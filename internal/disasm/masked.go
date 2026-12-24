package disasm

// maskedArray requires an input that can reach every index, not just an
// AND instruction. In particular a mask after a branch can be wider than
// the array. Only follow a leaf's first argument or an entry byte loop.
func maskedArray(code []byte, pc uint64, arch string) (PossibleStr, bool) {
	var none PossibleStr
	if len(code) < 14 || pc+uint64(len(code)) < pc {
		return none, false
	}
	var at int
	var index uint8
	var mask, factor uint64
	switch arch {
	case "amd64":
		at, index, mask, factor = maskedIndexX86(code)
	case "arm64":
		at, index, mask, factor = maskedIndexARM(code)
	default:
		return none, false
	}
	if index == 0 || mask < 3 || mask >= boundsCount || mask&(mask+1) != 0 {
		return none, false
	}
	base, n := boundsDecode(code[at:], pc+uint64(at), arch)
	if base.kind != boundsAddress || base.dst == 0 || base.dst == index {
		return none, false
	}
	at += n
	if arch == "arm64" {
		add, size := boundsDecode(code[at:], pc+uint64(at), arch)
		if add.kind != boundsOffset || add.dst != base.dst || add.src != base.dst {
			return none, false
		}
		base.imm += add.imm
		at += size
	}
	load, n := boundsDecode(code[at:], pc+uint64(at), arch)
	if !load.mem || !load.load || load.opaque || load.writeback || load.disp != 0 ||
		load.index != index || load.base != base.dst || load.width == 0 || load.times != load.width {
		return none, false
	}
	if factor == 0 {
		// The leaf returns the value without further conditional paths.
		tail := code[at+n:]
		if load.dst != 1 || arch == "amd64" && (len(tail) < 1 || tail[0] != 0xc3) ||
			arch == "arm64" && (len(tail) < 4 || arrayLE.Uint32(tail) != 0xd65f03c0) {
			return none, false
		}
	} else if !maskedByteDomain(mask, factor) {
		return none, false
	}
	width := uint64(load.width)
	size := width * (mask + 1)
	if base.imm == 0 || base.imm%width != 0 || base.imm+size < base.imm {
		return none, false
	}
	return PossibleStr{Addr: base.imm, Size: size, Array: true, PC: pc + uint64(at)}, true
}

// For h = (h ^ byte) * factor, consider just inputs of length two.
// The first byte freely selects the low byte x. The high bits of h*factor
// are then a constant plus (x*factor)>>8. If these cover all high residues
// modulo mask+1, the second byte can select the remaining low bits freely.
// An odd final multiplier permutes those residues. Bound the test to one
// word and 256 steps independently of the program's loop count.
func maskedByteDomain(mask, factor uint64) bool {
	if factor&1 == 0 || mask >= 1<<14 {
		return false
	}
	high := mask >> 8
	var seen uint64
	for x := range uint64(256) {
		seen |= 1 << (x * factor >> 8 & high)
	}
	return seen == uint64(1)<<(high+1)-1
}
