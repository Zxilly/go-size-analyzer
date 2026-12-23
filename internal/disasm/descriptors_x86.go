package disasm

import (
	"bytes"

	"golang.org/x/arch/x86/x86asm"
)

func descriptorCandidateX86(code []byte, pc uint64, calls map[uint64]string) bool {
	for i := 0; i+5 <= len(code); {
		n := bytes.IndexByte(code[i:len(code)-4], 0xe8)
		if n < 0 {
			return false
		}
		i += n + 1
		if isDescriptorHelper(calls[pc+uint64(i+4)+uint64(int32(arrayLE.Uint32(code[i:])))]) {
			return true
		}
	}
	return false
}

func descriptorDecodeX86(f *descriptorFlow, code []byte, pc uint64) bool {
	for start := pc; len(code) > 0; {
		inst, err := x86asm.Decode(code, 64)
		if err != nil || inst.Len == 0 || inst.Op == 0 {
			return false
		}
		next := pc + uint64(inst.Len)
		op := descriptorOp{offset: uint32(pc - start), writes: descriptorWritesX86(&inst)}
		rel, direct := inst.Args[0].(x86asm.Rel)
		if direct {
			op.value = next + uint64(rel)
		}
		switch inst.Op {
		case x86asm.JA, x86asm.JAE, x86asm.JB, x86asm.JBE, x86asm.JCXZ, x86asm.JE, x86asm.JECXZ, x86asm.JG, x86asm.JGE, x86asm.JL,
			x86asm.JLE, x86asm.JNE, x86asm.JNO, x86asm.JNP, x86asm.JNS, x86asm.JO, x86asm.JP, x86asm.JRCXZ, x86asm.JS:
			op.kind, op.writes = descriptorBranch, 0
		case x86asm.JMP:
			op.kind, op.writes = descriptorJump, 0
			if !direct {
				op.kind = descriptorStop
				f.indirect = true
			}
		case x86asm.CALL:
			if direct {
				op.kind = descriptorCall
			}
		case x86asm.RET, x86asm.UD1, x86asm.UD2:
			op.kind = descriptorStop
		case x86asm.NOP:
			op.kind = descriptorNop
		default:
			if direct {
				return false // LOOP and XBEGIN also branch
			}
			descriptorValueX86(&op, &inst, pc)
		}
		f.ops = append(f.ops, op)
		code = code[inst.Len:]
		pc = next
	}
	return true
}

// descriptorValueX86 recognizes 64-bit writes whose value can be followed.
func descriptorValueX86(op *descriptorOp, inst *x86asm.Inst, pc uint64) {
	dst, ok := inst.Args[0].(x86asm.Reg)
	if !ok || dst < x86asm.RAX || dst > x86asm.R15 {
		return
	}
	base := x86asm.Reg(0)
	switch src := inst.Args[1].(type) {
	case x86asm.Reg:
		if inst.Op == x86asm.MOV {
			base = src
		}
	case x86asm.Imm:
		if inst.Op == x86asm.ADD {
			base, op.value = dst, uint64(src)
		}
	case x86asm.Mem:
		if inst.Op != x86asm.LEA || inst.AddrSize != 64 || src.Index != 0 || src.Segment != 0 {
			return
		}
		if addr, ok := ripAddress(src, pc, inst.Len); ok {
			op.kind, op.dst, op.value = descriptorAddress, uint8(dst-x86asm.RAX), addr
			return
		}
		base, op.value = src.Base, uint64(src.Disp)
	default:
	}
	// Stack addresses are never static.
	if base >= x86asm.RAX && base <= x86asm.R15 && base != x86asm.RSP {
		op.kind, op.dst, op.src = descriptorCopy, uint8(dst-x86asm.RAX), uint8(base-x86asm.RAX)
	}
}

// descriptorMaskX86 includes partial registers: writing AH changes RAX.
func descriptorMaskX86(arg x86asm.Arg) uint32 {
	r, ok := arg.(x86asm.Reg)
	if !ok {
		return 0
	}
	switch {
	case r >= x86asm.AL && r <= x86asm.BL:
		return 1 << (r - x86asm.AL)
	case r >= x86asm.AH && r <= x86asm.BH:
		return 1 << (r - x86asm.AH)
	case r >= x86asm.SPB && r <= x86asm.R15B:
		return 1 << (r - x86asm.SPB + 4)
	case r >= x86asm.AX && r <= x86asm.R15W:
		return 1 << (r - x86asm.AX)
	case r >= x86asm.EAX && r <= x86asm.R15L:
		return 1 << (r - x86asm.EAX)
	case r >= x86asm.RAX && r <= x86asm.R15:
		return 1 << (r - x86asm.RAX)
	default:
		return 0
	}
}

func isXMM(arg x86asm.Arg) bool {
	r, ok := arg.(x86asm.Reg)
	return ok && r >= x86asm.X0 && r <= x86asm.X15
}
