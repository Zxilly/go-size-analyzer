package disasm

const baseWindow = 32 // instructions searched before a bounds check

// boundsArrayBase is boundsArray for a table whose address is already in a
// register when the index is checked. A multi-level lookup loads the address
// once and reuses it for each level:
//
//	LEAQ table(SB), R8; ...; CMPQ DX, $n; JAE panic; MOVWLZX (R8)(DX*2), BX
//
// Only plain static addresses are carried to the check, along code that has no
// other way in. The access itself has to satisfy the same rules as before.
func boundsArrayBase(ops []arrayOp, i int, code []byte, pc uint64, arch string) (PossibleStr, bool) {
	count, ok := boundsLimit(ops, i)
	if !ok || ops[i+1].kind != arrayHS || count < 2 || count > boundsCount || ops[i].base == 0 || ops[i+1].join {
		return PossibleStr{}, false
	}
	var t boundsTrace
	if !t.loadBases(ops, i, code, pc, arch) {
		return PossibleStr{}, false
	}
	t.regs[ops[i].base] = boundsValue{stride: 1}
	for next := i + 2; next < len(ops) && next < i+2+boundsWindow; next++ {
		op := ops[next]
		if op.join {
			return t.result(count)
		}
		if op.kind == arrayAddress {
			t.regs[op.dst] = boundsValue{addr: op.addr}
			continue
		}
		inst, _ := boundsDecode(code[op.pc-pc:], op.pc, arch)
		if inst.kind == boundsReject || !t.step(inst) {
			return PossibleStr{}, false
		}
		if t.mask != 0 && t.pc == 0 {
			t.pc = op.pc
		}
		if inst.kind == boundsEnd {
			return t.result(count)
		}
	}
	return PossibleStr{}, false
}

// loadBases collects the static addresses held in registers just before ops[i]
// and reports whether there are any.
func (t *boundsTrace) loadBases(ops []arrayOp, i int, code []byte, pc uint64, arch string) bool {
	start, found := i, false
	for start > 0 && i-start < baseWindow && !ops[start].join {
		kind := ops[start-1].kind
		if kind == arrayCall || kind == arrayJump {
			break
		}
		start--
		found = found || kind == arrayAddress
	}
	if !found {
		return false
	}
	for _, op := range ops[start:i] {
		if op.kind == arrayAddress {
			t.regs[op.dst] = boundsValue{addr: op.addr}
			continue
		}
		inst, _ := boundsDecode(code[op.pc-pc:], op.pc, arch)
		switch {
		case inst.kind == boundsEnd && op.branch:
			// The fall-through path of a conditional branch.
		case inst.kind == boundsReject || inst.kind == boundsEnd:
			// Unknown effects, an indirect call, or code entered elsewhere.
			t.regs = [32]boundsValue{}
		default:
			inst.mem = false // accesses before the check prove nothing
			t.step(inst)
		}
	}
	found = false
	for r, v := range t.regs {
		if v.mixed || v.stride != 0 {
			t.regs[r] = boundsValue{}
		} else if v.addr != 0 {
			found = true
		}
	}
	return found
}

// arrayBaseCandidateX86 looks for a RIP-relative LEAQ closely followed by
// CMPQ reg,$imm; JAE. Instruction boundaries are checked by the decoder later.
func arrayBaseCandidateX86(code []byte) bool {
	const window = 6 * baseWindow
	table := -window
	for i := 1; i+2 < len(code); i++ {
		switch code[i] {
		case 0x8d:
			if code[i-1]&0xfb == 0x48 && code[i+1]&0xc7 == 5 {
				table = i
			}
			continue
		case 0x73:
		case 0x0f:
			if code[i+1] != 0x83 {
				continue
			}
		default:
			continue
		}
		if i < 7 || i-table >= window {
			continue
		}
		if code[i-4]&0xfe == 0x48 && code[i-3] == 0x83 && code[i-2]&0xf8 == 0xf8 ||
			code[i-7]&0xfe == 0x48 && code[i-6] == 0x81 && code[i-5]&0xf8 == 0xf8 ||
			code[i-6] == 0x48 && code[i-5] == 0x3d {
			return true
		}
	}
	return false
}
