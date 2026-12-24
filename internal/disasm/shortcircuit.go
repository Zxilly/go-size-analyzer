package disasm

const (
	shortCircuitTables = 8 // tables followed after one bounds check
	shortCircuitDef    = 8 // instructions searched for the index definition
)

// shortCircuitArrays continues a match of boundsArray through a[i] || b[i].
// The bounds check of a also covers b, whose block has no check of its own:
//
//	MOVL op, CX; CMPQ CX, $n; JAE panic
//	LEAQ a(SB), SI; MOVBLZX (CX)(SI*1), DI; TESTL DI, DI; JNE done
//	LEAQ b(SB), DI; MOVBLZX (DI)(CX*1), DI; TESTL DI, DI; JNE done
//
// The missing check only proves that b has at least n elements, so the result
// is a prefix of b. That holds as long as the check of a
// is what bounds the index: nothing on the way to b may compare the index
// again, and the index must not have a smaller limit that only lacked a sign
// check (i%5). Hence the branch between the tables has to test the value just
// loaded, and the index has to be zero-extended or an untouched argument.
func shortCircuitArrays(refs []PossibleStr, first PossibleStr, ops []arrayOp, i int, code []byte, pc uint64, arch string) []PossibleStr {
	cmp := ops[i]
	count, ok := boundsLimit(ops, i)
	if !ok || cmp.kind == arrayCmpWord || cmp.join {
		return refs
	}
	var tables [shortCircuitTables]PossibleStr
	n := 0
	var t boundsTrace
	t.regs[cmp.base].stride = 1
	loaded, decided := uint8(0), false // element register; flags depend on it alone
	taken := -1
	for next := i + 2; next < min(len(ops), i+2+boundsWindow); next++ {
		op := ops[next]
		if next == taken {
			op.join = false // the only incoming edge is the branch we followed
		}
		var in boundsInst
		if !op.join {
			in, _ = boundsDecode(code[op.pc-pc:], op.pc, arch)
			if op.kind == arrayAddress { // includes the ADD of an ADRP pair
				in = boundsInst{kind: boundsAddress, dst: op.dst, imm: op.addr}
			}
		}
		if op.join || in.kind == boundsEnd {
			ref, ok := t.result(count)
			if !ok || n == 0 && ref != first {
				break
			}
			known := false
			for _, prev := range tables[:n] {
				if prev.Addr < ref.Addr+ref.Size && ref.Addr < prev.Addr+prev.Size {
					if prev.Addr != ref.Addr || prev.Size != ref.Size {
						return refs
					}
					known = true
				}
			}
			if !known {
				tables[n] = ref
				n++
			}
			if op.join || n == len(tables) || !op.branch || op.kind == arrayJump ||
				!shortBranch(code[op.pc-pc:], arch, loaded, decided) ||
				n == 1 && !unsignedIndex(ops, i, code, pc, arch) {
				break
			}
			t = boundsTrace{regs: t.regs}
			loaded, decided = 0, false
			if shortReturn(ops, next) {
				taken = next + 3
				next = taken - 1
			}
			continue
		}
		element := in.mem && in.load && t.element(in)
		if in.kind == boundsReject || !t.step(in) {
			break
		}
		if t.mask != 0 && t.pc == 0 {
			t.pc = op.pc
		}
		if !op.nop {
			decided = shortTest(code[op.pc-pc:], arch, loaded, element)
		}
		if loaded != 0 && (in.dst == loaded || in.pair == loaded) || in.dst != 0 && element {
			loaded = 0
			if element && in.pair == 0 {
				loaded = in.dst
			}
		}
	}
	for _, ref := range tables[min(n, 1):n] {
		refs = appendBounds(refs, ref)
	}
	return refs
}

// In a boolean return expression the second load can be on the taken edge.
// The other path sets the result and jumps past the load. Do not propagate
// the index across a merge with any other predecessor.
func shortReturn(ops []arrayOp, branch int) bool {
	target := branch + 3
	if target >= len(ops) || ops[branch].addr != ops[target].pc || ops[target].kind != arrayAddress ||
		ops[target-1].kind != arrayJump || ops[target-1].addr <= ops[target].pc {
		return false
	}
	for i, op := range ops {
		if i != branch && op.branch && op.addr == ops[target].pc {
			return false
		}
	}
	return true
}

// element reports whether in addresses a static table at the checked index.
func (t *boundsTrace) element(in boundsInst) bool {
	a, b := t.regs[in.base], t.regs[in.index]
	return !a.mixed && !b.mixed && (a.addr != 0 || b.addr != 0) && (a.stride != 0 || b.stride != 0)
}

// unsignedIndex reports whether the compared register cannot have been
// negative without the check: it holds a zero-extended narrow value, or an
// argument about which nothing is known yet.
func unsignedIndex(ops []arrayOp, i int, code []byte, pc uint64, arch string) bool {
	reg := ops[i].base
	if arrayArgument(code[:ops[i].pc-pc], arch, reg) {
		return true
	}
	for k := i; k > max(i-shortCircuitDef, 0) && !ops[k].join; k-- {
		op := ops[k-1]
		if op.kind == arrayAddress {
			if op.dst == reg {
				return false
			}
			continue
		}
		in, _ := boundsDecode(code[op.pc-pc:], op.pc, arch)
		switch {
		case in.kind == boundsReject || in.kind == boundsEnd || in.pair == reg || in.writeback && in.base == reg:
			return false
		case in.dst != reg:
		case in.kind == boundsMove:
			reg = in.src
		case arch == "amd64":
			return zeroExtendX86(code[op.pc-pc:])
		default:
			return zeroExtendARM(arrayLE.Uint32(code[op.pc-pc:]))
		}
	}
	return false
}

// shortBranch reports whether a conditional branch depends on the element only:
// through the flags, or on arm64 by testing its register.
func shortBranch(code []byte, arch string, loaded uint8, decided bool) bool {
	if arch == "amd64" {
		return decided
	}
	ins := arrayLE.Uint32(code)
	if ins&0xff000010 == 0x54000000 { // B.cond
		return decided
	}
	return shortBranchARM(ins, loaded)
}

// shortTest reports whether an instruction sets the flags from the element
// and a constant only. The element may be the memory operand itself.
func shortTest(code []byte, arch string, loaded uint8, element bool) bool {
	if arch == "amd64" {
		return shortTestX86(code, loaded, element)
	}
	return shortTestARM(arrayLE.Uint32(code), loaded)
}

// Match only the frame setup before the comparison, including the arm64
// stack check. Neither sequence touches integer argument registers.
func arrayArgument(prefix []byte, arch string, reg uint8) bool {
	if arch == "amd64" {
		switch reg {
		case 1, 4, 2, 8, 7, 9, 10, 11, 12: // AX, BX, CX, DI, SI, R8-R11
			return string(prefix) == "\x55\x48\x89\xe5" ||
				len(prefix) == 8 && string(prefix[:7]) == "\x55\x48\x89\xe5\x48\x83\xec"
		}
		return false
	}
	return reg > 0 && reg <= 16 && len(prefix) == 24 &&
		arrayLE.Uint32(prefix) == 0xf9400b90 && arrayLE.Uint32(prefix[4:]) == 0xeb3063ff &&
		arrayLE.Uint32(prefix[8:])&0xff00001f == 0x54000009 &&
		arrayLE.Uint32(prefix[12:])&0xffe00fff == 0xf8000ffe &&
		arrayLE.Uint32(prefix[16:]) == 0xf81f83fd && arrayLE.Uint32(prefix[20:]) == 0xd10023fd
}
