package disasm

const (
	copyLoopBack   = 0xb5ffff78 // CBNZ R24, -5(PC)
	copyLegacyBack = 0x54ffffad // BLE -3(PC)
)

func copyARM(code []byte, pc uint64) []PossibleStr {
	if pc&3 != 0 {
		return nil
	}
	// Both loops end in a branch whose encoding is constant.
	var refs []PossibleStr
	for i := 0; i+4 <= len(code); i += 4 {
		var ref PossibleStr
		var ok bool
		switch arrayLE.Uint32(code[i:]) {
		case copyLoopBack:
			ref, ok = copyARMLoop(code, pc, i)
		case copyLegacyBack:
			ref, ok = copyARMLegacy(code, pc, i)
		default:
			continue
		}
		if ok {
			refs = append(refs, ref)
		}
	}
	return refs
}

// copyWord returns the instruction at offset i, or 0 (UDF) outside the code.
func copyWord(code []byte, i int) uint32 {
	if i < 0 || i+4 > len(code) {
		return 0
	}
	return arrayLE.Uint32(code[i:])
}

// copyARMLoop matches the 64-byte loop whose CBNZ is at offset back:
//
//	MOVD $src, S; MOVD $count, R24
//	loop: two pairs of FLDPQ.P 32(S), (F16, F17); FSTPQ.P (F16, F17), 32(D)
//	SUB $1, R24; CBNZ R24, loop
func copyARMLoop(code []byte, pc uint64, back int) (PossibleStr, bool) {
	var none PossibleStr
	load, store := copyWord(code, back-20), copyWord(code, back-16)
	src, dst := load>>5&31, store>>5&31
	if load != 0xacc14410|src<<5 || store != 0xac814410|dst<<5 ||
		copyWord(code, back-12) != load || copyWord(code, back-8) != store ||
		copyWord(code, back-4) != 0xd1000718 {
		return none, false
	}
	// R24 counts, R25 is scratch, and 31 is SP: none can hold a pointer here.
	if src == dst || src == 24 || src == 25 || src == 31 || dst == 24 || dst == 25 || dst == 31 {
		return none, false
	}
	count, start, ok := copyARMCount(code, back-24)
	if !ok || count == 0 || count > 1<<32 {
		return none, false
	}
	reg, addr, _, ok := copyARMAddress(code, pc, start-4)
	if !ok || reg != src {
		return none, false
	}
	return copyRange(addr, count*64+copyARMTail(code[back+4:], src, dst))
}

// copyARMTail returns the size of the remainder copied after the loop, when S
// addresses the first byte past it. The last pair may overlap copied bytes.
func copyARMTail(code []byte, src, dst uint32) uint64 {
	i, done := 0, uint32(0)
	pair := func(load, store uint32) bool {
		if copyWord(code, i) != load|src<<5 || copyWord(code, i+4) != store|dst<<5 {
			return false
		}
		i += 8
		return true
	}
	if pair(0xad404410, 0xad004410) { // FLDPQ, FSTPQ
		done = 32
	}
	if pair(0x3dc00010|done/16<<10, 0x3d800010|done/16<<10) { // FMOVQ
		done += 16
	}
	if pair(0xf9400019|done/8<<10, 0xf9000019|done/8<<10) { // MOVD via R25
		done += 8
	}
	unscaled := copyWord(code, i) & (511 << 12)
	off := signExtend(unscaled>>12, 9)
	if off > int64(done)-8 && off < int64(done) && pair(0xf8400019|unscaled, 0xf8000019|unscaled) {
		return uint64(off + 8)
	}
	return uint64(done)
}

// copyARMCount evaluates the constant load into R24 that ends at offset last,
// and returns the offset at which it starts.
func copyARMCount(code []byte, last int) (uint64, int, bool) {
	start := last
	for start > last-12 && copyWord(code, start)&0xff80001f == 0xf2800018 { // MOVK
		start -= 4
	}
	ins := copyWord(code, start)
	var value uint64
	switch {
	case ins&0xff80001f == 0xd2800018: // MOVZ
		value = uint64(ins>>5&0xffff) << ((ins >> 21 & 3) * 16)
	case ins&0xff8003ff == 0xb20003f8: // ORR $imm, ZR
		var ok bool
		if value, ok = armLogicalImmediate(ins); !ok {
			return 0, 0, false
		}
	default:
		return 0, 0, false
	}
	for i := start + 4; i <= last; i += 4 {
		ins := copyWord(code, i)
		shift := (ins >> 21 & 3) * 16
		value = value&^(0xffff<<shift) | uint64(ins>>5&0xffff)<<shift
	}
	return value, start, true
}

// copyARMAddress evaluates the static address load that ends at offset last,
// and returns its register and starting offset. External linkers may relax
// ADRP and ADD to an ADR next to a NOP.
func copyARMAddress(code []byte, pc uint64, last int) (reg uint32, addr uint64, start int, ok bool) {
	const nop = 0xd503201f
	ins, prev := copyWord(code, last), copyWord(code, last-4)
	if ins&0xffc00000 == 0x91000000 { // ADD $imm, R, R
		reg = ins & 31
		if ins>>5&31 != reg || prev&0x9f00001f != 0x90000000|reg {
			return 0, 0, 0, false
		}
		page := (pc + uint64(last-4)) &^ 4095
		return reg, page + uint64(copyARMDisp(prev)<<12) + uint64(ins>>10&4095), last - 4, true
	}
	at := last
	start = last
	if ins == nop {
		ins, at, start = prev, last-4, last-4
	} else if prev == nop {
		start = last - 4
	}
	if ins&0x9f000000 != 0x10000000 { // ADR
		return 0, 0, 0, false
	}
	return ins & 31, pc + uint64(at) + uint64(copyARMDisp(ins)), start, true
}

// copyARMDisp returns the signed immediate of ADR or ADRP.
func copyARMDisp(ins uint32) int64 {
	return signExtend(ins>>5&0x7ffff<<2|ins>>29&3, 21)
}

// copyARMLegacy matches the 16-byte loop of older releases, such as Go 1.23,
// whose BLE is at offset back. E is the address of the last 16 bytes to copy:
//
//	MOVD $src, R16; MOVD $src+size-16, E
//	loop: LDP.P 16(R16), (R25, R27); STP.P (R25, R27), 16(R17); CMP E, R16; BLE loop
//
// The compiler copies a size%16 remainder separately, with a static load.
func copyARMLegacy(code []byte, pc uint64, back int) (PossibleStr, bool) {
	var none PossibleStr
	cmp := copyWord(code, back-4)
	bound := cmp >> 16 & 31
	if copyWord(code, back-12) != 0xa8c16e19 || copyWord(code, back-8) != 0xa8816e39 || cmp != 0xeb00021f|bound<<16 {
		return none, false
	}
	switch bound {
	case 16, 17, 25, 27, 31: // written by the loop, or ZR
		return none, false
	}
	reg, end, start, ok := copyARMAddress(code, pc, back-16)
	if !ok || reg != bound {
		return none, false
	}
	reg, addr, _, ok := copyARMAddress(code, pc, start-4)
	if !ok || reg != 16 || end < addr || (end-addr)%16 != 0 || end >= 1<<63 {
		return none, false
	}
	return copyRange(addr, end-addr+16)
}
