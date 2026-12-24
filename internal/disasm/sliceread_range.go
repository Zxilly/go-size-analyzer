package disasm

// sliceReadStep is a register that holds a header word when a loop is entered
// and that the loop changes. by is what one iteration adds.
//
// The compiler turns "for _, v := range s" into a pointer that advances by the
// element width while a counter falls from len(s) to zero. A pointer moving by
// k for each element that is counted off proves a stride of k.
type sliceReadStep struct {
	header, by, width     uint64
	head                  int
	id                    uint32 // the value in one iteration
	reg                   uint8
	up, seen, bad, tested bool
}

// induce numbers the changing header words afresh at a loop head. before holds
// the registers on entry to the loop.
func (r *sliceReader) induce(head int, writes uint32, before *[32]sliceValue) {
	for reg, v := range before {
		if writes&(1<<reg) == 0 || v.c != 0 {
			continue
		}
		var header uint64
		if !v.constant() {
			id, scale, ok := v.single()
			if !ok || id == sliceUnknown || scale != 1 || r.t.origins[id].kind != sliceStatic {
				continue
			}
			header = r.t.origins[id].off
		}
		next := r.t.opaque()
		r.t.set(reg, next)
		if r.steps == nil {
			r.steps = make(map[int][]*sliceReadStep)
			r.t.rangeSteps = make(map[uint32]*sliceReadStep)
		}
		step := &sliceReadStep{header: header, up: v.constant(), head: head, id: next.a, reg: uint8(reg)}
		r.steps[head] = append(r.steps[head], step)
		r.t.rangeSteps[next.a] = step
	}
}

// advance checks an edge that closes the loop at head. All of them must agree.
func (r *sliceReader) advance(head int, s *sliceState) {
	for _, step := range r.steps[head] {
		if step.bad {
			continue
		}
		v := s.regs[step.reg]
		id, scale, ok := v.single()
		if !ok || id != step.id || scale != 1 || step.seen && v.c != step.by {
			step.bad = true
			continue
		}
		step.by, step.seen = v.c, true
	}
}

func (r *sliceReader) ranges(add func(SliceAccess, uint32)) {
	// A matching change of two registers alone does not prove a slice read.
	// Require a test of the counter and an access within one element.
	for _, steps := range r.steps {
		for _, ptr := range steps {
			if ptr.up || ptr.bad || !ptr.seen || ptr.width == 0 || ptr.width > ptr.by || ptr.by > maxSliceStride {
				continue
			}
			for _, count := range steps {
				if count.tested && count.seen && !count.bad && count.header == ptr.header+8 && (count.up && count.by == 1 || !count.up && count.by == ^uint64(0)) {
					add(SliceAccess{Offset: ptr.header, Stride: ptr.by}, 0)
					break
				}
			}
		}
	}
}

// Go 1.25 can count up from zero to len(s) while advancing a separate
// pointer. Later compilers also count down from len(s) to zero.
func (r *sliceReader) testRange(cond sliceReadCond) {
	t := r.t
	if t.rangeSteps == nil || !t.compared || t.x.c != 0 {
		return
	}
	id, scale, ok := t.x.single()
	if !ok || scale != 1 {
		return
	}
	step := t.rangeSteps[id]
	if step == nil || step.head != r.rpo[r.rank] {
		return
	}
	// loopWrites marked the blocks that lead back to this head. Exactly
	// one successor must continue the loop, on the in-range condition.
	next := r.blocks[step.head].next
	inside := func(n int) bool { return n >= 0 && r.blocks[n].seen == r.walk }
	taken := inside(next[1])
	if taken == inside(next[0]) {
		return
	}
	if !step.up {
		step.tested = t.y == sliceConst(0) && (taken && cond == sliceReadGreater || !taken && cond == sliceReadLessEqual)
		return
	}
	n, scale, ok := t.y.single()
	if !ok || scale != 1 || t.y.c != 0 || t.origins[n].kind != sliceStatic {
		return
	}
	step.header = t.origins[n].off
	step.tested = taken && cond == sliceReadLess || !taken && cond == sliceReadGreaterEqual
}
