package disasm

import "golang.org/x/arch/x86/x86asm"

// fieldMemX86 returns the base location and displacement of a plain memory
// operand.
func fieldMemX86(mem x86asm.Mem, pc uint64, n int) (uint8, uint64, bool) {
	if addr, ok := ripAddress(mem, pc, n); ok {
		return fieldStatic, addr, true
	}
	base := x86Register(mem.Base)
	if base < 0 || mem.Index != 0 || mem.Segment != 0 {
		return fieldNone, 0, false
	}
	return uint8(base), uint64(mem.Disp), true
}

func fieldCondX86(op x86asm.Op) (uint8, bool) {
	switch op {
	case x86asm.JE:
		return fieldEQ, true
	case x86asm.JNE:
		return fieldNE, true
	case x86asm.JL, x86asm.JB:
		return fieldLT, true
	case x86asm.JGE, x86asm.JAE:
		return fieldGE, true
	case x86asm.JG, x86asm.JA:
		return fieldGT, true
	case x86asm.JLE, x86asm.JBE:
		return fieldLE, true
	case x86asm.JO, x86asm.JNO, x86asm.JP, x86asm.JNP, x86asm.JS, x86asm.JNS, x86asm.JCXZ, x86asm.JECXZ, x86asm.JRCXZ:
		return fieldAlways, true
	default:
		return 0, false
	}
}

func (f *fieldFlow) decodeX86(code []byte, pc uint64) bool {
	for start := 0; start < len(code); {
		var inst x86asm.Inst
		if !decodeX86(&inst, code[start:]) {
			return false
		}
		first := len(f.ops)
		if !f.appendX86(&inst, pc+uint64(start)) {
			return false
		}
		for i := first; i < len(f.ops); i++ {
			f.ops[i].offset = uint32(start)
		}
		start += inst.Len
	}
	return true
}

func (f *fieldFlow) add(op fieldOp) bool {
	f.ops = append(f.ops, op)
	return true
}

// appendX86 translates one instruction. It fails if the effect on the stack
// pointer or on control flow is not known.
func (f *fieldFlow) appendX86(inst *x86asm.Inst, pc uint64) bool {
	rel, direct := inst.Args[0].(x86asm.Rel)
	target := pc + uint64(inst.Len) + uint64(int64(rel))
	if cond, ok := fieldCondX86(inst.Op); ok {
		return direct && f.add(fieldOp{kind: fopBranch, value: target, cond: cond, keepFlags: true})
	}
	switch inst.Op {
	case x86asm.NOP:
		return f.add(fieldOp{keepFlags: true})
	case x86asm.CALL:
		if !direct {
			target = 0
		}
		return f.add(fieldOp{kind: fopCall, value: target})
	case x86asm.JMP:
		// The targets of an indirect jump are unknown.
		return direct && f.add(fieldOp{kind: fopJump, value: target})
	case x86asm.LOOP, x86asm.LOOPE, x86asm.LOOPNE:
		return false
	case x86asm.RET, x86asm.UD2, x86asm.INT:
		return f.add(fieldOp{kind: fopStop})
	case x86asm.PUSH:
		f.add(fieldOp{kind: fopMove, regs: [4]uint8{f.sp}, base: f.sp, value: ^uint64(7), keepFlags: true})
		return f.add(fieldOp{kind: fopClear, base: f.sp, width: 8, push: true, keepFlags: true})
	case x86asm.POP:
		dst := x86Register(inst.Args[0])
		if dst < 0 || dst == int(f.sp) {
			return false
		}
		f.add(fieldOp{writes: 1 << dst, keepFlags: true})
		return f.add(fieldOp{kind: fopMove, regs: [4]uint8{f.sp}, base: f.sp, value: 8, keepFlags: true})
	default:
	}
	op, ok := fieldValueX86(inst, pc)
	if ok {
		return f.add(op)
	}
	// An indexed destination is unknown, but the stored words can still
	// escape. appendOtherX86 handles possible aliases of the destination.
	if op.kind == fopStore {
		f.add(op)
	}
	return f.appendOtherX86(inst, pc)
}

// fieldValueX86 translates instructions whose result can be followed.
func fieldValueX86(inst *x86asm.Inst, pc uint64) (fieldOp, bool) {
	dst, src := x86Register(inst.Args[0]), x86Register(inst.Args[1])
	to, store := inst.Args[0].(x86asm.Mem)
	from, load := inst.Args[1].(x86asm.Mem)
	imm, constant := inst.Args[1].(x86asm.Imm)
	wide := inst.DataSize == 64
	op := fieldOp{regs: [4]uint8{uint8(dst)}, index: fieldNone, keepFlags: true}
	switch inst.Op {
	case x86asm.CMP, x86asm.TEST:
		op.kind, op.base = fopCompare, uint8(dst)
		switch {
		case !wide || dst < 0:
			return op, false
		case inst.Op == x86asm.TEST:
			return op, src == dst
		case constant:
			op.value = uint64(imm)
			return op, true
		default:
			op.index = uint8(src)
			return op, src >= 0
		}
	case x86asm.MOV:
		var ok bool
		switch {
		case dst >= 0 && constant:
			op.kind, op.value = fopConst, uint64(imm)
			if !wide {
				op.value = uint64(uint32(imm))
			}
			return op, true
		case dst >= 0 && src >= 0:
			op.kind, op.base = fopMove, uint8(src)
			if !wide {
				op.kind = fopMove32
			}
			return op, true
		case dst >= 0 && load && wide:
			op.kind, op.n = fopLoad, 1
			op.base, op.value, ok = fieldMemX86(from, pc, inst.Len)
		case store && src >= 0 && wide:
			op.kind, op.n, op.regs[0] = fopStore, 1, uint8(src)
			op.base, op.value, ok = fieldMemX86(to, pc, inst.Len)
		default:
		}
		return op, ok
	case x86asm.LEA:
		if !load || dst < 0 || !wide {
			return op, false
		}
		var ok bool
		if op.base, op.value, ok = fieldMemX86(from, pc, inst.Len); !ok {
			return fieldMixX86(uint8(dst), from.Base, from.Index, true), true
		}
		op.kind = fopMove
		if op.base == fieldStatic {
			op.kind = fopAddress
		}
		return op, true
	case x86asm.ADD, x86asm.SUB, x86asm.INC, x86asm.DEC:
		if dst < 0 || !wide {
			return op, false
		}
		if inst.Op == x86asm.INC || inst.Op == x86asm.DEC {
			imm, constant = 1, true
		}
		if !constant {
			return fieldMixX86(uint8(dst), inst.Args[0], inst.Args[1], false), src >= 0
		}
		if inst.Op == x86asm.SUB || inst.Op == x86asm.DEC {
			imm = -imm
		}
		op.kind, op.base, op.value, op.keepFlags = fopMove, uint8(dst), uint64(imm), false
		return op, true
	case x86asm.XOR:
		op.kind, op.keepFlags = fopConst, false
		return op, dst >= 0 && dst == src
	case x86asm.MOVUPS, x86asm.MOVUPD, x86asm.MOVAPS, x86asm.MOVAPD, x86asm.MOVDQU, x86asm.MOVDQA:
		arg, mem := inst.Args[0], from
		op.kind, op.n = fopLoad, 2
		if store {
			op.kind, arg, mem = fopStore, inst.Args[1], to
		}
		x, isReg := arg.(x86asm.Reg)
		if !store && !load || !isReg || !isXMM(arg) {
			return fieldOp{}, false
		}
		var ok bool
		op.base, op.value, ok = fieldMemX86(mem, pc, inst.Len)
		v := fieldVector + 2*uint8(x-x86asm.X0)
		op.regs = [4]uint8{v, v + 1}
		return op, ok
	default:
		return op, false
	}
}

// appendOtherX86 records what an unmodeled instruction may overwrite.
func (f *fieldFlow) appendOtherX86(inst *x86asm.Inst, pc uint64) bool {
	writes := descriptorWritesX86(inst)
	if writes&(1<<f.sp) != 0 {
		return false
	}
	switch inst.Op {
	case x86asm.MOVSB, x86asm.MOVSW, x86asm.MOVSD, x86asm.MOVSQ, x86asm.STOSB, x86asm.STOSW, x86asm.STOSD, x86asm.STOSQ:
		f.add(fieldOp{kind: fopWild, base: 7})
	default:
	}
	if to, ok := inst.Args[0].(x86asm.Mem); ok && inst.Op != x86asm.CMP && inst.Op != x86asm.TEST {
		if base, disp, ok := fieldMemX86(to, pc, inst.Len); ok {
			f.add(fieldOp{kind: fopClear, base: base, value: disp, width: uint8(min(max(inst.MemBytes, 16), 64))})
		} else {
			// Either register of an indexed address can be the pointer.
			for _, r := range [2]x86asm.Reg{to.Base, to.Index} {
				if n := x86Register(r); n >= 0 {
					f.add(fieldOp{kind: fopWild, base: uint8(n)})
				}
			}
		}
	}
	for _, arg := range inst.Args[:2] {
		if r, ok := arg.(x86asm.Reg); ok && isXMM(arg) {
			f.add(fieldOp{kind: fopVector, regs: [4]uint8{uint8(r - x86asm.X0)}})
		}
	}
	return f.add(fieldOp{writes: writes})
}

func fieldMixX86(dst uint8, a, b x86asm.Arg, flags bool) fieldOp {
	op := fieldOp{kind: fopMix, regs: [4]uint8{dst}, base: fieldNone, index: fieldNone, keepFlags: flags}
	if r := x86Register(a); r >= 0 {
		op.base = uint8(r)
	}
	if r := x86Register(b); r >= 0 {
		op.index = uint8(r)
	}
	return op
}
