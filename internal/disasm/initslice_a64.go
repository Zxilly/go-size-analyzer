package disasm

// zeroA64 reads a register in encodings where number 31 is the zero register.
func (t *sliceTracker) zeroA64(r uint32) sliceValue {
	if r == 31 {
		return sliceValue{}
	}
	return t.get(int(r))
}

func sliceStepA64(t *sliceTracker, code []byte, pc uint64, writes uint32) {
	ins := arrayLE.Uint32(code)
	rd, rn, rm := ins&31, ins>>5&31, ins>>16&31
	page := uint64(signExtend((ins>>5&0x7ffff)<<2|ins>>29&3, 21))
	imm12 := uint64(ins>>10&0xfff) << ((ins >> 22 & 1) * 12)
	imm6 := ins >> 10 & 63
	half := (ins >> 21 & 3) * 16
	move := uint64(ins>>5&0xffff) << half

	var result sliceValue
	switch {
	case ins == 0xd503201f: // NOP
		return
	case ins&0x9f000000 == 0x90000000: // ADRP
		result = sliceConst(pc&^0xfff + page<<12)
	case ins&0x9f000000 == 0x10000000: // ADR
		result = sliceConst(pc + page)
	case ins&0xff800000 == 0x91000000 && rd != 31: // ADD Xd, Xn, #imm
		result = t.sum(t.get(int(rn)), sliceConst(imm12), 1)
	case ins&0xff800000 == 0xd1000000 && rd != 31: // SUB Xd, Xn, #imm
		result = t.sum(t.get(int(rn)), sliceConst(imm12), ^uint64(0))
	case ins&0xffe00000 == 0x8b000000: // ADD Xd, Xn, Xm, LSL #imm
		result = t.sum(t.zeroA64(rn), t.zeroA64(rm), 1<<imm6)
	case ins&0xffe00000 == 0xcb000000: // SUB Xd, Xn, Xm, LSL #imm
		result = t.sum(t.zeroA64(rn), t.zeroA64(rm), -(uint64(1) << imm6))
	case ins&0xffe0ffe0 == 0xaa0003e0: // MOV Xd, Xm
		result = t.zeroA64(rm)
	case ins&0xff800000 == 0xd2800000, ins&0xffc00000 == 0x52800000: // MOVZ
		result = sliceConst(move)
	case ins&0xff800000 == 0x92800000: // MOVN Xd
		result = sliceConst(^move)
	case ins&0xff800000 == 0xf2800000 && t.zeroA64(rd).constant(): // MOVK Xd
		result = sliceConst(t.zeroA64(rd).c&^(uint64(0xffff)<<half) | move)
	case ins&0x7f8003e0 == 0x320003e0 && rd != 31: // MOV Rd, #bitmask
		v, ok := armLogicalImmediate(ins)
		if !ok {
			t.forget(writes)
			return
		}
		result = sliceConst(v)
	case ins&0xffc00000 == 0xd3400000 && imm6 != 63 && ins>>16&63 == imm6+1: // LSL Xd, Xn, #imm
		result = t.sum(sliceValue{}, t.zeroA64(rn), 1<<(63-imm6))
	case ins&0xffe08000 == 0x9b000000: // MADD Xd, Xn, Xm, Xa
		x, y := t.zeroA64(rn), t.zeroA64(rm)
		if x.constant() {
			x, y = y, x
		}
		if !y.constant() {
			t.forget(writes)
			return
		}
		result = t.sum(t.zeroA64(ins>>10&31), x, y.c)
	case ins&0xffe0001f == 0xeb00001f: // CMP Xn, Xm, LSL #imm
		t.compare(t.zeroA64(rn), t.sum(sliceValue{}, t.zeroA64(rm), 1<<imm6))
		return
	case ins&0xff80001f == 0xf100001f: // CMP Xn, #imm
		t.compare(t.get(int(rn)), sliceConst(imm12))
		return
	case ins&0x0a000000 == 0x08000000:
		t.memoryA64(ins, writes)
		return
	default:
		t.forget(writes)
		return
	}
	if rd != 31 {
		t.regs[rd] = result
	}
}

// memoryA64 handles the addressing modes that the compiler uses. Other loads
// and stores only invalidate the registers they may change.
func (t *sliceTracker) memoryA64(ins, writes uint32) {
	size, opc, vector := ins>>30, ins>>22&3, ins>>26&1 != 0
	n, load, count := uint64(1)<<size, opc != 0, 1
	if vector {
		load = opc&1 != 0
		if opc&2 != 0 {
			n = 16
		}
	}
	base := t.get(int(ins >> 5 & 31))
	at := base
	switch {
	case ins&0x3b000000 == 0x39000000: // unsigned offset
		at = t.sum(base, sliceConst(uint64(ins>>10&0xfff)*n), 1)
	case ins&0x3b200000 == 0x38000000: // unscaled, post-index, pre-index
		if ins>>10&3 != 1 {
			at = t.sum(base, sliceConst(uint64(signExtend(ins>>12&0x1ff, 9))), 1)
		}
	case ins&0x3b200c00 == 0x38200800: // register offset
		k := uint64(1)
		if ins>>12&1 != 0 {
			k = n
		}
		at = t.sum(base, t.zeroA64(ins>>16&31), k)
		if ins>>13&7 != 3 {
			at = t.opaque() // extended from 32 bits
		}
	case ins&0x3a000000 == 0x28000000 && (size == 0 || size == 2 || vector && size == 1): // pairs
		load, count, n = ins>>22&1 != 0, 2, 4<<size
		if !vector && size == 2 {
			n = 8
		}
		if ins>>23&3 != 1 {
			at = t.sum(base, sliceConst(uint64(signExtend(ins>>15&0x7f, 7))*n), 1)
		}
	default:
		t.forget(writes)
		return
	}
	if count == 1 && !vector && size == 3 && opc >= 2 { // PRFM
		return
	}

	word := n == 8 && !vector
	registers := [2]uint32{ins & 31, ins >> 10 & 31}
	var values [2]sliceValue
	for i, reg := range registers[:count] {
		from := t.sum(at, sliceConst(n), uint64(i))
		t.access(from, n)
		switch {
		case load && word:
			values[i] = t.load(from)
		case load:
		case word:
			t.store(from, t.zeroA64(reg), n)
		default:
			t.store(from, t.opaque(), n)
		}
	}
	compared := t.compared
	t.forget(writes)
	t.compared = compared // loads and stores keep the flags
	for i, reg := range registers[:count] {
		if load && word && reg != 31 {
			t.regs[reg] = values[i]
		}
	}
}
