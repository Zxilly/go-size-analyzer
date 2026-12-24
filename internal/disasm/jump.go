package disasm

import (
	"encoding/binary"
	"math/bits"
)

const (
	jumpEntrySize  = 8
	maxJumpEntries = 1 << 16
	// Bounds the backward search from one dispatch, including all joined paths.
	maxJumpSteps = 4096
)

// JumpReferences returns the jump tables dispatched by one Go function.
//
// The Go compiler never records a table length, so it is derived from the
// instructions that bound the index: a guard, a mask, a bit-field extraction
// or a byte or halfword zero extension. Signed guards require proof that the
// index is nonnegative at the comparison width. A table is reported only when
// all entries resolve to instruction boundaries inside the same function.
//
// read returns file-backed bytes at a virtual address. resolve maps the raw
// word stored at slot to its virtual address, applying any relocation or chained
// fixup; a nil resolve means the stored words are already virtual addresses.
func JumpReferences(code []byte, pc uint64, arch string, read func(addr, size uint64) ([]byte, error), resolve func(raw, slot uint64) uint64) []PossibleStr {
	if read == nil || len(code) > 256<<10 || pc+uint64(len(code)) < pc {
		return nil
	}
	// Almost no function has a jump table. Decode only after a raw scan finds
	// the encoding of the compiler's dispatch instruction.
	switch arch {
	case "amd64":
		if !hasAmd64Dispatch(code) {
			return nil
		}
	case "arm64":
		if !hasArm64Dispatch(code) {
			return nil
		}
	default:
		return nil
	}

	flow := newJumpFlow(code, pc, arch)
	if flow == nil {
		return nil
	}
	defer flow.release()

	// A case may dispatch again on the same index, leaving the first table as
	// its only predecessor. Each table found can therefore bound further ones.
	var dispatches []int
	for i, op := range flow.cfg.Ops {
		if op.Kind == effDispatch {
			if len(dispatches) == 256 {
				return nil
			}
			dispatches = append(dispatches, i)
		}
	}
	if len(dispatches) == 0 {
		return nil
	}
	flow.link()
	// Bound both the number of chained dispatches and total bytes read
	// from untrusted tables, including retries.
	budget := uint64(1 << 18)
	found := make(map[int]PossibleStr)
	for depth, progress := 0, true; progress && depth < 8; depth++ {
		progress = false
		for _, i := range dispatches {
			if _, done := found[i]; done {
				continue
			}
			base, ok := flow.tableBase(i)
			if !ok {
				continue
			}
			count, ok := flow.entryCount(i)
			if !ok {
				continue
			}
			if count > budget {
				continue
			}
			budget -= count
			targets, ok := flow.tableTargets(base, count, read, resolve)
			if !ok {
				continue
			}
			flow.linkTable(i, count, targets)
			found[i] = PossibleStr{Addr: base, Size: count * jumpEntrySize, Jump: true}
			progress = true
		}
	}
	tables := make([]PossibleStr, 0, len(found))
	for _, i := range dispatches {
		if table, ok := found[i]; ok {
			tables = append(tables, table)
		}
	}
	return separateJumpTables(tables)
}

// separateJumpTables removes duplicates and any table that runs into another
// one: distinct tables never overlap, so its length evidence was too loose.
func separateJumpTables(tables []PossibleStr) []PossibleStr {
	var out []PossibleStr
next:
	for i, t := range tables {
		for j, other := range tables {
			if other.Addr > t.Addr && other.Addr-t.Addr < t.Size {
				continue next
			}
			if other.Addr == t.Addr && (other.Size < t.Size || other.Size == t.Size && j < i) {
				continue next
			}
		}
		out = append(out, t)
	}
	return out
}

type jumpLimit uint8

const (
	limitNone  jumpLimit = iota
	limitLess            // compared register < value
	limitEqual           // compared register <= value
	limitSignedLess
	limitSignedEqual
)

func jumpCondLimits(cond effectCond) (taken, notTaken jumpLimit) {
	switch cond {
	case condULT:
		return limitLess, limitNone
	case condUGE:
		return limitNone, limitLess
	case condULE:
		return limitEqual, limitNone
	case condUGT:
		return limitNone, limitEqual
	case condSLT:
		return limitSignedLess, limitNone
	case condSGE:
		return limitNone, limitSignedLess
	case condSLE:
		return limitSignedEqual, limitNone
	case condSGT:
		return limitNone, limitSignedEqual
	default:
		return limitNone, limitNone
	}
}

type jumpFlow struct {
	cfg     *FuncCFG
	preds   map[int][]int32 // op index to the branches that target it
	entries map[int]uint64  // resolved dispatch op index to table length
}

func newJumpFlow(code []byte, pc uint64, arch string) *jumpFlow {
	cfg := decodeFuncCFG(code, pc, arch)
	if cfg == nil {
		return nil
	}
	return &jumpFlow{cfg: cfg}
}

func (f *jumpFlow) release() {
	if f != nil && f.cfg != nil {
		f.cfg.release()
		f.cfg = nil
	}
}

func (f *jumpFlow) link() {
	f.preds = make(map[int][]int32)
	for i, op := range f.cfg.Ops {
		if op.Kind == effGoto || op.Kind == effBranch {
			if target, ok := f.cfg.opAt(op.Imm); ok {
				f.preds[target] = append(f.preds[target], int32(i))
			}
		}
	}
}

// linkTable adds the edges of a resolved table to the control flow.
func (f *jumpFlow) linkTable(dispatch int, count uint64, targets map[int]struct{}) {
	if f.entries == nil {
		f.entries = make(map[int]uint64)
	}
	f.entries[dispatch] = count
	for target := range targets {
		f.preds[target] = append(f.preds[target], int32(dispatch))
	}
}

func (e InstEffect) writesSP(sp uint8) bool {
	if e.Kind == effBarrier {
		return true
	}
	if sp < 32 && e.Writes&(1<<sp) != 0 {
		return true
	}
	switch e.Kind {
	case effConst, effAddress, effCopy, effMove, effMix, effBound:
		return e.Regs[0] == sp
	case effLoad:
		if e.Flags&effFlagVector != 0 {
			return false
		}
		for _, r := range e.Regs[:e.N] {
			if r == sp {
				return true
			}
		}
	default:
	}
	return false
}

// tableBase finds the address loaded into the base register. The compiler
// materializes it in the dispatch block, so no branch needs to be followed.
func (f *jumpFlow) tableBase(dispatch int) (uint64, bool) {
	sp := f.cfg.SP
	reg, offset := f.cfg.Ops[dispatch].Base, f.cfg.Ops[dispatch].Imm
	if reg >= 32 {
		return 0, false
	}
	for i := dispatch - 1; i >= 0; i-- {
		op := f.cfg.Ops[i]
		if op.writesSP(sp) {
			return 0, false
		}
		switch op.Kind {
		case effBarrier, effCall, effDuff, effStop, effGoto, effBranch, effDispatch:
			return 0, false
		case effAddress:
			if op.Regs[0] == reg {
				return op.Imm + offset, true
			}
		case effMove:
			if op.Regs[0] == reg {
				if op.Width != 64 || op.setsFlags() || op.Base == sp || op.Base >= 32 {
					return 0, false
				}
				reg = op.Base
				offset += op.Imm
			}
		case effConst, effCopy, effMix, effBound:
			if op.Regs[0] == reg {
				return 0, false
			}
		case effLoad:
			if op.Flags&effFlagVector == 0 {
				for _, r := range op.Regs[:op.N] {
					if r == reg {
						return 0, false
					}
				}
			}
		case effOther:
			if op.Writes&(1<<reg) != 0 {
				return 0, false
			}
		default:
		}
	}
	return 0, false
}

// Keep the tightest count at each comparison width. A tighter byte guard
// may not cover the index even when a wider guard does.
type jumpBounds [4]uint32 // 8, 16, 32 and 64 bits

func (b *jumpBounds) record(width uint8, count uint64) {
	for i := range b {
		if width != 8<<i {
			continue
		}
		// Larger counts all exceed the table size limit.
		if b[i] == 0 || count < uint64(b[i]) {
			b[i] = uint32(min(count, maxJumpEntries+1))
		}
		return
	}
}

func (b *jumpBounds) mergeUpTo(other jumpBounds, maxWidth uint8) {
	for i, count := range other {
		width := uint8(8 << i)
		if width <= maxWidth && count != 0 {
			b.record(width, uint64(count))
		}
	}
}

type jumpHint struct {
	unsigned jumpBounds
	signed   jumpBounds // requires proof that the sign bit is clear
}

// jumpState describes the index while walking backwards from the dispatch.
type jumpState struct {
	reg   int8 // register holding the index, or -1 when it is in slot
	slot  int64
	width uint8  // only these low bits of the location reach the index
	limit uint64 // tightest entry count from later guards or zero extensions
	flags jumpLimit
	// Guards on registers since their last write. A copy or spill may
	// establish that one of these registers holds the index.
	hints [32]jumpHint
}

type jumpVerdict uint8

const (
	jumpUnknown    jumpVerdict = iota
	jumpKnown                  // the path bounds the index
	jumpImpossible             // the index cannot be live along the path
	jumpContinue
)

// jumpVisit includes the evidence collected so far: a path without a bound must
// not reuse the answer of one that had it.
type jumpVisit struct {
	op    int
	state jumpState
}

type jumpSearch struct {
	flow    *jumpFlow
	visited map[jumpVisit]bool
	steps   int
}

func (f *jumpFlow) entryCount(dispatch int) (uint64, bool) {
	idx := f.cfg.Ops[dispatch].Index
	if idx >= 32 {
		return 0, false
	}
	search := jumpSearch{flow: f, visited: make(map[jumpVisit]bool)}
	count, verdict := search.walk(dispatch, jumpState{reg: int8(idx), width: 64})
	return count, verdict == jumpKnown && count > 0 && count <= maxJumpEntries
}

// walk returns the largest entry count over every path that reaches op i. One
// unbounded path makes the whole result unknown.
func (s *jumpSearch) walk(i int, st jumpState) (uint64, jumpVerdict) {
	for {
		s.steps++
		if s.steps > maxJumpSteps {
			return st.unbounded()
		}
		falls := i > 0 && !s.flow.cfg.Ops[i-1].terminates()
		preds := s.flow.preds[i]
		if len(preds) == 0 {
			if !falls {
				return st.unbounded()
			}
			i--
			if count, verdict := st.apply(s.flow, i, false); verdict != jumpContinue {
				return count, verdict
			}
			continue
		}

		// A path that only returns to a join already being examined adds nothing.
		visit := jumpVisit{op: i, state: st}
		if s.visited[visit] {
			return 0, jumpImpossible
		}
		s.visited[visit] = true
		var most uint64
		result := jumpImpossible
		follow := func(p int, taken bool) bool {
			next := st
			count, verdict := next.apply(s.flow, p, taken)
			if verdict == jumpContinue {
				count, verdict = s.walk(p, next)
			}
			if verdict == jumpKnown {
				most, result = max(most, count), jumpKnown
			}
			return verdict != jumpUnknown
		}
		if falls && !follow(i-1, false) {
			return st.unbounded()
		}
		for _, p := range preds {
			if !follow(int(p), true) {
				return st.unbounded()
			}
		}
		return most, result
	}
}

// apply undoes one op, updating where the index lives before it executes.
func (st *jumpState) apply(f *jumpFlow, i int, taken bool) (uint64, jumpVerdict) {
	op := f.cfg.Ops[i]
	sp := f.cfg.SP
	flags := st.flags
	if op.setsFlags() || op.Kind == effCompare {
		st.flags = limitNone
	}
	if op.writesSP(sp) {
		return st.unbounded()
	}
	switch op.Kind {
	case effBarrier, effStop:
		return st.unbounded()
	case effDispatch:
		// Reached through a resolved table, whose index was in range.
		entries := f.entries[i]
		if op.Index < 32 {
			if int8(op.Index) == st.reg {
				return st.bounded(entries)
			}
			st.hints[op.Index].unsigned.record(64, entries)
		}
	case effCall, effDuff:
		if st.reg >= 0 {
			if st.limit != 0 {
				return st.unbounded()
			}
			// Go has no callee-saved registers. This is a call that never
			// returns, such as a bounds panic, laid out before a live block.
			return 0, jumpImpossible
		}
		st.hints = [32]jumpHint{}
	case effBranch:
		if op.Cond == condCXZ {
			return st.unbounded()
		}
		t, nt := jumpCondLimits(op.Cond)
		st.flags = nt
		if taken {
			st.flags = t
		}
	case effCompare:
		if op.Index != effNone || op.Base >= 32 || op.Base == sp || op.Width == 0 || op.Flags&(effFlagTestZero|effFlagNegImm) != 0 {
			return 0, jumpContinue
		}
		count := op.Imm
		switch flags {
		case limitEqual, limitSignedEqual:
			count++
		case limitLess, limitSignedLess:
		default:
			return 0, jumpContinue
		}
		if count == 0 {
			return 0, jumpContinue
		}
		src := int8(op.Base)
		signed := flags == limitSignedLess || flags == limitSignedEqual
		if !signed && src == st.reg && op.Width >= st.width {
			// A preceding zero extension may be tighter than this guard.
			st.constrain(count)
			return 0, jumpContinue
		}
		if signed {
			st.hints[src].signed.record(op.Width, count)
		} else {
			st.hints[src].unsigned.record(op.Width, count)
		}
	case effStore:
		if st.reg >= 0 || op.Base != sp {
			return 0, jumpContinue
		}
		byteWidth := int64(op.Width / 8)
		if byteWidth == 0 {
			return st.unbounded()
		}
		stEnd := st.slot + int64((st.width+7)/8)
		for k := range int(op.N) {
			slot := int64(op.Imm) + int64(k)*byteWidth
			if slot+byteWidth <= st.slot || stEnd <= slot {
				continue
			}
			// Only a store starting at the reload and covering every tracked bit
			// can tell us which register held the index.
			src := int8(-1)
			if op.Flags&effFlagVector == 0 && op.Regs[k] < 32 {
				src = int8(op.Regs[k])
			}
			if slot != st.slot || src < 0 || op.Width < st.width {
				return st.unbounded()
			}
			return st.move(src)
		}
	case effClear:
		if st.reg >= 0 || op.Base != sp {
			return 0, jumpContinue
		}
		if op.Width == 0 || op.Width > 16 {
			return st.unbounded()
		}
		slot, byteWidth := int64(op.Imm), int64(op.Width)
		if slot+byteWidth <= st.slot || st.slot+int64((st.width+7)/8) <= slot {
			return 0, jumpContinue
		}
		return st.unbounded()
	case effWild:
		if op.Base == sp {
			return st.unbounded()
		}
	case effLoad:
		if op.Flags&effFlagVector != 0 {
			return 0, jumpContinue
		}
		w := op.Width
		if op.Flags&effFlagSignExt != 0 {
			w = 0
		}
		hit := -1
		var hitHint jumpHint
		for k := range int(op.N) {
			r := op.Regs[k]
			if r >= 32 {
				continue
			}
			hint := st.hints[r]
			st.hints[r] = jumpHint{}
			if int8(r) == st.reg {
				hit, hitHint = k, hint
			}
		}
		if hit < 0 {
			return 0, jumpContinue
		}
		st.applyWidthAndHint(w, hitHint)
		if op.Base == sp && op.Flags&effFlagSignExt == 0 && w != 0 {
			st.reg, st.slot = -1, int64(op.Imm)+int64(hit)*int64(w/8)
			return 0, jumpContinue
		}
		return st.unbounded()
	case effCopy, effBound, effConst, effAddress, effMove, effMix:
		r := op.Regs[0]
		if r >= 32 {
			return 0, jumpContinue
		}
		hint := st.hints[r]
		st.hints[r] = jumpHint{}
		if int8(r) != st.reg {
			return 0, jumpContinue
		}
		if op.Kind == effBound {
			// Imm bounds the entire register. Only these low bits can be set,
			// even if the instruction writes a wider destination.
			st.applyWidthAndHint(uint8(max(1, bits.Len64(op.Imm))), hint)
			if op.Imm < maxJumpEntries {
				return st.bounded(op.Imm + 1)
			}
			return st.unbounded()
		}
		st.applyWidthAndHint(op.Width, hint)
		if op.Kind == effCopy && op.Base < 32 {
			// Guards on the copied bits may need an earlier source write
			// to prove that they bound the index.
			src := &st.hints[op.Base]
			src.unsigned.mergeUpTo(hint.unsigned, op.Width)
			src.signed.mergeUpTo(hint.signed, op.Width)
			return st.move(int8(op.Base))
		}
		return st.unbounded()
	case effOther:
		if op.Writes == 0 {
			return 0, jumpContinue
		}
		matched := false
		var hitHint jumpHint
		for mask := op.Writes; mask != 0; {
			r := uint8(bits.TrailingZeros32(mask))
			mask &= mask - 1
			hint := st.hints[r]
			st.hints[r] = jumpHint{}
			if int8(r) == st.reg {
				matched, hitHint = true, hint
			}
		}
		if !matched {
			return 0, jumpContinue
		}
		w := uint8(0)
		if op.Width != 0 && op.Regs[0] == uint8(st.reg) {
			w = op.Width
		}
		st.applyWidthAndHint(w, hitHint)
		return st.unbounded()
	default:
	}
	return 0, jumpContinue
}

func (st *jumpState) applyWidthAndHint(width uint8, hint jumpHint) {
	if width == 0 {
		return
	}
	st.width = min(st.width, width)
	if st.width <= 16 {
		st.constrain(1 << st.width)
	}
	st.applyBounds(hint.unsigned, st.width)
	// The defining write must clear the sign bit. A later truncation of
	// the index (st.width) cannot establish that.
	st.applyBounds(hint.signed, width+1)
}

func (st *jumpState) applyBounds(bounds jumpBounds, minWidth uint8) {
	for i, count := range bounds {
		if count != 0 && 8<<i >= minWidth {
			st.constrain(uint64(count))
		}
	}
}

func (st *jumpState) move(reg int8) (uint64, jumpVerdict) {
	st.reg, st.slot = reg, 0
	st.applyBounds(st.hints[reg].unsigned, st.width)
	return 0, jumpContinue
}

func (st *jumpState) constrain(count uint64) {
	if st.limit == 0 || count < st.limit {
		st.limit = count
	}
}

func (st *jumpState) bounded(count uint64) (uint64, jumpVerdict) {
	if st.limit != 0 {
		count = min(count, st.limit)
	}
	return count, jumpKnown
}

func (st *jumpState) unbounded() (uint64, jumpVerdict) {
	if st.limit != 0 {
		return st.limit, jumpKnown
	}
	return 0, jumpUnknown
}

// tableTargets returns the distinct ops a table can reach, or false unless every
// entry is an instruction boundary in this function.
func (f *jumpFlow) tableTargets(base, count uint64, read func(addr, size uint64) ([]byte, error), resolve func(raw, slot uint64) uint64) (map[int]struct{}, bool) {
	size := count * jumpEntrySize
	if base == 0 || base%jumpEntrySize != 0 || base+size < base {
		return nil, false
	}
	data, err := read(base, size)
	if err != nil || uint64(len(data)) != size {
		return nil, false
	}
	targets := make(map[int]struct{})
	for offset := uint64(0); offset < size; offset += jumpEntrySize {
		addr := binary.LittleEndian.Uint64(data[offset:])
		if resolve != nil {
			addr = resolve(addr, base+offset)
		}
		// The entry block has no predecessors, so it is never a switch target.
		target, ok := f.cfg.opAt(addr)
		if !ok || addr == f.cfg.PC {
			return nil, false
		}
		targets[target] = struct{}{}
	}
	return targets, true
}
