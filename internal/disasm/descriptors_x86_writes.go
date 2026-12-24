package disasm

import "golang.org/x/arch/x86/x86asm"

// descriptorWritesX86 lists the general registers an instruction may change.
// Instructions outside these lists are taken to change all of them.
func descriptorWritesX86(inst *x86asm.Inst) uint32 {
	const ax, cx, dx, bp, si, di = 1 << 0, 1 << 1, 1 << 2, 1 << 5, 1 << 6, 1 << 7
	dst := descriptorMaskX86(inst.Args[0])
	switch inst.Op {
	case x86asm.CMP, x86asm.TEST, x86asm.BT, x86asm.NOP, x86asm.PUSH,
		x86asm.LFENCE, x86asm.MFENCE, x86asm.SFENCE, x86asm.PAUSE, x86asm.CLD,
		x86asm.PREFETCHNTA, x86asm.PREFETCHT0, x86asm.PREFETCHT1, x86asm.PREFETCHT2, x86asm.PREFETCHW:
		return 0
	case x86asm.MOV, x86asm.MOVZX, x86asm.MOVSX, x86asm.MOVSXD, x86asm.LEA, x86asm.POP,
		x86asm.ADC, x86asm.ADD, x86asm.AND, x86asm.OR, x86asm.SBB, x86asm.SUB, x86asm.XOR,
		x86asm.INC, x86asm.DEC, x86asm.NEG, x86asm.NOT, x86asm.BSWAP,
		x86asm.RCL, x86asm.RCR, x86asm.ROL, x86asm.ROR, x86asm.SAR, x86asm.SHL, x86asm.SHR, x86asm.SHLD, x86asm.SHRD,
		x86asm.BSF, x86asm.BSR, x86asm.BTC, x86asm.BTR, x86asm.BTS, x86asm.LZCNT, x86asm.POPCNT, x86asm.TZCNT,
		x86asm.CMOVA, x86asm.CMOVAE, x86asm.CMOVB, x86asm.CMOVBE, x86asm.CMOVE, x86asm.CMOVG, x86asm.CMOVGE, x86asm.CMOVL, x86asm.CMOVLE,
		x86asm.CMOVNE, x86asm.CMOVNO, x86asm.CMOVNP, x86asm.CMOVNS, x86asm.CMOVO, x86asm.CMOVP, x86asm.CMOVS,
		x86asm.SETA, x86asm.SETAE, x86asm.SETB, x86asm.SETBE, x86asm.SETE, x86asm.SETG, x86asm.SETGE, x86asm.SETL, x86asm.SETLE,
		x86asm.SETNE, x86asm.SETNO, x86asm.SETNP, x86asm.SETNS, x86asm.SETO, x86asm.SETP, x86asm.SETS,
		x86asm.CVTSD2SI, x86asm.CVTSS2SI, x86asm.CVTTSD2SI, x86asm.CVTTSS2SI,
		x86asm.MOVD, x86asm.MOVQ, x86asm.MOVMSKPD, x86asm.MOVMSKPS, x86asm.PMOVMSKB:
		return dst
	case x86asm.XCHG, x86asm.XADD:
		return dst | descriptorMaskX86(inst.Args[1])
	case x86asm.CMPXCHG:
		return dst | ax
	case x86asm.IMUL:
		if inst.Args[1] != nil {
			return dst
		}
		return ax | dx
	case x86asm.MUL, x86asm.DIV, x86asm.IDIV:
		return ax | dx
	case x86asm.CDQE, x86asm.CWDE, x86asm.CBW:
		return ax
	case x86asm.CQO, x86asm.CDQ, x86asm.CWD:
		return dx
	case x86asm.LEAVE:
		return bp | 1<<4
	case x86asm.MOVSB, x86asm.MOVSW, x86asm.MOVSD, x86asm.MOVSQ:
		return cx | si | di
	case x86asm.STOSB, x86asm.STOSW, x86asm.STOSD, x86asm.STOSQ:
		return cx | di
	case x86asm.PCMPESTRI, x86asm.PCMPISTRI:
		return cx
	default:
	}
	if _, store := inst.Args[0].(x86asm.Mem); isXMM(inst.Args[0]) || store && isXMM(inst.Args[1]) {
		return 0
	}
	return descriptorAll
}
