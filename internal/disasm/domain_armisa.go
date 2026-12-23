package disasm

// domainTripleARM matches x + 2*x or x - 4*x. Go 1.25 uses the negative
// triple with a second subtraction to address a slice table.
func domainTripleARM(ins uint32) bool {
	op := ins & 0xffe0fc00
	return (op == 0x8b000400 || op == 0xcb000800) && ins>>16&31 == ins>>5&31
}

// domainLoadARM matches LDRB with an immediate or 64-bit register offset.
// Go reserves R27 (REGTMP) for address expansion. A large stack offset can
// turn a reload of an already checked index into ADD from SP, then LDRB
// through R27. Neither base proves a fresh byte.
func domainLoadARM(ins uint32) bool {
	immediate := ins&0xffc00000 == 0x39400000 || ins&0xffe00c00 == 0x38400000
	base := ins >> 5 & 31
	return base != 31 && base != 27 && (immediate || ins&0xffe0ec00 == 0x38606800)
}

// domainCandidateARM requires a byte load, then an index multiplied by three
// close to an ADRP.
func domainCandidateARM(code []byte) bool {
	load := false
	for i := 0; i+4 <= len(code); i += 4 {
		ins := arrayLE.Uint32(code[i:])
		load = load || domainLoadARM(ins)
		if !load || !domainTripleARM(ins) {
			continue
		}
		for j := max(i-64, 0); j+4 <= min(i+64, len(code)); j += 4 {
			if arrayLE.Uint32(code[j:])&0x9f000000 == 0x90000000 {
				return true
			}
		}
	}
	return false
}

func domainFlowARM(code []byte) []domainOp {
	ops := make([]domainOp, 0, len(code)/4)
	for off := 0; off+4 <= len(code); off += 4 {
		ins := arrayLE.Uint32(code[off:])
		op := domainOp{off: off}
		switch {
		case ins&0x7c000000 == 0x14000000: // B, BL
			op.flow = domainJump
			if ins>>31 == 1 {
				op.flow = domainCall
			}
			op.target = off + int(signExtend(ins&0x3ffffff, 26))*4
		case ins&0xff000000 == 0x54000000, ins&0x7e000000 == 0x34000000: // B.cond, CBZ, CBNZ
			op.flow = domainBranch
			op.target = off + int(signExtend(ins>>5&0x7ffff, 19))*4
		case ins&0x7e000000 == 0x36000000: // TBZ, TBNZ
			op.flow = domainBranch
			op.target = off + int(signExtend(ins>>5&0x3fff, 14))*4
		case ins&0xfffffc1f == 0xd63f0000: // BLR
			op.flow = domainCall
		case ins&0xfe000000 == 0xd6000000, ins&0xffe00000 == 0xd4200000: // BR, RET, BRK
			op.flow = domainEnd
		default:
			op.flow = domainNext
		}
		ops = append(ops, op)
	}
	return ops
}

func domainDecodeARM(ins uint32, pc uint64) domainInst {
	in := domainInst{boundsInst: boundsDecodeARM(ins, pc)}
	reg := func(shift uint) uint8 { return (uint8(ins>>shift&31) + 1) & 31 }
	immr, imms := ins>>16&63, ins>>10&63
	switch {
	case ins&0xffe0fc00 == 0xcb000800 && reg(5) == reg(16), ins&0xffe0fc00 == 0xcb000c00:
		in.kind, in.dst, in.src, in.other = boundsAdd, reg(0), reg(5), reg(16)
		in.subtract, in.scale = true, 1<<(ins>>10&63)
		return in
	case ins&0xfffffc00 == 0xd3401c00, ins&0xfffffc00 == 0x53001c00: // UXTB
		in.kind, in.bits = boundsMove, 8
		return in
	case ins&0xffe0ffe0 == 0x2a0003e0: // 32-bit MOV
		in.kind, in.src, in.bits = boundsMove, reg(16), 32
		return in
	case ins&0xffc00000 == 0xd3400000 && immr >= 58 && imms >= 7 && imms < immr-1:
		// UBFIZ, which shifts the low imms+1 bits. LSL is already a shift.
		in.kind, in.scale, in.bits = boundsShift, 1<<(64-immr), uint8(imms+1)
		return in
	case ins&0x7c000000 == 0x34000000: // CBZ, CBNZ, TBZ, TBNZ
		in.kind, in.uses[0] = boundsOther, reg(0)
		return in
	case in.kind != boundsOther:
		return in
	}
	in.uses = domainUses{in.src, in.other, in.third}
	switch {
	case in.mem && !in.load: // stores
		in.uses[0] = reg(0)
		if ins>>27&7 == 5 {
			in.uses[1] = reg(10)
		}
	case in.mem:
		in.byteLoad = domainLoadARM(ins)
	case ins&0x1fe00000 == 0x1a400000, ins&0x0e000000 == 0x0e000000: // CCMP, FMOV
		in.uses[2], in.uses[3] = reg(5), reg(16)
	default:
	}
	return in
}
