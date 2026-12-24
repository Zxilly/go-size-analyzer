package disasm

import (
	"encoding/binary"
	"sync"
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
// instructions that bound the index: an unsigned guard, a mask, a bit-field
// extraction or a byte or halfword zero extension. A table is reported only when all
// of its entries resolve to instruction boundaries inside the same function.
//
// read returns file-backed bytes at a virtual address. resolve maps the raw
// word stored at slot to its virtual address, applying any relocation or chained
// fixup; a nil resolve means the stored words are already virtual addresses.
func JumpReferences(code []byte, pc uint64, arch string, read func(addr, size uint64) ([]byte, error), resolve func(raw, slot uint64) uint64) []PossibleStr {
	if read == nil || len(code) > 256<<10 || pc+uint64(len(code)) < pc {
		return nil
	}
	var flow *jumpFlow
	// Almost no function has a jump table. Decode only after a raw scan finds
	// the encoding of the compiler's dispatch instruction.
	switch arch {
	case "amd64":
		if !hasAmd64Dispatch(code) {
			return nil
		}
		flow = lowerAmd64Jumps(code, pc)
	case "arm64":
		if !hasArm64Dispatch(code) {
			return nil
		}
		flow = lowerArm64Jumps(code, pc)
	default:
		return nil
	}

	defer flow.release()

	// A case may dispatch again on the same index, leaving the first table as
	// its only predecessor. Each table found can therefore bound further ones.
	var dispatches []int
	for i, op := range flow.ops {
		if op.kind == jumpDispatch {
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

type jumpKind uint8

const (
	jumpOther    jumpKind = iota // no tracked register or stack slot changes
	jumpBarrier                  // unknown effects
	jumpCall                     // clobbers every register
	jumpStop                     // control does not continue
	jumpGoto                     // unconditional branch to target
	jumpBranch                   // conditional branch to target
	jumpCompare                  // compares src with value
	jumpWrite                    // dst = unknown, zero-extended from width bits
	jumpBound                    // dst = unknown, but at most value
	jumpCopy                     // dst = src zero-extended from width bits
	jumpLoad                     // dst = stack slot zero-extended from width bits
	jumpStore                    // stack slot = low width bits of src
	jumpAddress                  // dst = value
	jumpOffset                   // dst = src + value
	jumpDispatch                 // jump through table dst, indexed by src
)

type jumpLimit uint8

const (
	limitNone  jumpLimit = iota
	limitLess            // compared register < value
	limitEqual           // compared register <= value
)

// jumpOp is the small architecture-neutral form used to trace a dispatch.
type jumpOp struct {
	kind       jumpKind
	dst, src   int8
	width      uint8
	setsFlags  bool
	taken      jumpLimit // what a branch proves when it is taken
	notTaken   jumpLimit // what a branch proves when it falls through
	slot       int64
	value      uint64
	targetAddr uint64
	entries    uint64 // table length of a resolved dispatch
}

type jumpFlow struct {
	pc    uint64
	size  uint64
	ops   []jumpOp
	start []int32         // code offset to op index + 1, zero inside instructions
	preds map[int][]int32 // op index to the branches that target it
}

var jumpBuffers sync.Pool

func newJumpFlow(code []byte, pc uint64) *jumpFlow {
	f, ok := jumpBuffers.Get().(*jumpFlow)
	if !ok {
		f = &jumpFlow{ops: make([]jumpOp, 0, len(code)/4)}
	}
	f.pc, f.size = pc, uint64(len(code))
	if cap(f.start) < len(code) {
		f.start = make([]int32, len(code))
	} else {
		f.start = f.start[:len(code)]
		clear(f.start)
	}
	return f
}

func (f *jumpFlow) release() {
	// No input, CFG edges or table results may survive extraction.
	if cap(f.ops) <= 8192 && cap(f.start) <= 32<<10 {
		f.ops = f.ops[:0]
		f.preds = nil
		jumpBuffers.Put(f)
	}
}

// begin records an instruction boundary. An instruction may emit several ops.
func (f *jumpFlow) begin(offset int) { f.start[offset] = int32(len(f.ops)) + 1 }

func (f *jumpFlow) emit(op jumpOp) { f.ops = append(f.ops, op) }

func (f *jumpFlow) opAt(addr uint64) (int, bool) {
	if addr < f.pc || addr-f.pc >= f.size {
		return 0, false
	}
	i := f.start[addr-f.pc]
	return int(i) - 1, i != 0
}

func (f *jumpFlow) link() {
	f.preds = make(map[int][]int32)
	for i, op := range f.ops {
		if op.kind == jumpGoto || op.kind == jumpBranch {
			if target, ok := f.opAt(op.targetAddr); ok {
				f.preds[target] = append(f.preds[target], int32(i))
			}
		}
	}
}

// linkTable adds the edges of a resolved table to the control flow.
func (f *jumpFlow) linkTable(dispatch int, count uint64, targets map[int]struct{}) {
	f.ops[dispatch].entries = count
	for target := range targets {
		f.preds[target] = append(f.preds[target], int32(dispatch))
	}
}

// tableBase finds the address loaded into the base register. The compiler
// materializes it in the dispatch block, so no branch needs to be followed.
func (f *jumpFlow) tableBase(dispatch int) (uint64, bool) {
	reg, offset := f.ops[dispatch].dst, f.ops[dispatch].value
	for i := dispatch - 1; i >= 0; i-- {
		op := f.ops[i]
		switch op.kind {
		case jumpBarrier, jumpCall, jumpStop, jumpGoto, jumpBranch, jumpDispatch:
			return 0, false
		case jumpAddress:
			if op.dst == reg {
				return op.value + offset, true
			}
		case jumpOffset:
			if op.dst == reg {
				reg = op.src
				offset += op.value
			}
		case jumpWrite, jumpBound, jumpCopy, jumpLoad:
			if op.dst == reg {
				return 0, false
			}
		default:
		}
	}
	return 0, false
}

type jumpHint struct {
	count uint64
	width uint8
}

// jumpState describes the index while walking backwards from the dispatch.
type jumpState struct {
	reg   int8 // register holding the index, or -1 when it is in slot
	slot  int64
	width uint8  // only these low bits of the location reach the index
	limit uint64 // tightest entry count from later guards or zero extensions
	flags jumpLimit
	// Bounds proven for registers since they were last written. They apply once
	// the index is found to be a copy or a spill of that register.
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
	search := jumpSearch{flow: f, visited: make(map[jumpVisit]bool)}
	count, verdict := search.walk(dispatch, jumpState{reg: f.ops[dispatch].src, width: 64})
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
		falls := i > 0 && !s.flow.ops[i-1].terminates()
		preds := s.flow.preds[i]
		if len(preds) == 0 {
			if !falls {
				return st.unbounded()
			}
			i--
			if count, verdict := st.apply(s.flow.ops[i], false); verdict != jumpContinue {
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
			count, verdict := next.apply(s.flow.ops[p], taken)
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

func (op jumpOp) terminates() bool {
	return op.kind == jumpStop || op.kind == jumpGoto || op.kind == jumpDispatch
}

// apply undoes one op, updating where the index lives before it executes.
func (st *jumpState) apply(op jumpOp, taken bool) (uint64, jumpVerdict) {
	flags := st.flags
	if op.setsFlags || op.kind == jumpCompare {
		st.flags = limitNone
	}
	switch op.kind {
	case jumpBarrier, jumpStop:
		return st.unbounded()
	case jumpDispatch:
		// Reached through a resolved table, whose index was in range.
		if op.src == st.reg {
			return st.bounded(op.entries)
		}
		st.hints[op.src] = jumpHint{count: op.entries, width: 64}
	case jumpCall:
		if st.reg >= 0 {
			if st.limit != 0 {
				return st.unbounded()
			}
			// Go has no callee-saved registers. This is a call that never
			// returns, such as a bounds panic, laid out before a live block.
			return 0, jumpImpossible
		}
		st.hints = [32]jumpHint{}
	case jumpBranch:
		st.flags = op.notTaken
		if taken {
			st.flags = op.taken
		}
	case jumpCompare:
		count := op.value
		switch flags {
		case limitEqual:
			count++
		case limitLess:
		default:
			return 0, jumpContinue
		}
		if count == 0 {
			return 0, jumpContinue
		}
		if op.src == st.reg && op.width >= st.width {
			// A preceding zero extension may be tighter than this guard.
			st.constrain(count)
			return 0, jumpContinue
		}
		if old := st.hints[op.src]; old.count == 0 || count < old.count {
			st.hints[op.src] = jumpHint{count: count, width: op.width}
		}
	case jumpStore:
		if st.reg >= 0 || op.slot+int64(op.width/8) <= st.slot || st.slot+int64((st.width+7)/8) <= op.slot {
			return 0, jumpContinue
		}
		// Only a store starting at the reload and covering every tracked bit
		// can tell us which register held the index.
		if op.slot != st.slot || op.src < 0 || op.width < st.width {
			return st.unbounded()
		}
		return st.move(op.src)
	case jumpWrite, jumpBound, jumpCopy, jumpLoad, jumpAddress, jumpOffset:
		return st.undoWrite(op)
	default:
	}
	return 0, jumpContinue
}

func (st *jumpState) undoWrite(op jumpOp) (uint64, jumpVerdict) {
	hint := st.hints[op.dst]
	st.hints[op.dst] = jumpHint{}
	if op.dst != st.reg {
		return 0, jumpContinue
	}
	if op.width != 0 {
		st.width = min(st.width, op.width)
		if st.width <= 16 {
			st.constrain(1 << st.width)
		}
	}
	// A narrow comparison covers the whole index if this write cleared
	// the bits above it.
	if hint.count != 0 && op.width != 0 && hint.width >= st.width {
		st.constrain(hint.count)
	}
	if op.kind == jumpBound && op.value < maxJumpEntries {
		return st.bounded(op.value + 1)
	}
	switch op.kind {
	case jumpCopy:
		return st.move(op.src)
	case jumpLoad:
		st.reg, st.slot = -1, op.slot
		return 0, jumpContinue
	default:
		return st.unbounded()
	}
}

func (st *jumpState) move(reg int8) (uint64, jumpVerdict) {
	st.reg, st.slot = reg, 0
	if hint := st.hints[reg]; hint.count != 0 && hint.width >= st.width {
		st.constrain(hint.count)
	}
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
		target, ok := f.opAt(addr)
		if !ok || addr == f.pc {
			return nil, false
		}
		targets[target] = struct{}{}
	}
	return targets, true
}
