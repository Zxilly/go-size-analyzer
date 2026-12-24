package disasm

import "encoding/binary"

// REGTMP in the Go assembler. The compiler always dispatches through it.
const armJumpRegister = 27

// isArm64Dispatch matches MOVD (base)(index<<3), R27 followed by JMP (R27).
func isArm64Dispatch(load, branch uint32) bool {
	return branch == 0xd61f0000|armJumpRegister<<5 && load&0xffe0fc1f == 0xf8607800|armJumpRegister
}

func hasArm64Dispatch(code []byte) bool {
	for i := 4; i+4 <= len(code); i += 4 {
		if isArm64Dispatch(binary.LittleEndian.Uint32(code[i-4:]), binary.LittleEndian.Uint32(code[i:])) {
			return true
		}
	}
	return false
}

func effectCondA64(cond uint32) effectCond {
	switch cond {
	case 0:
		return condEQ
	case 1:
		return condNE
	case 2: // HS
		return condUGE
	case 3: // LO
		return condULT
	case 8: // HI
		return condUGT
	case 9: // LS
		return condULE
	case 10: // GE
		return condSGE
	case 11: // LT
		return condSLT
	case 12: // GT
		return condSGT
	case 13: // LE
		return condSLE
	default:
		return condAlways
	}
}

// effDataA64 returns the register at shift, mapping register 31 (ZR) to effZero.
func effDataA64(ins uint32, shift uint) uint8 {
	if r := uint8(ins >> shift & 31); r != 31 {
		return r
	}
	return effZero
}

func decodeEffectsA64(cfg *FuncCFG, code []byte, pc uint64) {
	if len(code)%4 != 0 || pc%4 != 0 {
		cfg.BadDecode = true
	}
	var previous uint32
	for offset := 0; offset+4 <= len(code); offset += 4 {
		bits := binary.LittleEndian.Uint32(code[offset:])
		cfg.begin(offset)
		first := len(cfg.Ops)
		if offset > 0 && isArm64Dispatch(previous, bits) {
			cfg.HasIndirect = true
			cfg.emit(InstEffect{
				Kind: effDispatch, Base: uint8(previous >> 5 & 31), Index: uint8(previous >> 16 & 31),
				Flags: effFlagIndirect,
			})
		} else {
			appendEffectA64(cfg, bits, pc+uint64(offset))
		}
		cfg.stampOffset(first, uint32(offset))
		previous = bits
	}
}

func appendEffectA64(cfg *FuncCFG, ins uint32, pc uint64) {
	branch := pc + uint64(signExtend(ins>>5&0x7ffff, 19)*4)
	switch {
	case ins&0x7c000000 == 0x14000000: // B, BL
		target := pc + uint64(signExtend(ins&0x3ffffff, 26)*4)
		if ins>>31 == 1 {
			cfg.emit(InstEffect{Kind: effCall, Imm: target, Flags: effFlagSetsFlags})
		} else {
			cfg.emit(InstEffect{Kind: effGoto, Imm: target})
		}
		return
	case ins&0xfffffc1f == 0xd63f0000: // BLR
		cfg.emit(InstEffect{Kind: effCall, Flags: effFlagSetsFlags})
		return
	case ins&0xfffffc1f == 0xd65f0000 || ins&0xffff0000 == 0 || ins&0xffe0001f == 0xd4200000: // RET, UDF, BRK
		cfg.emit(InstEffect{Kind: effStop})
		return
	case ins&0xfe000000 == 0xd6000000: // BR and other indirect/exception returns
		cfg.HasIndirect = true
		cfg.emit(InstEffect{Kind: effStop, Flags: effFlagIndirect})
		return
	case ins&0xff000010 == 0x54000000: // B.cond
		cfg.emit(InstEffect{Kind: effBranch, Imm: branch, Cond: effectCondA64(ins & 15)})
		return
	case ins&0x7e000000 == 0x34000000: // CBZ, CBNZ
		cond := condAlways
		if ins>>31 != 0 {
			cond = condCBZ
			if ins>>24&1 != 0 {
				cond = condCBNZ
			}
		}
		cfg.emit(InstEffect{Kind: effBranch, Imm: branch, Cond: cond, Base: effDataA64(ins, 0)})
		return
	case ins&0x7e000000 == 0x36000000: // TBZ, TBNZ
		cfg.emit(InstEffect{Kind: effBranch, Imm: pc + uint64(signExtend(ins>>5&0x3fff, 14)*4), Cond: condAlways})
		return
	case ins&0xffc00000 == 0xf9800000, ins&0xffe00c00 == 0xf8800000, ins&0xffe00c00 == 0xf8a00800:
		// PRFM and PRFUM do not write general registers or memory.
		cfg.emit(InstEffect{})
		return
	case ins&0x0a000000 == 0x08000000:
		appendMemoryEffectA64(cfg, ins)
		return
	}

	if appendValueEffectA64(cfg, ins, pc) {
		return
	}

	rd := uint8(ins & 31)
	writes := descriptorWritesA64(ins)
	// Immediate logical and extended add/sub forms can write SP.
	if writes == descriptorAll || rd == 31 && ins>>29&1 == 0 && (ins&0x1f800000 == 0x12000000 || ins&0x1fe00000 == 0x0b200000) {
		cfg.emit(InstEffect{Kind: effBarrier})
		return
	}
	if ins&0x0e000000 == 0x0e000000 { // floating point and SIMD
		cfg.emit(InstEffect{Kind: effVectorOp, Regs: [4]uint8{rd}, N: 1})
	}
	flags := effectFlags(0)
	if armSetsFlags(ins) {
		flags = effFlagSetsFlags
	}
	cfg.emit(InstEffect{Writes: writes &^ (1 << 31), Flags: flags})
}

func appendValueEffectA64(cfg *FuncCFG, ins uint32, pc uint64) bool {
	rd, rn, rm := uint8(ins&31), uint8(ins>>5&31), uint8(ins>>16&31)
	width := uint8(32)
	if ins>>31 != 0 {
		width = 64
	}
	page := signExtend((ins>>5&0x7ffff)<<2|ins>>29&3, 21)
	imm := uint64(ins>>10&0xfff) << ((ins >> 22 & 1) * 12)

	switch {
	case ins&0xfffff01f == 0xd503201f: // NOP and hints
		cfg.emit(InstEffect{})
	case ins&0x9f000000 == 0x90000000: // ADRP
		cfg.emit(InstEffect{Kind: effAddress, Regs: [4]uint8{effDataA64(ins, 0)}, Imm: pc&^0xfff + uint64(page<<12), Width: 64})
	case ins&0x9f000000 == 0x10000000: // ADR
		cfg.emit(InstEffect{Kind: effAddress, Regs: [4]uint8{effDataA64(ins, 0)}, Imm: pc + uint64(page), Width: 64})
	case ins&0xff800000 == 0x91000000: // ADD Xd, Xn, #imm
		cfg.emit(InstEffect{Kind: effMove, Regs: [4]uint8{rd}, Base: rn, Imm: imm, Width: 64})
	case ins&0xff800000 == 0xd1000000: // SUB Xd, Xn, #imm
		cfg.emit(InstEffect{Kind: effMove, Regs: [4]uint8{rd}, Base: rn, Imm: -imm, Width: 64})
	case rd == 31 && ins&0x3f800000 == 0x11000000: // 32-bit ADD/SUB writing SP
		cfg.emit(InstEffect{Kind: effBarrier})
	case ins&0x7f80001f == 0x7100001f: // CMP Rn, #imm
		cfg.emit(InstEffect{Kind: effCompare, Base: rn, Index: effNone, Imm: imm, Width: width, Flags: effFlagSetsFlags})
	case ins&0xffe0fc1f == 0xeb00001f: // CMP Xn, Xm
		cfg.emit(InstEffect{Kind: effCompare, Base: effDataA64(ins, 5), Index: effDataA64(ins, 16), Width: 64, Flags: effFlagSetsFlags})
	case ins&0x7fe0ffe0 == 0x2a0003e0: // MOV Rd, Rm
		dst := effDataA64(ins, 0)
		if rm == 31 {
			cfg.emit(InstEffect{Kind: effConst, Regs: [4]uint8{dst}, Imm: 0, Width: width})
		} else {
			cfg.emit(InstEffect{Kind: effCopy, Regs: [4]uint8{dst}, Base: rm, Width: width})
		}
	case ins&0x7f800000 == 0x52800000: // MOVZ
		cfg.emit(InstEffect{Kind: effConst, Regs: [4]uint8{effDataA64(ins, 0)}, Imm: uint64(ins>>5&0xffff) << ((ins >> 21 & 3) * 16), Width: width})
	case ins&0xff8003e0 == 0xb20003e0 && rd != 31: // MOV Xd, #bitmask
		v, ok := armLogicalImmediate(ins)
		if !ok {
			return false
		}
		cfg.emit(InstEffect{Kind: effConst, Regs: [4]uint8{rd}, Imm: v, Width: 64})
	case ins&0x7f800000 == 0x53000000: // UBFM: LSR, UBFX, UXTB, UXTH, LSL
		dst := effDataA64(ins, 0)
		lsb, last := uint8(ins>>16&63), uint8(ins>>10&63)
		switch {
		case last < lsb:
			var w uint32
			if rd != 31 {
				w = 1 << rd
			}
			cfg.emit(InstEffect{Writes: w, Regs: [4]uint8{dst}, Width: width})
		case lsb == 0 && last >= 7:
			cfg.emit(InstEffect{Kind: effCopy, Regs: [4]uint8{dst}, Base: effDataA64(ins, 5), Width: last + 1})
		default:
			cfg.emit(InstEffect{Kind: effBound, Regs: [4]uint8{dst}, Imm: 1<<(last-lsb+1) - 1, Width: width})
		}
	case ins&0x7f800000 == 0x12000000: // AND Rd, Rn, #mask
		if rd == 31 {
			cfg.emit(InstEffect{Kind: effBarrier})
			return true
		}
		if mask, ok := armLogicalImmediate(ins); ok {
			cfg.emit(InstEffect{Kind: effBound, Regs: [4]uint8{rd}, Imm: mask, Width: width})
		} else {
			cfg.emit(InstEffect{Writes: 1 << rd, Regs: [4]uint8{rd}, Width: width})
		}
	case ins&0xbfe00000 == 0x8b000000: // ADD, SUB of registers
		cfg.emit(InstEffect{Kind: effMix, Regs: [4]uint8{effDataA64(ins, 0)}, Base: effDataA64(ins, 5), Index: effDataA64(ins, 16), Width: 64})
	case ins&0xbfe00000 == 0x8b200000 && rd != 31: // extended ADD, SUB
		cfg.emit(InstEffect{Kind: effMix, Regs: [4]uint8{rd}, Base: rn, Index: effDataA64(ins, 16), Width: 64})
	default:
		return false
	}
	return true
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

func appendMemoryEffectA64(cfg *FuncCFG, ins uint32) {
	rn := uint8(ins >> 5 & 31)
	vector := ins>>26&1 == 1
	switch {
	case ins&0xfffffc00 == 0xc89ffc00: // STLR Xt, [Xn]
		cfg.emit(InstEffect{Kind: effStore, Base: rn, N: 1, Regs: [4]uint8{effDataA64(ins, 0)}, Width: 64})
		return
	case ins&0xffe00c00 == 0xf8200800, ins&0xffe00c00 == 0x3ca00800: // STR Xt or Qt, [Xn, Xm]
		op := InstEffect{Kind: effStore, Base: effNone, N: 1, Regs: [4]uint8{effDataA64(ins, 0)}, Width: 64}
		if vector {
			v := effVector + 2*uint8(ins&31)
			op.N, op.Regs, op.Flags = 2, [4]uint8{v, v + 1}, effFlagVector
		}
		cfg.emit(op)
		cfg.emit(InstEffect{Kind: effWild, Base: effDataA64(ins, 16)})
		cfg.emit(InstEffect{Kind: effWild, Base: rn})
		return
	case ins&0x3fe00c00 == 0x38600800: // zero-extending LDRB/LDRH/LDRW/LDRX (register)
		cfg.emit(InstEffect{Kind: effLoad, Base: effNone, N: 1, Regs: [4]uint8{effDataA64(ins, 0)}, Width: 8 << (ins >> 30)})
		return
	case ins&0x3fe00c00 == 0x38200800: // other STR (register)
		cfg.emit(InstEffect{Kind: effWild, Base: effDataA64(ins, 16)})
		cfg.emit(InstEffect{Kind: effWild, Base: rn})
		return
	}

	a, ok := decodeFieldAccess(ins)
	if !ok {
		writes := descriptorWritesA64(ins)
		if writes == descriptorAll || rn == 31 && ins&31 != 31 && writes&(1<<31) != 0 {
			cfg.emit(InstEffect{Kind: effBarrier})
			return
		}
		// Signed register-offset loads (LDRSB/LDRSH/LDRSW) do not write memory.
		if ins&0x3b200c00 != 0x38200800 || ins>>22&3 == 0 {
			cfg.emit(InstEffect{Kind: effWild, Base: rn})
		}
		if vector {
			cfg.emit(InstEffect{Kind: effVectorOp}) // N == 0: clobbers all vector regs
		}
		cfg.emit(InstEffect{Writes: writes &^ (1 << 31)})
		return
	}

	update := InstEffect{Kind: effMove, Regs: [4]uint8{rn}, Base: rn, Imm: a.offset, Width: 64}
	if a.before {
		cfg.emit(update)
	}
	off := a.offset
	if a.before || a.after {
		off = 0
	}
	count := uint8(1)
	if a.pair {
		count = 2
	}
	raw := [2]uint8{uint8(ins & 31), uint8(ins >> 10 & 31)}
	signLoad := !a.pair && ins>>23&1 != 0 || a.pair && ins>>30 == 1
	flags := effectFlags(0)
	if a.before {
		flags |= effFlagPush
	}

	switch {
	case a.width == 16: // Q-register load or store (two 64-bit words per register)
		kind := effStore
		if a.load {
			kind = effLoad
		}
		cfg.emit(InstEffect{
			Kind: kind, Base: rn, Imm: off, N: 2 * count, Width: 64,
			Regs:  [4]uint8{effVector + 2*raw[0], effVector + 2*raw[0] + 1, effVector + 2*raw[1], effVector + 2*raw[1] + 1},
			Flags: flags | effFlagVector,
		})
	case !vector:
		kind := effStore
		if a.load {
			kind = effLoad
			if signLoad {
				flags |= effFlagSignExt
			}
		}
		cfg.emit(InstEffect{
			Kind: kind, Base: rn, Imm: off, N: count, Width: uint8(a.width * 8),
			Regs:  [4]uint8{effDataA64(ins, 0), effDataA64(ins, 10)},
			Flags: flags,
		})
	case !a.load: // vector store narrower than 16 bytes
		cfg.emit(InstEffect{Kind: effClear, Base: rn, Imm: off, Width: uint8(a.width) * count, Flags: flags})
	default: // vector load narrower than 16 bytes
		cfg.emit(InstEffect{Kind: effVectorOp, Regs: [4]uint8{raw[0], raw[1]}, N: count})
	}

	if a.after {
		cfg.emit(update)
	}
}

func armSetsFlags(bits uint32) bool {
	switch {
	case bits&0x3f000000 == 0x31000000, bits&0x3f000000 == 0x2b000000: // ADDS, SUBS
		return true
	case bits&0x7f800000 == 0x72000000, bits&0x7f800000 == 0x6a000000: // flag-setting logical instructions
		return true
	case bits&0x3fe00000 == 0x3a000000, bits&0x3fe00000 == 0x3a400000: // ADCS, SBCS, CCMN, CCMP
		return true
	case bits&0xff000000 == 0x1e000000: // FCMP, FCCMP
		return true
	case bits&0xfff00000 == 0xd5100000: // MSR
		return true
	default:
		return false
	}
}
