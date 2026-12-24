package disasm

import (
	"maps"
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

// Locations are general registers, then two words for each vector register.
const (
	fieldVector = 32
	fieldRegs   = fieldVector + 64
	fieldZero   = 253 // reads as zero, ignores writes
	fieldStatic = 254 // memory operand with a static address
	fieldNone   = 255
)

const (
	fopOther   uint8 = iota // clobbers the registers in writes
	fopConst                // regs[0] = value
	fopAddress              // regs[0] = static address value
	fopMove                 // regs[0] = base + value
	fopMove32               // regs[0] = uint32(base)
	fopMix                  // regs[0] depends on base and index
	fopLoad                 // regs[:n] = 8-byte words at base + value
	fopStore                // 8-byte words at base + value = regs[:n]
	fopClear                // width other bytes stored at base + value
	fopWild                 // store at an unknown offset from base
	fopVector               // clobbers vector register regs[0]
	fopCompare              // flags = base <=> index, or value without index
	fopBranch               // goes to value if cond, else continues
	fopJump                 // goes to value
	fopCall                 // calls value; zero for an indirect call
	fopDuff                 // DUFFZERO or DUFFCOPY
	fopStop                 // never continues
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

type fieldOp struct {
	value       uint64
	offset      uint32
	writes      uint32
	kind, n     uint8
	regs        [4]uint8
	base, index uint8
	cond        uint8
	width       uint8
	keepFlags   bool
	push        bool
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
	regs        [fieldRegs]fieldValue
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
	if r == fieldZero {
		return fieldValue{kind: fieldConst}
	}
	return s.regs[r]
}

func (s *fieldState) set(r uint8, v fieldValue) {
	if r < fieldRegs {
		s.regs[r] = v
	}
}

type fieldBlock struct {
	first, last int // operations [first, last)
	taken, next int // successor blocks, or -1
	preds       []int
	in, out     *fieldState
	queued      bool
}

type fieldRead struct {
	addr  fieldValue
	block int
}

type fieldFlow struct {
	runtimeCalls FieldRuntime
	ops          []fieldOp
	blocks       []fieldBlock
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
	f := &fieldFlow{runtimeCalls: runtimeCalls, index: make(map[fieldSymbol]uint32), escaped: fieldTop}
	var ok bool
	switch arch {
	case "amd64":
		for _, r := range amd64ABI {
			f.params = append(f.params, uint8(r))
		}
		f.sp, f.bp, f.helpers = 4, 5, []uint8{7}
		f.duffWrites = 1<<6 | 1<<7
		ok = f.decodeX86(code, pc)
	case "arm64":
		for r := range uint8(16) {
			f.params = append(f.params, r)
		}
		// The word at the stack pointer holds the return address.
		f.sp, f.bp, f.outBase, f.helpers = 31, 29, 8, []uint8{20, 21}
		f.duffWrites = 1<<16 | 1<<17 | 1<<20 | 1<<21 | 1<<26 | 1<<27 | 1<<30
		ok = f.decodeA64(code, pc)
	default:
	}
	for i := range f.ops {
		op := &f.ops[i]
		if op.kind != fopCall || op.value == 0 {
			continue
		}
		if descriptorNoReturn(runtimeCalls.Entries[op.value]) {
			op.kind = fopStop
		} else if runtimeCalls.duff(op.value) {
			op.kind = fopDuff
		}
	}
	if !ok || !f.link(uint64(len(code)), pc) {
		return nil
	}
	return f
}

// link splits the operations into blocks. A branch into the middle of an
// instruction means that the decoding cannot be trusted.
func (f *fieldFlow) link(size, pc uint64) bool {
	starts := []uint32{0}
	for i := range f.ops {
		op := &f.ops[i]
		if op.kind == fopBranch || op.kind == fopJump {
			if t := op.value - pc; t < size {
				starts = append(starts, uint32(t))
			}
		}
		if (op.kind == fopBranch || op.kind == fopJump || op.kind == fopStop) && i+1 < len(f.ops) {
			starts = append(starts, f.ops[i+1].offset)
		}
	}
	slices.Sort(starts)
	starts = slices.Compact(starts)
	if len(starts) > fieldBlockLimit {
		return false
	}
	op := 0
	for _, start := range starts {
		for op < len(f.ops) && f.ops[op].offset < start {
			op++
		}
		if op == len(f.ops) || f.ops[op].offset != start {
			return false
		}
		if n := len(f.blocks); n > 0 {
			f.blocks[n-1].last = op
		}
		f.blocks = append(f.blocks, fieldBlock{first: op, last: len(f.ops), taken: -1, next: -1})
	}
	for i := range f.blocks {
		b := &f.blocks[i]
		op := &f.ops[b.last-1]
		if t := op.value - pc; (op.kind == fopBranch || op.kind == fopJump) && t < size {
			b.taken, _ = slices.BinarySearch(starts, uint32(t))
		}
		if op.kind != fopJump && op.kind != fopStop && i+1 < len(f.blocks) {
			b.next = i + 1
		}
	}
	for i, b := range f.blocks {
		if b.taken >= 0 {
			f.blocks[b.taken].preds = append(f.blocks[b.taken].preds, i)
		}
		if b.next >= 0 && b.next != b.taken {
			f.blocks[b.next].preds = append(f.blocks[b.next].preds, i)
		}
	}
	return true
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
	budget := 32*len(f.ops) + 4096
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
		block := &f.blocks[b]
		block.queued = false
		*budget -= block.last - block.first + 8*(1+len(block.preds))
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
		for _, succ := range [2]int{block.next, block.taken} {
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
	for _, p := range f.blocks[b].preds {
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
	block := &f.blocks[b]
	s := block.in.clone()
	s.compared = false // a condition only counts in the block that compares
	for i := block.first; i < block.last && !f.failed; i++ {
		f.step(s, &f.ops[i], b)
		f.failed = f.failed || s.regs[f.sp].kind != fieldFrame
	}
	block.out = s
}

func (f *fieldFlow) step(s *fieldState, op *fieldOp, b int) {
	switch op.kind {
	case fopConst:
		s.set(op.regs[0], fieldValue{kind: fieldConst, off: op.value})
	case fopAddress:
		s.set(op.regs[0], fieldValue{kind: fieldAddr, off: op.value})
	case fopMove:
		v := s.get(op.base).add(op.value)
		if op.regs[0] != f.bp && op.regs[0] != f.sp {
			f.argument(s, v)
		}
		s.set(op.regs[0], v)
	case fopMove32:
		v := s.get(op.base)
		if v.kind == fieldConst {
			v.off = uint64(uint32(v.off))
		} else {
			v = fieldValue{kind: fieldUnknown}
		}
		s.set(op.regs[0], v)
	case fopMix:
		v := fieldValue{kind: fieldUnknown}
		for _, r := range [2]uint8{op.base, op.index} {
			if r != fieldNone && s.get(r).stack() {
				v.kind = fieldSpill
			}
		}
		s.set(op.regs[0], v)
	case fopLoad:
		f.load(s, op, b)
	case fopStore, fopClear:
		f.store(s, op)
	case fopWild:
		if s.get(op.base).stack() {
			clear(s.slots)
		}
	case fopVector:
		s.regs[fieldVector+2*op.regs[0]] = fieldValue{kind: fieldUnknown}
		s.regs[fieldVector+2*op.regs[0]+1] = fieldValue{kind: fieldUnknown}
	case fopCompare:
		s.left, s.right, s.compared = s.get(op.base), fieldValue{kind: fieldConst, off: op.value}, true
		if op.index != fieldNone {
			s.right = s.get(op.index)
		}
	case fopCall, fopDuff:
		f.call(s, op)
	default:
	}
	for r := range uint8(32) {
		if op.writes&(1<<r) != 0 {
			s.regs[r] = fieldValue{kind: fieldUnknown}
		}
	}
	if !op.keepFlags {
		s.compared = false
	}
}

func (f *fieldFlow) load(s *fieldState, op *fieldOp, b int) {
	base := fieldValue{kind: fieldAddr, off: op.value}
	if op.base != fieldStatic {
		base = s.get(op.base).add(op.value)
	}
	for i, r := range op.regs[:op.n] {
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

func (f *fieldFlow) store(s *fieldState, op *fieldOp) {
	var words [4]fieldValue
	size := int64(op.width)
	if op.kind == fopStore {
		size = 8 * int64(op.n)
		for i, r := range op.regs[:op.n] {
			words[i] = s.get(r)
			if words[i].kind == fieldFrame && r != f.bp {
				f.escaped = min(f.escaped, int64(words[i].off))
			} else if words[i].kind == fieldSpill {
				f.escaped = fieldBottom
			}
		}
	}
	if op.base == fieldStatic || op.base == fieldNone {
		return
	}
	// Go stores through a pointer write the variable's own type, and the
	// function initializes a variable directly before its address is used. So
	// a pointer that is not derived from the stack pointer here cannot give a
	// slot another type.
	addr := s.get(op.base).add(op.value)
	if addr.kind == fieldSpill {
		clear(s.slots)
	}
	if addr.kind != fieldFrame {
		return
	}
	if !op.push {
		f.argument(s, addr)
	}
	from := int64(addr.off)
	for off := from - 7; off < from+size; off++ {
		delete(s.slots, off)
	}
	for i := range int64(op.n) {
		if words[i].kind > fieldUnknown && len(s.slots) < fieldSlotLimit {
			s.slots[from+8*i] = words[i]
		}
	}
}

func (f *fieldFlow) call(s *fieldState, op *fieldOp) {
	if f.recording && f.wanted != nil && op.kind == fopCall && op.value != 0 {
		f.recordCall(s, op.value)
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
	if f.runtimeCalls.Entries[op.value] == "mapassign_faststr" {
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
	if op.kind == fopDuff {
		// The compiler keeps live arguments in other general registers.
		clear(s.regs[fieldVector:])
		for r := range uint8(fieldVector) {
			if f.duffWrites&(1<<r) != 0 {
				s.regs[r] = fieldValue{}
			}
		}
		return
	}
	sp := s.regs[f.sp]
	s.regs = [fieldRegs]fieldValue{}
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
