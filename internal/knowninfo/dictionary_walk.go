package knowninfo

import "slices"

// dictionaryBody is what the code of a shaped function proves about the
// dictionary it receives.
type dictionaryBody struct {
	size   uint64 // the dictionary has at least this many bytes
	passes []dictionaryPass
}

// dictionaryPass is a call that passes on a dictionary: the received one, or
// the one listed at a byte offset of it.
type dictionaryPass struct {
	callee uint64
	off    uint64
	self   bool
}

type dictionaryValueKind uint8

const (
	dictionaryUnknown dictionaryValueKind = iota
	dictionaryBase                        // the received dictionary
	dictionaryEntry                       // its word at off
	dictionaryStack                       // the stack pointer at entry, minus off
)

type dictionaryValue struct {
	kind dictionaryValueKind
	off  int64
}

// dictionaryFlow is the machine state on one path from the function entry.
type dictionaryFlow struct {
	regs [32]dictionaryValue
	// home is the caller-provided spill slot of the dictionary register, as an
	// offset from the stack pointer at entry. The slot belongs to that
	// parameter, unlike other spill slots, which the compiler can share.
	home  int64
	saved bool
	depth int64 // bytes the stack pointer moved down since entry
}

// dictionaryWalk follows paths of the control flow graph. The compiler's
// register assignment holds on each of them, so a dictionary register seen on
// any path identifies a typed array access, whose bound the compiler checked.
type dictionaryWalk struct {
	code    []byte
	pc      uint64
	callees map[uint64]dictionaryCallee
	argRegs [2]int

	flow    dictionaryFlow
	visited []uint64
	pending []dictionaryBranch
	body    dictionaryBody
}

type dictionaryBranch struct {
	at   int
	flow dictionaryFlow
}

const (
	maxDictionaryBranches = 256
	maxDictionaryPasses   = 256
)

// run calls step for each instruction. step returns its length, or zero to end
// the path.
func (w *dictionaryWalk) run(arg uint8, step func(at int) int) dictionaryBody {
	if int(arg) >= len(w.argRegs) {
		return dictionaryBody{}
	}
	w.visited = make([]uint64, len(w.code)/64+1)
	w.flow.regs[w.argRegs[arg]] = dictionaryValue{kind: dictionaryBase}
	w.pending = append(w.pending, dictionaryBranch{flow: w.flow})
	for len(w.pending) > 0 {
		last := len(w.pending) - 1
		at := w.pending[last].at
		w.flow = w.pending[last].flow
		w.pending = w.pending[:last]
		// Each instruction is visited once, on the first path that reaches it.
		for at < len(w.code) && w.visited[at/64]&(1<<(at%64)) == 0 {
			w.visited[at/64] |= 1 << (at % 64)
			n := step(at)
			if n <= 0 {
				break
			}
			at += n
		}
	}
	return w.body
}

// branch queues a jump inside the function with the current state.
func (w *dictionaryWalk) branch(target int64) {
	if target >= 0 && target < int64(len(w.code)) && len(w.pending) < maxDictionaryBranches && w.visited[target/64]&(1<<(target%64)) == 0 {
		w.pending = append(w.pending, dictionaryBranch{at: int(target), flow: w.flow})
	}
}

// load returns the value of an 8-byte load through reg, and records what it
// proves about the dictionary.
func (w *dictionaryWalk) load(reg int, off int64) dictionaryValue {
	if w.flow.regs[reg].kind != dictionaryBase || off < 0 || off%dictionaryWord != 0 || off >= maxDictionaryBytes {
		return dictionaryValue{}
	}
	w.body.size = max(w.body.size, uint64(off)+dictionaryWord)
	return dictionaryValue{kind: dictionaryEntry, off: off}
}

// loadStack returns the value of an 8-byte load from the stack.
func (w *dictionaryWalk) loadStack(off int64) dictionaryValue {
	if w.flow.saved && off-w.flow.depth == w.flow.home {
		return dictionaryValue{kind: dictionaryBase}
	}
	return dictionaryValue{}
}

// storeStack tracks a store of size bytes. Offsets above the entry stack
// pointer address the spill area of the register arguments.
func (w *dictionaryWalk) storeStack(off, size int64, value dictionaryValue) {
	at := off - w.flow.depth
	switch {
	case value.kind == dictionaryBase && size == dictionaryWord && at >= dictionaryWord:
		w.flow.home, w.flow.saved = at, true
	case at < w.flow.home+dictionaryWord && at+size > w.flow.home:
		w.flow.saved = false
	default:
	}
}

// jump ends a block, inside the function or as a tail call.
func (w *dictionaryWalk) jump(target int64) {
	if target >= 0 && target < int64(len(w.code)) {
		w.branch(target)
		return
	}
	w.pass(w.pc + uint64(target))
}

func (w *dictionaryWalk) kill(reg int) {
	if reg >= 0 {
		w.flow.regs[reg] = dictionaryValue{}
	}
}

// pass records a dictionary in the argument register of a shaped callee.
func (w *dictionaryWalk) pass(target uint64) {
	callee, ok := w.callees[target]
	if !ok || int(callee.arg) >= len(w.argRegs) || len(w.body.passes) >= maxDictionaryPasses {
		return
	}
	value := w.flow.regs[w.argRegs[callee.arg]]
	pass := dictionaryPass{callee: target, self: value.kind == dictionaryBase, off: uint64(value.off)}
	if (value.kind == dictionaryBase || value.kind == dictionaryEntry) && !slices.Contains(w.body.passes, pass) {
		w.body.passes = append(w.body.passes, pass)
	}
}
