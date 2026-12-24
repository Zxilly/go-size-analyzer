package disasm

import (
	"bytes"

	"golang.org/x/arch/x86/x86asm"
)

// substringCandidateX86 looks for a sign mask and for CMPQ reg, $imm; JA to a
// panic block. The decoder checks the instruction boundaries later.
func substringCandidateX86(code []byte, pc uint64, calls map[uint64]string) bool {
	masked := false
	for i := 2; i < len(code) && !masked; i++ { // SAR $63
		n := bytes.IndexByte(code[i:], 0x3f)
		if n < 0 {
			return false
		}
		i += n
		masked = code[i-2] == 0xc1 && code[i-1]&0xf8 == 0xf8
	}
	if !masked {
		return false
	}
	for i := 4; i+2 <= len(code); i++ {
		var target uint64
		switch {
		case code[i] == 0x77:
			target = pc + uint64(i+2) + uint64(int64(int8(code[i+1])))
		case code[i] == 0x0f && code[i+1] == 0x87 && i+6 <= len(code):
			target = pc + uint64(i+6) + uint64(int64(int32(arrayLE.Uint32(code[i+2:]))))
		default:
			continue
		}
		short := code[i-4]&0xfe == 0x48 && code[i-3] == 0x83 && code[i-2]&0xf8 == 0xf8
		long := i >= 7 && code[i-7]&0xfe == 0x48 && code[i-6] == 0x81 && code[i-5]&0xf8 == 0xf8
		accumulator := i >= 6 && code[i-6] == 0x48 && code[i-5] == 0x3d
		if (short || long || accumulator) && target > pc+uint64(i) &&
			substringStub(code, pc, target, "amd64", calls) != substringCheckNone {
			return true
		}
	}
	return false
}

func substringStubX86(code []byte, pc uint64) (callee uint64, size int) {
	var inst x86asm.Inst
	if !decodeX86(&inst, code[:min(len(code), 15)]) {
		return 0, 0
	}
	switch inst.Op {
	case x86asm.CALL:
		if rel, ok := inst.Args[0].(x86asm.Rel); ok {
			return pc + uint64(inst.Len) + uint64(int64(rel)), inst.Len
		}
		return 0, 0
	case x86asm.NOP:
		return 0, inst.Len
	case x86asm.MOV, x86asm.XCHG, x86asm.XOR, x86asm.LEA:
		if boundsRegX86(inst.Args[0]) != 0 {
			return 0, inst.Len
		}
	default:
	}
	return 0, 0
}

func substringDecodeX86(code []byte, pc uint64) []substringOp {
	ops := make([]substringOp, 0, len(code)/4)
	for len(code) > 0 {
		var inst x86asm.Inst
		if !decodeX86(&inst, code) {
			return nil // later instruction boundaries would be a guess
		}
		op := substringLowerX86(&inst, pc+uint64(inst.Len))
		op.pc = pc
		ops = append(ops, op)
		code, pc = code[inst.Len:], pc+uint64(inst.Len)
	}
	return ops
}

func substringLowerX86(inst *x86asm.Inst, next uint64) substringOp {
	for _, p := range inst.Prefix {
		if p&0xfff == x86asm.PrefixLOCK {
			return substringOp{kind: substringReset}
		}
	}
	if rel, ok := inst.Args[0].(x86asm.Rel); ok {
		op := substringOp{kind: substringBranch, imm: next + uint64(int64(rel))}
		switch inst.Op {
		case x86asm.CALL:
			op = substringOp{kind: substringReset, stack: compressedCall}
		case x86asm.JMP:
			op.kind = substringJump
		case x86asm.JA:
			op.cond = substringAbove
		case x86asm.JB:
			op.cond = substringBelow
		default:
		}
		return op
	}
	in := boundsLowerX86(inst, next)
	if in.kind == boundsReject || in.kind == boundsEnd {
		return substringOp{kind: substringReset}
	}
	op := substringOp{dst: in.dst, pair: in.pair, base: in.base, index: in.index, flags: true}
	if r, ok := inst.Args[0].(x86asm.Reg); ok {
		// Writing a 32-bit register clears the upper half.
		op.narrow = r >= x86asm.EAX && r <= x86asm.R15L || inst.Op == x86asm.MOVZX && r >= x86asm.RAX && r <= x86asm.R15
	}
	dst, src := boundsRegX86(inst.Args[0]), boundsRegX86(inst.Args[1])
	value, isImm := inst.Args[1].(x86asm.Imm)
	wide := inst.DataSize == 64
	set := func(kind, src, other uint8, imm uint64) {
		op.kind, op.dst, op.src, op.other, op.scale, op.imm = kind, dst, src, other, 1, imm
	}
	switch inst.Op {
	case x86asm.NOP:
		return substringOp{}
	case x86asm.MOVZX:
		op.flags = false
	case x86asm.LEA:
		op.flags = false
		m, ok := inst.Args[1].(x86asm.Mem)
		if !ok {
			return substringOp{kind: substringReset}
		}
		if in.kind == boundsAddress {
			set(substringAddress, 0, 0, in.imm)
		} else if (in.kind == boundsOffset || in.kind == boundsAdd) && m.Segment == 0 {
			set(substringAdd, in.src, in.other, uint64(int64(int32(m.Disp))))
			op.scale = m.Scale
		}
	case x86asm.MOV:
		op.flags = false
		switch {
		case dst == 0:
		case isImm && wide:
			set(substringConst, 0, 0, uint64(value))
		case isImm && inst.DataSize == 32:
			set(substringConst, 0, 0, uint64(uint32(value)))
		case src != 0 && wide:
			set(substringAdd, src, 0, 0)
		case src != 0 && inst.DataSize == 32:
			set(substringMove32, src, 0, 0)
		default:
		}
	case x86asm.XOR:
		if dst != 0 && dst == src && inst.DataSize >= 32 {
			set(substringConst, 0, 0, 0)
		}
	case x86asm.CMP:
		if wide && dst != 0 && src != 0 {
			set(substringCmp, dst, src, 0)
		} else if wide && dst != 0 && isImm {
			set(substringCmpN, dst, 0, uint64(value))
		}
	case x86asm.AND:
		if wide && dst != 0 && src != 0 {
			set(substringAnd, dst, src, 0)
		} else if inst.DataSize >= 32 && dst != 0 && isImm && value >= 0 {
			set(substringAndN, dst, 0, uint64(value))
		}
	case x86asm.ADD, x86asm.SUB:
		kind := substringAdd
		if inst.Op == x86asm.SUB {
			kind = substringSub
		}
		if wide && dst != 0 && src != 0 {
			set(kind, dst, src, 0)
		} else if wide && dst != 0 && isImm {
			set(kind, dst, 0, uint64(value))
		}
	case x86asm.INC:
		if wide && dst != 0 {
			set(substringAdd, dst, 0, 1)
		}
	case x86asm.DEC:
		if wide && dst != 0 {
			set(substringSub, dst, 0, 1)
		}
	case x86asm.NEG:
		if wide && dst != 0 {
			set(substringSub, 0, dst, 0)
		}
	case x86asm.SHL:
		if wide && dst != 0 && isImm && value > 0 && value <= 6 {
			set(substringAdd, 0, dst, 0)
			op.scale = 1 << value
		}
	case x86asm.SAR:
		if wide && dst != 0 && isImm && value == 63 {
			set(substringSign, dst, 0, 0)
		}
	default:
	}
	compressedStackX86(inst, &op)
	return op
}
