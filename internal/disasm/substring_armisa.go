package disasm

func substringBranchARM(ins uint32, pc uint64) uint64 {
	return pc + uint64(signExtend(ins>>5&0x7ffff, 19)*4)
}

// substringCandidateARM looks for a sign mask and for an unsigned branch from a
// comparison to a panic block.
func substringCandidateARM(code []byte, pc uint64, calls map[uint64]string) bool {
	masked, checked := false, false
	var previous uint32
	for i := 0; i+4 <= len(code); i += 4 {
		ins := arrayLE.Uint32(code[i:])
		masked = masked || ins&0xfffffc00 == 0x937ffc00 || ins&0xffe0fc00 == 0x8a80fc00
		// B.HI and B.LO after CMP
		if at := pc + uint64(i); !checked && (ins&0xff00001f == 0x54000008 || ins&0xff00001f == 0x54000003) &&
			(previous&0xffe0fc1f == 0xeb00001f || previous&0xff80001f == 0xf100001f) {
			if target := substringBranchARM(ins, at); target > at {
				checked = substringStub(code, pc, target, "arm64", calls) != substringCheckNone
			}
		}
		if masked && checked {
			return true
		}
		previous = ins
	}
	return false
}

func substringStubARM(code []byte, pc uint64) (callee uint64, size int) {
	if len(code) < 4 {
		return 0, 0
	}
	ins := arrayLE.Uint32(code)
	switch {
	case ins&0xfc000000 == 0x94000000: // BL
		return pc + uint64(signExtend(ins&0x3ffffff, 26)*4), 4
	case ins == 0xd503201f, // NOP
		ins&0x7fe0ffe0 == 0x2a0003e0, // MOV register
		ins&0x7f8003e0 == 0x320003e0, // MOV bitmask immediate
		ins&0x1f800000 == 0x12800000: // MOVZ, MOVN, MOVK
		return 0, 4
	}
	return 0, 0
}

func substringDecodeARM(code []byte, pc uint64) []substringOp {
	ops := make([]substringOp, 0, len(code)/4)
	for ; len(code) >= 4; code, pc = code[4:], pc+4 {
		ins := arrayLE.Uint32(code)
		op := substringLowerARM(ins, pc)
		// MOVK completes the constant of the instruction before it.
		if ins&0xff800000 == 0xf2800000 && len(ops) > 0 && op.dst != 0 {
			if last := ops[len(ops)-1]; last.kind == substringConst && last.dst == op.dst {
				shift := (ins >> 21 & 3) * 16
				op = substringOp{kind: substringConst, dst: op.dst}
				op.imm = last.imm&^(0xffff<<shift) | uint64(ins>>5&0xffff)<<shift
			}
		}
		op.pc = pc
		ops = append(ops, op)
	}
	return ops
}

func substringLowerARM(ins uint32, pc uint64) substringOp {
	reg := func(shift uint) uint8 { return (uint8(ins>>shift&31) + 1) & 31 }
	rd, rn, rm := reg(0), reg(5), reg(16)
	immediate := uint64(ins>>10&4095) << ((ins >> 22 & 1) * 12)
	switch {
	case ins&0xfc000000 == 0x14000000: // B
		return substringOp{kind: substringJump, imm: pc + uint64(signExtend(ins&0x3ffffff, 26)*4)}
	case ins&0xfc000000 == 0x94000000: // BL
		return substringOp{kind: substringReset, stack: compressedCall}
	case ins&0xff000010 == 0x54000000: // B.cond
		op := substringOp{kind: substringBranch, imm: substringBranchARM(ins, pc)}
		switch ins & 15 {
		case 8: // HI
			op.cond = substringAbove
		case 3: // LO
			op.cond = substringBelow
		default:
		}
		return op
	case ins&0x7e000000 == 0x34000000: // CBZ, CBNZ
		return substringOp{kind: substringBranch, imm: substringBranchARM(ins, pc)}
	case ins&0x7e000000 == 0x36000000: // TBZ, TBNZ
		return substringOp{kind: substringBranch, imm: pc + uint64(signExtend(ins>>5&0x3fff, 14)*4)}
	case ins&0xffe0fc1f == 0xeb00001f: // CMP register
		return substringOp{kind: substringCmp, src: rn, other: rm}
	case ins&0xff80001f == 0xf100001f && rn != 0: // CMP immediate, not of SP
		return substringOp{kind: substringCmpN, src: rn, imm: immediate}
	case ins&0xffe00000 == 0xcb000000 && ins>>10&63 <= 6: // SUB, NEG
		return substringOp{kind: substringSub, dst: rd, src: rn, other: rm, scale: 1 << (ins >> 10 & 63)}
	case ins&0xff800000 == 0xd1000000 && rn != 0: // SUB immediate
		return substringOp{kind: substringSub, dst: rd, src: rn, scale: 1, imm: immediate}
	case ins&0xffe0fc00 == 0x8a80fc00: // AND with ASR $63
		return substringOp{kind: substringAndSign, dst: rd, src: rn, other: rm}
	case ins&0xffe00000 == 0x8a000000 && ins>>10&63 <= 6: // AND with LSL
		return substringOp{kind: substringAnd, dst: rd, src: rn, other: rm, scale: 1 << (ins >> 10 & 63)}
	case ins&0xfffffc00 == 0x937ffc00: // ASR $63
		return substringOp{kind: substringSign, dst: rd, src: rn}
	case ins&0xffff0000 == 0xd3400000 && ins>>10&63 <= 31: // UBFX from bit zero
		return substringOp{kind: substringScaleLow, dst: rd, src: rn, scale: 1, imm: 1 << (1 + ins>>10&63)}
	case ins&0xffc00000 == 0xd3400000 && ins>>16&63 >= 58 && ins>>10&63 <= 31: // UBFIZ
		return substringOp{kind: substringScaleLow, dst: rd, src: rn, scale: 1 << (64 - ins>>16&63), imm: 1 << (1 + ins>>10&63)}
	case ins&0x7f800000 == 0x52800000 && (ins>>31 == 1 || ins>>22&1 == 0): // MOVZ
		return substringOp{kind: substringConst, dst: rd, imm: uint64(ins>>5&0xffff) << ((ins >> 21 & 3) * 16)}
	case ins&0x7f8003e0 == 0x320003e0 && rd != 0: // MOV bitmask immediate
		if value, ok := armLogicalImmediate(ins); ok {
			return substringOp{kind: substringConst, dst: rd, imm: value}
		}
	default:
	}
	in := boundsDecodeARM(ins, pc)
	op := substringOp{dst: in.dst, pair: in.pair, src: in.src, other: in.other, imm: in.imm, scale: 1, base: in.base, index: in.index}
	switch in.kind {
	case boundsReject, boundsEnd:
		return substringOp{kind: substringReset}
	case boundsAddress:
		op.kind = substringAddress
	case boundsMove:
		op.kind = substringAdd
	case boundsOffset:
		if in.src != 0 { // otherwise relative to SP
			op.kind = substringAdd
		}
	case boundsAdd:
		op.kind, op.scale = substringAdd, in.scale
	case boundsShift:
		op.kind, op.src, op.other, op.scale = substringAdd, 0, in.src, in.scale
	default:
		op.flags = !in.mem
		if in.writeback && op.pair != 0 {
			return substringOp{kind: substringReset}
		} else if in.writeback {
			op.pair = in.base
		}
	}
	compressedStackARM(ins, in, &op)
	return op
}
