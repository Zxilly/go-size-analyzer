package disasm

// StaticAddresses visits directly materialized addresses in a short function.
// An address alone gives no size. The caller must validate the pointed-to data.
func StaticAddresses(code []byte, pc uint64, arch string, visit func(addr, at uint64)) {
	if len(code) == 0 || len(code) > descriptorCodeLimit || pc+uint64(len(code)) < pc {
		return
	}
	f := acquireDescriptorFlow()
	defer f.release()
	switch arch {
	case "amd64":
		if !descriptorDecodeX86(f, code, pc) {
			return
		}
	case "arm64":
		if !descriptorDecodeA64(f, code, pc) {
			return
		}
	default:
		return
	}
	for i, op := range f.ops {
		if op.kind != descriptorAddress {
			continue
		}
		addr := op.value
		if arch == "arm64" && arrayLE.Uint32(code[op.offset:])>>31 != 0 {
			// ADRP supplies the page only. Require the matching ADD.
			if i+1 >= len(f.ops) {
				continue
			}
			add := f.ops[i+1]
			if add.kind != descriptorCopy || add.src != op.dst || add.value >= 4096 || addr+add.value < addr {
				continue
			}
			addr += add.value
		}
		visit(addr, pc+uint64(op.offset))
	}
}
