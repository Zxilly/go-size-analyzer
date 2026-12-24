package disasm

func descriptorCandidateA64(code []byte, pc uint64, calls map[uint64]string) bool {
	for i := 0; i+4 <= len(code); i += 4 {
		ins := arrayLE.Uint32(code[i:])
		if ins&0xfc000000 == 0x94000000 && isDescriptorHelper(calls[pc+uint64(i)+uint64(signExtend(ins&0x3ffffff, 26)*4)]) {
			return true
		}
	}
	return false
}

func descriptorDecodeA64(f *descriptorFlow, code []byte, pc uint64) bool {
	f.ops = reserveOps(f.ops, code)
	if len(code)%4 != 0 || pc%4 != 0 {
		return false
	}
	for i := 0; i < len(code); i += 4 {
		ins := arrayLE.Uint32(code[i:])
		at := pc + uint64(i)
		op := descriptorOp{offset: uint32(i)}
		rd, rn, rm := uint8(ins&31), uint8(ins>>5&31), uint8(ins>>16&31)
		page := signExtend((ins>>5&0x7ffff)<<2|ins>>29&3, 21)
		switch {
		case ins&0xfc000000 == 0x14000000: // B
			op.kind = descriptorJump
			op.value = at + uint64(signExtend(ins&0x3ffffff, 26)*4)
		case ins&0xfc000000 == 0x94000000: // BL
			op.kind, op.writes = descriptorCall, descriptorAll
			op.value = at + uint64(signExtend(ins&0x3ffffff, 26)*4)
		case ins&0xff000000 == 0x54000000 || ins&0x7e000000 == 0x34000000: // B.cond, CBZ, CBNZ
			op.kind = descriptorBranch
			op.value = at + uint64(signExtend(ins>>5&0x7ffff, 19)*4)
		case ins&0x7e000000 == 0x36000000: // TBZ, TBNZ
			op.kind = descriptorBranch
			op.value = at + uint64(signExtend(ins>>5&0x3fff, 14)*4)
		case ins&0xfffffc1f == 0xd61f0000: // BR
			op.kind = descriptorStop
			f.indirect = true
		case ins&0xfffffc1f == 0xd65f0000 || ins&0xffff0000 == 0 || ins&0xffe0001f == 0xd4200000: // RET, UDF, BRK
			op.kind = descriptorStop
		case ins == 0xd503201f:
			op.kind = descriptorNop
		case ins&0x9f000000 == 0x90000000 && rd != 31: // ADRP
			op.kind, op.dst, op.writes = descriptorAddress, rd, 1<<rd
			op.value = at&^0xfff + uint64(page<<12)
		case ins&0x9f000000 == 0x10000000 && rd != 31: // ADR
			op.kind, op.dst, op.writes = descriptorAddress, rd, 1<<rd
			op.value = at + uint64(page)
		case ins&0xff800000 == 0x91000000 && rd != 31 && rn != 31: // ADD Xd, Xn, #imm
			op.kind, op.dst, op.src, op.writes = descriptorCopy, rd, rn, 1<<rd
			op.value = uint64(ins>>10&0xfff) << ((ins >> 22 & 1) * 12)
		case ins&0xffe0ffe0 == 0xaa0003e0 && rd != 31 && rm != 31: // MOV Xd, Xm
			op.kind, op.dst, op.src, op.writes = descriptorCopy, rd, rm, 1<<rd
		default:
			op.writes = descriptorWritesA64(ins)
		}
		f.ops = append(f.ops, op)
	}
	return true
}

// descriptorWritesA64 lists the general registers an instruction may change.
// It follows the top-level encoding groups. Where a group is not taken apart,
// the result covers every register field that could be a destination.
func descriptorWritesA64(ins uint32) uint32 {
	rt, rn, rt2, rs := uint32(1)<<(ins&31), uint32(1)<<(ins>>5&31), uint32(1)<<(ins>>10&31), uint32(1)<<(ins>>16&31)
	switch {
	case ins&0x1c000000 == 0x10000000: // data processing, immediate
		return rt
	case ins&0x0e000000 == 0x0a000000: // data processing, register
		if ins&0x3fe00000 == 0x3a400000 { // CCMP, CCMN: the low bits are flags
			return 0
		}
		return rt
	case ins&0x0e000000 == 0x0e000000: // floating point and SIMD, including FMOV to Xd
		return rt
	case ins&0x1c000000 == 0x14000000: // system; branches were handled above
		switch {
		case ins&0xfffff01f == 0xd503301f, // barriers
			ins == 0xd503203f,            // YIELD
			ins&0xffffff3f == 0xd503241f, // BTI
			ins&0xfff80000 == 0xd5080000, // SYS, such as DC ZVA
			ins&0xfff00000 == 0xd5100000: // MSR
			return 0
		case ins&0xfff00000 == 0xd5300000: // MRS
			return rt
		}
		return descriptorAll
	case ins&0x0a000000 == 0x08000000: // loads and stores
	default:
		return descriptorAll
	}

	vector := ins>>26&1 == 1
	loaded := rt
	if vector {
		loaded = 0
	}
	switch {
	case ins&0x3b000000 == 0x39000000: // unsigned offset
		if ins>>22&3 == 0 {
			return 0
		}
		return loaded
	case ins&0x3b200000 == 0x38000000: // unscaled, post-index, unprivileged, pre-index
		if ins>>22&3 == 0 {
			loaded = 0
		}
		if ins>>10&1 == 1 {
			loaded |= rn
		}
		return loaded
	case ins&0x3b200c00 == 0x38200800: // register offset
		if ins>>22&3 == 0 {
			return 0
		}
		return loaded
	case ins&0x3f200c00 == 0x38200000: // atomics
		if ins>>12&15 > 8 && ins>>12&15 != 12 { // not LDADD and friends, SWP or LDAPR
			return descriptorAll // LD64B writes eight registers
		}
		return rt
	case ins&0x3a000000 == 0x28000000: // pairs
		loaded |= rt2
		if vector || ins>>22&1 == 0 {
			loaded = 0
		}
		if ins>>23&1 == 1 {
			loaded |= rn
		}
		return loaded
	case ins&0x3b000000 == 0x18000000: // literal
		return loaded
	case ins&0x3fa00000 == 0x08800000: // LDAR, STLR
		if ins>>22&1 == 0 {
			return 0
		}
		return rt
	case ins&0xbe000000 == 0x0c000000: // SIMD structures
		if ins>>23&1 == 1 {
			return rn
		}
		return 0
	}
	// Exclusives, compare and swap, and memory copies. CASP writes a pair.
	return rt | rt<<1 | rt2 | rn | rs | rs<<1
}
