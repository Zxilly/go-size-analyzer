package disasm

// MapPointerStore identifies a global pointer copied into the result of
// runtime.mapassign_faststr. Type is the map descriptor, not the value type.
type MapPointerStore struct {
	Type, Slot uint64
}

// MapPointerStores follows the register ABI used in generated map literals.
// A map assignment is useful only if the type argument is known on every
// incoming path and the returned slot receives the unmodified global load.
func (e *Extractor) MapPointerStores(start, end uint64) []MapPointerStore {
	if start < e.textStart || end > e.textEnd || start >= end {
		return nil
	}
	return mapPointerStores(e.text[start-e.textStart:end-e.textStart], start, e.goarch, e.runtimeCalls)
}

func mapPointerStores(code []byte, pc uint64, arch string, calls map[uint64]string) []MapPointerStore {
	if len(code) == 0 || len(code) > descriptorCodeLimit || pc+uint64(len(code)) < pc || len(calls) == 0 {
		return nil
	}
	decode := descriptorDecodeX86
	switch arch {
	case "amd64":
	case "arm64":
		decode = descriptorDecodeA64
	default:
		return nil
	}
	f, ok := descriptorBuffers.Get().(*descriptorFlow)
	if !ok {
		f = new(descriptorFlow)
	}
	defer f.release()
	f.reset()
	if !decode(f, code, pc) || !f.link(uint64(len(code)), pc, calls, arch) || f.indirect {
		return nil
	}
	f.budget = 16*len(f.ops) + 1024
	var result []MapPointerStore
	for i, op := range f.ops {
		if op.kind != descriptorCall || calls[op.value] != "mapassign_faststr" {
			continue
		}
		// AX on amd64 and R0 on arm64 carry the type and then the result.
		typ, ok := f.resolve(i, 0)
		if !ok {
			continue
		}
		if slot, ok := f.mapPointerStore(code, pc, arch, i+1, calls); ok {
			result = append(result, MapPointerStore{Type: typ, Slot: slot})
		}
	}
	return result
}

func (f *descriptorFlow) mapPointerStore(code []byte, pc uint64, arch string, i int, calls map[uint64]string) (uint64, bool) {
	ops := f.ops
	if i+2 >= len(ops) || ops[i].entry != 0 {
		return 0, false
	}
	// Go 1.25 emits a nil check of the returned slot before the load.
	b := code[ops[i].offset:ops[i+1].offset]
	if arch == "amd64" && len(b) == 2 && b[0] == 0x84 && b[1] == 0x00 ||
		arch == "arm64" && arrayLE.Uint32(b) == 0x3980001b {
		i++
		if ops[i].entry != 0 {
			return 0, false
		}
	}
	var slot uint64
	var reg uint8
	if arch == "amd64" {
		// MOVQ global(IP), R
		b := code[ops[i].offset:ops[i+1].offset]
		if len(b) != 7 || b[0]&^4 != 0x48 || b[1] != 0x8b || b[2]&0xc7 != 5 {
			return 0, false
		}
		reg = b[2]>>3&7 | (b[0]&4)<<1
		slot = pc + uint64(ops[i+1].offset) + uint64(int32(arrayLE.Uint32(b[3:])))
	} else {
		// ADRP page, Xn followed by LDR Xt, [Xn, #off].
		page := ops[i]
		i++
		load := arrayLE.Uint32(code[ops[i].offset:])
		if page.kind != descriptorAddress || page.dst == 0 || ops[i].entry != 0 || load&0xffc00000 != 0xf9400000 || uint8(load>>5&31) != page.dst {
			return 0, false
		}
		slot = page.value + uint64(load>>10&4095)*8
		reg = uint8(load & 31)
	}
	if reg == 0 || reg == 31 || slot == 0 {
		return 0, false
	}

	// The last insertion may share a barrier with publishing the map.
	// All paths must stay between this load and a common store, with no
	// other entry, no loops, and both the slot and the value preserved.
	var target uint64
	barrier := false
	for j := i + 1; j < min(i+18, len(ops)); j++ {
		op := ops[j]
		if op.entry != 0 {
			for _, edge := range f.edges[op.entry-1:] {
				if edge.target != op.offset {
					break
				}
				if int(edge.source) <= i || int(edge.source) >= j {
					return 0, false
				}
			}
			if barrier && pc+uint64(op.offset) == target {
				b := code[op.offset:]
				if arch == "arm64" {
					// STR Xt, [X0]
					return slot, arrayLE.Uint32(b) == 0xf9000000|uint32(reg)
				}
				// MOVQ R, (AX)
				return slot, len(b) >= 3 && b[0] == 0x48|(reg>>3)<<2 && b[1] == 0x89 && b[2] == (reg&7)<<3
			}
		}
		if op.writes&(1|1<<reg) != 0 {
			return 0, false
		}
		switch op.kind {
		case descriptorBranch, descriptorJump:
			if op.value <= pc+uint64(op.offset) {
				return 0, false
			}
			target = max(target, op.value)
		case descriptorPlain, descriptorAddress, descriptorNop:
			if op.kind == descriptorPlain && target != 0 && isWriteBarrier(calls[op.value]) {
				barrier = true
			}
		default:
			return 0, false
		}
	}
	return 0, false
}
