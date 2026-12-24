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

// x86Integer returns the number and bit width of a general-purpose register.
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
		return int8(r - x86asm.AH), 0 // high byte: not the low bits
	case r >= x86asm.SPB && r <= x86asm.R15B:
		return int8(r-x86asm.SPB) + 4, 8
	default:
		return -1, 0
	}
}

// effectMemX86 returns the base location and displacement of a plain memory operand.
func effectMemX86(mem x86asm.Mem, pc uint64, n int) (uint8, uint64, bool) {
	if addr, ok := ripAddress(mem, pc, n); ok {
		return effStatic, addr, true
	}
	base := x86Register(mem.Base)
	if base < 0 || mem.Index != 0 || mem.Segment != 0 {
		return effNone, 0, false
	}
	return uint8(base), uint64(mem.Disp), true
}

func effectRegOrNoneX86(arg x86asm.Arg) uint8 {
	if r := x86Register(arg); r >= 0 {
		return uint8(r)
	}
	return effNone
}

func effectCondX86(op x86asm.Op) (effectCond, bool) {
	switch op {
	case x86asm.JE:
		return condEQ, true
	case x86asm.JNE:
		return condNE, true
	case x86asm.JB:
		return condULT, true
	case x86asm.JAE:
		return condUGE, true
	case x86asm.JA:
		return condUGT, true
	case x86asm.JBE:
		return condULE, true
	case x86asm.JL:
		return condSLT, true
	case x86asm.JGE:
		return condSGE, true
	case x86asm.JG:
		return condSGT, true
	case x86asm.JLE:
		return condSLE, true
	case x86asm.JO, x86asm.JNO, x86asm.JP, x86asm.JNP, x86asm.JS, x86asm.JNS:
		return condAlways, true
	case x86asm.JCXZ, x86asm.JECXZ, x86asm.JRCXZ:
		return condCXZ, true
	default:
		return 0, false
	}
}

func decodeEffectsX86(cfg *FuncCFG, code []byte, pc uint64) {
	var inst x86asm.Inst
	for offset := 0; offset < len(code); {
		if !decodeX86(&inst, code[offset:]) {
			cfg.BadDecode = true
			first := len(cfg.Ops)
			cfg.emit(InstEffect{Kind: effBarrier})
			cfg.stampOffset(first, uint32(offset))
			offset++
			continue
		}
		cfg.begin(offset)
		first := len(cfg.Ops)
		appendEffectX86(cfg, &inst, pc+uint64(offset))
		cfg.stampOffset(first, uint32(offset))
		offset += inst.Len
	}
}

func appendEffectX86(cfg *FuncCFG, inst *x86asm.Inst, pc uint64) {
	next := pc + uint64(inst.Len)
	rel, direct := inst.Args[0].(x86asm.Rel)
	target := next + uint64(int64(rel))

	if cond, ok := effectCondX86(inst.Op); ok {
		if !direct {
			cfg.HasUnknownFlow = true
			cfg.emit(InstEffect{Kind: effBarrier})
			return
		}
		cfg.emit(InstEffect{Kind: effBranch, Imm: target, Cond: cond})
		return
	}

	switch inst.Op {
	case x86asm.NOP:
		cfg.emit(InstEffect{})
		return
	case x86asm.CALL:
		if !direct {
			target = 0
		}
		cfg.emit(InstEffect{Kind: effCall, Imm: target, Flags: effFlagSetsFlags})
		return
	case x86asm.JMP:
		if direct {
			cfg.emit(InstEffect{Kind: effGoto, Imm: target})
			return
		}
		cfg.HasIndirect = true
		if to, ok := inst.Args[0].(x86asm.Mem); ok {
			base, _ := x86Integer(to.Base)
			index, _ := x86Integer(to.Index)
			if to.Scale == jumpEntrySize && to.Segment == 0 && base >= 0 && index >= 0 {
				cfg.emit(InstEffect{Kind: effDispatch, Base: uint8(base), Index: uint8(index), Imm: uint64(to.Disp), Flags: effFlagIndirect})
				return
			}
		}
		cfg.emit(InstEffect{Kind: effStop, Flags: effFlagIndirect})
		return
	case x86asm.LOOP, x86asm.LOOPE, x86asm.LOOPNE:
		cfg.HasUnknownFlow = true
		cfg.emit(InstEffect{Kind: effBarrier})
		return
	case x86asm.RET, x86asm.UD2, x86asm.INT, x86asm.HLT:
		cfg.emit(InstEffect{Kind: effStop})
		return
	case x86asm.PUSH:
		cfg.emit(InstEffect{Kind: effMove, Regs: [4]uint8{cfg.SP}, Base: cfg.SP, Imm: ^uint64(7), Width: 64})
		cfg.emit(InstEffect{Kind: effClear, Base: cfg.SP, Width: 8, Flags: effFlagPush})
		return
	case x86asm.POP:
		dst := x86Register(inst.Args[0])
		if dst < 0 || dst == int(cfg.SP) {
			cfg.BadDecode = true
			cfg.emit(InstEffect{Kind: effBarrier})
			return
		}
		cfg.emit(InstEffect{Writes: 1 << uint8(dst)})
		cfg.emit(InstEffect{Kind: effMove, Regs: [4]uint8{cfg.SP}, Base: cfg.SP, Imm: 8, Width: 64})
		return
	default:
	}

	if appendValueEffectX86(cfg, inst, pc) {
		return
	}
	appendOtherEffectX86(cfg, inst, pc)
}

func appendValueEffectX86(cfg *FuncCFG, inst *x86asm.Inst, pc uint64) bool {
	dst, dstWidth := x86Integer(inst.Args[0])
	src, srcWidth := x86Integer(inst.Args[1])
	to, store := inst.Args[0].(x86asm.Mem)
	from, load := inst.Args[1].(x86asm.Mem)
	imm, constant := inst.Args[1].(x86asm.Imm)

	switch inst.Op {
	case x86asm.CMP:
		if dst >= 0 && dstWidth != 0 && constant {
			flags := effFlagSetsFlags
			if imm < 0 {
				flags |= effFlagNegImm
			}
			cfg.emit(InstEffect{Kind: effCompare, Base: uint8(dst), Index: effNone, Imm: uint64(imm), Width: dstWidth, Flags: flags})
			return true
		}
		if dst >= 0 && dstWidth == 64 && src >= 0 {
			cfg.emit(InstEffect{Kind: effCompare, Base: uint8(dst), Index: uint8(src), Width: 64, Flags: effFlagSetsFlags})
			return true
		}
		cfg.emit(InstEffect{Flags: effFlagSetsFlags})
		return true
	case x86asm.TEST:
		if dst >= 0 && dstWidth == 64 && src == dst {
			cfg.emit(InstEffect{Kind: effCompare, Base: uint8(dst), Index: effNone, Width: 64, Flags: effFlagSetsFlags | effFlagTestZero})
			return true
		}
		cfg.emit(InstEffect{Flags: effFlagSetsFlags})
		return true
	case x86asm.LEA:
		if !load || dst < 0 {
			return false
		}
		if dstWidth != 64 {
			w := uint8(0)
			if dstWidth >= 32 {
				w = dstWidth
			}
			cfg.emit(InstEffect{Writes: 1 << uint8(dst), Regs: [4]uint8{uint8(dst)}, Width: w})
			return true
		}
		base, disp, ok := effectMemX86(from, pc, inst.Len)
		if !ok {
			cfg.emit(InstEffect{
				Kind: effMix, Regs: [4]uint8{uint8(dst)}, Width: 64,
				Base: effectRegOrNoneX86(from.Base), Index: effectRegOrNoneX86(from.Index),
			})
			return true
		}
		kind := effMove
		if base == effStatic {
			kind = effAddress
		}
		cfg.emit(InstEffect{Kind: kind, Regs: [4]uint8{uint8(dst)}, Base: base, Imm: disp, Width: 64})
		return true
	case x86asm.MOV:
		switch {
		case dst >= 0 && constant:
			if dstWidth < 32 {
				cfg.emit(InstEffect{Writes: 1 << uint8(dst)})
				return true
			}
			val := uint64(imm)
			if dstWidth == 32 {
				val = uint64(uint32(imm))
			}
			cfg.emit(InstEffect{Kind: effConst, Regs: [4]uint8{uint8(dst)}, Imm: val, Width: dstWidth})
			return true
		case dst >= 0 && src >= 0:
			if dstWidth < 32 {
				cfg.emit(InstEffect{Writes: 1 << uint8(dst)})
				return true
			}
			cfg.emit(InstEffect{Kind: effCopy, Regs: [4]uint8{uint8(dst)}, Base: uint8(src), Width: dstWidth})
			return true
		case dst >= 0 && load:
			if dstWidth < 32 {
				cfg.emit(InstEffect{Writes: 1 << uint8(dst)})
				return true
			}
			base, disp, _ := effectMemX86(from, pc, inst.Len)
			cfg.emit(InstEffect{Kind: effLoad, Regs: [4]uint8{uint8(dst)}, N: 1, Base: base, Imm: disp, Width: dstWidth})
			return true
		case store:
			base, disp, plain := effectMemX86(to, pc, inst.Len)
			if plain && src >= 0 && srcWidth != 0 {
				cfg.emit(InstEffect{Kind: effStore, Base: base, Imm: disp, N: 1, Regs: [4]uint8{uint8(src)}, Width: srcWidth})
				return true
			}
			if plain {
				w := uint8(0)
				if inst.MemBytes > 0 && inst.MemBytes <= 64 {
					w = uint8(inst.MemBytes)
				}
				cfg.emit(InstEffect{Kind: effClear, Base: base, Imm: disp, Width: w})
				return true
			}
			// Indexed or segmented store: record escape of stored value, then wild stores.
			if src >= 0 && srcWidth == 64 {
				cfg.emit(InstEffect{Kind: effStore, Base: effNone, N: 1, Regs: [4]uint8{uint8(src)}, Width: 64})
			}
			emitWildMemX86(cfg, to)
			return true
		default:
			return false
		}
	case x86asm.MOVZX:
		if dst < 0 {
			return false
		}
		if dstWidth < 32 {
			cfg.emit(InstEffect{Writes: 1 << uint8(dst)})
			return true
		}
		if src >= 0 && srcWidth != 0 {
			cfg.emit(InstEffect{Kind: effCopy, Regs: [4]uint8{uint8(dst)}, Base: uint8(src), Width: srcWidth})
			return true
		}
		if load && inst.MemBytes > 0 && inst.MemBytes <= 8 {
			base, disp, _ := effectMemX86(from, pc, inst.Len)
			cfg.emit(InstEffect{Kind: effLoad, Regs: [4]uint8{uint8(dst)}, N: 1, Base: base, Imm: disp, Width: uint8(inst.MemBytes * 8)})
			return true
		}
		cfg.emit(InstEffect{Writes: 1 << uint8(dst), Regs: [4]uint8{uint8(dst)}, Width: dstWidth})
		return true
	case x86asm.MOVUPS, x86asm.MOVUPD, x86asm.MOVAPS, x86asm.MOVAPD, x86asm.MOVDQU, x86asm.MOVDQA:
		arg, mem := inst.Args[0], from
		if store {
			arg, mem = inst.Args[1], to
		}
		x, isReg := arg.(x86asm.Reg)
		if (!store && !load) || !isReg || !isXMM(arg) {
			return false
		}
		v := effVector + 2*uint8(x-x86asm.X0)
		regs := [4]uint8{v, v + 1}
		base, disp, plain := effectMemX86(mem, pc, inst.Len)
		if !store {
			if plain {
				cfg.emit(InstEffect{Kind: effLoad, Base: base, Imm: disp, N: 2, Regs: regs, Width: 64, Flags: effFlagVector})
			} else {
				cfg.emit(InstEffect{Kind: effVectorOp, Regs: [4]uint8{uint8(x - x86asm.X0)}, N: 1})
			}
			return true
		}
		if plain {
			cfg.emit(InstEffect{Kind: effStore, Base: base, Imm: disp, N: 2, Regs: regs, Width: 64, Flags: effFlagVector})
			return true
		}
		cfg.emit(InstEffect{Kind: effStore, Base: effNone, N: 2, Regs: regs, Width: 64, Flags: effFlagVector})
		emitWildMemX86(cfg, to)
		return true
	case x86asm.ADD, x86asm.SUB, x86asm.INC, x86asm.DEC:
		if dst < 0 || dstWidth != 64 {
			return false
		}
		if inst.Op == x86asm.INC || inst.Op == x86asm.DEC {
			imm, constant = 1, true
		}
		if constant {
			if inst.Op == x86asm.SUB || inst.Op == x86asm.DEC {
				imm = -imm
			}
			cfg.emit(InstEffect{Kind: effMove, Regs: [4]uint8{uint8(dst)}, Base: uint8(dst), Imm: uint64(imm), Width: 64, Flags: effFlagSetsFlags})
			return true
		}
		if src >= 0 {
			cfg.emit(InstEffect{Kind: effMix, Regs: [4]uint8{uint8(dst)}, Base: uint8(dst), Index: uint8(src), Width: 64, Flags: effFlagSetsFlags})
			return true
		}
		return false
	case x86asm.XOR:
		if dst >= 0 && dst == src && dstWidth >= 32 {
			cfg.emit(InstEffect{Kind: effConst, Regs: [4]uint8{uint8(dst)}, Imm: 0, Width: dstWidth, Flags: effFlagSetsFlags})
			return true
		}
		return false
	case x86asm.AND, x86asm.SHR:
		if dst < 0 || uint8(dst) == cfg.SP || !constant || dstWidth < 32 {
			return false
		}
		switch {
		case inst.Op == x86asm.AND && imm >= 0:
			cfg.emit(InstEffect{Kind: effBound, Regs: [4]uint8{uint8(dst)}, Imm: uint64(imm), Width: dstWidth, Flags: effFlagSetsFlags})
			return true
		case inst.Op == x86asm.SHR && imm > 0 && uint8(imm) < dstWidth:
			cfg.emit(InstEffect{Kind: effBound, Regs: [4]uint8{uint8(dst)}, Imm: 1<<(dstWidth-uint8(imm)) - 1, Width: dstWidth, Flags: effFlagSetsFlags})
			return true
		}
		return false
	default:
		return false
	}
}

func emitWildMemX86(cfg *FuncCFG, mem x86asm.Mem) {
	for _, r := range [2]x86asm.Reg{mem.Base, mem.Index} {
		if n := x86Register(r); n >= 0 {
			cfg.emit(InstEffect{Kind: effWild, Base: uint8(n)})
		}
	}
}

func appendOtherEffectX86(cfg *FuncCFG, inst *x86asm.Inst, pc uint64) {
	writes := descriptorWritesX86(inst)
	dst, dstWidth := x86Integer(inst.Args[0])
	flags := effFlagSetsFlags
	switch inst.Op {
	case x86asm.MOVSX, x86asm.MOVSXD, x86asm.NOT, x86asm.BSWAP:
		flags = 0
	case x86asm.MOVSB, x86asm.MOVSW, x86asm.MOVSD, x86asm.MOVSQ,
		x86asm.STOSB, x86asm.STOSW, x86asm.STOSD, x86asm.STOSQ:
		cfg.emit(InstEffect{Kind: effWild, Base: 7})
	default:
	}

	if to, ok := inst.Args[0].(x86asm.Mem); ok && inst.Op != x86asm.BT && inst.Op != x86asm.MUL && inst.Op != x86asm.DIV && inst.Op != x86asm.IDIV && (inst.Op != x86asm.IMUL || inst.Args[1] != nil) {
		if base, disp, ok := effectMemX86(to, pc, inst.Len); ok {
			w := uint8(0)
			if inst.MemBytes > 0 && inst.MemBytes <= 64 {
				w = uint8(inst.MemBytes)
			}
			cfg.emit(InstEffect{Kind: effClear, Base: base, Imm: disp, Width: w, Flags: flags})
		} else {
			emitWildMemX86(cfg, to)
		}
	}

	for _, arg := range inst.Args[:2] {
		if r, ok := arg.(x86asm.Reg); ok && isXMM(arg) {
			cfg.emit(InstEffect{Kind: effVectorOp, Regs: [4]uint8{uint8(r - x86asm.X0)}, N: 1})
		}
	}

	op := InstEffect{Writes: writes, Flags: flags}
	if dst >= 0 && dstWidth >= 32 && writes == 1<<uint8(dst) {
		op.Regs[0] = uint8(dst)
		op.Width = dstWidth
	}
	cfg.emit(op)
}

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
