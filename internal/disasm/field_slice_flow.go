package disasm

import (
	"maps"
	"math/bits"
	"slices"
)

const (
	// FieldCodeLimit bounds the size of a single function before decoding.
	FieldCodeLimit  = 128 << 10
	fieldBlockLimit = 1024
	fieldSlotLimit  = 512
	fieldUseLimit   = 256
	fieldOffsetMax  = 1 << 16 // largest struct field offset or array stride
	fieldTop        = 1 << 62
	fieldBottom     = -1 << 62
)

const (
	fieldAlways uint8 = iota // condition not modeled
	fieldEQ
	fieldNE
	fieldLT
	fieldGE
	fieldGT
	fieldLE
)

func fieldCond(c effectCond) uint8 {
	switch c {
	case condEQ, condCBZ:
		return fieldEQ
	case condNE, condCBNZ:
		return fieldNE
	case condULT, condSLT:
		return fieldLT
	case condUGE, condSGE:
		return fieldGE
	case condUGT, condSGT:
		return fieldGT
	case condULE, condSLE:
		return fieldLE
	default:
		return fieldAlways
	}
}

const (
	fieldUndef   uint8 = iota // not written since the last call
	fieldUnknown              // written, but not modeled
	fieldSpill                // some address in the stack frame
	fieldConst                // off
	fieldAddr                 // static address off
	fieldFrame                // stack pointer at function entry plus off
	fieldSym                  // symbol sym plus off
)

type fieldValue struct {
	off  uint64
	sym  uint32
	kind uint8
}

func (v fieldValue) add(n uint64) fieldValue {
	switch v.kind {
	case fieldConst, fieldAddr, fieldFrame, fieldSym:
		v.off += n
	case fieldUndef:
		v.kind = fieldUnknown
	default:
	}
	return v
}

func (v fieldValue) stack() bool { return v.kind == fieldFrame || v.kind == fieldSpill }

const (
	symParam uint8 = iota // parameter register at entry
	symLoad               // word loaded from addr
	symPhi                // value of a location at the start of a block
)

type fieldSymbol struct {
	addr  fieldValue
	loc   int64 // register, or stack offset if slot
	block int32
	kind  uint8
	slot  bool
}

type fieldState struct {
	regs        [effRegs]fieldValue
	slots       map[int64]fieldValue // words, by offset from the entry stack pointer
	left, right fieldValue
	compared    bool
}

func (s *fieldState) clone() *fieldState {
	c := *s
	c.slots = maps.Clone(s.slots)
	return &c
}

func (s *fieldState) get(r uint8) fieldValue {
	if r == effZero {
		return fieldValue{kind: fieldConst}
	}
	return s.regs[r]
}

func (s *fieldState) set(r uint8, v fieldValue) {
	if r < effRegs {
		s.regs[r] = v
	}
}

type fieldBlockState struct {
	in, out *fieldState
	queued  bool
}

type fieldRead struct {
	addr  fieldValue
	block int
}

type fieldFlow struct {
	runtimeCalls FieldRuntime
	cfg          *FuncCFG
	blocks       []fieldBlockState
	symbols      []fieldSymbol
	index        map[fieldSymbol]uint32
	params       []uint8
	helpers      []uint8 // pointer arguments of DUFFZERO and DUFFCOPY
	duffWrites   uint32  // general registers that DUFFZERO and DUFFCOPY change
	sp, bp       uint8
	outBase      uint64 // first stack argument, relative to the stack pointer
	escaped      int64  // lowest stack address stored to memory
	outgoing     bool   // passes arguments on the stack
	failed       bool

	recording bool
	wanted    func(uint64) bool
	calls     []FieldSliceCall
	reads     []fieldRead
}

func newFieldFlow(code []byte, pc uint64, arch string, runtimeCalls FieldRuntime) *fieldFlow {
	if len(code) == 0 || len(code) > FieldCodeLimit || pc+uint64(len(code)) < pc {
		return nil
	}
	cfg := decodeFuncCFG(code, pc, arch)
	if cfg == nil {
		return nil
	}
	if cfg.BadDecode || cfg.HasIndirect || cfg.HasUnknownFlow {
		cfg.release()
		return nil
	}
	f := &fieldFlow{
		runtimeCalls: runtimeCalls,
		cfg:          cfg,
		index:        make(map[fieldSymbol]uint32),
		sp:           cfg.SP,
		bp:           cfg.BP,
		escaped:      fieldTop,
	}
	switch arch {
	case "amd64":
		for _, r := range amd64ABI {
			f.params = append(f.params, uint8(r))
		}
		f.helpers = []uint8{7}
		f.duffWrites = 1<<6 | 1<<7
	case "arm64":
		for r := range uint8(16) {
			f.params = append(f.params, r)
		}
		// The word at the stack pointer holds the return address.
		f.outBase, f.helpers = 8, []uint8{20, 21}
		f.duffWrites = 1<<16 | 1<<17 | 1<<20 | 1<<21 | 1<<26 | 1<<27 | 1<<30
	default:
		cfg.release()
		return nil
	}
	for i := range cfg.Ops {
		op := &cfg.Ops[i]
		if op.Kind == effBarrier || op.Writes&(1<<f.sp) != 0 {
			cfg.release()
			return nil
		}
		if op.Kind != effCall || op.Imm == 0 {
			continue
		}
		if descriptorNoReturn(runtimeCalls.Entries[op.Imm]) {
			op.Kind = effStop
		} else if runtimeCalls.duff(op.Imm) {
			op.Kind = effDuff
		}
	}
	if !cfg.buildBlocks(fieldBlockLimit) {
		cfg.release()
		return nil
	}
	f.blocks = make([]fieldBlockState, len(cfg.Blocks))
	return f
}

func (f *fieldFlow) release() {
	if f != nil && f.cfg != nil {
		f.cfg.release()
		f.cfg = nil
	}
}

func (f *fieldFlow) symbol(s fieldSymbol) fieldValue {
	id, ok := f.index[s]
	if !ok {
		id = uint32(len(f.symbols))
		f.symbols = append(f.symbols, s)
		f.index[s] = id
	}
	return fieldValue{kind: fieldSym, sym: id}
}

// run finds the state at the start of every block. A budget bounds the work;
// a function that exceeds it has no result.
func (f *fieldFlow) run() bool {
	budget := 32*len(f.cfg.Ops) + 4096
	for {
		// Which slots a call may change depends on every address stored
		// anywhere in the function, so repeat until that is known.
		escaped := f.escaped
		if !f.solve(&budget) {
			return false
		}
		if f.escaped == escaped {
			break
		}
	}
	f.recording = true // evidence only comes from final states
	for b := range f.blocks {
		if f.blocks[b].in != nil {
			f.exec(b)
		}
	}
	return !f.failed
}

func (f *fieldFlow) solve(budget *int) bool {
	for i := range f.blocks {
		f.blocks[i].in, f.blocks[i].out = nil, nil
	}
	work := []int{0}
	for len(work) > 0 {
		b := work[len(work)-1]
		work = work[:len(work)-1]
		cfgBlock := &f.cfg.Blocks[b]
		block := &f.blocks[b]
		block.queued = false
		*budget -= cfgBlock.Last - cfgBlock.First + 8*(1+len(cfgBlock.Preds))
		if *budget < 0 || len(f.symbols) > 1<<16 {
			return false
		}
		in := f.join(b)
		if block.in != nil && in.regs == block.in.regs && maps.Equal(in.slots, block.in.slots) {
			continue
		}
		block.in = in
		if f.exec(b); f.failed {
			return false
		}
		for _, succ := range [2]int{cfgBlock.Next, cfgBlock.Taken} {
			if succ >= 0 && !f.blocks[succ].queued {
				f.blocks[succ].queued = true
				work = append(work, succ)
			}
		}
	}
	return true
}

func (f *fieldFlow) entry() *fieldState {
	s := &fieldState{slots: make(map[int64]fieldValue)}
	for i, r := range f.params {
		s.regs[r] = f.symbol(fieldSymbol{kind: symParam, loc: int64(i)})
	}
	s.regs[f.sp] = fieldValue{kind: fieldFrame}
	return s
}

// join merges the final states of the predecessors reached so far. A location
// becomes a phi symbol only if they disagree. A predecessor that still has the
// phi of this block did not change the location since.
func (f *fieldFlow) join(b int) *fieldState {
	var from []*fieldState
	if b == 0 {
		from = append(from, f.entry())
	}
	for _, p := range f.cfg.Blocks[b].Preds {
		if f.blocks[p].out != nil {
			from = append(from, f.blocks[p].out)
		}
	}
	if len(from) == 1 {
		// exec clones the input before writing any register or slot.
		return from[0]
	}
	in := from[0].clone()
	values := make([]fieldValue, len(from))
	for r := range in.regs {
		for i, s := range from {
			values[i] = s.regs[r]
		}
		in.regs[r] = f.merge(values, fieldSymbol{kind: symPhi, block: int32(b), loc: int64(r)})
	}
	for off := range from[0].slots {
		for i, s := range from {
			values[i] = s.slots[off]
		}
		v := f.merge(values, fieldSymbol{kind: symPhi, block: int32(b), loc: off, slot: true})
		if v.kind <= fieldUnknown {
			delete(in.slots, off)
		} else {
			in.slots[off] = v
		}
	}
	return in
}

func (f *fieldFlow) merge(values []fieldValue, phi fieldSymbol) fieldValue {
	result := values[0]
	if !slices.ContainsFunc(values, func(v fieldValue) bool { return v != result }) {
		return result
	}
	self := f.symbol(phi)
	result = self
	for _, v := range values {
		switch {
		case v == self || v == result:
		case result == self:
			result = v
		case v.stack() || result.stack():
			return fieldValue{kind: fieldSpill}
		case v.kind == fieldUndef || result.kind == fieldUndef:
			result = fieldValue{}
		case v.kind == fieldUnknown || result.kind == fieldUnknown:
			result = fieldValue{kind: fieldUnknown}
		default:
			return fieldConflict(values, self)
		}
	}
	return result
}

// fieldConflict returns the phi symbol unless an input has no usable value.
func fieldConflict(values []fieldValue, self fieldValue) fieldValue {
	result := self
	for _, v := range values {
		if v.stack() {
			return fieldValue{kind: fieldSpill}
		}
		if v.kind <= fieldUnknown && (result == self || v.kind < result.kind) {
			result = fieldValue{kind: v.kind}
		}
	}
	return result
}

func (f *fieldFlow) exec(b int) {
	cfgBlock := &f.cfg.Blocks[b]
	block := &f.blocks[b]
	s := block.in.clone()
	s.compared = false // a condition only counts in the block that compares
	for i := cfgBlock.First; i < cfgBlock.Last && !f.failed; i++ {
		f.step(s, &f.cfg.Ops[i], b)
		f.failed = f.failed || s.regs[f.sp].kind != fieldFrame
	}
	block.out = s
}

func (f *fieldFlow) step(s *fieldState, op *InstEffect, b int) {
	switch op.Kind {
	case effConst:
		s.set(op.Regs[0], fieldValue{kind: fieldConst, off: op.Imm})
	case effAddress:
		s.set(op.Regs[0], fieldValue{kind: fieldAddr, off: op.Imm})
	case effMove:
		v := s.get(op.Base).add(op.Imm)
		if op.Regs[0] != f.bp && op.Regs[0] != f.sp {
			f.argument(s, v)
		}
		s.set(op.Regs[0], v)
	case effCopy:
		switch op.Width {
		case 64:
			v := s.get(op.Base)
			if op.Regs[0] != f.bp && op.Regs[0] != f.sp {
				f.argument(s, v)
			}
			s.set(op.Regs[0], v)
		case 32:
			v := s.get(op.Base)
			if v.kind == fieldConst {
				v.off = uint64(uint32(v.off))
			} else {
				v = fieldValue{kind: fieldUnknown}
			}
			s.set(op.Regs[0], v)
		default:
			s.set(op.Regs[0], fieldValue{kind: fieldUnknown})
		}
	case effMix:
		v := fieldValue{kind: fieldUnknown}
		for _, r := range [2]uint8{op.Base, op.Index} {
			if r != effNone && s.get(r).stack() {
				v.kind = fieldSpill
			}
		}
		s.set(op.Regs[0], v)
	case effBound:
		s.set(op.Regs[0], fieldValue{kind: fieldUnknown})
	case effLoad:
		if op.Width == 64 && op.Base != effNone {
			f.load(s, op, b)
		} else {
			for _, r := range op.Regs[:op.N] {
				s.set(r, fieldValue{kind: fieldUnknown})
			}
		}
	case effStore:
		if op.Width == 64 {
			f.store(s, op)
		} else {
			f.clearSlots(s, op, int64(op.Width/8)*int64(op.N))
		}
	case effClear:
		size := int64(op.Width)
		if size == 0 {
			size = 16
		}
		f.clearSlots(s, op, size)
	case effWild:
		if op.Base != effNone && s.get(op.Base).stack() {
			clear(s.slots)
		}
	case effVectorOp:
		if op.N == 0 {
			for r := range uint8(32) {
				s.regs[effVector+2*r] = fieldValue{kind: fieldUnknown}
				s.regs[effVector+2*r+1] = fieldValue{kind: fieldUnknown}
			}
		} else {
			for _, r := range op.Regs[:op.N] {
				s.regs[effVector+2*r] = fieldValue{kind: fieldUnknown}
				s.regs[effVector+2*r+1] = fieldValue{kind: fieldUnknown}
			}
		}
	case effCompare:
		if op.Width == 64 {
			s.left, s.right, s.compared = s.get(op.Base), fieldValue{kind: fieldConst, off: op.Imm}, true
			if op.Index != effNone {
				s.right = s.get(op.Index)
			}
		} else {
			s.compared = false
		}
	case effBranch:
		if op.Cond == condCBZ || op.Cond == condCBNZ {
			s.left, s.right, s.compared = s.get(op.Base), fieldValue{kind: fieldConst}, true
		}
	case effCall, effDuff:
		f.call(s, op)
	default:
	}
	for mask := op.Writes; mask != 0; {
		r := uint8(bits.TrailingZeros32(mask))
		mask &= mask - 1
		s.regs[r] = fieldValue{kind: fieldUnknown}
	}
	if op.setsFlags() && op.Kind != effCompare {
		s.compared = false
	}
}

func (f *fieldFlow) load(s *fieldState, op *InstEffect, b int) {
	base := fieldValue{kind: fieldAddr, off: op.Imm}
	if op.Base != effStatic {
		base = s.get(op.Base).add(op.Imm)
	}
	for i, r := range op.Regs[:op.N] {
		addr := base.add(8 * uint64(i))
		v := fieldValue{kind: fieldUnknown}
		switch addr.kind {
		case fieldFrame:
			if f.escaped != fieldTop {
				v.kind = fieldSpill // a forgotten slot may hold a stack address
			}
			if slot, ok := s.slots[int64(addr.off)]; ok {
				v = slot
			}
		case fieldAddr, fieldSym:
			v = f.symbol(fieldSymbol{kind: symLoad, addr: addr})
			if f.recording && addr.kind == fieldSym {
				f.reads = append(f.reads, fieldRead{addr, b})
			}
		default:
		}
		s.set(r, v)
	}
}

// argument notices the use of the outgoing argument area. A callee may return
// other results in the same slots, which this analysis does not see.
func (f *fieldFlow) argument(s *fieldState, v fieldValue) {
	if v.kind == fieldFrame && int64(v.off) < 0 && v.off == s.regs[f.sp].off+f.outBase {
		f.outgoing = true
	}
}

func (f *fieldFlow) clearSlots(s *fieldState, op *InstEffect, size int64) {
	if op.Base == effStatic || op.Base == effNone {
		return
	}
	addr := s.get(op.Base).add(op.Imm)
	if addr.kind == fieldSpill {
		clear(s.slots)
	}
	if addr.kind != fieldFrame {
		return
	}
	if op.Flags&effFlagPush == 0 {
		f.argument(s, addr)
	}
	from := int64(addr.off)
	for off := from - 7; off < from+size; off++ {
		delete(s.slots, off)
	}
}

func (f *fieldFlow) store(s *fieldState, op *InstEffect) {
	var words [4]fieldValue
	size := 8 * int64(op.N)
	for i, r := range op.Regs[:op.N] {
		words[i] = s.get(r)
		if words[i].kind == fieldFrame && r != f.bp {
			f.escaped = min(f.escaped, int64(words[i].off))
		} else if words[i].kind == fieldSpill {
			f.escaped = fieldBottom
		}
	}
	if op.Base == effStatic || op.Base == effNone {
		return
	}
	// Go stores through a pointer write the variable's own type, and the
	// function initializes a variable directly before its address is used. So
	// a pointer that is not derived from the stack pointer here cannot give a
	// slot another type.
	addr := s.get(op.Base).add(op.Imm)
	if addr.kind == fieldSpill {
		clear(s.slots)
	}
	if addr.kind != fieldFrame {
		return
	}
	if op.Flags&effFlagPush == 0 {
		f.argument(s, addr)
	}
	from := int64(addr.off)
	for off := from - 7; off < from+size; off++ {
		delete(s.slots, off)
	}
	for i := range int64(op.N) {
		if words[i].kind > fieldUnknown && len(s.slots) < fieldSlotLimit {
			s.slots[from+8*i] = words[i]
		}
	}
}

func (f *fieldFlow) call(s *fieldState, op *InstEffect) {
	if f.recording && f.wanted != nil && op.Kind == effCall && op.Imm != 0 {
		f.recordCall(s, op.Imm)
	}
	from := f.escaped
	consider := func(r uint8) {
		if v := s.regs[r]; v.kind == fieldFrame {
			from = min(from, int64(v.off))
		} else if v.kind == fieldSpill {
			from = fieldBottom
		}
	}
	// A register left undefined after a call does not rule out a stack
	// address in a later argument.
	params := f.params
	// runtime.mapassign_faststr takes (*MapType, *Map, string). After
	// those four words the compiler may leave a pointer to a local copy
	// of the enclosing struct in the next register.
	if f.runtimeCalls.Entries[op.Imm] == "mapassign_faststr" {
		params = params[:4]
	}
	for _, r := range params {
		if s.regs[r].kind == fieldUndef {
			continue
		}
		consider(r)
	}
	for _, r := range f.helpers {
		consider(r)
	}
	for off, v := range s.slots {
		_, static := f.header(v)
		if static || off+8 > from {
			delete(s.slots, off)
		}
	}
	if op.Kind == effDuff {
		// The compiler keeps live arguments in other general registers.
		clear(s.regs[effVector:])
		for r := range uint8(effVector) {
			if f.duffWrites&(1<<r) != 0 {
				s.regs[r] = fieldValue{}
			}
		}
		return
	}
	sp := s.regs[f.sp]
	s.regs = [effRegs]fieldValue{}
	s.regs[f.sp] = sp
}

// header returns the static address a word was loaded from.
func (f *fieldFlow) header(v fieldValue) (uint64, bool) {
	if v.kind != fieldSym || v.off != 0 || f.symbols[v.sym].kind != symLoad || f.symbols[v.sym].addr.kind != fieldAddr {
		return 0, false
	}
	return f.symbols[v.sym].addr.off, true
}

func (f *fieldFlow) recordCall(s *fieldState, target uint64) {
	const limit = 1 << 14
	if len(f.calls) >= limit {
		return
	}
	var offsets []int64
	for i, r := range f.params {
		arg := s.regs[r]
		// Positive call evidence requires a contiguous argument list.
		// Clobber analysis in call must also consider later registers.
		if arg.kind == fieldUndef {
			return
		}
		if arg.kind != fieldFrame {
			continue
		}
		var count uint64
		if i+1 < len(f.params) && s.regs[f.params[i+1]].kind == fieldConst {
			count = s.regs[f.params[i+1]].off
		}
		start := int64(arg.off)
		if offsets == nil {
			offsets = slices.Sorted(maps.Keys(s.slots))
		}
		for _, off := range offsets {
			slot, ok := f.header(s.slots[off])
			if !ok || off < start || !f.wanted(slot) {
				continue
			}
			length, okLen := f.header(s.slots[off+8])
			capacity, okCap := f.header(s.slots[off+16])
			if okLen && okCap && length == slot+8 && capacity == slot+16 {
				f.calls = append(f.calls, FieldSliceCall{Target: target, Slot: slot, Offset: uint64(off - start), Arg: i, Count: count})
				if len(f.calls) == limit {
					return
				}
			}
		}
	}
}
