package disasm

import (
	"bytes"

	"golang.org/x/arch/x86/x86asm"
)

// hasAmd64Dispatch looks for JMP (base)(index*8): FF /4 with a SIB byte.
func hasAmd64Dispatch(code []byte) bool {
	for {
		i := bytes.IndexByte(code, 0xff)
		if i < 0 || i+2 >= len(code) {
			return false
		}
		// Mod is 0, or 1 with a zero displacement when the base is BP or R13.
		if modrm := code[i+1]; (modrm == 0x24 || modrm == 0x64) && code[i+2]>>6 == 3 {
			return true
		}
		code = code[i+1:]
	}
}

// x86Integer returns the number and width of a general-purpose register.
func x86Integer(arg x86asm.Arg) (int8, uint8) {
	r, ok := arg.(x86asm.Reg)
	if !ok {
		return -1, 0
	}
	switch {
	case r >= x86asm.RAX && r <= x86asm.R15:
		return int8(r - x86asm.RAX), 64
	case r >= x86asm.EAX && r <= x86asm.R15L:
		return int8(r - x86asm.EAX), 32
	case r >= x86asm.AX && r <= x86asm.R15W:
		return int8(r - x86asm.AX), 16
	case r >= x86asm.AL && r <= x86asm.BL:
		return int8(r - x86asm.AL), 8
	case r >= x86asm.AH && r <= x86asm.BH:
		return int8(r - x86asm.AH), 0 // not the low bits, so it has no usable width
	case r >= x86asm.SPB && r <= x86asm.R15B:
		return int8(r-x86asm.SPB) + 4, 8
	default:
		return -1, 0
	}
}

func x86StackSlot(arg x86asm.Arg) (int64, bool) {
	mem, ok := arg.(x86asm.Mem)
	return mem.Disp, ok && mem.Base == x86asm.RSP && mem.Index == 0 && mem.Segment == 0
}

func lowerAmd64Jumps(code []byte, pc uint64) *jumpFlow {
	flow := newJumpFlow(code, pc)
	for offset := 0; offset < len(code); {
		var inst x86asm.Inst
		if !decodeX86(&inst, code[offset:]) {
			flow.emit(jumpOp{kind: jumpBarrier})
			offset++
			continue
		}
		flow.begin(offset)
		flow.emit(lowerAmd64Jump(inst, pc+uint64(offset)))
		offset += inst.Len
	}
	return flow
}

func x86Branch(inst x86asm.Inst, next uint64, taken, notTaken jumpLimit) jumpOp {
	rel, ok := inst.Args[0].(x86asm.Rel)
	if !ok {
		return jumpOp{kind: jumpBarrier}
	}
	return jumpOp{kind: jumpBranch, targetAddr: next + uint64(int64(rel)), taken: taken, notTaken: notTaken}
}

func x86Jump(inst x86asm.Inst, next uint64) jumpOp {
	switch to := inst.Args[0].(type) {
	case x86asm.Rel:
		return jumpOp{kind: jumpGoto, targetAddr: next + uint64(int64(to))}
	case x86asm.Mem:
		base, _ := x86Integer(to.Base)
		index, _ := x86Integer(to.Index)
		if to.Scale == jumpEntrySize && to.Segment == 0 && base >= 0 && index >= 0 {
			return jumpOp{kind: jumpDispatch, dst: base, src: index, value: uint64(to.Disp)}
		}
	default:
	}
	return jumpOp{kind: jumpStop}
}

func lowerAmd64Jump(inst x86asm.Inst, pc uint64) jumpOp {
	next := pc + uint64(inst.Len)
	dst, dstWidth := x86Integer(inst.Args[0])
	src, srcWidth := x86Integer(inst.Args[1])
	imm, isImm := inst.Args[1].(x86asm.Imm)
	// Writing a 32-bit register clears its upper half; narrower writes merge.
	write := jumpOp{kind: jumpWrite, dst: dst, width: dstWidth}
	if dstWidth < 32 {
		write.width = 0
	}

	switch inst.Op {
	case x86asm.MUL, x86asm.DIV, x86asm.IDIV:
		return jumpOp{kind: jumpBarrier}
	case x86asm.IMUL:
		if inst.Args[1] == nil {
			return jumpOp{kind: jumpBarrier}
		}
	case x86asm.PUSH, x86asm.POP, x86asm.XCHG, x86asm.XADD, x86asm.CMPXCHG, x86asm.CMPXCHG8B, x86asm.CMPXCHG16B:
		return jumpOp{kind: jumpBarrier}
	case x86asm.NOP:
		return jumpOp{}
	case x86asm.CALL:
		return jumpOp{kind: jumpCall, setsFlags: true}
	case x86asm.RET, x86asm.UD2, x86asm.INT, x86asm.HLT:
		return jumpOp{kind: jumpStop}
	case x86asm.JMP:
		return x86Jump(inst, next)
	case x86asm.JA, x86asm.JG:
		return x86Branch(inst, next, limitNone, limitEqual)
	case x86asm.JAE, x86asm.JGE:
		return x86Branch(inst, next, limitNone, limitLess)
	case x86asm.JBE, x86asm.JLE:
		return x86Branch(inst, next, limitEqual, limitNone)
	case x86asm.JB, x86asm.JL:
		return x86Branch(inst, next, limitLess, limitNone)
	case x86asm.JE, x86asm.JNE, x86asm.JS, x86asm.JNS, x86asm.JO, x86asm.JNO, x86asm.JP, x86asm.JNP:
		return x86Branch(inst, next, limitNone, limitNone)
	case x86asm.CMP:
		if dst >= 0 && dstWidth != 0 && isImm && imm >= 0 {
			return jumpOp{kind: jumpCompare, src: dst, width: dstWidth, value: uint64(imm)}
		}
		return jumpOp{setsFlags: true}
	case x86asm.TEST, x86asm.BT, x86asm.UCOMISS, x86asm.UCOMISD, x86asm.COMISS, x86asm.COMISD, x86asm.PTEST:
		return jumpOp{setsFlags: true}
	default:
	}

	// A spill offset is relative to the current stack pointer.
	if dst == 4 {
		return jumpOp{kind: jumpBarrier}
	}
	if mem, ok := inst.Args[0].(x86asm.Mem); ok && mem.Base == x86asm.RSP {
		slot, plain := x86StackSlot(mem)
		if !plain || inst.MemBytes <= 0 || inst.MemBytes > 16 {
			return jumpOp{kind: jumpBarrier}
		}
		// RMW, immediate and vector stores overwrite bytes without
		// providing a register whose value we can trace.
		if inst.Op != x86asm.MOV || srcWidth == 0 {
			src = -1
		}
		return jumpOp{
			kind: jumpStore, slot: slot, src: src, width: uint8(inst.MemBytes * 8),
			setsFlags: inst.Op != x86asm.MOV && inst.Op != x86asm.NOT,
		}
	}
	switch inst.Op {
	case x86asm.LEA:
		if mem, ok := inst.Args[1].(x86asm.Mem); ok && dstWidth == 64 {
			if addr, ok := ripAddress(mem, pc, inst.Len); ok {
				return jumpOp{kind: jumpAddress, dst: dst, value: addr}
			}
		}
		return write
	case x86asm.MOV:
		if dst < 0 {
			return jumpOp{}
		}
		if dstWidth >= 32 && src >= 0 {
			return jumpOp{kind: jumpCopy, dst: dst, src: src, width: srcWidth}
		}
		if slot, ok := x86StackSlot(inst.Args[1]); ok && dstWidth >= 32 {
			return jumpOp{kind: jumpLoad, dst: dst, slot: slot, width: dstWidth}
		}
		return write
	case x86asm.MOVZX:
		if dstWidth < 32 {
			return write
		}
		if srcWidth != 0 {
			return jumpOp{kind: jumpCopy, dst: dst, src: src, width: srcWidth}
		}
		if _, ok := inst.Args[1].(x86asm.Mem); ok && inst.MemBytes > 0 {
			write.width = uint8(inst.MemBytes * 8)
			if slot, ok := x86StackSlot(inst.Args[1]); ok {
				return jumpOp{kind: jumpLoad, dst: dst, slot: slot, width: write.width}
			}
		}
		return write
	case x86asm.AND, x86asm.SHR:
		if dst < 0 {
			return jumpOp{setsFlags: true}
		}
		write.setsFlags = true
		switch {
		case !isImm || dstWidth < 32:
		case inst.Op == x86asm.AND && imm >= 0:
			write.kind, write.value = jumpBound, uint64(imm)
		case inst.Op == x86asm.SHR && imm > 0 && uint8(imm) < dstWidth:
			write.kind, write.value = jumpBound, 1<<(dstWidth-uint8(imm))-1
		default:
		}
		return write
	case x86asm.MOVSX, x86asm.MOVSXD, x86asm.NOT, x86asm.BSWAP:
		if dst < 0 {
			return jumpOp{}
		}
		return write
	case x86asm.CDQ, x86asm.CQO, x86asm.CWD, x86asm.CWDE, x86asm.CDQE, x86asm.CBW,
		x86asm.CPUID, x86asm.RDTSC, x86asm.RDTSCP, x86asm.XGETBV, x86asm.SYSCALL, x86asm.LEAVE,
		x86asm.MOVSB, x86asm.MOVSW, x86asm.MOVSD, x86asm.MOVSQ,
		x86asm.STOSB, x86asm.STOSW, x86asm.STOSD, x86asm.STOSQ,
		x86asm.LODSB, x86asm.LODSW, x86asm.LODSD, x86asm.LODSQ,
		x86asm.SCASB, x86asm.SCASW, x86asm.SCASD, x86asm.SCASQ,
		x86asm.CMPSB, x86asm.CMPSW, x86asm.CMPSD, x86asm.CMPSQ,
		x86asm.LOOP, x86asm.LOOPE, x86asm.LOOPNE, x86asm.JCXZ, x86asm.JECXZ, x86asm.JRCXZ:
		// These write registers that are not their first operand.
		return jumpOp{kind: jumpBarrier}
	default:
	}
	// Remaining instructions write only their first operand.
	if dst < 0 {
		return jumpOp{setsFlags: true}
	}
	write.setsFlags = true
	return write
}
