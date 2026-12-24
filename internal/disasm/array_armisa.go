package disasm

func arrayCandidateARM(code []byte, pc uint64, calls map[uint64]string) bool {
	var paired, bounds, fixed, word bool
	guard := -1 // latest B.HS following a 64-bit comparison
	table := -1 // latest ADRP
	for i := 0; i+4 <= len(code); i += 4 {
		ins := arrayLE.Uint32(code[i:])
		// MOVN followed by a jump to the loop comparison.
		if ins&0xffe00000 == 0x92800000 && i+8 <= len(code) && arrayLE.Uint32(code[i+4:])&0xfc000000 == 0x14000000 {
			return true
		}
		if ins&0xfc000000 == 0x94000000 {
			name := calls[pc+uint64(i)+uint64(signExtend(ins&0x3ffffff, 26)*4)]
			if mapAssign(name) {
				return true
			}
			bounds = bounds || isBoundsCall(name)
		}
		if ins&0xffc00000 == 0xa9400000 && i >= 8 && arrayLE.Uint32(code[i-8:])&0x9f000000 == 0x90000000 {
			paired = true
		}
		if ins&0xff00001f == 0x54000002 && i >= 4 {
			cmp := arrayLE.Uint32(code[i-4:])
			if cmp&0xff80001f == 0x7100001f {
				word = true
				guard = i
			}
			if cmp&0xff80001f == 0xf100001f || cmp&0xffe0fc1f == 0xeb00001f {
				guard = i
				fixed = fixed || table >= 0 && i-table <= 4*(baseWindow+2)
			}
		}
		if ins&0x9f000000 == 0x90000000 {
			table = i
			fixed = fixed || guard >= 0 && i-guard <= 4*boundsWindow
		}
	}
	return bounds && (paired || fixed) || word && fixed
}

func arrayDecodeARM(ops []arrayOp, code []byte, pc uint64) []arrayOp {
	for len(code) >= 4 {
		ins := arrayLE.Uint32(code)
		rd, rn, rm, rt2 := uint8(ins&31+1), uint8(ins>>5&31+1), uint8(ins>>16&31+1), uint8(ins>>10&31+1)
		op := arrayOp{pc: pc, dst: rd, base: rn}
		switch {
		case ins&0x7c000000 == 0x14000000: // B, BL
			op.kind = arrayJump
			if ins>>31 == 1 {
				op.kind = arrayCall
			}
			op.branch = op.kind == arrayJump
			op.addr = pc + uint64(signExtend(ins&0x3ffffff, 26)*4)
		case ins&0xff000010 == 0x54000000: // B.cond
			op.branch = true
			op.addr = pc + uint64(signExtend(ins>>5&0x7ffff, 19)*4)
			switch ins & 15 {
			case 2:
				op.kind = arrayHS
			case 9:
				op.kind = arrayLS
			case 10:
				op.kind = arrayGE
			case 11:
				op.kind = arrayLT
			default:
				op.kind = arrayStop
			}
		case ins&0x7e000000 == 0x34000000: // CBZ, CBNZ
			op.branch = true
			op.addr = pc + uint64(signExtend(ins>>5&0x7ffff, 19)*4)
		case ins&0x7e000000 == 0x36000000: // TBZ, TBNZ
			op.branch = true
			op.addr = pc + uint64(signExtend(ins>>5&0x3fff, 14)*4)
		case ins&0xff80001f == 0xf100001f: // CMP immediate
			op.kind = arrayCmpN
			op.addr = uint64(ins>>10&4095) << (ins >> 22 & 1 * 12)
		case ins&0xffc0001f == 0x7100001f: // CMPW immediate
			op.kind, op.addr = arrayCmpWord, uint64(ins>>10&4095)
		case ins&0x7f800000 == 0x52800000: // MOVZ
			op.kind = arrayConst
			op.addr = uint64(ins>>5&0xffff) << (ins >> 21 & 3 * 16)
		case ins&0xff800000 == 0xf2800000: // MOVK
			op.kind = arrayClear
			op.base = 0
			if n := len(ops); n > 0 && ops[n-1].kind == arrayConst && ops[n-1].dst == rd {
				shift := ins >> 21 & 3 * 16
				op.kind = arrayConst
				op.addr = ops[n-1].addr&^(0xffff<<shift) | uint64(ins>>5&0xffff)<<shift
			}
		case ins&0xff8003e0 == 0xb20003e0: // MOV with a logical immediate
			if value, ok := armLogicalImmediate(ins); ok {
				op.kind = arrayConst
				op.addr = value
			}
		case ins&0xffe0fc1f == 0xeb00001f: // CMP register
			op.kind = arrayCmp
			op.index = rm
		case ins&0xffe0fc1f == 0xeb80041f && len(ops) > 0: // CMP with ASR #1
			// A binary search often materializes the same shifted index in
			// the preceding ASR instruction, then uses it to scale the load.
			prev := ops[len(ops)-1]
			if prev.kind == arrayClear && prev.base == rm && prev.addr == 1 {
				op.kind = arrayCmp
				op.index = prev.dst
			}
		case ins&0x9f000000 == 0x90000000 && len(code) >= 8: // ADRP + ADD
			add := arrayLE.Uint32(code[4:])
			if add&0xffc00000 == 0x91000000 && rd != 32 && uint8(add>>5&31+1) == rd && uint8(add&31+1) == rd {
				offset := signExtend(((ins>>5)&0x7ffff)<<2|((ins>>29)&3), 21) << 12
				op.addr = (pc &^ 4095) + uint64(offset) + uint64(add>>10&4095)
				op.kind = arrayAddress
				code = code[4:]
				pc += 4
			}
		case ins&0xffc00000 == 0xa9400000: // LDP X
			op.width = 16
			op.pair = rt2
			op.addr = uint64(signExtend((ins>>15)&127, 7) * 8)
			op.kind = arrayLoad
			if len(ops) > 0 {
				prev := ops[len(ops)-1]
				if prev.kind == arrayAddress && prev.dst == rn {
					op.kind = arrayGlobal
					op.addr += prev.addr
				}
			}
		case ins&0xffc00000 == 0xad400000 || ins&0xffc00000 == 0x3dc00000: // LDP or LDR Q
			op.kind = arrayLoad
			op.dst = 0
			op.width = 16
			op.addr = uint64(ins>>10&4095) * 16
			if ins&0xffc00000 == 0xad400000 {
				op.width = 32
				op.addr = uint64(signExtend((ins>>15)&127, 7) * 16)
			}
		case ins&0x3fe0ec00 == 0x38606800 || ins&0xffe0ec00 == 0xb8a06800: // LDR, LDRSW indexed
			op.kind = arrayLoad
			op.index = rm
			op.width = 1 << (ins >> 30)
			op.scale = 1
			if ins&(1<<12) != 0 {
				op.scale = op.width
			}
		case ins&0xffc00000 == 0xf9400000: // LDR X, unsigned offset
			op.kind = arrayLoad
			op.width = 8
			op.addr = uint64(ins>>10&4095) * 8
			if rn == 32 {
				op.kind = arrayRestore
			}
		case ins&0xffc00000 == 0xf9000000 && rn == 32: // STR X, [SP]
			op.kind = arraySpill
			op.addr = uint64(ins>>10&4095) * 8
		case ins&0x3fc00000 == 0x39000000 || ins&0x3fe00c00 == 0x38000000 || ins&0xffc00000 == 0xa9000000: // stores
			op.kind = arrayPass
		case ins&0xffe0ffe0 == 0xaa0003e0: // MOV X, X
			op.kind = arrayMove
			op.base = rm
			if rm == 32 {
				op.kind = arrayZero
			}
		case ins&0xfffffc00 == 0x91000400:
			op.kind = arrayInc // ADD #1
		case ins&0xffc00000 == 0x8b000000: // ADD with shifted register
			shift := ins >> 10 & 63
			if shift <= 6 {
				op.kind = arrayAdd
				op.index = rm
				op.scale = 1 << shift
			}
		case ins&0xffc00000 == 0xd3400000: // LSL
			shift := 64 - (ins >> 16 & 63)
			if shift <= 6 && ins>>10&63 == 63-shift {
				op.kind = arrayShift
				op.scale = 1 << shift
			}
		case ins&0xfffffc00 == 0x9341fc00: // ASR #1
			op.kind = arrayClear
			op.addr = 1
		case ins&0xfffffc00 == 0x93407c00 || ins&0xffe0fc00 == 0x8b40fc00 || ins&0xffc003e0 == 0x910003e0:
			op.kind = arrayClear // SXTW, ADD with LSR #63, stack address
		case ins == 0xd503201f:
			op.kind = arrayPass // NOP
		default:
			op.kind = arrayStop
		}
		// Register 31 is the zero register or stack pointer.
		op.dst &= 31
		op.base &= 31
		op.index &= 31
		op.pair &= 31
		ops = append(ops, op)
		code = code[4:]
		pc += 4
	}
	return ops
}
