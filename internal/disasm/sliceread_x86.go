package disasm

// sliceReadCandidateX86 looks for operands naming two adjacent static words.
// Bytes inside other instructions may match; the decoder settles it.
func sliceReadCandidateX86(code []byte, pc uint64, header func(uint64) bool) bool {
	var found [64]uint64
	n := 0
	for i := 2; i+5 <= len(code); i++ {
		// REX.W, then MOV or CMP, then ModRM for disp32(IP).
		if code[i]&0xc7 != 5 || code[i-2]&0xfb != 0x48 || code[i-1] != 0x8b && code[i-1] != 0x3b && code[i-1] != 0x39 {
			continue
		}
		addr := pc + uint64(i+5) + uint64(int32(arrayLE.Uint32(code[i+1:])))
		// Only retain plausible data or length loads. Long initializers
		// can otherwise fill the buffer with unrelated globals.
		if header != nil && !header(addr) && !header(addr-8) {
			continue
		}
		for _, old := range found[:n] {
			if old == addr+8 || addr == old+8 {
				return true
			}
		}
		if n == len(found) {
			return true
		}
		found[n] = addr
		n++
	}
	return false
}
