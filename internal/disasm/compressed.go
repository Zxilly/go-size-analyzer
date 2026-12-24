package disasm

import (
	"slices"

	"golang.org/x/arch/x86/x86asm"
)

const (
	compressedSlots  = 8  // spilled offsets followed at once
	compressedStride = 64 // bytes in one element
)

// Compressed lookup tables keep all their variable-length entries in one
// array, sliced at running offsets. For a[lo:hi] with a fixed-size array the
// compiler emits
//
//	if hi > cap(a) { panicSliceAcap }        // unsigned
//	if lo > hi     { panicSliceB }           // unsigned
//	ptr = &a[0] + (lo*size)&((lo-cap(a))>>63)
//
// Unlike the slice of a string, the mask involves the capacity. It states the
// number of elements a second time, for the very object whose address is added
// to the offset, and the offset states the element size. The array therefore
// extends at least to cap(a)*size, and exactly so unless it was sliced before.

// compressedOffset is a masked offset whose capacity has been proven.
type compressedOffset struct {
	count, stride uint64 // elements, and bytes in one element
}

type compressedOp uint8

const (
	compressedNone    compressedOp = iota
	compressedStore                // 64-bit src to the stack slot
	compressedLoad                 // 64-bit dst from the stack slot
	compressedClobber              // the stack pointer or an unknown slot changes
	compressedCall                 // registers are lost, spilled values are not
	compressedAddress              // the address of a stack variable is taken
)

type compressedSlot struct {
	at    int64
	value compressedOffset
}

// offset returns the proof for lo*stride masked with lo-size. The checks must
// be the latest ones, before any other condition.
func (t *substringTrace) offset(num, sign substringLinear) compressedOffset {
	if t.capacity != 0 {
		if lo, ok := sign.plus(substringLinear{value: t.capacity}, 1); ok && lo == t.reloaded {
			return compressedScale(num, lo, t.capacity)
		}
	}
	lo, ok := sign.plus(substringLinear{value: t.size}, 1)
	if !ok || !t.checkedLow(lo) {
		return compressedOffset{}
	}
	return compressedScale(num, lo, t.size)
}

func (t *substringTrace) checkedLow(lo substringLinear) bool {
	return t.size != 0 && t.kind != substringCheckLow && !lo.constant() && lo != t.limit &&
		slices.Contains(t.lower, substringOrder{lo, t.limit})
}

func compressedScale(num, lo substringLinear, size uint64) compressedOffset {
	stride := num.terms[0].factor / lo.terms[0].factor
	if stride == 0 || stride > compressedStride || size*stride > substringSize {
		return compressedOffset{}
	}
	if scaled, ok := (substringLinear{}).plus(lo, stride); !ok || scaled != num {
		return compressedOffset{}
	}
	return compressedOffset{size, stride}
}

// array records the array at base sliced at a proven offset. Two arrays may
// share the offset, because the mask holds the capacity of each of them.
func (t *substringTrace) array(offset compressedOffset, base, scale, pc uint64) bool {
	stride := offset.stride * max(scale, 1)
	size := offset.count * stride
	if offset.count == 0 || stride > compressedStride || size > substringSize || base == 0 || base+size < base {
		return false
	}
	ref := PossibleStr{Addr: base, Size: size, PC: pc, Array: true}
	for _, r := range t.refs {
		if r.Addr == ref.Addr && r.Size == ref.Size && r.Array {
			return true
		}
	}
	t.refs = append(t.refs, ref)
	return true
}

// stack follows proven offsets through the frame. It reports whether it has
// evaluated the instruction.
func (t *substringTrace) stack(op substringOp) bool {
	if op.stack == compressedClobber {
		t.slots = t.slots[:0]
		return false
	}
	at := -1
	for i, slot := range t.slots {
		if slot.at == op.slot {
			at = i
		} else if op.stack == compressedStore && slot.at < op.slot+8 && op.slot < slot.at+8 {
			t.slots = t.slots[:0] // overlapping, not a compiler spill
			return false
		}
	}
	switch op.stack {
	case compressedStore:
		if op.slot < 0 || op.slot%8 != 0 || op.slot+8 > t.stackLimit {
			t.slots = t.slots[:0]
			return false
		}
		src := t.regs[op.src]
		value := src.array
		if src.kind == substringNumber && t.checkedLow(src.num) {
			// A zero stride denotes a checked low bound. Some versions
			// compute the masked byte offset only after mapassign.
			value = compressedOffset{count: t.size}
		}
		switch {
		case at >= 0:
			t.slots[at].value = value
		case value.count != 0 && len(t.slots) < compressedSlots:
			t.slots = append(t.slots, compressedSlot{op.slot, value})
		default:
		}
	case compressedLoad:
		if at >= 0 && t.slots[at].value.count != 0 {
			v := t.unknown(false)
			if value := t.slots[at].value; value.stride == 0 {
				t.reloaded, t.capacity = v.num, value.count
			} else {
				v.kind, v.array = substringOffset, value
			}
			t.set(op.dst, v)
			return true
		}
	default:
	}
	return false
}

func compressedStackX86(inst *x86asm.Inst, op *substringOp) {
	switch inst.Op {
	case x86asm.PUSH, x86asm.POP:
		op.stack = compressedClobber
		return
	case x86asm.CMP, x86asm.TEST, x86asm.NOP:
		return
	default:
	}
	if inst.Args[0] == x86asm.RSP {
		op.stack = compressedClobber
		return
	}
	if inst.Args[1] == x86asm.RSP && inst.Args[0] != x86asm.RBP {
		op.stack, op.slot = compressedAddress, 0
		return
	}
	if inst.Op == x86asm.LEA {
		if m, ok := inst.Args[1].(x86asm.Mem); ok && m.Base == x86asm.RSP {
			op.stack, op.slot = compressedAddress, m.Disp
			if m.Index != 0 || m.Disp < 0 || m.Segment != 0 {
				op.slot = 0
			}
		}
		return
	}
	if m, ok := inst.Args[0].(x86asm.Mem); ok && m.Base == x86asm.RSP {
		op.stack = compressedClobber
		if r := x86Register(inst.Args[1]); inst.Op == x86asm.MOV && inst.DataSize == 64 && m.Index == 0 && m.Segment == 0 && r >= 0 {
			op.stack, op.slot, op.src = compressedStore, m.Disp, uint8(r+1)
		}
		return
	}
	if m, ok := inst.Args[1].(x86asm.Mem); ok && inst.Op == x86asm.MOV && inst.DataSize == 64 && op.dst != 0 &&
		m.Base == x86asm.RSP && m.Index == 0 && m.Segment == 0 {
		op.stack, op.slot = compressedLoad, m.Disp
	}
}

func compressedStackARM(ins uint32, in boundsInst, op *substringOp) {
	switch slot := int64(ins>>10&4095) * 8; {
	case ins == 0xd10023fd: // SUB X29, SP, #8 sets up the frame pointer
	case ins&0x3f80001f == 0x1100001f, ins&0x3fe0001f == 0x0b20001f: // ADD, SUB to SP
		op.stack = compressedClobber
	case ins&0xff8003e0 == 0xd10003e0: // SUB Rd, SP, #offset
		op.stack, op.slot = compressedAddress, 0
	case ins&0xff8003e0 == 0x910003e0: // ADD Rd, SP, #offset
		op.stack, op.slot = compressedAddress, int64(in.imm)
	case ins&0x3fe003e0 == 0x0b2003e0: // ADD using SP and an extended register
		op.stack, op.slot = compressedAddress, 0
	case ins>>5&31 != 31 || !in.mem:
	case ins&0xffc00000 == 0xf9000000 && ins&31 != 31:
		op.stack, op.slot, op.src = compressedStore, slot, uint8(ins&31)+1
	case ins&0xffc00000 == 0xf9400000 && ins&31 != 31:
		op.stack, op.slot = compressedLoad, slot
	case !in.load || in.writeback:
		op.stack = compressedClobber
	default:
	}
}
