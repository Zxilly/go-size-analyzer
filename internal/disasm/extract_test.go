package disasm

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/arch/x86/x86asm"
)

func TestExtractAmd64AdjacentStringInstructions(t *testing.T) {
	// LEA -16(RIP), AX; optional NOPs; MOV $5, BX.
	lea := []byte{0x48, 0x8d, 0x05, 0xf0, 0xff, 0xff, 0xff}
	mov := []byte{0xbb, 0x05, 0, 0, 0}
	for _, nops := range [][]byte{nil, {0x90}, {0x0f, 0x1f, 0x00, 0x90}} {
		code := slices.Concat(lea, nops, mov)
		got := extractAmd64(code, 0x1000)
		require.Equal(t, []PossibleStr{{Addr: 0xff7, Size: 5}}, got)
	}
	require.Empty(t, extractAmd64(lea, 0x1000), "incomplete instruction window")
	require.Empty(t, extractAmd64([]byte{0x48, 0x8d}, 0x1000), "truncated instruction")
}

func TestBarrierRegionRequiresResolvedCallAndOnlyBufferWrites(t *testing.T) {
	// MOV (AX), CX; CALL 0x2000; MOV CX, (R11).
	code := []byte{0x48, 0x8b, 0x08, 0xe8, 0xf8, 0x0f, 0, 0, 0x49, 0x89, 0x0b}
	require.True(t, x86BarrierBlock(code, 0x1000, barrierCalls{0x2000: true}))
	require.False(t, x86BarrierBlock(code, 0x1000, nil))
	code[8] = 0x48 // The store now targets BX, outside the GC buffer.
	require.False(t, x86BarrierBlock(code, 0x1000, barrierCalls{0x2000: true}))
}

func TestStringEvidenceDoesNotCrossIndirectCalls(t *testing.T) {
	// LEA -16(RIP), BX; CALL AX; MOV $5, CX must not reuse pre-call BX.
	code := []byte{0x48, 0x8d, 0x1d, 0xf0, 0xff, 0xff, 0xff, 0xff, 0xd0, 0xb9, 5, 0, 0, 0}
	require.Empty(t, extractAmd64(code, 0x1000))
	// A partial write changes the address and must invalidate the full register.
	code = []byte{0x48, 0x8d, 0x05, 0xf0, 0xff, 0xff, 0xff, 0xb0, 1, 0xbb, 5, 0, 0, 0}
	require.Empty(t, extractAmd64(code, 0x1000))
	// DX is not the ABI length register corresponding to an AX string pointer.
	code = []byte{0x48, 0x8d, 0x05, 0xf0, 0xff, 0xff, 0xff, 0xba, 5, 0, 0, 0}
	require.Empty(t, extractAmd64(code, 0x1000))
}

func TestStringEvidenceSurvivesIndependentRegisterWrites(t *testing.T) {
	// LEA -16(RIP), AX; XOR R8D, R8D; MOV $5, BX.
	code := []byte{0x48, 0x8d, 0x05, 0xf0, 0xff, 0xff, 0xff, 0x45, 0x31, 0xc0, 0xbb, 5, 0, 0, 0}
	require.Equal(t, []PossibleStr{{Addr: 0xff7, Size: 5}}, extractAmd64(code, 0x1000))
}

func TestExtractAmd64ClobberedWords(t *testing.T) {
	for middle, valid := range map[string]bool{
		"": true, "894110": true, "894104": false, "668901": false, "8801": false, "488904d1": false, "48894104": false,
	} {
		// LEA address into AX; store at CX; ...; store length at CX+8.
		got := extractAmd64(sliceReadBytes(t, "488d05f00f0000488901"+middle+"48c7410805000000"), 0x1000)
		require.Equal(t, valid, slices.Contains(got, PossibleStr{Addr: 0x1ff7, Size: 5}), middle)
	}
	for _, prefix := range []string{"488d05f00f000089c0", "8d05f00f0000"} {
		require.Empty(t, extractAmd64(sliceReadBytes(t, prefix+"bb05000000"), 0x1000))
	}
}

func TestArm64BarrierScratchBases(t *testing.T) {
	for _, reg := range []uint32{16, 17, 25, 30, 19} {
		// ADR; STR; CBZ over BL; MOVZ; STR
		code := descA64{0x10000000, 0xf9000000 | reg<<5, 0x34000041, 0x94000001, 0xd28000a1, 0xf9000401 | reg<<5}.bytes()
		got := extractArm64WithCalls(code, 0x1000, barrierCalls{0x1010: true}, nativeCalls{})
		require.Equal(t, reg == 19, slices.Contains(got, PossibleStr{Addr: 0x1000, Size: 5}), reg)
	}
}

func TestInstructionWriteEffects(t *testing.T) {
	require.Equal(t, uint32(1<<4|1<<5), descriptorWritesX86(&x86asm.Inst{Op: x86asm.LEAVE}))
	ops := arrayDecodeARM(nil, descA64{0x8b220020, 0x8b020c20}.bytes(), 0)
	require.NotEqual(t, arrayAdd, ops[0].kind)
	require.Equal(t, arrayAdd, ops[1].kind)
	require.EqualValues(t, 8, ops[1].scale)

	tr := newSliceTracker(31)
	tr.set(0, sliceConst(0x2000))
	tr.store(sliceConst(0x2008), sliceConst(42), 8)
	tr.memoryA64(0x29010801, 0) // STP W1,W2,[X0,#8]
	require.False(t, tr.words[0x2008].known)
	for ins, want := range map[uint32]compressedOp{0xd10043e0: compressedAddress, 0xd1004020: compressedNone, 0xd100403f: compressedClobber} {
		var op substringOp
		compressedStackARM(ins, boundsInst{}, &op)
		require.Equal(t, want, op.stack)
	}
}

func TestResolveSliceWithoutRaw(t *testing.T) {
	e := Extractor{resolvePointer: func(v, _ uint64) uint64 { return v }, dataCheck: func(uint64, uint64) bool { return true }}
	_, ok := e.resolveSlice(PossibleStr{Addr: 0x2000, Size: 8})
	require.False(t, ok)
}
