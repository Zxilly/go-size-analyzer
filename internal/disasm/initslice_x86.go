package disasm

import "golang.org/x/arch/x86/x86asm"

func sliceConditionX86(code []byte) sliceCond {
	var inst x86asm.Inst
	if !decodeX86(&inst, code) {
		return sliceCondOther
	}
	switch inst.Op {
	case x86asm.JAE:
		return sliceCondHS
	case x86asm.JBE:
		return sliceCondLS
	default:
		return sliceCondOther
	}
}

func sliceReg64(arg x86asm.Arg) int {
	if r, ok := arg.(x86asm.Reg); ok && r >= x86asm.RAX && r <= x86asm.R15 {
		return int(r - x86asm.RAX)
	}
	return -1
}

func (t *sliceTracker) memoryX86(mem x86asm.Mem, inst *x86asm.Inst, pc uint64) sliceValue {
	if addr, ok := ripAddress(mem, pc, inst.Len); ok {
		return sliceConst(addr)
	}
	if mem.Segment != 0 || inst.AddrSize != 64 || mem.Base == x86asm.RIP {
		return t.opaque()
	}
	v := sliceConst(uint64(mem.Disp))
	if mem.Base != 0 {
		v = t.sum(v, t.get(sliceReg64(mem.Base)), 1)
	}
	if mem.Index != 0 {
		v = t.sum(v, t.get(sliceReg64(mem.Index)), uint64(mem.Scale))
	}
	return v
}

func sliceStepX86(t *sliceTracker, code []byte, pc uint64, writes uint32) {
	var inst x86asm.Inst
	if !decodeX86(&inst, code) {
		t.forget(descriptorAll)
		return
	}
	switch inst.Op {
	case x86asm.NOP:
		return
	case x86asm.CALL:
		t.forget(writes)
		return
	default:
	}

	// Evaluate the operands before the instruction changes any register.
	var at sliceValue
	memory := -1
	for i, arg := range inst.Args {
		if mem, ok := arg.(x86asm.Mem); ok && memory < 0 {
			at, memory = t.memoryX86(mem, &inst, pc), i
		}
	}
	if memory >= 0 && inst.Op != x86asm.LEA && inst.MemBytes > 0 {
		t.access(at, uint64(inst.MemBytes))
	}
	operand := func(i int) (sliceValue, bool) {
		switch arg := inst.Args[i].(type) {
		case x86asm.Imm:
			return sliceConst(uint64(arg)), true
		case x86asm.Reg:
			if r := sliceReg64(arg); r >= 0 {
				return t.get(r), true
			}
		case x86asm.Mem:
			if inst.MemBytes == 8 {
				return t.load(at), true
			}
		default:
		}
		return sliceValue{}, false
	}
	x, xok := operand(0)
	y, yok := operand(1)

	switch inst.Op {
	case x86asm.CMP:
		t.compared = false
		if xok && yok && inst.DataSize == 64 {
			t.compare(x, y)
		}
		return
	case x86asm.TEST:
		t.compared = false
		if t.rangeSteps != nil && inst.DataSize == 64 && xok && yok && x == y {
			t.compare(x, sliceConst(0))
		}
		return
	default:
	}
	if memory == 0 || memory > 0 && inst.Op == x86asm.XCHG {
		v := t.opaque()
		if inst.Op == x86asm.MOV && yok {
			v = y
		}
		t.store(at, v, uint64(max(inst.MemBytes, 0)))
	}

	compared, dst := t.compared, sliceReg64(inst.Args[0])
	result, known := sliceValue{}, false
	keep := false // the instruction leaves the flags alone
	switch inst.Op {
	case x86asm.MOV:
		keep = true
		result, known = y, yok
		if r, ok := inst.Args[0].(x86asm.Reg); ok && r >= x86asm.EAX && r <= x86asm.R15L {
			// Writing half a register clears the other half.
			known = false
			if imm, ok := inst.Args[1].(x86asm.Imm); ok {
				dst, result, known = int(r-x86asm.EAX), sliceConst(uint64(uint32(imm))), true
			}
		}
	case x86asm.LEA:
		keep = true
		result, known = at, memory == 1
	case x86asm.MOVZX, x86asm.MOVSX, x86asm.MOVSXD:
		keep = true
	case x86asm.XOR:
		r, ok := inst.Args[0].(x86asm.Reg)
		if ok && inst.Args[0] == inst.Args[1] && r >= x86asm.EAX && r <= x86asm.R15 {
			dst, known = x86Register(r), true
		}
	case x86asm.ADD:
		if xok && yok {
			result, known = t.sum(x, y, 1), true
		}
	case x86asm.SUB:
		if xok && yok {
			result, known = t.sum(x, y, ^uint64(0)), true
		}
	case x86asm.INC:
		result, known = t.sum(x, sliceConst(1), 1), xok
	case x86asm.DEC:
		result, known = t.sum(x, sliceConst(1), ^uint64(0)), xok
	case x86asm.SHL:
		if imm, ok := inst.Args[1].(x86asm.Imm); ok && xok && imm > 0 && imm < 64 {
			result, known = t.sum(sliceValue{}, x, 1<<uint(imm)), true
		}
	case x86asm.IMUL:
		if imm, ok := inst.Args[2].(x86asm.Imm); ok && yok {
			result, known = t.sum(sliceValue{}, y, uint64(imm)), true
		}
	default:
	}
	t.forget(writes)
	t.compared = compared && keep
	if known && dst >= 0 {
		t.set(dst, result)
	}
}
