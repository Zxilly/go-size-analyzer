package disasm

import (
	"cmp"
	"math/bits"
	"slices"
	"strings"
)

// InitSlice is a pointer, length and capacity that one function stores, each
// exactly once, into three consecutive words. The stores alone do not prove
// that the words form a slice, and they say nothing about the element width.
type InitSlice struct {
	Header, Addr, Len uint64
}

// SliceAccess is an element access behind a compiler bounds check. Offset
// locates the slice header: an absolute address, or relative to the pointer
// that general register Reg holds on entry if Param is set.
type SliceAccess struct {
	Offset, Stride uint64
	Reg            uint8
	Param          bool
}

// SliceCall is a direct call or tail jump made with a constant in a register.
type SliceCall struct {
	Callee, Value uint64
	Reg           uint8
}

// SliceFacts holds what one function proves about slices with static headers.
type SliceFacts struct {
	Slices   []InitSlice
	Accesses []SliceAccess
	Calls    []SliceCall
}

const (
	maxSliceStride = 1 << 20
	maxSliceGuards = 32
	maxSliceFacts  = 1 << 16
	minStaticAddr  = 1 << 12
)

// InitSliceFacts follows register values through one complete function.
//
// An access proves the element width only if all of the following hold: the
// base was loaded from a word, the index was compared with the word after it,
// failing that comparison leads to an index panic, and the accessed address is
// base + index*stride + field with the field inside one stride. The scaled
// index must be the very value that was compared, so b[4*i] of a byte slice is
// not mistaken for a four byte element.
//
// States meet at forward branches and are dropped at loop heads. A function
// that cannot be decoded completely, or that has an indirect jump, yields
// nothing. calls maps runtime entry points to names without "runtime.".
func InitSliceFacts(code []byte, pc uint64, arch string, calls map[uint64]string) (SliceFacts, bool) {
	if len(code) == 0 || len(code) > descriptorCodeLimit || pc+uint64(len(code)) < pc {
		return SliceFacts{}, false
	}
	decode := descriptorDecodeX86
	step := sliceStepX86
	stack := 4
	switch arch {
	case "amd64":
	case "arm64":
		decode, step, stack = descriptorDecodeA64, sliceStepA64, 31
	default:
		return SliceFacts{}, false
	}
	f, ok := descriptorBuffers.Get().(*descriptorFlow)
	if !ok {
		f = new(descriptorFlow)
	}
	defer f.release()
	f.reset()
	if !decode(f, code, pc) || !f.link(uint64(len(code)), pc, calls, arch) || f.indirect {
		return SliceFacts{}, false
	}

	t := newSliceTracker(stack)
	for r := range t.regs {
		t.regs[r] = t.value(sliceOrigin{kind: sliceEntry, reg: uint8(r)})
	}
	pending := make(map[uint32]*sliceState)
	live := true
	for i := range f.ops {
		op := &f.ops[i]
		if op.entry != 0 {
			live = t.join(f, i, live, pending, calls)
		}
		if !live {
			continue
		}
		end := uint32(len(code))
		if i+1 < len(f.ops) {
			end = f.ops[i+1].offset
		}
		target := op.value - pc
		switch op.kind {
		case descriptorCall, descriptorHelper:
			t.call(op.value)
			t.forget(descriptorAll)
		case descriptorStop:
			live = false
		case descriptorJump:
			if target < uint64(len(code)) {
				t.branch(pending, uint32(target))
			} else {
				t.call(op.value)
			}
			live = false
		case descriptorBranch:
			if target < uint64(len(code)) && f.indexPanic(target, calls) {
				t.guard(sliceCondition(code[op.offset:end], arch))
			} else if target < uint64(len(code)) {
				t.branch(pending, uint32(target))
			}
		default:
			step(t, code[op.offset:end], pc+uint64(op.offset), op.writes)
		}
		if len(t.words) > maxSliceFacts || len(t.accesses)+len(t.calls) > maxSliceFacts {
			return SliceFacts{}, false
		}
	}
	return t.facts(), true
}

type sliceOriginKind uint8

const (
	sliceOpaque sliceOriginKind = iota
	sliceEntry                  // the value of reg on entry
	sliceStatic                 // loaded from the address off
	sliceParam                  // loaded from the entry value of reg, plus off
)

type sliceOrigin struct {
	off  uint64
	kind sliceOriginKind
	reg  uint8
}

// sliceValue is ma*a + mb*b + c modulo 2^64, where a and b number values that
// never change. Zero is no term. Terms are ordered to make values comparable.
type sliceValue struct {
	ma, mb, c uint64
	a, b      uint32
}

// sliceUnknown defers numbering a value until something reads the register.
const sliceUnknown = ^uint32(0)

func sliceConst(c uint64) sliceValue { return sliceValue{c: c} }

func (v sliceValue) constant() bool { return v.a == 0 && v.b == 0 }

// single reports the only term of v.
func (v sliceValue) single() (id uint32, scale uint64, ok bool) {
	return v.a, v.ma, v.a != 0 && v.b == 0
}

func (v sliceValue) scale(k uint64) (sliceValue, bool) {
	if k == 0 {
		return sliceValue{}, true
	}
	v.ma, v.mb, v.c = v.ma*k, v.mb*k, v.c*k
	// A product that wraps to zero no longer names its term.
	return v, (v.a == 0 || v.ma != 0) && (v.b == 0 || v.mb != 0)
}

func (v sliceValue) add(w sliceValue) (sliceValue, bool) {
	v.c += w.c
	for _, term := range [2]struct {
		id uint32
		m  uint64
	}{{w.a, w.ma}, {w.b, w.mb}} {
		switch {
		case term.id == 0:
		case term.id == v.a:
			v.ma += term.m
		case term.id == v.b:
			v.mb += term.m
		case v.a == 0:
			v.a, v.ma = term.id, term.m
		case v.b == 0:
			v.b, v.mb = term.id, term.m
		default:
			return sliceValue{}, false
		}
		if v.a != 0 && v.ma == 0 {
			v.a, v.ma, v.b, v.mb = v.b, v.mb, 0, 0
		}
		if v.b != 0 && v.mb == 0 {
			v.b = 0
		}
		if v.b != 0 && v.b < v.a {
			v.a, v.ma, v.b, v.mb = v.b, v.mb, v.a, v.ma
		}
	}
	return v, true
}

// A guard states that index is below the word loaded from length.
type sliceGuard struct {
	length       sliceOrigin
	index        uint32
	scale, delta uint64
}

type sliceState struct {
	regs     [32]sliceValue
	guards   []sliceGuard
	x, y     sliceValue // operands of the comparison that set the flags
	compared bool
	slots    []sliceSlot // saved registers, only tracked by sliceReader
}

type sliceWord struct {
	value  uint64
	writes int
	known  bool
}

type sliceTracker struct {
	sliceState
	stack    int
	origins  []sliceOrigin
	words    map[uint64]sliceWord
	scaled   map[uint32]bool // compared after multiplication
	accesses map[SliceAccess]uint32
	calls    map[SliceCall]struct{}
	// repeated holds further indexes that proved an access already found.
	repeated   []sliceIndexed
	rangeSteps map[uint32]*sliceReadStep // optional pointer and length inductions
}

type sliceIndexed struct {
	access SliceAccess
	index  uint32
}

func newSliceTracker(stack int) *sliceTracker {
	return &sliceTracker{
		stack: stack, origins: make([]sliceOrigin, 1, 256),
		words: make(map[uint64]sliceWord), scaled: make(map[uint32]bool),
		accesses: make(map[SliceAccess]uint32), calls: make(map[SliceCall]struct{}),
	}
}

func (t *sliceTracker) value(o sliceOrigin) sliceValue {
	t.origins = append(t.origins, o)
	return sliceValue{a: uint32(len(t.origins) - 1), ma: 1}
}

func (t *sliceTracker) opaque() sliceValue { return t.value(sliceOrigin{}) }

func (t *sliceTracker) get(r int) sliceValue {
	// Pushes and prologues move the stack pointer without a tracked write.
	if r < 0 || r >= len(t.regs) || r == t.stack {
		return t.opaque()
	}
	if t.regs[r].a == sliceUnknown {
		t.regs[r] = t.opaque()
	}
	return t.regs[r]
}

func (t *sliceTracker) set(r int, v sliceValue) {
	if r >= 0 && r < len(t.regs) && r != t.stack {
		t.regs[r] = v
	}
}

func (t *sliceTracker) forget(writes uint32) {
	for writes != 0 {
		r := bits.TrailingZeros32(writes)
		t.regs[r] = sliceValue{a: sliceUnknown}
		writes &= writes - 1
	}
	t.compared = false
}

// sum returns x + y*k, or an unrelated value if that has too many terms.
func (t *sliceTracker) sum(x, y sliceValue, k uint64) sliceValue {
	if y, ok := y.scale(k); ok {
		if v, ok := x.add(y); ok {
			return v
		}
	}
	return t.opaque()
}

func (t *sliceTracker) load(at sliceValue) sliceValue {
	if at.constant() {
		return t.value(sliceOrigin{kind: sliceStatic, off: at.c})
	}
	if id, scale, ok := at.single(); ok && scale == 1 && t.origins[id].kind == sliceEntry {
		return t.value(sliceOrigin{kind: sliceParam, reg: t.origins[id].reg, off: at.c})
	}
	return t.opaque()
}

func (t *sliceTracker) store(at, v sliceValue, size uint64) {
	if !at.constant() || at.c+64 < at.c {
		return
	}
	if size == 8 && at.c%8 == 0 {
		w := t.words[at.c]
		t.words[at.c] = sliceWord{value: v.c, known: v.constant(), writes: w.writes + 1}
		return
	}
	// Partial and wide stores are not one header word each.
	for word := at.c &^ 7; word < at.c+min(max(size, 1), 64); word += 8 {
		t.words[word] = sliceWord{writes: 2}
	}
}

func (t *sliceTracker) compare(x, y sliceValue) {
	t.x, t.y, t.compared = x, y, true
	for _, v := range [2]sliceValue{x, y} {
		if v.a != 0 && v.ma != 1 {
			t.scaled[v.a] = true
		}
		if v.b != 0 && v.mb != 1 {
			t.scaled[v.b] = true
		}
	}
}

type sliceCond uint8

const (
	sliceCondOther sliceCond = iota
	sliceCondHS              // unsigned x >= y
	sliceCondLS              // unsigned x <= y
)

// guard records the index check that holds when cond did not branch.
func (t *sliceTracker) guard(cond sliceCond) {
	if !t.compared || len(t.guards) >= maxSliceGuards {
		return
	}
	index, length := t.x, t.y
	switch cond {
	case sliceCondHS:
	case sliceCondLS:
		index, length = length, index
	default:
		return
	}
	n, scale, ok := length.single()
	if !ok || scale != 1 || length.c != 0 || t.origins[n].kind < sliceStatic {
		return
	}
	if i, scale, ok := index.single(); ok {
		// Clip the slice so that states sharing a prefix stay independent.
		t.guards = append(slices.Clip(t.guards), sliceGuard{t.origins[n], i, scale, index.c})
	}
}

func (t *sliceTracker) access(at sliceValue, size uint64) {
	if t.rangeSteps != nil && at.b == 0 && at.ma == 1 && size != 0 {
		if step := t.rangeSteps[at.a]; step != nil {
			if at.c > maxSliceStride || size > maxSliceStride-at.c {
				step.bad = true
			} else {
				step.width = max(step.width, at.c+size)
			}
		}
	}
	if at.a == 0 || at.b == 0 || size == 0 || len(t.guards) == 0 {
		return
	}
	t.accessBy(at.a, at.ma, at.b, at.mb, at.c, size)
	t.accessBy(at.b, at.mb, at.a, at.ma, at.c, size)
}

func (t *sliceTracker) accessBy(base uint32, one uint64, index uint32, stride, offset, size uint64) {
	header := t.origins[base]
	if one != 1 || header.kind < sliceStatic || stride == 0 || stride > maxSliceStride {
		return
	}
	length := header
	length.off += 8
	for _, g := range t.guards {
		field := offset - stride*g.delta
		if g.length != length || g.index != index || g.scale != 1 || field >= stride || size > stride-field {
			continue
		}
		a := SliceAccess{Offset: header.off, Stride: stride}
		if header.kind == sliceParam {
			a.Param, a.Reg = true, header.reg
		}
		if old, ok := t.accesses[a]; !ok {
			t.accesses[a] = index
		} else if old != index && len(t.repeated) < maxSliceFacts {
			t.repeated = append(t.repeated, sliceIndexed{a, index})
		}
		return
	}
}

func (t *sliceTracker) call(callee uint64) {
	for r, v := range t.regs {
		if r != t.stack && v.constant() && v.c >= minStaticAddr {
			t.calls[SliceCall{Callee: callee, Value: v.c, Reg: uint8(r)}] = struct{}{}
		}
	}
}

func (t *sliceTracker) branch(pending map[uint32]*sliceState, target uint32) {
	if old := pending[target]; old != nil {
		old.meet(&t.sliceState)
		return
	}
	s := t.sliceState
	pending[target] = &s
}

// meet keeps only what holds on both paths.
func (s *sliceState) meet(o *sliceState) {
	for r := range s.regs {
		if s.regs[r] != o.regs[r] {
			s.regs[r] = sliceValue{a: sliceUnknown}
		}
	}
	var guards []sliceGuard
	for _, g := range s.guards {
		if slices.Contains(o.guards, g) {
			guards = append(guards, g)
		}
	}
	s.guards, s.compared = guards, false
	s.slots = meetSlots(s.slots, o.slots)
}

// join enters a branch target. It reports whether a known path reaches it.
func (t *sliceTracker) join(f *descriptorFlow, i int, live bool, pending map[uint32]*sliceState, calls map[uint64]string) bool {
	offset := f.ops[i].offset
	for _, edge := range f.edges[f.ops[i].entry-1:] {
		if edge.target != offset {
			break
		}
		if int(edge.source) < i || i == 0 && f.restarts(int(edge.source), calls) {
			continue
		}
		// The rest of the loop has not been seen, so nothing is known here.
		t.guards = nil
		t.forget(descriptorAll)
		delete(pending, offset)
		return true
	}
	if s := pending[offset]; s != nil {
		delete(pending, offset)
		if live {
			t.meet(s)
		} else {
			t.sliceState = *s
		}
		return true
	}
	return live
}

// restarts recognizes the jump back to the entry after growing the stack.
// The compiler reloads the argument registers in front of it.
func (f *descriptorFlow) restarts(source int, calls map[uint64]string) bool {
	if f.ops[source].kind != descriptorJump {
		return false
	}
	for i := source - 1; i >= max(0, source-40); i-- {
		switch f.ops[i].kind {
		case descriptorPlain, descriptorNop:
		case descriptorCall:
			return strings.HasPrefix(calls[f.ops[i].value], "morestack")
		default:
			return false
		}
	}
	return false
}

// indexPanic reports whether the block at target only raises an index panic.
func (f *descriptorFlow) indexPanic(target uint64, calls map[uint64]string) bool {
	i, ok := slices.BinarySearchFunc(f.ops, target, func(op descriptorOp, target uint64) int {
		return cmp.Compare(uint64(op.offset), target)
	})
	if !ok {
		return false
	}
	for _, op := range f.ops[i:min(len(f.ops), i+8)] {
		switch op.kind {
		case descriptorPlain, descriptorNop, descriptorAddress, descriptorCopy:
		case descriptorStop:
			name := calls[op.value]
			return IsIndexPanic(name)
		default:
			return false
		}
	}
	return false
}

func (t *sliceTracker) facts() SliceFacts {
	var facts SliceFacts
	for header, ptr := range t.words {
		length, capacity := t.words[header+8], t.words[header+16]
		if ptr.once() && length.once() && capacity.once() && ptr.value >= minStaticAddr && length.value > 0 && length.value <= capacity.value {
			facts.Slices = append(facts.Slices, InitSlice{header, ptr.value, length.value})
		}
	}
	proven := make(map[SliceAccess]bool)
	for a, index := range t.accesses {
		if !t.scaled[index] {
			proven[a] = true
		}
	}
	for _, r := range t.repeated {
		if !t.scaled[r.index] {
			proven[r.access] = true
		}
	}
	for a := range proven {
		facts.Accesses = append(facts.Accesses, a)
	}
	for c := range t.calls {
		facts.Calls = append(facts.Calls, c)
	}
	slices.SortFunc(facts.Slices, func(a, b InitSlice) int { return cmp.Compare(a.Header, b.Header) })
	return facts
}

func (w sliceWord) once() bool { return w.known && w.writes == 1 }

func sliceCondition(code []byte, arch string) sliceCond {
	if arch == "amd64" {
		return sliceConditionX86(code)
	}
	if ins := arrayLE.Uint32(code); ins&0xff000010 == 0x54000000 {
		switch ins & 15 {
		case 2:
			return sliceCondHS
		case 9:
			return sliceCondLS
		default:
		}
	}
	return sliceCondOther
}

// IsIndexPanic reports whether a runtime function can terminate an index check.
func IsIndexPanic(name string) bool {
	return strings.HasPrefix(name, "panicIndex") || strings.HasPrefix(name, "goPanicIndex") || strings.HasPrefix(name, "panicBounds")
}

// SliceBranchCandidate looks for a possible call or tail jump to targets.
// On x86 even opcodes inside other instructions are considered. Only the
// full decoder can confirm a call and the values supplied in registers.
func SliceBranchCandidate(code []byte, pc uint64, arch string, targets map[uint64]bool) bool {
	if arch == "arm64" {
		for i := 0; i+4 <= len(code); i += 4 {
			ins := arrayLE.Uint32(code[i:])
			if ins&0x7c000000 == 0x14000000 && targets[pc+uint64(i)+uint64(signExtend(ins&0x3ffffff, 26)*4)] {
				return true
			}
		}
		return false
	}
	for i, op := range code {
		switch op {
		case 0xe8, 0xe9: // CALL, JMP
			if i+5 <= len(code) && targets[pc+uint64(i+5)+uint64(int32(arrayLE.Uint32(code[i+1:])))] {
				return true
			}
			if i+3 <= len(code) && targets[pc+uint64(i+3)+uint64(int16(arrayLE.Uint16(code[i+1:])))] {
				return true
			}
		case 0xeb: // JMP rel8
			if i+2 <= len(code) && targets[pc+uint64(i+2)+uint64(int8(code[i+1]))] {
				return true
			}
		default:
		}
	}
	return false
}
