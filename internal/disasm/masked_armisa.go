package disasm

func maskedIndexARM(code []byte) (next int, index uint8, mask, factor uint64) {
	ins := arrayLE.Uint32(code)
	at := 0
	if ins&0x7f8003e0 != 0x12000000 { // AND immediate from R0
		if len(code) < 112 || ins != 0xf9400b90 {
			return 0, 0, 0, 0
		}
		factor = maskedLoopARM(code)
		at = 108
		ins = arrayLE.Uint32(code[at:])
		if factor == 0 || ins&0x7f8003e0 != 0x12000060 { // AND immediate from R3
			return 0, 0, 0, 0
		}
	}
	mask, ok := armLogicalImmediate(ins)
	if !ok || ins&31 == 31 {
		return 0, 0, 0, 0
	}
	return at + 4, uint8(ins&31) + 1, mask, factor
}

func maskedLoopARM(code []byte) uint64 {
	u := func(i int) uint32 { return arrayLE.Uint32(code[i*4:]) }
	// Stack guard and frame setup, then spill s.Data.
	if u(1) != 0xeb3063ff || u(2)&0xff00001f != 0x54000009 ||
		u(3)&0xffe00fff != 0xf8000ffe || u(4) != 0xf81f83fd ||
		u(5) != 0xd10023fd || u(6)&0xffc003ff != 0xf90003e0 {
		return 0
	}
	// CBZ R1; CMP limit,R1; BGT; NOP. A length of two falls through.
	if u(7)&0xff00001f != 0xb4000001 || u(8)&0xffc003ff != 0xf100003f ||
		u(8)>>10&4095 < 2 || u(9)&0xff00001f != 0x5400000c || u(10) != 0xd503201f {
		return 0
	}
	// MOVD ZR,R2; MOVN/MOVZ and MOVK initialize R3; JMP compare.
	if u(11) != 0xaa1f03e2 || u(12)&0xbfe0001f != 0x92800003 ||
		u(13)&0xffe0001f != 0xf2a00003 || u(14) != 0x1400000b {
		return 0
	}
	// MOVBU (R0)(R2),R4; EOR R4,R3,R4; MOVZ/MOVK factor,R5;
	// MULW R5,R4,R3; ADD $1,R2; CMP R2,R1; BGT body.
	if u(19) != 0x38626804 || u(20) != 0xca040064 || u(21)&0xffe0001f != 0xd2800005 ||
		u(22)&0xffe0001f != 0xf2a00005 || u(23) != 0x1b057c83 || u(24) != 0x91000442 ||
		u(25) != 0xeb02003f || u(26) != 0x54ffff2c {
		return 0
	}
	return uint64(u(21)>>5&0xffff | (u(22)>>5&0xffff)<<16)
}
