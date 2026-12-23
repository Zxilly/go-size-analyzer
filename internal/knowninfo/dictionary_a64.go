package knowninfo

import "encoding/binary"

// arm64 encodes both the stack pointer and the zero register as 31.
const a64SP = 31

func walkDictionaryARM64(code []byte, pc uint64, arg uint8, callees map[uint64]dictionaryCallee) dictionaryBody {
	w := &dictionaryWalk{code: code, pc: pc, callees: callees, argRegs: [2]int{0, 1}}
	return w.run(arg, w.stepA64)
}

func a64Signed(ins uint32, shift, bits uint) int64 {
	return int64(int32(ins<<(32-shift-bits)) >> (32 - bits))
}

// stepA64 reads the encoding directly, like internal/disasm. Unknown
// instructions end the path.
func (w *dictionaryWalk) stepA64(at int) int {
	const size = 4
	if at+size > len(w.code) {
		return 0
	}
	ins := binary.LittleEndian.Uint32(w.code[at:])
	rd, rn, rt2, rm := int(ins&31), int(ins>>5&31), int(ins>>10&31), int(ins>>16&31)
	here := int64(at)
	switch {
	case ins&0xfc000000 == 0x14000000: // B
		w.jump(here + a64Signed(ins, 0, 26)*size)
		return 0
	case ins&0xfc000000 == 0x94000000: // BL
		w.pass(w.pc + uint64(here+a64Signed(ins, 0, 26)*size))
		w.flow.regs = [32]dictionaryValue{}
	case ins&0xff000010 == 0x54000000, ins&0x7e000000 == 0x34000000: // B.cond, CBZ, CBNZ
		w.branch(here + a64Signed(ins, 5, 19)*size)
	case ins&0x7e000000 == 0x36000000: // TBZ, TBNZ
		w.branch(here + a64Signed(ins, 5, 14)*size)
	case ins&0xfffffc1f == 0xd63f0000: // BLR
		w.flow.regs = [32]dictionaryValue{}
	case ins&0xffc00000 == 0xd5000000: // hints, barriers and system registers
		w.killA64(rd)
	case ins&0x0a000000 == 0x08000000:
		return w.memoryA64(ins, rd, rn, rt2, rm)
	case ins&0xffe0ffe0 == 0xaa0003e0: // MOV Xd, Xm
		if rd != a64SP {
			w.flow.regs[rd] = w.flow.regs[rm]
			if rm == a64SP {
				w.killA64(rd)
			}
		}
	case ins&0xbf800000 == 0x91000000 && (rd == a64SP || rn == a64SP): // ADD, SUB with SP
		return w.stackA64(ins, rd, rn)
	case ins&0x1c000000 == 0x10000000: // other immediates
		if rd == a64SP && ins&0x1f800000 == 0x12000000 && ins&0x60000000 != 0x60000000 {
			return 0 // AND, ORR and EOR can write SP
		}
		w.killA64(rd)
	case ins&0x0e000000 == 0x0a000000: // registers
		if rd == a64SP && ins&0x3fe00000 == 0x0b200000 {
			return 0 // ADD and SUB with an extended register can write SP
		}
		w.killA64(rd)
	case ins&0x0e000000 == 0x0e000000: // SIMD, some of which write Xd
		w.killA64(rd)
	default:
		return 0
	}
	return size
}

func (w *dictionaryWalk) killA64(reg int) {
	if reg != a64SP {
		w.kill(reg)
	}
}

// stackA64 handles ADD and SUB (immediate) that read or write SP.
func (w *dictionaryWalk) stackA64(ins uint32, rd, rn int) int {
	depth := w.flow.depth
	if rn != a64SP {
		value := w.flow.regs[rn]
		if value.kind != dictionaryStack {
			return 0
		}
		depth = value.off
	}
	imm := int64(ins>>10&0xfff) << (ins >> 22 & 1 * 12)
	if ins&0x40000000 == 0 {
		imm = -imm
	}
	depth += imm
	if rd == a64SP {
		w.flow.depth = depth
	} else {
		w.flow.regs[rd] = dictionaryValue{kind: dictionaryStack, off: depth}
	}
	return 4
}

func (w *dictionaryWalk) memoryA64(ins uint32, rd, rn, rt2, rm int) int {
	unsigned := int64(ins >> 10 & 0xfff)
	pair := a64Signed(ins, 15, 7) * dictionaryWord
	load := func(off int64) dictionaryValue {
		if rn == a64SP {
			return w.loadStack(off)
		}
		return w.load(rn, off)
	}
	set := func(reg int, value dictionaryValue) {
		if reg != a64SP {
			w.flow.regs[reg] = value
		}
	}
	stored := func(reg int) dictionaryValue {
		if reg == a64SP {
			return dictionaryValue{} // XZR
		}
		return w.flow.regs[reg]
	}
	switch {
	case ins&0xffc00000 == 0xf9400000: // LDR Xt, [Xn, #imm]
		set(rd, load(unsigned*dictionaryWord))
	case ins&0xffc00000 == 0xa9400000: // LDP Xt, Xt2, [Xn, #imm]
		first, second := load(pair), load(pair+dictionaryWord)
		set(rd, first)
		set(rt2, second)
	case ins&0xffc00000 == 0xf9000000: // STR Xt, [Xn, #imm]
		if rn == a64SP {
			w.storeStack(unsigned*dictionaryWord, dictionaryWord, stored(rd))
		}
	case ins&0xffc00000 == 0xa9000000: // STP Xt, Xt2, [Xn, #imm]
		if rn == a64SP {
			w.storeStack(pair, dictionaryWord, stored(rd))
			w.storeStack(pair+dictionaryWord, dictionaryWord, stored(rt2))
		}
	case ins&0xffe00c00 == 0xf8400000: // LDUR Xt, [Xn, #simm]
		set(rd, load(a64Signed(ins, 12, 9)))
	case ins&0xffe00c00 == 0xf8000000: // STUR Xt, [Xn, #simm]
		if rn == a64SP {
			w.storeStack(a64Signed(ins, 12, 9), dictionaryWord, stored(rd))
		}
	case ins&0xffe00400 == 0xf8000400: // STR Xt with SP or register writeback
		if rn != a64SP {
			w.killA64(rn)
			break
		}
		w.flow.depth -= a64Signed(ins, 12, 9)
	case ins&0xffe00400 == 0xf8400400: // LDR Xt with writeback
		if rn == a64SP {
			w.flow.depth -= a64Signed(ins, 12, 9)
		}
		w.killA64(rn)
		w.killA64(rd)
	case ins&0x3b000000 == 0x39000000: // other unsigned offsets
		if rn == a64SP && ins&0x04c00000 != 0x00400000 {
			w.flow.saved = false
		}
		if ins&0x04000000 == 0 {
			w.killA64(rd)
		}
	default:
		// Drop everything that the remaining encodings can write.
		if rn == a64SP {
			if ins&0x3a800000 == 0x28800000 || ins&0x3b200400 == 0x38000400 {
				return 0 // writeback to SP
			}
			w.flow.saved = false
		}
		for _, reg := range []int{rd, rn, rt2, rm} {
			w.killA64(reg)
		}
	}
	return 4
}
