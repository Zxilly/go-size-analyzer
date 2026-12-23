package disasm

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// baseX86 puts head in front of CMPQ AX,$40; JAE panic; body.
func baseX86(t *testing.T, head, body string) []byte {
	t.Helper()
	code, err := hex.DecodeString(strings.ReplaceAll(head, " ", ""))
	require.NoError(t, err)
	return append(code, boundsX86(t, body, 0, 0x2000-uint64(len(code)))...)
}

func TestArrayBaseX86(t *testing.T) {
	const read = "0fb70441" // MOVWLZX (CX)(AX*2),AX
	for name, head := range map[string]string{
		"address only":       boundsLEA,
		"earlier lookup":     boundsLEA + "0fb70441 c1e006 01d0",
		"conditional branch": boundsLEA + "83fe40 0f8300100000",
		"other table read":   boundsLEA + "488d3500500000 0fb71456",
	} {
		t.Run(name, func(t *testing.T) {
			want := []PossibleStr{{Addr: 0x1007, Size: 80, Array: true}}
			require.Equal(t, want, boundsRefs(baseX86(t, head, read), "amd64"))
		})
	}
	for name, test := range map[string][2]string{
		"no address":          {"4889d1", read},
		"address reloaded":    {boundsLEA + "488b4c2410", read},
		"address indexed":     {boundsLEA + "4801d1", read},
		"call":                {boundsLEA + "e800000000", read},
		"indirect call":       {boundsLEA + "ffd0", read},
		"return":              {boundsLEA + "c3", read},
		"indirect jump":       {boundsLEA + "ffe2", read},
		"jump":                {boundsLEA + "eb00", read},
		"address skipped":     {"7507 " + boundsLEA, read},
		"unknown instruction": {boundsLEA + "0fa2", read},
		"too far":             {boundsLEA + strings.Repeat("90", baseWindow), read},
		"index changed":       {boundsLEA, "ffc0 " + read},
		"address changed":     {boundsLEA, "488b4c2410 " + read},
		"other index":         {boundsLEA, "0fb70451"},
		"second table":        {boundsLEA + "488d3500500000", "0fb71c41 0fb71446"},
		"one word of two":     {boundsLEA, "48c1e004 488b1401"},
	} {
		t.Run(name, func(t *testing.T) {
			code := baseX86(t, test[0], test[1])
			require.Equal(t, name != "no address", arrayCandidateX86(code, 0, boundsCalls), "decoded")
			require.Empty(t, ArrayReferences(code, 0, "amd64", boundsCalls))
		})
	}
	head, err := hex.DecodeString(strings.ReplaceAll(boundsLEA, " ", ""))
	require.NoError(t, err)
	unrelated := append(head, boundsX86(t, read, 0, 0x3000)...)
	require.Empty(t, ArrayReferences(unrelated, 0, "amd64", boundsCalls), "range check without a panic")
	code := baseX86(t, boundsLEA, read)
	for i := range code {
		require.Empty(t, ArrayReferences(code[:i], 0, "amd64", boundsCalls))
	}
}

func TestArrayBaseARM(t *testing.T) {
	const adrp, add, cmp = 0xb0000001, 0x91008021, 0xf100a01f // R1 = 0x1020; CMP $40,R0
	read := []uint32{0x78607820}                              // MOVHU (R1)(R0<<1),R0
	for name, head := range map[string][]uint32{
		"address only":       {adrp, add, cmp},
		"earlier lookup":     {adrp, add, 0x78607820, 0x8b001840, 0x2a0003e0, cmp},
		"conditional branch": {adrp, add, 0x710100bf, 0x54008002, cmp},
		"MOVD limit":         {adrp, add, 0xd2800502, 0xeb02001f},
	} {
		t.Run(name, func(t *testing.T) {
			want := []PossibleStr{{Addr: 0x1020, Size: 80, Array: true}}
			require.Equal(t, want, boundsRefs(boundsARM(head, read, 0), "arm64"))
		})
	}
	for name, head := range map[string][]uint32{
		"no address":       {cmp},
		"address reloaded": {adrp, add, 0xf94013e1, cmp},
		"address indexed":  {adrp, add, 0x8b020021, cmp},
		"writeback":        {adrp, add, 0xf8408422, cmp},
		"call":             {adrp, add, 0x94000100, cmp},
		"indirect call":    {adrp, add, 0xd63f0040, cmp},
		"return":           {adrp, add, 0xd65f03c0, cmp},
		"indirect jump":    {adrp, add, 0xd61f0040, cmp},
		"address skipped":  {0xb4000062, adrp, add, cmp},
	} {
		t.Run(name, func(t *testing.T) {
			code := boundsARM(head, read, 0)
			require.Equal(t, name != "no address", arrayCandidateARM(code, 0, boundsCalls), "decoded")
			require.Empty(t, ArrayReferences(code, 0, "arm64", boundsCalls))
		})
	}
}
