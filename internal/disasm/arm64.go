package disasm

import (
	"encoding/binary"
	mathbits "math/bits"
)

var arm64ABI = [...]int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}

func signExtend(v uint32, bits uint) int64 { return int64(int32(v<<(32-bits)) >> (32 - bits)) }

// armLogicalImmediate decodes the N:immr:imms field used by ORR and AND.
// Direct decoding keeps the hot loop free of the global coverage writes
// made by arm64asm.Decode. Each element is a rotated run of ones.
func armLogicalImmediate(ins uint32) (uint64, bool) {
	n, rotation, end := ins>>22&1, ins>>16&63, ins>>10&63
	length := mathbits.Len32(n<<6 | (^end & 63))
	if length < 2 || (ins>>31 == 0 && n != 0) {
		return 0, false
	}
	width := uint32(1) << (length - 1)
	ones := (end & (width - 1)) + 1
	if ones == width {
		return 0, false
	}
	value := (uint64(1) << ones) - 1
	for w := width; w < 64; w *= 2 {
		value |= value << w
	}
	value = mathbits.RotateLeft64(value, -int(rotation))
	if ins>>31 == 0 {
		value &= 0xffffffff
	}
	return value, true
}

func extractArm64(code []byte, pc uint64) []PossibleStr {
	return extractArm64WithCalls(code, pc, nil, nativeCalls{})
}

func extractArm64WithCalls(code []byte, pc uint64, calls barrierCalls, mem nativeCalls) []PossibleStr {
	s := newWordTracker()
	var barrierEnd uint64
	for len(code) >= 4 {
		s.clock++
		if pc == barrierEnd {
			s.endBarrier(1<<16 | 1<<17 | 1<<25 | 1<<30)
			barrierEnd = 0
		}
		bits := binary.LittleEndian.Uint32(code)
		rd, rn := int(bits&31), int((bits>>5)&31)
		captureARM64Load(&s, bits)
		switch {
		case bits&0x7f000000 == 0x34000000: // CBZ skipping a bounded write-barrier block
			distance := signExtend((bits>>5)&0x7ffff, 19) * 4
			if distance > 4 && distance <= int64(len(code)) && armBarrierBlock(code[4:distance], pc+4, calls) {
				s.beginBarrier()
				barrierEnd = pc + uint64(distance)
			} else {
				s.reset()
			}
		case bits&0x7c000000 == 0x14000000: // B or BL
			target := pc + uint64(signExtend(bits&0x3ffffff, 26)*4)
			s.dictionaryOperand(arm64ABI[:], target, mem)
			if bits>>31 != 0 && target != 0 && (target == mem.equal || target == mem.move) {
				s.memoryOperands(arm64ABI[:], target == mem.move)
			}
			if bits>>31 != 0 && barrierEnd > pc && calls[target] {
				s.regs = [32]trackedWord{}
			} else {
				s.reset()
			}
		case bits&0x9f000000 == 0x90000000: // ADRP
			offset := signExtend(((bits>>5)&0x7ffff)<<2|((bits>>29)&3), 21) << 12
			s.set(rd, trackedWord{kind: wordAddress, value: (pc &^ 0xfff) + uint64(offset)})
		case bits&0x9f000000 == 0x10000000: // ADR
			offset := signExtend(((bits>>5)&0x7ffff)<<2|((bits>>29)&3), 21)
			s.set(rd, trackedWord{kind: wordAddress, value: pc + uint64(offset)})
		case bits&0xff800000 == 0x91000000: // ADD Xd, Xn, #imm
			w := s.get(rn)
			if w.kind == wordAddress || w.kind == wordConstant {
				w.value += uint64((bits>>10)&0xfff) << (((bits >> 22) & 1) * 12)
			} else {
				w = trackedWord{}
			}
			s.set(rd, w)
		case bits&0xffc00000 == 0x52c00000 || bits&0xffc00000 == 0x72c00000:
			s.reset() // A 32-bit wide move cannot shift by 32 or 48.
		case bits&0x7f800000 == 0x52800000: // MOVZ
			s.set(rd, trackedWord{kind: wordConstant, value: uint64((bits>>5)&0xffff) << (((bits >> 21) & 3) * 16)})
		case bits&0x7f800000 == 0x72800000: // MOVK
			w := s.get(rd)
			if w.kind == wordConstant {
				shift := ((bits >> 21) & 3) * 16
				w.value = w.value&^(uint64(0xffff)<<shift) | uint64((bits>>5)&0xffff)<<shift
			} else {
				w = trackedWord{}
			}
			s.set(rd, w)
		case bits&0xffc00000 == 0xf9400000: // LDR Xt, [Xn,#imm]
			w := s.get(rn)
			if w.kind == wordAddress {
				w = trackedWord{kind: wordLoad, value: w.value + uint64((bits>>10)&0xfff)*8}
			} else {
				w = trackedWord{}
			}
			s.set(rd, w)
		case bits&0xffc00000 == 0xb9400000: // LDR Wt does not alter stored object fields.
			s.set(rd, trackedWord{})
		case bits&0xffc00000 == 0x39400000 || bits&0xffc00000 == 0x79400000:
			s.set(rd, trackedWord{}) // LDRB/LDRH
		case bits&0x3fc00000 == 0x3d400000 || bits&0xffc00000 == 0x3dc00000:
			// Unsigned-offset SIMD loads do not write integer registers.
		case bits&0xffc00000 == 0xa9400000: // LDP Xt1, Xt2, [Xn,#imm]
			base := s.get(rn)
			w := trackedWord{}
			if base.kind == wordAddress {
				w = trackedWord{kind: wordLoad, value: base.value + uint64(signExtend((bits>>15)&127, 7)*8)}
			}
			s.set(rd, w)
			if w.kind != wordUnknown {
				w.value += 8
			}
			second := int((bits >> 10) & 31)
			s.set(second, w)
			// Both destinations must be updated before looking for pairs.
			s.registerPairs(arm64ABI[:], second)
		case bits&0xffc00000 == 0xad400000: // LDP Qt1, Qt2: static aggregate copy
			base := s.get(rn)
			if base.kind == wordAddress {
				addr := base.value + uint64(signExtend((bits>>15)&127, 7)*16)
				s.result[PossibleStr{Addr: addr, Header: true}] = struct{}{}
				s.result[PossibleStr{Addr: addr + 16, Header: true}] = struct{}{}
			}
		case bits&0xffc00000 == 0xf9000000: // STR Xt, [Xn,#imm]
			if barrierEnd <= pc || rn != 25 {
				s.store(rn, int64((bits>>10)&0xfff)*8, s.get(rd))
			}
		case bits&0xffc00000 == 0xa9000000: // STP Xt1, Xt2, [Xn,#imm]
			offset := signExtend((bits>>15)&127, 7) * 8
			s.store(rn, offset, s.get(rd))
			s.store(rn, offset+8, s.get(int((bits>>10)&31)))
		case bits&0xffe0ffe0 == 0xaa0003e0: // MOV Xd, Xm (ORR Xd, XZR, Xm)
			s.set(rd, s.get(int(bits>>16&31)))
		case bits&0x7f800000 == 0x32000000: // ORR immediate, including MOV
			w := trackedWord{}
			if value, valid := armLogicalImmediate(bits); valid && rn == 31 {
				w = trackedWord{kind: wordConstant, value: value}
			}
			s.set(rd, w)
		case bits&0x7f200000 == 0x2a000000: // ORR shifted register
			s.set(rd, trackedWord{})
		case bits == 0xd503201f, // NOP
			bits&0x7f80001f == 0x7100001f, bits&0x7f00001f == 0x6b00001f, // CMP
			bits&0x7f80001f == 0x7200001f, bits&0x7f20001f == 0x6a00001f: // TST
		default:
			s.reset()
		}
		// Encoding 31 is XZR for these writes, but SP for memory bases.
		// Never carry a discarded XZR value into a later SP-relative load.
		s.regs[31] = trackedWord{}
		s.registerPairs(arm64ABI[:], rd)
		code = code[4:]
		pc += 4
	}
	return s.candidates()
}

func captureARM64Load(s *wordTracker, bits uint32) {
	base := s.get(int((bits >> 5) & 31))
	if base.kind != wordAddress {
		return
	}
	var size uint64
	var offset int64
	paired := false
	switch bits & 0xffc00000 {
	case 0x39400000: // LDRB
		size = 1
	case 0x79400000: // LDRH
		size = 2
	case 0xb9400000, 0xb9800000, 0xbd400000: // LDR W/LDRSW/LDR S
		size = 4
	case 0xf9400000, 0xfd400000: // LDR X/LDR D
		size = 8
	case 0x3dc00000: // LDR Q
		size = 16
	case 0xa9400000, 0x6d400000: // LDP X/LDP D, signed offset
		paired = true
		size = 16
		offset = signExtend((bits>>15)&127, 7) * 8
	case 0xad400000: // LDP Q
		paired = true
		size = 32
		offset = signExtend((bits>>15)&127, 7) * 16
	default:
		return
	}
	if !paired {
		offset = int64(uint64((bits>>10)&0xfff) * size)
	}
	s.result[PossibleStr{Addr: base.value + uint64(offset), Size: size, Read: true}] = struct{}{}
}
