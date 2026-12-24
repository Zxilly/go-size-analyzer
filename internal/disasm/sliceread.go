package disasm

import (
	"cmp"
	"slices"
	"sync"
)

// sliceReadBudget bounds the blocks visited while collecting loop bodies.
const sliceReadBudget = 1 << 16

// SliceReadReferences finds element reads of slices with static headers, in
// loops as well as behind bounds checks. Each result is a slice header, with
// the element stride in Size, pending header validation.
//
// An indexed read counts only if its address is base + index*stride + field, base was
// loaded from the header, the field lies inside one stride, and a comparison
// on every path to the read found that same index below the length loaded from
// the same header. An index that is also compared after multiplication proves
// nothing: the compiler may have folded b[4*i] into a larger scale. A range
// loop without an index proves the stride by itself, see sliceReadStep. A
// header with two different strides is dropped.
//
// A range loop instead requires a pointer step, an access within the element,
// and a tested counter that advances by one or counts down from the length.
//
// Unlike InitSliceFacts, this visits blocks in reverse postorder and keeps
// the registers that a loop does not write. A function that cannot be decoded
// completely, or that has an indirect jump, yields nothing.
func SliceReadReferences(code []byte, pc uint64, arch string, calls map[uint64]string) []PossibleStr {
	return traceSliceReads(code, pc, arch, calls, nil)
}

func traceSliceReads(code []byte, pc uint64, arch string, calls map[uint64]string, header func(uint64) bool) []PossibleStr {
	if len(code) == 0 || len(code) > descriptorCodeLimit || pc+uint64(len(code)) < pc {
		return nil
	}
	r := sliceReader{code: code, pc: pc, arch: arch, budget: sliceReadBudget}
	decode, stack := descriptorDecodeX86, 4
	switch arch {
	case "amd64":
		if !sliceReadCandidateX86(code, pc, header) {
			return nil
		}
	case "arm64":
		if !sliceReadCandidateA64(code, pc, header) {
			return nil
		}
		decode, stack = descriptorDecodeA64, 31
	default:
		return nil
	}
	f := acquireDescriptorFlow()
	defer f.release()
	if !decode(f, code, pc) || len(f.ops) == 0 || !f.link(uint64(len(code)), pc, calls, arch) || f.indirect {
		return nil
	}
	r.f = f
	r.sliceReadGraph = acquireSliceReadGraph()
	defer r.sliceReadGraph.release()
	r.split()
	r.order()
	if !r.trace(stack) {
		return nil
	}
	return r.references()
}

type sliceReadBlock struct {
	start, end int // operations
	next       [2]int
	preds      []int
	writes     uint32
	rank       int // position in reverse postorder, or -1 if unreachable
	seen       int
	in         *sliceState
}

// Keep the graph storage separate from the reader. A reader retains the input
// bytes and tracker state, neither of which should survive a function scan.
type sliceReadGraph struct {
	blocks   []sliceReadBlock
	preds    []int
	rpo      []int
	stack    []sliceReadFrame
	frameOps []sliceStackOp // one per instruction when tracking spills
}

type sliceReadFrame struct{ block, edge int }

var sliceReadGraphs sync.Pool

func acquireSliceReadGraph() *sliceReadGraph {
	if g, ok := sliceReadGraphs.Get().(*sliceReadGraph); ok {
		return g
	}
	return new(sliceReadGraph)
}

func (g *sliceReadGraph) release() {
	// Each block has at most two outgoing edges. This also bounds preds,
	// the traversal stack and the reverse postorder list.
	if cap(g.blocks) > 1024 {
		return
	}
	if cap(g.frameOps) > maxPooledOps {
		g.frameOps = nil
	}
	clear(g.blocks) // an interrupted trace can leave states in unvisited blocks
	g.blocks = g.blocks[:0]
	g.rpo = g.rpo[:0]
	sliceReadGraphs.Put(g)
}

type sliceReader struct {
	*sliceReadGraph
	f      *descriptorFlow
	t      *sliceTracker
	code   []byte
	pc     uint64
	arch   string
	steps  map[int][]*sliceReadStep
	budget int
	walk   int
	rank   int           // of the block being visited
	free   []*sliceState // storage of visited blocks, for reuse
	loop   []int         // blocks that loopWrites visited last
	spills *sliceSpills  // nil if no loop needs them
}

// split forms basic blocks. link already checked that branch targets are
// instruction boundaries.
func (r *sliceReader) split() {
	ops := r.f.ops
	ends := func(kind uint8) bool {
		return kind == descriptorBranch || kind == descriptorJump || kind == descriptorStop
	}
	for i := range ops {
		if i == 0 || ops[i].entry != 0 || ends(ops[i-1].kind) {
			r.blocks = append(r.blocks, sliceReadBlock{start: i, next: [2]int{-1, -1}, rank: -1})
		}
		b := &r.blocks[len(r.blocks)-1]
		b.end = i + 1
		b.writes |= ops[i].writes
		if ops[i].kind == descriptorCall || ops[i].kind == descriptorHelper {
			b.writes = descriptorAll
		}
	}
	for i := range r.blocks {
		b := &r.blocks[i]
		last := &ops[b.end-1]
		if last.kind != descriptorJump && last.kind != descriptorStop && i+1 < len(r.blocks) {
			b.next[0] = i + 1
		}
		if last.kind == descriptorJump || last.kind == descriptorBranch {
			if target := last.value - r.pc; target < uint64(len(r.code)) {
				n, ok := slices.BinarySearchFunc(r.blocks, uint32(target), func(b sliceReadBlock, target uint32) int {
					return cmp.Compare(ops[b.start].offset, target)
				})
				if ok {
					b.next[1] = n
				}
			}
		}
		// Count incoming edges before assigning each block its own range
		// of the predecessor buffer. The first loop walk starts at one.
		for _, n := range b.next {
			if n >= 0 {
				r.blocks[n].seen++
			}
		}
	}
	r.preds = slices.Grow(r.preds[:0], 2*len(r.blocks))
	space := r.preds[:2*len(r.blocks)]
	for i := range r.blocks {
		b := &r.blocks[i]
		b.preds = space[:0:b.seen]
		space = space[b.seen:]
		b.seen = 0
	}
	for i := range r.blocks {
		for _, n := range r.blocks[i].next {
			if n >= 0 {
				r.blocks[n].preds = append(r.blocks[n].preds, i)
			}
		}
	}
}

func (r *sliceReader) order() {
	// A non-negative rank marks a visited block until the final numbering.
	r.blocks[0].rank = 0
	stack := append(r.stack[:0], sliceReadFrame{})
	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		if top.edge == 2 {
			r.rpo = append(r.rpo, top.block)
			stack = stack[:len(stack)-1]
			continue
		}
		n := r.blocks[top.block].next[top.edge]
		top.edge++
		if n >= 0 && r.blocks[n].rank < 0 {
			r.blocks[n].rank = 0
			stack = append(stack, sliceReadFrame{block: n})
		}
	}
	r.stack = stack
	slices.Reverse(r.rpo)
	for i, b := range r.rpo {
		r.blocks[b].rank = i
	}
}

// loopWrites lists the registers that may change between two visits of head.
// It walks back from every edge that closes a loop. Reaching the entry means
// that head does not dominate the loop, so nothing known at head can be kept.
// The second result reports whether head is the only way into the loop.
func (r *sliceReader) loopWrites(head int) (uint32, bool) {
	r.loop = r.loop[:0]
	var writes uint32
	var work []int
	r.walk++
	rank := r.blocks[head].rank
	for _, p := range r.blocks[head].preds {
		if r.blocks[p].rank >= rank {
			work = append(work, p)
		}
	}
	for len(work) > 0 {
		n := work[len(work)-1]
		work = work[:len(work)-1]
		b := &r.blocks[n]
		if b.seen == r.walk || b.rank < 0 {
			continue
		}
		b.seen = r.walk
		r.loop = append(r.loop, n)
		writes |= b.writes
		if n == head {
			continue
		}
		if r.budget--; r.budget < 0 || b.rank == 0 {
			return descriptorAll, false
		}
		work = append(work, b.preds...)
	}
	return writes, true
}

func (r *sliceReader) run() bool {
	t := r.t
	for i := range t.regs {
		t.regs[i] = sliceValue{a: sliceUnknown}
	}
	entry := t.sliceState
	r.blocks[0].in = &entry
	for _, n := range r.rpo {
		b := &r.blocks[n]
		if b.in == nil {
			continue
		}
		t.sliceState, r.rank = *b.in, b.rank
		r.free = append(r.free, b.in)
		b.in = nil
		loop := slices.ContainsFunc(b.preds, func(p int) bool { return r.blocks[p].rank >= b.rank })
		if loop {
			writes, closed := r.loopWrites(n)
			if writes == descriptorAll {
				t.guards = nil
			}
			before := t.regs
			t.forget(writes)
			if writes != descriptorAll {
				r.induce(n, writes, &before)
			}
			if r.spills != nil {
				r.keepSlots(closed)
				r.hold(n, writes, &before)
			}
		}
		r.block(b)
		if r.budget < 0 || len(t.words) > maxSliceFacts || len(t.accesses)+len(t.repeated) >= maxSliceFacts {
			return false
		}
	}
	return true
}

func (r *sliceReader) block(b *sliceReadBlock) {
	t := r.t
	step := sliceStepX86
	if r.arch == "arm64" {
		step = sliceStepA64
	}
	var shift sliceReadShift
	for i := b.start; i < b.end; i++ {
		op := &r.f.ops[i]
		end := uint32(len(r.code))
		if i+1 < len(r.f.ops) {
			end = r.f.ops[i+1].offset
		}
		code := r.code[op.offset:end]
		switch op.kind {
		case descriptorCall, descriptorHelper:
			t.forget(descriptorAll)
			shift = sliceReadShift{}
		case descriptorStop:
			return
		case descriptorJump:
			r.enter(b.next[1], t.sliceState)
			return
		case descriptorBranch:
			taken, fall := t.sliceState, t.sliceState
			cond := sliceReadConditionA64
			if r.arch == "amd64" {
				cond = sliceReadConditionX86
			}
			condition := cond(code)
			r.testRange(condition)
			switch condition {
			case sliceReadLess:
				taken.below(t, t.x, t.y)
			case sliceReadGreaterEqual:
				fall.below(t, t.x, t.y)
			case sliceReadGreater:
				taken.below(t, t.y, t.x)
			case sliceReadLessEqual:
				fall.below(t, t.y, t.x)
			default:
			}
			r.enter(b.next[1], taken)
			r.enter(b.next[0], fall)
			return
		default:
			if r.arch == "arm64" {
				if shift.compare(t, code) {
					continue
				}
				sliceReadPair(t, code)
			}
			if r.spills == nil {
				step(t, code, r.pc+uint64(op.offset), op.writes)
			} else {
				frame := &r.frameOps[i]
				r.spill(frame)
				step(t, code, r.pc+uint64(op.offset), op.writes)
				r.reload(frame)
			}
			if r.arch == "arm64" {
				shift.update(code, op.writes)
			}
		}
	}
	r.enter(b.next[0], t.sliceState)
}

// enter passes a state along an edge. Loops were accounted for at their head,
// which has been visited by the time the closing edge is reached.
func (r *sliceReader) enter(n int, s sliceState) {
	if n < 0 {
		return
	}
	b := &r.blocks[n]
	if b.rank <= r.rank {
		r.advance(n, &s)
		if r.spills != nil {
			r.confirm(n, &s)
		}
		return
	}
	if b.in != nil {
		b.in.meet(&s)
		return
	}
	// Copy only here: taking the address of s would allocate for every edge.
	in := r.state()
	*in = s
	b.in = in
}

// state returns storage for the state of a block. The contents are stale.
func (r *sliceReader) state() *sliceState {
	n := len(r.free)
	if n == 0 {
		return new(sliceState)
	}
	in := r.free[n-1]
	r.free = r.free[:n-1]
	return in
}
