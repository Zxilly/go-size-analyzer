package disasm

// maskedIndexX86 returns the offset after the AND, the one-based index
// register, the mask, and the loop multiplier (zero for an entry AND).
func maskedIndexX86(code []byte) (next int, index uint8, mask, factor uint64) {
	switch {
	case code[0] == 0x25: // ANDL imm32, AX
		return 5, 1, uint64(arrayLE.Uint32(code[1:])), 0
	case code[0] == 0x83 && code[1] == 0xe0: // ANDL imm8, AX
		return 3, 1, uint64(int8(code[2])), 0
	case code[0] == 0x48 && code[1] == 0x25:
		return 6, 1, uint64(arrayLE.Uint32(code[2:])), 0
	case string(code[:3]) == "\x48\x83\xe0":
		return 4, 1, uint64(int8(code[3])), 0
	}

	// Go frame setup, possibly reserving stack space for panic arguments.
	if len(code) < 64 || string(code[:4]) != "\x55\x48\x89\xe5" {
		return 0, 0, 0, 0
	}
	i := 4
	if string(code[i:i+3]) == "\x48\x83\xec" {
		i += 4
	}
	// Spill s.Data, test len(s) != 0 && len(s) <= limit. The two-byte
	// path must fall through both branches without touching the input.
	if string(code[i:i+4]) != "\x48\x89\x44\x24" || string(code[i+5:i+9]) != "\x48\x85\xdb\x74" ||
		string(code[i+10:i+13]) != "\x48\x83\xfb" || int8(code[i+13]) < 2 || code[i+14] != 0x7f {
		return 0, 0, 0, 0
	}
	i += 16
	if code[i] == 0x90 {
		i++
	}
	// XORL CX,CX; MOVL seed,DX; JMP compare.
	if string(code[i:i+3]) != "\x31\xc9\xba" {
		return 0, 0, 0, 0
	}
	i += 7
	if code[i] == 0x90 {
		i++
	}
	if code[i] != 0xeb {
		return 0, 0, 0, 0
	}
	body := i + 2 + int(int8(code[i+1])) - 15
	if body < i+2 || body+28 > len(code) {
		return 0, 0, 0, 0
	}
	// MOVBLZX (AX)(CX),SI; XORL SI,DX; IMULL imm,DX,DX;
	// INCQ CX; CMPQ BX,CX; JG body.
	b := code[body:]
	if string(b[:8]) != "\x0f\xb6\x34\x08\x31\xf2\x69\xd2" ||
		string(b[12:20]) != "\x48\xff\xc1\x48\x39\xcb\x7f\xec" {
		return 0, 0, 0, 0
	}
	factor = uint64(arrayLE.Uint32(b[8:]))
	// The hash may be saved in CX or SI for a later probe.
	if b[20] == 0x89 && (b[21] == 0xd1 || b[21] == 0xd6) {
		body += 2
	}
	if factor == 0 || string(code[body+20:body+22]) != "\x81\xe2" {
		return 0, 0, 0, 0
	}
	return body + 26, 3, uint64(arrayLE.Uint32(code[body+22:])), factor
}
