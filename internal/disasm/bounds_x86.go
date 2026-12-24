package disasm

import (
	"bytes"

	"golang.org/x/arch/x86/x86asm"
)

// boundsCandidateX86 looks for CMPQ reg,$imm; JAE closely followed by a
// RIP-relative LEAQ. Instruction boundaries are checked by the decoder later.
func boundsCandidateX86(code []byte) bool {
	for i := 4; i+2 < len(code); i++ {
		next := i + 2
		if code[i] == 0x0f && code[i+1] == 0x83 {
			next = i + 6
		} else if code[i] != 0x73 {
			continue
		}
		short := code[i-4]&0xfe == 0x48 && code[i-3] == 0x83 && code[i-2]&0xf8 == 0xf8
		long := i >= 7 && code[i-7]&0xfe == 0x48 && code[i-6] == 0x81 && code[i-5]&0xf8 == 0xf8
		accumulator := i >= 6 && code[i-6] == 0x48 && code[i-5] == 0x3d
		if !short && !long && !accumulator {
			continue
		}
		window := code[min(next, len(code)):min(next+128, len(code))]
		for j := 1; j+1 < len(window); j++ {
			n := bytes.IndexByte(window[j:], 0x8d)
			if n < 0 {
				break
			}
			j += n
			if j+1 < len(window) && window[j-1]&0xfb == 0x48 && window[j+1]&0xc7 == 5 {
				return true
			}
		}
	}
	return false
}

// boundsRegX86 includes the narrow registers, whose writes leave the rest of
// the register alone and must still invalidate it.
func boundsRegX86(arg x86asm.Arg) uint8 {
	r, ok := arg.(x86asm.Reg)
	if !ok {
		return 0
	}
	switch {
	case r >= x86asm.AL && r <= x86asm.BL:
		return uint8(r-x86asm.AL) + 1
	case r >= x86asm.AH && r <= x86asm.BH:
		return uint8(r-x86asm.AH) + 1
	case r >= x86asm.SPB && r <= x86asm.R15B:
		return uint8(r-x86asm.SPB) + 5
	case r >= x86asm.AX && r <= x86asm.R15W:
		return uint8(r-x86asm.AX) + 1
	}
	return uint8(x86Register(r) + 1)
}

func boundsDecodeX86(code []byte, pc uint64) (boundsInst, int) {
	var inst x86asm.Inst
	if !decodeX86(&inst, code) {
		return boundsInst{}, 0
	}
	for _, p := range inst.Prefix {
		if p&0xfff == x86asm.PrefixLOCK {
			return boundsInst{}, 0
		}
	}
	return boundsLowerX86(&inst, pc+uint64(inst.Len)), inst.Len
}

func boundsLowerX86(inst *x86asm.Inst, next uint64) boundsInst {
	in := boundsInst{kind: boundsOther}
	if inst.Op == x86asm.NOP { // its memory operand is never accessed
		return in
	}
	dst, src := boundsRegX86(inst.Args[0]), boundsRegX86(inst.Args[1])
	imm, isImm := inst.Args[1].(x86asm.Imm)
	wide := inst.DataSize == 64
	if inst.Op == x86asm.LEA {
		m, ok := inst.Args[1].(x86asm.Mem)
		if !ok || inst.AddrSize != 64 {
			return boundsInst{}
		}
		in.dst, in.src, in.other = dst, boundsRegX86(m.Base), boundsRegX86(m.Index)
		in.scale, in.imm = m.Scale, uint64(m.Disp)
		switch {
		case !wide:
		case m.Base == x86asm.RIP:
			in.kind, in.imm = boundsAddress, next+uint64(int32(m.Disp))
		case m.Index == 0:
			in.kind = boundsOffset
		default:
			in.kind = boundsAdd
		}
		return in
	}
	for i, arg := range inst.Args {
		m, ok := arg.(x86asm.Mem)
		if !ok {
			continue
		}
		in.mem = true
		in.base, in.index, in.times = boundsRegX86(m.Base), boundsRegX86(m.Index), m.Scale
		in.disp = m.Disp
		if inst.MemBytes > 0 && inst.MemBytes <= 16 {
			in.width = uint8(inst.MemBytes)
		}
		// CMP and TEST also read their first operand. In a search loop
		// the compiler can fold one endpoint load into the comparison.
		in.load = i > 0 || inst.Op == x86asm.CMP || inst.Op == x86asm.TEST
		in.opaque = m.Segment != 0 || inst.AddrSize != 64
	}
	if _, ok := inst.Args[0].(x86asm.Rel); ok {
		in.kind = boundsEnd
		return in
	}
	switch inst.Op {
	case x86asm.JMP, x86asm.CALL, x86asm.RET, x86asm.UD2, x86asm.INT:
		in.kind = boundsEnd
	case x86asm.CMP, x86asm.TEST, x86asm.PUSH,
		x86asm.MOVUPS, x86asm.MOVAPS, x86asm.MOVUPD, x86asm.MOVAPD, x86asm.MOVDQU, x86asm.MOVDQA, x86asm.MOVSS, x86asm.MOVSD_XMM:
	case x86asm.MOV:
		in.dst, in.src = dst, src
		if wide && dst != 0 && src != 0 {
			in.kind = boundsMove
		}
	case x86asm.MOVZX, x86asm.MOVSX, x86asm.MOVSXD, x86asm.MOVD, x86asm.MOVQ, x86asm.POP,
		x86asm.CVTTSD2SI, x86asm.CVTTSS2SI, x86asm.CVTSD2SI, x86asm.CVTSS2SI,
		x86asm.MOVMSKPD, x86asm.MOVMSKPS, x86asm.PMOVMSKB:
		in.dst, in.src = dst, src
	case x86asm.CDQ, x86asm.CQO:
		in.dst = 3
	case x86asm.XOR:
		in.dst = dst
		if dst != src {
			in.src, in.other = dst, src
		}
	case x86asm.ADD:
		in.dst, in.src, in.other, in.scale = dst, dst, src, 1
		if wide && dst != 0 && src != 0 {
			in.kind = boundsAdd
		} else if wide && dst != 0 && isImm {
			in.kind, in.imm = boundsOffset, uint64(imm)
		}
	case x86asm.SHL:
		in.dst, in.src, in.other = dst, dst, src
		if wide && dst != 0 && isImm && imm > 0 && imm <= 6 {
			in.kind, in.scale = boundsShift, 1<<imm
		}
	case x86asm.MUL, x86asm.DIV, x86asm.IDIV, x86asm.IMUL:
		if inst.Args[1] != nil {
			in.dst, in.src, in.other = dst, dst, src
			break
		}
		// Reads and writes DX:AX.
		in.dst, in.pair, in.src, in.other, in.third = 1, 3, dst, 1, 3
		in.load = in.mem
	case x86asm.ADC, x86asm.SUB, x86asm.SBB, x86asm.AND, x86asm.OR, x86asm.NOT, x86asm.NEG, x86asm.INC, x86asm.DEC,
		x86asm.SHR, x86asm.SAR, x86asm.ROL, x86asm.ROR, x86asm.BSWAP, x86asm.BSF, x86asm.BSR,
		x86asm.POPCNT, x86asm.LZCNT, x86asm.TZCNT,
		x86asm.CMOVA, x86asm.CMOVAE, x86asm.CMOVB, x86asm.CMOVBE, x86asm.CMOVE, x86asm.CMOVG, x86asm.CMOVGE, x86asm.CMOVL,
		x86asm.CMOVLE, x86asm.CMOVNE, x86asm.CMOVNO, x86asm.CMOVNP, x86asm.CMOVNS, x86asm.CMOVO, x86asm.CMOVP, x86asm.CMOVS,
		x86asm.SETA, x86asm.SETAE, x86asm.SETB, x86asm.SETBE, x86asm.SETE, x86asm.SETG, x86asm.SETGE, x86asm.SETL,
		x86asm.SETLE, x86asm.SETNE, x86asm.SETNO, x86asm.SETNP, x86asm.SETNS, x86asm.SETO, x86asm.SETP, x86asm.SETS:
		in.dst, in.src, in.other = dst, dst, src
	case x86asm.PCMPESTRI, x86asm.PCMPISTRI: // write ECX
		return boundsInst{}
	default:
		// Remaining vector instructions only write their first operand.
		if r, ok := inst.Args[0].(x86asm.Reg); !ok || r < x86asm.X0 || r > x86asm.X15 {
			return boundsInst{}
		}
	}
	return in
}
