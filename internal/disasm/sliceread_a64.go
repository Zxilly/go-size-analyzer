package disasm

// sliceReadShift remembers dst = src >> n while both registers are unchanged.
// A binary search on arm64 checks src>>n in the comparison itself, but indexes
// with dst.
type sliceReadShift struct {
	dst, src, n uint32
	arithmetic  bool
	ok          bool
}

func (s *sliceReadShift) update(code []byte, writes uint32) {
	if s.ok && writes&(1<<s.dst|1<<s.src) != 0 {
		s.ok = false
	}
	ins := arrayLE.Uint32(code)
	logical := ins&0xffc0fc00 == 0xd340fc00 // LSR Xd, Xn, #n
	if !logical && ins&0xffc0fc00 != 0x9340fc00 {
		return // not ASR either
	}
	dst, src := ins&31, ins>>5&31
	if dst != src && dst != 31 && src != 31 {
		*s = sliceReadShift{dst: dst, src: src, n: ins >> 16 & 63, arithmetic: !logical, ok: true}
	}
}

// compare handles CMP Xn, Xm, LSR or ASR #n if the shifted value is known.
func (s *sliceReadShift) compare(t *sliceTracker, code []byte) bool {
	ins := arrayLE.Uint32(code)
	logical := ins&0xffe0001f == 0xeb40001f
	if !s.ok || !logical && ins&0xffe0001f != 0xeb80001f || logical == s.arithmetic || ins>>16&31 != s.src || ins>>10&63 != s.n {
		return false
	}
	t.compare(t.zeroA64(ins>>5&31), t.get(int(s.dst)))
	return true
}

// sliceReadCandidateA64 looks for loads of adjacent words based on ADRP.
// Filter direct loads by address, then compare word offsets modulo the page
// size so a pair can cross a page. Dataflow verifies the actual addresses.
func sliceReadCandidateA64(code []byte, pc uint64, header func(uint64) bool) bool {
	var loads [8]uint64
	page, at := uint32(32), 0
	var base uint64
	var knownAt int
	for i := 0; i+4 <= len(code); i += 4 {
		ins := arrayLE.Uint32(code[i:])
		switch {
		case ins&0x9f000000 == 0x90000000:
			page, at = ins&31, i
			knownAt = i + 4
			offset := signExtend(((ins>>5)&0x7ffff)<<2|((ins>>29)&3), 21) << 12
			base = ((pc + uint64(i)) &^ 4095) + uint64(offset)
		case i-at > 12 || ins>>5&31 != page:
		case i == at+4 && ins&0xffc00000 == 0x91000000 && ins&31 == page:
			// Go also materializes a global with ADRP; ADD before LDP.
			base += uint64(ins >> 10 & 4095)
			knownAt = i + 4
		case ins&0xffc00000 == 0xa9400000: // LDP Xt1, Xt2, [Xn]
			// Leave untracked register adjustments to the full decoder.
			if header == nil || i != knownAt || header(base+uint64(signExtend(ins>>15&127, 7)*8)) {
				return true
			}
		case ins&0xffc00000 == 0xf9400000: // LDR Xt, [Xn]
			addr := base + uint64(ins>>10&4095)*8
			if header != nil && i == knownAt && !header(addr) && !header(addr-8) {
				continue
			}
			word := (ins >> 10) & 511
			lo, hi := (word-1)&511, (word+1)&511
			if loads[lo/64]&(1<<(lo%64)) != 0 || loads[hi/64]&(1<<(hi%64)) != 0 {
				return true
			}
			loads[word/64] |= 1 << (word % 64)
		default:
		}
	}
	return false
}

// sliceReadPair records both halves of LDP Wt1, Wt2 and LDPSW with a plain
// offset, which sliceStepA64 only treats as register writes.
func sliceReadPair(t *sliceTracker, code []byte) {
	ins := arrayLE.Uint32(code)
	if ins&0xbfc00000 != 0x29400000 {
		return
	}
	at := t.sum(t.get(int(ins>>5&31)), sliceConst(uint64(signExtend(ins>>15&0x7f, 7))*4), 1)
	t.access(at, 4)
	t.access(t.sum(at, sliceConst(4), 1), 4)
}
