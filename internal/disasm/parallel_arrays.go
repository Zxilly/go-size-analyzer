package disasm

// parallelArrays recognizes a single bounds check followed by reads of
// several arrays at the same index. The check only proves a common prefix:
// a table may have additional elements that this function never reads.
//
// Require the index to be an unmodified argument at entry. If it is derived
// (for example i%5), the compiler may have eliminated a smaller bound that
// does not follow from this check alone. See readBoth in the compiler tests.
func parallelArrays(refs []PossibleStr, ops []arrayOp, i int, code []byte, pc uint64, arch string) []PossibleStr {
	cmp := ops[i]
	if cmp.kind != arrayCmpN || cmp.addr < 2 || cmp.addr > boundsCount ||
		ops[i+1].kind != arrayHS || ops[i+1].join || cmp.join ||
		!arrayArgument(code[:cmp.pc-pc], arch, cmp.base) {
		return refs
	}
	var tables [8]PossibleStr
	n := 0
	var addr arrayOp
	for _, op := range ops[i+2 : min(len(ops), i+2+boundsWindow)] {
		if op.join || op.branch || op.kind == arrayCall {
			break
		}
		if op.kind == arrayAddress && op.dst != 0 && op.dst != cmp.base {
			addr = op
			continue
		}
		in, _ := boundsDecode(code[op.pc-pc:], op.pc, arch)
		if in.kind == boundsReject || in.kind == boundsEnd || in.writeback {
			break
		}
		if in.mem {
			if !in.load || in.opaque || in.disp != 0 || in.index != cmp.base || in.base != addr.dst ||
				addr.addr == 0 || in.width == 0 || in.times != in.width {
				break
			}
			size := cmp.addr * uint64(in.width)
			if size > boundsSize || addr.addr+size < addr.addr {
				return refs
			}
			for _, prev := range tables[:n] {
				if prev.Addr < addr.addr+size && addr.addr < prev.Addr+prev.Size {
					return refs
				}
			}
			tables[n] = PossibleStr{Addr: addr.addr, Size: size, Array: true, PC: op.pc}
			n++
		}
		if n == len(tables) || in.dst == cmp.base || in.pair == cmp.base {
			break
		}
		addr = arrayOp{}
	}
	if n >= 2 {
		for _, ref := range tables[:n] {
			refs = appendBounds(refs, ref)
		}
	}
	return refs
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
