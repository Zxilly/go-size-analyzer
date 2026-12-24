package disasm

func (f *fieldFlow) decodeA64(code []byte, pc uint64) bool {
	if len(code)%4 != 0 || pc%4 != 0 {
		return false
	}
	for i := 0; i < len(code); i += 4 {
		first := len(f.ops)
		if !f.appendA64(arrayLE.Uint32(code[i:]), pc+uint64(i)) {
			return false
		}
		for j := first; j < len(f.ops); j++ {
			f.ops[j].offset = uint32(i)
		}
	}
	return true
}

func fieldCondA64(cond uint32) uint8 {
	switch cond {
	case 0:
		return fieldEQ
	case 1:
		return fieldNE
	case 2, 10: // HS, GE
		return fieldGE
	case 3, 11: // LO, LT
		return fieldLT
	case 8, 12: // HI, GT
		return fieldGT
	case 9, 13: // LS, LE
		return fieldLE
	default:
		return fieldAlways
	}
}

// fieldDataA64 returns the register at shift. Register 31 is zero in data and
// the stack pointer in addresses.
func fieldDataA64(ins uint32, shift uint) uint8 {
	if r := uint8(ins >> shift & 31); r != 31 {
		return r
	}
	return fieldZero
}

// appendA64 translates one instruction. It fails if the effect on the stack
// pointer or on control flow is not known.
func (f *fieldFlow) appendA64(ins uint32, pc uint64) bool {
	branch := pc + uint64(signExtend(ins>>5&0x7ffff, 19)*4)
	switch {
	case ins&0x7c000000 == 0x14000000: // B, BL
		kind := fopJump
		if ins>>31 == 1 {
			kind = fopCall
		}
		return f.add(fieldOp{kind: kind, value: pc + uint64(signExtend(ins&0x3ffffff, 26)*4)})
	case ins&0xfffffc1f == 0xd63f0000: // BLR
		return f.add(fieldOp{kind: fopCall})
	case ins&0xfffffc1f == 0xd65f0000 || ins&0xffff0000 == 0 || ins&0xffe0001f == 0xd4200000: // RET, UDF, BRK
		return f.add(fieldOp{kind: fopStop})
	case ins&0xfe000000 == 0xd6000000: // BR and others: unknown targets
		return false
	case ins&0xff000010 == 0x54000000: // B.cond
		return f.add(fieldOp{kind: fopBranch, value: branch, cond: fieldCondA64(ins & 15), keepFlags: true})
	case ins&0x7e000000 == 0x34000000: // CBZ, CBNZ
		cond := fieldEQ + uint8(ins>>24&1)
		if ins>>31 == 0 {
			cond = fieldAlways
		}
		f.add(fieldOp{kind: fopCompare, base: fieldDataA64(ins, 0), index: fieldNone, keepFlags: true})
		return f.add(fieldOp{kind: fopBranch, value: branch, cond: cond, keepFlags: true})
	case ins&0x7e000000 == 0x36000000: // TBZ, TBNZ
		return f.add(fieldOp{kind: fopBranch, value: pc + uint64(signExtend(ins>>5&0x3fff, 14)*4), keepFlags: true})
	case ins&0xffc00000 == 0xf9800000, ins&0xffe00c00 == 0xf8800000, ins&0xffe00c00 == 0xf8a00800:
		// PRFM and PRFUM encode a prefetch operation in the destination
		// field. They do not load a general register or change memory.
		return f.add(fieldOp{keepFlags: true})
	case ins&0x0a000000 == 0x08000000:
		return f.appendMemoryA64(ins)
	}
	if op, ok := fieldValueA64(ins, pc); ok {
		return f.add(op)
	}
	writes := descriptorWritesA64(ins)
	// Immediate and extended forms can write the stack pointer.
	if writes == descriptorAll || ins&31 == 31 && ins>>29&1 == 0 && (ins&0x1f800000 == 0x12000000 || ins&0x1fe00000 == 0x0b200000) {
		return false
	}
	if ins&0x0e000000 == 0x0e000000 { // floating point and SIMD
		f.add(fieldOp{kind: fopVector, regs: [4]uint8{uint8(ins & 31)}})
	}
	return f.add(fieldOp{writes: writes &^ (1 << 31)})
}

// fieldValueA64 translates instructions whose result can be followed.
func fieldValueA64(ins uint32, pc uint64) (fieldOp, bool) {
	rd, rn := uint8(ins&31), uint8(ins>>5&31)
	page := signExtend((ins>>5&0x7ffff)<<2|ins>>29&3, 21)
	imm := uint64(ins>>10&0xfff) << ((ins >> 22 & 1) * 12)
	op := fieldOp{regs: [4]uint8{fieldDataA64(ins, 0)}, index: fieldNone, keepFlags: true}
	switch {
	case ins&0xfffff01f == 0xd503201f: // NOP and other hints
	case ins&0x9f000000 == 0x90000000: // ADRP
		op.kind, op.value = fopAddress, pc&^0xfff+uint64(page<<12)
	case ins&0x9f000000 == 0x10000000: // ADR
		op.kind, op.value = fopAddress, pc+uint64(page)
	case ins&0xff800000 == 0x91000000: // ADD Xd, Xn, #imm
		op.kind, op.regs[0], op.base, op.value = fopMove, rd, rn, imm
	case ins&0xff800000 == 0xd1000000: // SUB Xd, Xn, #imm
		op.kind, op.regs[0], op.base, op.value = fopMove, rd, rn, -imm
	case ins&0xff80001f == 0xf100001f: // CMP Xn, #imm
		op.kind, op.base, op.value = fopCompare, rn, imm
	case ins&0xffe0fc1f == 0xeb00001f: // CMP Xn, Xm
		op.kind, op.base, op.index = fopCompare, fieldDataA64(ins, 5), fieldDataA64(ins, 16)
	case ins&0xffe0ffe0 == 0xaa0003e0: // MOV Xd, Xm
		op.kind, op.base = fopMove, fieldDataA64(ins, 16)
	case ins&0x7f800000 == 0x52800000: // MOVZ
		op.kind, op.value = fopConst, uint64(ins>>5&0xffff)<<((ins>>21&3)*16)
	case ins&0xff8003e0 == 0xb20003e0 && rd != 31: // MOV Xd, #bitmask
		v, ok := armLogicalImmediate(ins)
		op.kind, op.value = fopConst, v
		return op, ok
	case ins&0xbfe00000 == 0x8b000000: // ADD, SUB of registers
		op.kind, op.base, op.index = fopMix, fieldDataA64(ins, 5), fieldDataA64(ins, 16)
	case ins&0xbfe00000 == 0x8b200000 && rd != 31: // extended
		op.kind, op.base, op.index = fopMix, rn, fieldDataA64(ins, 16)
	default:
		return op, false
	}
	return op, true
}

// fieldAccess is a load or store of one register or a pair.
type fieldAccess struct {
	offset, width uint64
	load, pair    bool
	before, after bool // when the base register is updated, if at all
}

func decodeFieldAccess(ins uint32) (a fieldAccess, ok bool) {
	vector := ins>>26&1 == 1
	switch {
	case ins&0x3b000000 == 0x39000000, ins&0x3b200000 == 0x38000000:
		scale, opc := ins>>30, ins>>22&3
		a.load = opc != 0
		if vector {
			a.load = opc&1 == 1
			if opc >= 2 {
				if scale != 0 {
					return a, false
				}
				scale = 4
			}
		}
		a.width = 1 << scale
		if ins>>24&1 == 1 {
			a.offset = uint64(ins>>10&0xfff) * a.width
		} else {
			a.offset = uint64(signExtend(ins>>12&0x1ff, 9))
			a.before, a.after = ins>>10&3 == 3, ins>>10&3 == 1
		}
	case ins&0x3a000000 == 0x28000000:
		a.pair, a.load = true, ins>>22&1 == 1
		a.width = 4 << (ins >> 31)
		if vector {
			a.width = 4 << (ins >> 30)
		}
		a.offset = uint64(signExtend(ins>>15&0x7f, 7)) * a.width
		a.before, a.after = ins>>23&3 == 3, ins>>23&3 == 1
	default:
		return a, false
	}
	return a, a.width <= 16
}

func (f *fieldFlow) appendMemoryA64(ins uint32) bool {
	rn := uint8(ins >> 5 & 31)
	vector := ins>>26&1 == 1
	switch {
	case ins&0xfffffc00 == 0xc89ffc00: // STLR Xt, [Xn]
		return f.add(fieldOp{kind: fopStore, base: rn, n: 1, regs: [4]uint8{fieldDataA64(ins, 0)}, keepFlags: true})
	case ins&0xffe00c00 == 0xf8200800, ins&0xffe00c00 == 0x3ca00800: // STR Xt or Qt, [Xn, Xm]
		op := fieldOp{kind: fopStore, base: fieldNone, n: 1, regs: [4]uint8{fieldDataA64(ins, 0)}, keepFlags: true}
		if vector {
			v := fieldVector + 2*uint8(ins&31)
			op.n, op.regs = 2, [4]uint8{v, v + 1}
		}
		f.add(op)
		f.add(fieldOp{kind: fopWild, base: fieldDataA64(ins, 16), keepFlags: true})
		return f.add(fieldOp{kind: fopWild, base: rn, keepFlags: true})
	}
	a, ok := decodeFieldAccess(ins)
	if !ok {
		writes := descriptorWritesA64(ins)
		if writes == descriptorAll || rn == 31 && ins&31 != 31 && writes&(1<<31) != 0 {
			return false // may update the stack pointer
		}
		f.add(fieldOp{kind: fopWild, base: rn})
		if vector {
			for r := range uint8(32) {
				f.add(fieldOp{kind: fopVector, regs: [4]uint8{r}})
			}
		}
		return f.add(fieldOp{writes: writes &^ (1 << 31)})
	}

	update := fieldOp{kind: fopMove, regs: [4]uint8{rn}, base: rn, value: a.offset, keepFlags: true}
	op := fieldOp{base: rn, value: a.offset, keepFlags: true, push: a.before}
	if a.before {
		f.add(update)
	}
	if a.before || a.after {
		op.value = 0
	}
	count := uint8(1)
	if a.pair {
		count = 2
	}
	raw := [2]uint8{uint8(ins & 31), uint8(ins >> 10 & 31)}
	switch {
	case a.width == 16: // two words in each vector register
		op.kind, op.n = fopStore, 2*count
		op.regs = [4]uint8{fieldVector + 2*raw[0], fieldVector + 2*raw[0] + 1, fieldVector + 2*raw[1], fieldVector + 2*raw[1] + 1}
	case a.width == 8 && !vector:
		op.kind, op.n, op.regs = fopStore, count, [4]uint8{fieldDataA64(ins, 0), fieldDataA64(ins, 10)}
	case !a.load:
		op.kind, op.width = fopClear, uint8(a.width)*count
	default:
		for _, r := range raw[:count] {
			if vector {
				f.add(fieldOp{kind: fopVector, regs: [4]uint8{r}, keepFlags: true})
			} else if r != 31 {
				op.writes |= 1 << r
			}
		}
	}
	if a.load && op.kind == fopStore {
		op.kind = fopLoad
	}
	f.add(op)
	if a.after {
		f.add(update)
	}
	return true
}
