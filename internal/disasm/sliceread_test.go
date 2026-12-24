package disasm

import (
	"encoding/hex"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func sliceReadBytes(t *testing.T, code string) []byte {
	t.Helper()
	b, err := hex.DecodeString(code)
	require.NoError(t, err)
	return b
}

func TestSliceReadHeaderFilter(t *testing.T) {
	// On amd64 the length can be loaded first. Ignore a rejected pair
	// without losing a later pair that names a different header.
	first := sliceReadBytes(t, "488b0d01100000488b15f20f0000")
	second := sliceReadBytes(t, "488b15eb1f0000488b0dec1f0000")
	valid := func(addr uint64) bool { return addr == 0x3000 }
	require.False(t, sliceReadCandidateX86(first, 0x1000, valid))
	require.True(t, sliceReadCandidateX86(append(first, second...), 0x1000, valid))
	var unrelated []byte
	for range 80 {
		unrelated = append(unrelated, first...)
	}
	require.False(t, sliceReadCandidateX86(unrelated, 0x1000, valid))

	// ADRP X0, 0x2000; LDR X1, [X0, #4088]; ADRP X0, 0x3000;
	// LDR X2, [X0]. Both the code and the header cross a page.
	pair := sliceReadBytes(t, "000000b001fc47f9000000b0020040f9")
	cross := func(addr uint64) bool { return addr == 0x2ff8 }
	require.True(t, sliceReadCandidateA64(pair, 0x1ff8, cross))
	require.False(t, sliceReadCandidateA64(pair, 0x1ff8, valid))

	// ADRP X0, 0x3000; LDP X1, X2, [X0, #-8].
	ldp := sliceReadBytes(t, "000000b001887fa9")
	require.True(t, sliceReadCandidateA64(ldp, 0x2000, cross))
	require.False(t, sliceReadCandidateA64(ldp, 0x2000, valid))

	// Adding 8 to the page register cancels the negative LDP offset.
	adjusted := sliceReadBytes(t, "000000b00020009101887fa9")
	require.True(t, sliceReadCandidateA64(adjusted, 0x2000, valid))
	require.False(t, sliceReadCandidateA64(adjusted, 0x2000, cross))
}

func TestSliceReadIndexLoop(t *testing.T) {
	// 0: MOVQ 0x2000(SB),DX; 7: MOVQ 0x2008(SB),CX; 14: XORL AX,AX;
	// 16: JMP 26; 18: MOVL (DX)(AX*4),BX; 21: ADDL BX,SI; 23: INCQ AX;
	// 26: CMPQ AX,CX; 29: JL 18; 31: RET
	code := sliceReadBytes(t, "488b15f90f0000"+"488b0dfa0f0000"+"31c0"+"eb08"+"8b1c82"+"01de"+"48ffc0"+"4839c8"+"7cf3"+"c3")
	want := []PossibleStr{{Addr: 0x2000, Size: 4, Header: true, Array: true}}
	require.Equal(t, want, SliceReadReferences(code, 0x1000, "amd64", nil))

	for name, change := range map[string]struct {
		at    int
		bytes []byte
	}{
		"capacity instead of length": {10, []byte{0x02}},
		"unrelated length":           {28, []byte{0xd8}},
		"inclusive comparison":       {29, []byte{0x7e}},
		"32-bit comparison":          {26, []byte{0x90}},
		"first pass unchecked":       {17, []byte{0x00}},
		"pointer changes in loop":    {21, []byte{0x89, 0xf2}},
		"load wider than stride":     {20, []byte{0x02}},
		"load at unchecked index":    {20, []byte{0xb2}},
		"branch inside instruction":  {30, []byte{0xf4}},
	} {
		bad := slices.Clone(code)
		copy(bad[change.at:], change.bytes)
		require.Empty(t, SliceReadReferences(bad, 0x1000, "amd64", nil), name)
	}
	for n := range 31 {
		require.Empty(t, SliceReadReferences(code[:n], 0x1000, "amd64", nil), "%d bytes", n)
	}
	require.Empty(t, SliceReadReferences(code, 0x1000, "386", nil))
	require.Empty(t, SliceReadReferences(code, ^uint64(0)-4, "amd64", nil))
}

func TestSliceReadScaledIndex(t *testing.T) {
	// The loop checks AX*4 as well, so MOVL (DX)(AX*4) may read bytes.
	// 14: XORL AX,AX; 16: JMP 37; 18: LEAQ (AX*4),DI; 26: CMPQ DI,CX;
	// 29: JAE 42; 31: MOVB (DX)(AX*4),BL; 34: INCQ AX; 37: CMPQ AX,CX;
	// 40: JL 18; 42: RET
	head := "488b15f90f0000" + "488b0dfa0f0000" + "31c0" + "eb13"
	tail := "4839cf" + "730b" + "8a1c82" + "48ffc0" + "4839c8" + "7ce8" + "c3"
	scaled := sliceReadBytes(t, head+"488d3c8500000000"+tail)
	require.Empty(t, SliceReadReferences(scaled, 0x1000, "amd64", nil))
	// Without the scaled comparison the same load is an element read.
	plain := sliceReadBytes(t, head+"488d3c0500000000"+tail)
	require.Equal(t, []PossibleStr{{Addr: 0x2000, Size: 4, Header: true, Array: true}}, SliceReadReferences(plain, 0x1000, "amd64", nil))
}

func TestSliceReadRange(t *testing.T) {
	// 0: MOVQ 0x2000(SB),DX; 7: MOVQ 0x2008(SB),CX; 14: JMP 26;
	// 16: MOVQ (DX),BX; 19: ADDQ $24,DX; 23: DECQ CX; 26: TESTQ CX,CX; 29: JG 16; 31: RET
	code := sliceReadBytes(t, "488b15f90f0000"+"488b0dfa0f0000"+"eb0a"+"488b1a"+"4883c218"+"48ffc9"+"4885c9"+"7ff1"+"c3")
	want := []PossibleStr{{Addr: 0x2000, Size: 24, Header: true, Array: true}}
	require.Equal(t, want, SliceReadReferences(code, 0x1000, "amd64", nil))
	for name, change := range map[string][2]byte{
		"capacity instead of length": {10, 0x02},
		"unread pointer":             {18, 0x1e},
		"inverted branch":            {29, 0x7e},
		"unrelated test":             {28, 0xdb},
		"load crosses stride":        {22, 0x04},
		"pointer moves back":         {22, 0xe8},
		"pointer stays":              {22, 0x00},
		"count rises":                {25, 0xc1},
		"other counter":              {25, 0xcb},
		"other pointer":              {21, 0xc3},
	} {
		bad := slices.Clone(code)
		bad[change[0]] = change[1]
		require.Empty(t, SliceReadReferences(bad, 0x1000, "amd64", nil), name)
	}
}

func TestSliceReadRangeForwardExit(t *testing.T) {
	// TEST CX,CX; JLE exit; load; advance pointer; decrement CX; JMP test.
	code := sliceReadBytes(t, "488b15f90f0000488b0dfa0f00004885c97e0c488b1a4883c21848ffc9ebefc3")
	require.Equal(t, []PossibleStr{{Addr: 0x2000, Size: 24, Header: true, Array: true}}, SliceReadReferences(code, 0x1000, "amd64", nil))
	code[17] = 0x7f // JG exit
	require.Empty(t, SliceReadReferences(code, 0x1000, "amd64", nil))
}

func TestSliceReadRangeCountUp(t *testing.T) {
	// Count from AX = 0, advance DX by 24, and branch back while AX < CX.
	code := sliceReadBytes(t, "488b15f90f0000488b0dfa0f000031c0eb0a488b1a4883c21848ffc04839c87cf1c3")
	require.Equal(t, []PossibleStr{{Addr: 0x2000, Size: 24, Header: true, Array: true}}, SliceReadReferences(code, 0x1000, "amd64", nil))
	code[31] = 0x7d // JGE body
	require.Empty(t, SliceReadReferences(code, 0x1000, "amd64", nil))
}
