package knowninfo

import "golang.org/x/arch/x86/x86asm"

const x86SP = 4

// dictionaryX86Register maps every width of a general register to its number.
func dictionaryX86Register(arg x86asm.Arg) int {
	r, ok := arg.(x86asm.Reg)
	switch {
	case !ok:
	case r >= x86asm.RAX && r <= x86asm.R15:
		return int(r - x86asm.RAX)
	case r >= x86asm.EAX && r <= x86asm.R15L:
		return int(r - x86asm.EAX)
	case r >= x86asm.AX && r <= x86asm.R15W:
		return int(r - x86asm.AX)
	case r >= x86asm.SPB && r <= x86asm.R15B:
		return int(r-x86asm.SPB) + 4
	case r >= x86asm.AH && r <= x86asm.BH:
		return int(r - x86asm.AH)
	case r >= x86asm.AL && r <= x86asm.BL:
		return int(r - x86asm.AL)
	default:
	}
	return -1
}

func walkDictionaryAMD64(code []byte, pc uint64, arg uint8, callees map[uint64]dictionaryCallee) dictionaryBody {
	w := &dictionaryWalk{code: code, pc: pc, callees: callees, argRegs: [2]int{0, 3}} // AX, BX
	return w.run(arg, w.stepX86)
}

func (w *dictionaryWalk) stepX86(at int) int {
	inst, err := x86asm.Decode(w.code[at:], 64)
	if err != nil || inst.Len == 0 || inst.Op == 0 {
		return 0
	}
	next := at + inst.Len
	dst := dictionaryX86Register(inst.Args[0])
	loaded := dictionaryValue{}
	if inst.Op != x86asm.LEA && inst.Op != x86asm.NOP {
		for i, a := range inst.Args {
			mem, ok := a.(x86asm.Mem)
			if !ok || mem.Index != 0 || mem.Segment != 0 {
				continue
			}
			base := dictionaryX86Register(mem.Base)
			switch {
			case base < 0:
			case base != x86SP:
				if inst.MemBytes == dictionaryWord && i > 0 {
					loaded = w.load(base, mem.Disp)
				}
			case i > 0:
				if inst.MemBytes == dictionaryWord {
					loaded = w.loadStack(mem.Disp)
				}
			case inst.Op != x86asm.CMP && inst.Op != x86asm.TEST && inst.Op != x86asm.CALL && inst.Op != x86asm.PUSH:
				value := dictionaryValue{}
				if src := dictionaryX86Register(inst.Args[1]); inst.Op == x86asm.MOV && src >= 0 && inst.MemBytes == dictionaryWord {
					value = w.flow.regs[src]
				}
				w.storeStack(mem.Disp, int64(inst.MemBytes), value)
			default:
			}
		}
	}

	switch inst.Op {
	case x86asm.JMP:
		if rel, ok := inst.Args[0].(x86asm.Rel); ok {
			w.jump(int64(next) + int64(rel))
		}
		return 0
	case x86asm.JA, x86asm.JAE, x86asm.JB, x86asm.JBE, x86asm.JE, x86asm.JG, x86asm.JGE, x86asm.JL, x86asm.JLE,
		x86asm.JNE, x86asm.JNO, x86asm.JNP, x86asm.JNS, x86asm.JO, x86asm.JP, x86asm.JS:
		if rel, ok := inst.Args[0].(x86asm.Rel); ok {
			w.branch(int64(next) + int64(rel))
		}
	case x86asm.RET, x86asm.UD2, x86asm.INT, x86asm.HLT:
		return 0
	case x86asm.CALL:
		if rel, ok := inst.Args[0].(x86asm.Rel); ok {
			w.pass(w.pc + uint64(int64(next)+int64(rel)))
		}
		w.flow.regs = [32]dictionaryValue{}
	case x86asm.PUSH:
		w.flow.depth += 8
	case x86asm.POP:
		w.flow.depth -= 8
		w.kill(dst)
	case x86asm.CMP, x86asm.TEST, x86asm.NOP:
	case x86asm.ADD, x86asm.SUB:
		if dst != x86SP {
			w.kill(dst)
			break
		}
		imm, ok := inst.Args[1].(x86asm.Imm)
		if !ok {
			return 0
		}
		if inst.Op == x86asm.ADD {
			imm = -imm
		}
		w.flow.depth += int64(imm)
	case x86asm.MOV:
		if dst == x86SP {
			return 0
		}
		if dst < 0 {
			break
		}
		if r, ok := inst.Args[1].(x86asm.Reg); ok && r >= x86asm.RAX && r <= x86asm.R15 {
			loaded = w.flow.regs[r-x86asm.RAX]
		}
		w.flow.regs[dst] = loaded
	case x86asm.LEA, x86asm.AND, x86asm.OR, x86asm.XOR, x86asm.INC, x86asm.DEC, x86asm.NEG, x86asm.NOT,
		x86asm.SHL, x86asm.SHR, x86asm.SAR, x86asm.MOVZX, x86asm.MOVSX, x86asm.MOVSXD,
		x86asm.MOVUPS, x86asm.MOVAPS, x86asm.MOVDQU, x86asm.MOVQ, x86asm.MOVD, x86asm.PXOR, x86asm.XORPS:
		if dst == x86SP {
			return 0
		}
		w.kill(dst)
	default:
		// The instruction can write registers other than its first operand.
		if dst == x86SP {
			return 0
		}
		w.flow.regs = [32]dictionaryValue{}
	}
	return inst.Len
}
