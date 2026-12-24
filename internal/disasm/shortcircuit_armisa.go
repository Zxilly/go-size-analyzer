package disasm

// shortBranchARM matches CBZ, CBNZ, TBZ and TBNZ on the element.
func shortBranchARM(code []byte, arch string, loaded uint8) bool {
	if arch != "arm64" || loaded == 0 {
		return false
	}
	ins := arrayLE.Uint32(code)
	return ins&0x7c000000 == 0x34000000 && uint8(ins&31)+1 == loaded
}

// shortTestARM matches CMP and CMPW of the element with an immediate.
func shortTestARM(ins uint32, loaded uint8) bool {
	return loaded != 0 && ins&0x7f80001f == 0x7100001f && uint8(ins>>5&31)+1 == loaded
}

// zeroExtendARM matches the zero-extending integer loads narrower than 64 bits
// and MOVBU, MOVHU and MOVWU between registers. MOVWU may be UBFX or MOV Wd, Wm.
func zeroExtendARM(ins uint32) bool {
	if ins&0x3e000000 == 0x38000000 {
		return ins>>30 != 3 && ins>>22&3 == 1
	}
	if ins&0xffe0ffe0 == 0x2a0003e0 {
		return true
	}
	switch ins & 0xfffffc00 {
	case 0xd3401c00, 0xd3403c00, 0xd3407c00, 0x53001c00, 0x53003c00:
		return true
	}
	return false
}
