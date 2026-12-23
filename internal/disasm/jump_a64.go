package disasm

import (
	"encoding/binary"

	"golang.org/x/arch/arm64/arm64asm"
)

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

func lowerArm64Jumps(code []byte, pc uint64) *jumpFlow {
	flow := newJumpFlow(code, pc)
	var previous uint32
	for offset := 0; offset+4 <= len(code); offset += 4 {
		bits := binary.LittleEndian.Uint32(code[offset:])
		flow.begin(offset)
		if offset > 0 && isArm64Dispatch(previous, bits) {
			flow.emit(jumpOp{kind: jumpDispatch, dst: int8(previous >> 5 & 31), src: int8(previous >> 16 & 31)})
		} else {
			lowerArm64Jump(flow, code[offset:offset+4], bits, pc+uint64(offset))
		}
		previous = bits
	}
	return flow
}

func lowerArm64Jump(flow *jumpFlow, code []byte, bits uint32, pc uint64) {
	rd, rn, rm := int8(bits&31), int8(bits>>5&31), int8(bits>>16&31)
	width := uint8(32)
	if bits>>31 != 0 {
		width = 64
	}
	relative := func(value uint32, size uint) uint64 { return pc + uint64(signExtend(value, size)*4) }
	branch := func(target uint64, taken, notTaken jumpLimit) {
		flow.emit(jumpOp{kind: jumpBranch, targetAddr: target, taken: taken, notTaken: notTaken})
	}

	switch {
	case bits == 0xd503201f: // NOP
		flow.emit(jumpOp{})
	case bits&0xfc000000 == 0x94000000, bits&0xfffffc1f == 0xd63f0000: // BL, BLR
		flow.emit(jumpOp{kind: jumpCall, setsFlags: true})
	case bits&0xfc000000 == 0x14000000: // B
		flow.emit(jumpOp{kind: jumpGoto, targetAddr: relative(bits&0x3ffffff, 26)})
	case bits&0xfe000000 == 0xd6000000, bits&0xffe0001f == 0xd4200000, bits>>16 == 0: // BR, RET, BRK, UDF
		flow.emit(jumpOp{kind: jumpStop})
	case bits&0xff000010 == 0x54000000: // B.cond
		taken, notTaken := limitNone, limitNone
		switch bits & 15 {
		case 2, 10: // HS, GE
			notTaken = limitLess
		case 3, 11: // LO, LT
			taken = limitLess
		case 8, 12: // HI, GT
			notTaken = limitEqual
		case 9, 13: // LS, LE
			taken = limitEqual
		default:
		}
		branch(relative(bits>>5&0x7ffff, 19), taken, notTaken)
	case bits&0x7e000000 == 0x34000000: // CBZ, CBNZ
		branch(relative(bits>>5&0x7ffff, 19), limitNone, limitNone)
	case bits&0x7e000000 == 0x36000000: // TBZ, TBNZ
		branch(relative(bits>>5&0x3fff, 14), limitNone, limitNone)
	case bits&0x7f80001f == 0x7100001f && rn != 31: // CMP Rn, #imm
		flow.emit(jumpOp{kind: jumpCompare, src: rn, width: width, value: uint64(bits>>10&0xfff) << (bits >> 22 & 1 * 12)})
	case bits&0x1f000000 == 0x10000000: // ADR, ADRP
		offset, base := signExtend((bits>>5&0x7ffff)<<2|bits>>29&3, 21), pc
		if bits>>31 != 0 {
			offset, base = offset<<12, pc&^0xfff
		}
		flow.emit(jumpOp{kind: jumpAddress, dst: rd, value: base + uint64(offset)})
	case bits&0xff800000 == 0x91000000 && rn != 31 && rd != 31: // ADD Xd, Xn, #imm
		flow.emit(jumpOp{kind: jumpOffset, dst: rd, src: rn, value: uint64(bits>>10&0xfff) << (bits >> 22 & 1 * 12)})
	case bits&0x7fe0ffe0 == 0x2a0003e0 && rm != 31: // MOV Rd, Rm
		flow.emit(jumpOp{kind: jumpCopy, dst: rd, src: rm, width: width})
	case bits&0x7f800000 == 0x53000000: // UBFM: LSR, UBFX, UXTB, UXTH and LSL
		lsb, last := uint8(bits>>16&63), uint8(bits>>10&63)
		switch {
		case last < lsb:
			flow.emit(jumpOp{kind: jumpWrite, dst: rd, width: width})
		case lsb == 0 && last >= 7:
			flow.emit(jumpOp{kind: jumpCopy, dst: rd, src: rn, width: last + 1})
		default:
			flow.emit(jumpOp{kind: jumpBound, dst: rd, width: width, value: 1<<(last-lsb+1) - 1})
		}
	case bits&0x7f800000 == 0x12000000: // AND Rd, Rn, #mask
		op := jumpOp{kind: jumpWrite, dst: rd, width: width}
		if inst, err := arm64asm.Decode(code); err == nil {
			if mask, ok := armConstant(inst.Args[2]); ok {
				op.kind, op.value = jumpBound, mask
			}
		}
		flow.emit(op)
	case bits&0x3b000000 == 0x39000000: // load or store, unsigned offset
		size := uint8(8) << (bits >> 30)
		slot := int64(bits>>10&0xfff) << (bits >> 30)
		switch opc := bits >> 22 & 3; {
		case bits>>26&1 != 0: // vector register
			flow.emit(jumpOp{})
		case opc == 0 && rn == 31:
			flow.emit(jumpOp{kind: jumpStore, slot: slot, src: armStored(rd), width: size})
		case opc == 0:
			flow.emit(jumpOp{})
		case opc == 1 && rn == 31:
			flow.emit(jumpOp{kind: jumpLoad, dst: rd, slot: slot, width: size})
		case opc == 1:
			flow.emit(jumpOp{kind: jumpWrite, dst: rd, width: size})
		default: // sign-extending load
			flow.emit(jumpOp{kind: jumpWrite, dst: rd})
		}
	case bits&0x3a000000 == 0x28000000: // load or store pair
		load, vector, second := bits>>22&1 != 0, bits>>26&1 != 0, int8(bits>>10&31)
		slot := signExtend(bits>>15&127, 7) * 8
		stack := rn == 31 && bits&0xff800000 == 0xa9000000 // 64-bit registers, plain offset
		for i, reg := range []int8{rd, second} {
			switch {
			case vector:
			case load && stack:
				flow.emit(jumpOp{kind: jumpLoad, dst: reg, slot: slot + int64(i)*8, width: 64})
			case load:
				flow.emit(jumpOp{kind: jumpWrite, dst: reg})
			case stack:
				flow.emit(jumpOp{kind: jumpStore, slot: slot + int64(i)*8, src: armStored(reg), width: 64})
			default:
			}
		}
		if rn != 31 && bits>>23&1 != 0 { // pre- and post-indexed forms
			flow.emit(jumpOp{kind: jumpWrite, dst: rn})
		}
	case bits&0x3fe00c00 == 0x38000000, bits&0x3fe00c00 == 0x38200800: // STUR, STR (register)
		flow.emit(jumpOp{})
	case bits&0x3b000000 == 0x38000000: // other single-register loads and stores, and atomics
		// Writeback forms change the base, and atomics return through Rt.
		if rn != 31 && bits>>21&1 == 0 && bits>>10&1 != 0 {
			flow.emit(jumpOp{kind: jumpWrite, dst: rn})
		}
		size := uint8(0)
		if bits&0x3f600c00 == 0x38600800 || bits&0x3fe00c00 == 0x38400000 {
			size = 8 << (bits >> 30) // zero-extending LDR (register) and LDUR
		}
		flow.emit(jumpOp{kind: jumpWrite, dst: rd, width: size})
	case bits&0x3f000000 == 0x08000000: // exclusive and acquire/release accesses
		flow.emit(jumpOp{kind: jumpWrite, dst: rm})
		flow.emit(jumpOp{kind: jumpWrite, dst: rd})
	default:
		// Data processing writes Rd. Treating vector destinations the same way
		// only discards evidence.
		flow.emit(jumpOp{kind: jumpWrite, dst: rd, setsFlags: armSetsFlags(bits)})
	}
}

// armStored maps a stored ZR to "not a register".
func armStored(reg int8) int8 {
	if reg == 31 {
		return -1
	}
	return reg
}

func armSetsFlags(bits uint32) bool {
	switch {
	case bits&0x3f000000 == 0x31000000, bits&0x3f000000 == 0x2b000000: // ADDS, SUBS
		return true
	case bits&0x7f800000 == 0x72000000, bits&0x7f000000 == 0x6a000000: // ANDS, BICS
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
