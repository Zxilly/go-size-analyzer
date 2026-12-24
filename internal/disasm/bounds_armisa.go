package disasm

// UBFIZ is a left shift only if every possible checked index fits in
// the extracted field. Never apply this to an already scaled index.
func boundedShiftARM(ins uint32, in boundsInst, count uint64) boundsInst {
	rotate, width := ins>>16&63, (ins>>10&63)+1
	if ins&0xffc00000 == 0xd3400000 && rotate >= 58 && width < rotate && count <= uint64(1)<<width {
		in.kind, in.scale = boundsShift, 1<<(64-rotate)
	}
	return in
}

// The compiler may repeat a zero extension after the guard, folding a
// shift into the second copy. Require identical source and bit width.
func boundsScaledIndexARM(code []byte, pc uint64, cmp arrayOp, at uint64, in boundsInst) boundsInst {
	if cmp.pc-pc < 4 || at != cmp.pc+8 || at-pc+4 > uint64(len(code)) {
		return in
	}
	before := arrayLE.Uint32(code[cmp.pc-pc-4:])
	after := arrayLE.Uint32(code[at-pc:])
	if before&0xffff0000 != 0xd3400000 || uint8(before&31)+1 != cmp.base ||
		after&0xffc0ffe0 != before&0xffc0ffe0 || after>>16&63 < 58 || after>>10&63 > 31 {
		return in
	}
	return boundsInst{kind: boundsShift, dst: in.dst, src: cmp.base, scale: 1 << (64 - after>>16&63)}
}

func boundsDecodeARM(ins uint32, pc uint64) boundsInst {
	reg := func(shift uint) uint8 { return (uint8(ins>>shift&31) + 1) & 31 }
	rd, rn, rm := reg(0), reg(5), reg(16)
	switch {
	case ins&0xfffff01f == 0xd503201f: // NOP and other hints
		return boundsInst{kind: boundsOther}
	case ins&0x7c000000 == 0x14000000, ins&0xff000000 == 0x54000000, ins&0x7c000000 == 0x34000000,
		ins&0xfe000000 == 0xd6000000, ins&0xffe00000 == 0xd4200000: // branches and BRK
		return boundsInst{kind: boundsEnd}
	case ins&0x1f000000 == 0x10000000: // ADR, ADRP
		offset := signExtend(ins>>5&0x7ffff<<2|ins>>29&3, 21)
		if ins>>31 == 1 {
			pc, offset = pc&^4095, offset<<12
		}
		return boundsInst{kind: boundsAddress, dst: rd, imm: pc + uint64(offset)}
	case ins&0x1f800000 == 0x11000000: // ADD, SUB immediate
		in := boundsInst{kind: boundsOther, dst: rd, src: rn}
		if ins&0xff800000 == 0x91000000 {
			in.kind = boundsOffset
			in.imm = uint64(ins>>10&4095) << (ins >> 22 & 1 * 12)
		}
		return in
	case ins&0x1f800000 == 0x12800000: // MOVZ, MOVN, MOVK
		in := boundsInst{kind: boundsOther, dst: rd}
		if ins>>29&3 == 3 {
			in.src = rd
		}
		return in
	case ins&0xffc00000 == 0xd3400000 && ins>>16&63 >= 58 && ins>>10&63 == ins>>16&63-1: // LSL
		return boundsInst{kind: boundsShift, dst: rd, src: rn, scale: 1 << (64 - ins>>16&63)}
	case ins&0x1f000000 == 0x12000000, ins&0x1f000000 == 0x13000000: // logical, bitfield, EXTR
		in := boundsInst{kind: boundsOther, dst: rd, src: rn}
		if ins&0x1f800000 == 0x13800000 {
			in.other = rm
		} else if ins&0x7f800000 == 0x33000000 { // BFM keeps part of the destination
			in.other = rd
		}
		return in
	case ins&0x1fe00000 == 0x1a400000: // CCMP
		return boundsInst{kind: boundsOther}
	case ins&0xffe0ffe0 == 0xaa0003e0: // MOV
		return boundsInst{kind: boundsMove, dst: rd, src: rm}
	case ins&0xffe00000 == 0x8b000000 && ins>>10&63 <= 6: // ADD with LSL
		return boundsInst{kind: boundsAdd, dst: rd, src: rn, other: rm, scale: 1 << (ins >> 10 & 63)}
	case ins&0x0e000000 == 0x0a000000: // other register arithmetic
		in := boundsInst{kind: boundsOther, dst: rd, src: rn, other: rm}
		if ins&0x1f000000 == 0x1b000000 {
			in.third = reg(10)
		}
		return in
	case ins&0x0e000000 == 0x0e000000: // SIMD and floating point; may write a general register
		return boundsInst{kind: boundsOther, dst: rd, src: rd}
	case ins&0x0a000000 == 0x08000000:
		return boundsMemoryARM(ins, rd, rn, rm, reg(10))
	}
	return boundsInst{}
}

func boundsMemoryARM(ins uint32, rt, rn, rm, rt2 uint8) boundsInst {
	in := boundsInst{kind: boundsOther, mem: true, base: rn}
	size, vector := ins>>30, ins>>26&1 == 1
	switch ins >> 27 & 7 {
	case 3: // literal
		if ins>>24&1 != 0 {
			return boundsInst{}
		}
		in.base = 0
		if !vector {
			in.dst = rt
		}
		return in
	case 5: // LDP, STP
		if size == 3 || !vector && size == 1 && ins>>22&1 == 0 {
			return boundsInst{}
		}
		word := 4 << size
		if !vector {
			word = 4 << (size >> 1)
		}
		mode := ins >> 23 & 3
		in.width = uint8(2 * word)
		in.load = ins>>22&1 == 1
		in.writeback = mode&1 != 0
		if mode != 1 {
			in.disp = signExtend(ins>>15&127, 7) * int64(word)
		}
		if in.load && !vector {
			in.dst, in.pair = rt, rt2
		}
		return in
	case 7:
	default:
		return boundsInst{}
	}
	opc := ins >> 22 & 3
	switch {
	case !vector && size == 3 && opc == 2: // PRFM
		return boundsInst{kind: boundsOther}
	case !vector && size >= 2 && opc == 3, vector && opc >= 2 && size != 0:
		return boundsInst{}
	}
	in.width = 1 << size
	in.load = opc != 0
	if vector {
		in.load = opc&1 == 1
		if opc >= 2 {
			in.width = 16
		}
	} else if in.load {
		in.dst = rt
	}
	mode := ins >> 10 & 3
	switch {
	case ins>>24&1 == 1:
		in.disp = int64(ins>>10&4095) * int64(in.width)
	case ins>>21&1 == 0:
		in.writeback = mode&1 != 0
		if mode != 1 {
			in.disp = signExtend(ins>>12&511, 9)
		}
	case mode == 2:
		in.index, in.times = rm, 1
		in.opaque = ins>>13&7 != 3 // sign or zero extended index
		if ins>>12&1 == 1 {
			in.times = in.width
		}
	default: // atomics
		return boundsInst{}
	}
	return in
}
