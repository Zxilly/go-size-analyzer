package disasm

import (
	"slices"

	"golang.org/x/arch/x86/x86asm"
)

const (
	maxSliceSlots  = 32
	maxSlicePasses = 4
)

// sliceSlot is a value saved in the frame, off bytes above the stack pointer.
type sliceSlot struct {
	off   uint64
	value sliceValue
}

type sliceStackKind uint8

const (
	sliceStackNone    sliceStackKind = iota
	sliceStackLoad                   // a whole word into reg
	sliceStackStore                  // reg is -1 unless it is one whole word
	sliceStackAddress                // the address of a variable in the frame
	sliceStackUnknown                // moves the stack pointer or writes anywhere
)

// sliceStackOp is what one instruction does to the frame. A pair moves two
// adjacent words, the second one with register pair.
type sliceStackOp struct {
	off, size uint64
	reg, pair int8
	kind      sliceStackKind
}

// sliceSpills keeps header words that a loop saves across a call.
//
// Such a loop writes every register, but reloads the ones it needs before it
// jumps back. A slot that nothing in the loop writes still holds the value it
// had on entry. A register that held the same value as such a slot is assumed
// to hold it on every iteration. Each closing edge has to confirm this. If one
// does not, the function is traced again without the assumption.
type sliceSpills struct {
	// limit is the lowest frame address that is taken. Variables above it may
	// change through a pointer.
	limit  uint64
	held   map[int][]sliceHeld
	failed map[sliceHeldKey]bool
	retry  bool
}

type sliceHeldKey struct{ head, reg int }

type sliceHeld struct {
	reg   int
	value sliceValue
}

// trace visits the function until all assumptions about spilled words hold.
// The last pass makes none.
func (r *sliceReader) trace(stack int) bool {
	r.prepareSpills()
	for pass := 0; ; pass++ {
		if pass == maxSlicePasses {
			r.spills = nil
		}
		r.t = newSliceTracker(stack)
		r.steps, r.budget = nil, sliceReadBudget
		if r.spills != nil {
			r.spills.held, r.spills.retry = make(map[int][]sliceHeld), false
		}
		if !r.run() {
			return false
		}
		if r.spills == nil || !r.spills.retry {
			return true
		}
	}
}

// prepareSpills decodes frame accesses if a loop could need them.
func (r *sliceReader) prepareSpills() {
	loop := false
	for i := range r.blocks {
		b := &r.blocks[i]
		loop = loop || b.rank > 0 && slices.ContainsFunc(b.preds, func(p int) bool { return r.blocks[p].rank >= b.rank })
	}
	if !loop || !slices.ContainsFunc(r.f.ops, func(op descriptorOp) bool { return op.kind == descriptorCall || op.kind == descriptorHelper }) {
		return
	}
	s := &sliceSpills{limit: ^uint64(0), failed: make(map[sliceHeldKey]bool)}
	n := len(r.f.ops)
	r.frameOps = slices.Grow(r.frameOps[:0], n)[:n]
	decode := sliceStackX86
	if r.arch == "arm64" {
		decode = sliceStackA64
	}
	for i, op := range r.f.ops {
		switch op.kind {
		case descriptorCall, descriptorHelper, descriptorStop, descriptorJump, descriptorBranch:
			r.frameOps[i] = sliceStackOp{}
			continue
		default:
		}
		end := len(r.code)
		if i+1 < len(r.f.ops) {
			end = int(r.f.ops[i+1].offset)
		}
		frame := decode(r.code[op.offset:end])
		r.frameOps[i] = frame
		if frame.kind == sliceStackAddress {
			if i == 0 && r.arch == "amd64" && stackCheckX86(r.code) {
				continue
			}
			s.limit = min(s.limit, frame.off)
		}
	}
	r.spills = s
}

// spill saves the registers that op stores, before the instruction is traced.
func (r *sliceReader) spill(op *sliceStackOp) {
	t := r.t
	switch op.kind {
	case sliceStackUnknown:
		t.slots = nil
	case sliceStackStore:
		t.slots = dropSlots(t.slots, op)
		for i, reg := range [2]int8{op.reg, op.pair} {
			off := op.off + uint64(i)*8
			if reg < 0 || off%8 != 0 || off+8 > r.spills.limit || len(t.slots) >= maxSliceSlots {
				continue
			}
			if v := t.get(int(reg)); !v.constant() {
				t.slots = append(slices.Clip(t.slots), sliceSlot{off, v})
			}
		}
	default:
	}
}

// reload restores the registers that op loads, after the instruction.
func (r *sliceReader) reload(op *sliceStackOp) {
	if op.kind != sliceStackLoad {
		return
	}
	for i, reg := range [2]int8{op.reg, op.pair} {
		if reg < 0 {
			continue
		}
		for _, slot := range r.t.slots {
			if slot.off == op.off+uint64(i)*8 {
				r.t.set(int(reg), slot.value)
			}
		}
	}
}

// dropSlots returns the slots that a store leaves alone. States share the
// backing array, so it is never changed in place.
func dropSlots(slots []sliceSlot, op *sliceStackOp) []sliceSlot {
	hit := func(s sliceSlot) bool { return s.off < op.off+op.size && op.off < s.off+8 }
	if !slices.ContainsFunc(slots, hit) {
		return slots
	}
	return slices.DeleteFunc(slices.Clone(slots), hit)
}

// keepSlots enters the loop at head, whose blocks loopWrites just collected.
// closed is false if they are not the whole loop.
func (r *sliceReader) keepSlots(closed bool) {
	if !closed {
		r.t.slots = nil
	}
	for _, n := range r.loop {
		if len(r.t.slots) == 0 {
			return
		}
		b := &r.blocks[n]
		for i := b.start; i < b.end; i++ {
			switch op := &r.frameOps[i]; op.kind {
			case sliceStackUnknown:
				r.t.slots = nil
			case sliceStackStore:
				r.t.slots = dropSlots(r.t.slots, op)
			default:
			}
		}
	}
}

// hold assumes that the loop at head restores the registers it entered with.
func (r *sliceReader) hold(head int, writes uint32, before *[32]sliceValue) {
	for reg, v := range before {
		if writes&(1<<reg) == 0 || !r.t.headerWord(v) || r.spills.failed[sliceHeldKey{head, reg}] {
			continue
		}
		if slices.ContainsFunc(r.t.slots, func(s sliceSlot) bool { return s.value == v }) {
			r.t.set(reg, v)
			r.spills.held[head] = append(r.spills.held[head], sliceHeld{reg, v})
		}
	}
}

// confirm checks the assumptions of hold on an edge that closes the loop.
func (r *sliceReader) confirm(head int, s *sliceState) {
	for _, h := range r.spills.held[head] {
		if s.regs[h.reg] != h.value {
			r.spills.failed[sliceHeldKey{head, h.reg}], r.spills.retry = true, true
		}
	}
}

func (t *sliceTracker) headerWord(v sliceValue) bool {
	id, scale, ok := v.single()
	return ok && id != sliceUnknown && scale == 1 && v.c == 0 && t.origins[id].kind == sliceStatic
}

func meetSlots(a, b []sliceSlot) []sliceSlot {
	if slices.Equal(a, b) {
		return a
	}
	var both []sliceSlot
	for _, s := range a {
		if slices.Contains(b, s) {
			both = append(both, s)
		}
	}
	return both
}

func sliceStackX86(code []byte) sliceStackOp {
	var inst x86asm.Inst
	if !decodeX86(&inst, code) {
		return sliceStackOp{kind: sliceStackUnknown}
	}
	switch inst.Op {
	case x86asm.NOP, x86asm.CMP, x86asm.TEST:
		return sliceStackOp{}
	case x86asm.PUSH, x86asm.POP, x86asm.PUSHF, x86asm.PUSHFQ, x86asm.POPF, x86asm.POPFQ, x86asm.ENTER, x86asm.LEAVE:
		return sliceStackOp{kind: sliceStackUnknown}
	default:
	}
	if r, ok := inst.Args[0].(x86asm.Reg); ok && (r == x86asm.RSP || r == x86asm.ESP || r == x86asm.SP || r == x86asm.SPB) {
		return sliceStackOp{kind: sliceStackUnknown}
	}
	if inst.Args[1] == x86asm.RSP && inst.Args[0] != x86asm.RBP {
		return sliceStackOp{kind: sliceStackAddress}
	}
	for i, arg := range inst.Args {
		mem, ok := arg.(x86asm.Mem)
		if !ok || mem.Base != x86asm.RSP {
			continue
		}
		op := sliceStackOp{off: uint64(mem.Disp), size: uint64(max(inst.MemBytes, 0)), reg: -1, pair: -1}
		if op.size == 0 {
			op.size = 64
		}
		write := i == 0 || inst.Op == x86asm.XCHG || inst.Op == x86asm.XADD
		switch {
		case inst.Op == x86asm.LEA:
			if mem.Index != 0 || mem.Segment != 0 || mem.Disp < 0 {
				return sliceStackOp{kind: sliceStackAddress}
			}
			op.kind = sliceStackAddress
		case mem.Index != 0 || mem.Segment != 0 || mem.Disp < 0:
			if !write {
				return sliceStackOp{}
			}
			op.kind = sliceStackUnknown
		case inst.Op == x86asm.MOV && inst.MemBytes == 8:
			op.kind = sliceStackLoad
			if write {
				op.kind = sliceStackStore
			}
			op.reg = int8(sliceReg64(inst.Args[1-i]))
		case write:
			op.kind = sliceStackStore
		default:
			return sliceStackOp{}
		}
		return op
	}
	return sliceStackOp{}
}
