package disasm

import (
	"bytes"
	"slices"

	"golang.org/x/arch/x86/x86asm"
)

// Accepting an amd64 candidate requires decoding every instruction before it.
// Arm64 instructions are aligned words and need no such walk.
const maxCopyDecode = 256 << 10

// CopyReferences returns the source ranges of large copies that the Go compiler
// emits as one contiguous sequence: load a static address, load a constant
// count, copy. Each result has Copy set and gives the exact bytes the sequence
// reads, including the remainder it copies after a loop.
//
// Only contiguous sequences match. Executing the address load then always
// executes the whole copy, whatever other branches enter the sequence, so no
// control-flow or register analysis is needed. A copy whose address or count is
// computed elsewhere is not reported.
//
// Callers must check that the range is file-backed data: the source can be a
// variable in any section.
func CopyReferences(code []byte, pc uint64, arch string) []PossibleStr {
	if pc+uint64(len(code)) < pc {
		return nil
	}
	switch arch {
	case "amd64":
		return copyX86(code, pc)
	case "arm64":
		return copyARM(code, pc)
	}
	return nil
}

func copyRange(addr, size uint64) (PossibleStr, bool) {
	return PossibleStr{Addr: addr, Size: size, Copy: true}, size != 0 && addr+size >= addr
}

type copyCandidate struct {
	start int
	ref   PossibleStr
}

var copyRepMovsq = []byte{0xf3, 0x48, 0xa5}

func copyX86(code []byte, pc uint64) []PossibleStr {
	// Search for the rare final instruction of each sequence. Nothing is
	// decoded or allocated for the many functions without a match.
	var found []copyCandidate
	for i := 0; ; i++ {
		n := bytes.Index(code[i:], copyRepMovsq)
		if n < 0 {
			break
		}
		i += n
		if c, ok := copyX86Rep(code, pc, i); ok {
			found = append(found, c)
		}
	}
	for i := 0; ; i++ {
		n := bytes.IndexByte(code[i:], 0x75) // JNE rel8
		if n < 0 {
			break
		}
		i += n
		if i >= 2 && code[i-2] == 0xff && code[i-1]&0xf8 == 0xc8 { // DECL
			if c, ok := copyX86Loop(code, pc, i); ok {
				found = append(found, c)
			}
		}
	}
	if len(found) == 0 {
		return nil
	}
	slices.SortFunc(found, func(a, b copyCandidate) int { return a.start - b.start })

	// The same bytes can occur inside other instructions. Keep only sequences
	// that start on an instruction boundary; the rest of a sequence follows from
	// its first instruction. Undecodable bytes make later boundaries unknown.
	var refs []PossibleStr
	offset := 0
	for _, c := range found {
		if c.start > maxCopyDecode {
			break
		}
		for offset < c.start {
			inst, err := x86asm.Decode(code[offset:], 64)
			if err != nil || inst.Len == 0 || inst.Op == 0 {
				return refs
			}
			offset += inst.Len
		}
		if offset == c.start {
			refs = append(refs, c.ref)
		}
	}
	return refs
}

// copyX86Rep matches the copy whose REP MOVSQ is at offset end:
//
//	LEAQ src(RIP), SI; MOVL $words, CX; REP; MOVSQ
//
// The compiler copies a size%8 remainder first, with a separate static load.
func copyX86Rep(code []byte, pc uint64, end int) (copyCandidate, bool) {
	start := end - 12
	if start < 0 || code[start] != 0x48 || code[start+1] != 0x8d || code[start+2] != 0x35 || code[start+7] != 0xb9 {
		return copyCandidate{}, false
	}
	words := uint64(arrayLE.Uint32(code[start+8:]))
	ref, ok := copyRange(copyX86Address(code, pc, start), words*8)
	return copyCandidate{start, ref}, ok
}

// copyX86Address returns the target of the 7-byte LEAQ disp32(RIP) at start.
func copyX86Address(code []byte, pc uint64, start int) uint64 {
	return pc + uint64(start+7) + uint64(int64(int32(arrayLE.Uint32(code[start+3:]))))
}

// copyX86Loop matches the 64-byte loop whose JNE is at offset jne:
//
//	LEAQ src(RIP), S; MOVL $count, N
//	loop: four pairs of MOVUPS off(S), X14; MOVUPS X14, off(D)
//	ADDQ $64, S; ADDQ $64, D; DECL N; JNE loop
//
// The registers vary, so the expected encoding is built and compared whole.
func copyX86Loop(code []byte, pc uint64, jne int) (copyCandidate, bool) {
	var none copyCandidate
	if jne < 7 || jne+2 > len(code) {
		return none, false
	}
	// The byte before an unprefixed DECL is the immediate of ADDQ $64.
	dec, movLen := jne-2, 5
	counter := code[jne-1] & 7
	if code[dec-1] == 0x41 {
		dec, movLen = dec-1, 6
		counter |= 8
	}
	dst := code[dec-4]&1<<3 | code[dec-2]&7
	head := jne + 2 + int(int8(code[jne+1]))
	mov := head - movLen
	start := mov - 7
	if start < 0 || head >= dec || code[start]&^4 != 0x48 || code[start+1] != 0x8d || code[start+2]&0xc7 != 5 {
		return none, false
	}
	src := code[start]&4<<1 | code[start+2]>>3&7
	const sp = 4
	if src == dst || src == counter || dst == counter || src == sp || dst == sp || counter == sp {
		return none, false
	}
	if movLen == 6 && code[mov] != 0x41 || code[head-5] != 0xb8|counter&7 {
		return none, false
	}
	count := uint64(arrayLE.Uint32(code[head-4:]))
	if count == 0 { // DECL wraps, so this would be 2^32 iterations.
		return none, false
	}

	var buf [80]byte
	want := buf[:0]
	for off := int8(0); off < 64; off += 16 {
		want = appendCopyX86(want, src, dst, off)
	}
	want = append(want, 0x48|src>>3, 0x83, 0xc0|src&7, 64, 0x48|dst>>3, 0x83, 0xc0|dst&7, 64)
	if !bytes.Equal(code[head:dec], want) {
		return none, false
	}

	// S now addresses the remainder, which straight-line pairs copy. The last
	// one may overlap bytes already copied.
	tail, done := code[jne+2:], 0
	for {
		if want = appendCopyX86(buf[:0], src, dst, int8(done)); done < 48 && bytes.HasPrefix(tail, want) {
			tail = tail[len(want):]
			done += 16
			continue
		}
		disp := 4
		if src&7 == sp {
			disp++ // SIB byte
		}
		if disp < len(tail) {
			off := int(int8(tail[disp]))
			if off > done-16 && off < done && bytes.HasPrefix(tail, appendCopyX86(buf[:0], src, dst, int8(off))) {
				done = off + 16
			}
		}
		break
	}
	ref, ok := copyRange(copyX86Address(code, pc, start), count*64+uint64(done))
	return copyCandidate{start, ref}, ok
}

// appendCopyX86 encodes MOVUPS off(src), X14; MOVUPS X14, off(dst).
func appendCopyX86(b []byte, src, dst uint8, off int8) []byte {
	b = appendMovupsX14(b, 0x10, src, off)
	return appendMovupsX14(b, 0x11, dst, off)
}

func appendMovupsX14(b []byte, op, base uint8, off int8) []byte {
	mod := uint8(0)
	if off != 0 || base&7 == 5 { // BP and R13 have no displacement-free form.
		mod = 0x40
	}
	b = append(b, 0x44|base>>3, 0x0f, op, mod|6<<3|base&7)
	if base&7 == 4 {
		b = append(b, 0x24) // R12 needs a SIB byte.
	}
	if mod != 0 {
		b = append(b, byte(off))
	}
	return b
}
