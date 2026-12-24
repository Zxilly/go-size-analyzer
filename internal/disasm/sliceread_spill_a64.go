package disasm

func sliceStackA64(code []byte) sliceStackOp {
	const sp = 31
	ins := arrayLE.Uint32(code)
	rd, rn := int8(ins&31), ins>>5&31
	unknown := sliceStackOp{kind: sliceStackUnknown}
	switch {
	case ins&0x1f000000 == 0x11000000: // ADD, SUB immediate
		flags := ins&0x20000000 != 0
		if rd == sp && !flags {
			return unknown
		}
		// The frame pointer is not used to reach variables. A subtraction
		// yields an address below the frame.
		if rn != sp || rd == 29 || flags || ins&0x40000000 != 0 {
			return sliceStackOp{}
		}
		return sliceStackOp{kind: sliceStackAddress, off: uint64(ins>>10&0xfff) << ((ins >> 22 & 1) * 12)}
	case ins&0x3fe00000 == 0x0b200000: // ADD, SUB extended register
		if rd == sp {
			return unknown
		}
		if rn == sp {
			return sliceStackOp{kind: sliceStackAddress}
		}
		return sliceStackOp{}
	case ins&0x1f800000 == 0x12000000 && ins>>29&3 != 3 && rd == sp: // logical immediate
		return unknown
	case ins&0x0a000000 != 0x08000000 || rn != sp:
		return sliceStackOp{}
	}

	size, opc, vector := ins>>30, ins>>22&3, ins>>26&1 != 0
	op := sliceStackOp{size: 1 << size, reg: -1, pair: -1}
	load := opc != 0
	if vector {
		load = opc&1 != 0
		if opc&2 != 0 {
			op.size = 16
		}
	}
	word := size == 3 && !vector && opc < 2
	switch {
	case ins&0x3b000000 == 0x39000000: // unsigned offset
		op.off = uint64(ins>>10&0xfff) * op.size
	case ins&0x3b200c00 == 0x38000000: // unscaled offset
		op.off = uint64(signExtend(ins>>12&0x1ff, 9))
	case ins&0x3b800000 == 0x29000000 && size < 3: // pair with an offset
		each := uint64(4) << (size >> 1)
		if vector {
			each = 4 << size
		}
		load, word = ins>>22&1 != 0, size == 2 && !vector
		op.off, op.size = uint64(signExtend(ins>>15&0x7f, 7))*each, 2*each
		if word {
			op.pair = int8(ins >> 10 & 31)
		}
	case ins&0x3b200c00 == 0x38200800 && load: // register offset
		return sliceStackOp{}
	default:
		return unknown
	}
	if int64(op.off) < 0 {
		return unknown
	}
	if word {
		op.reg = rd
	}
	op.kind = sliceStackStore
	if load {
		op.kind = sliceStackLoad
	}
	// Register 31 reads as zero and discards what is written.
	if op.reg == 31 {
		op.reg = -1
	}
	if op.pair == 31 {
		op.pair = -1
	}
	return op
}
