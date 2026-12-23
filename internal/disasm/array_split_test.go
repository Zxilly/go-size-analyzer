package disasm

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
)

// Go 1.25.12 linux/amd64: a checked global [][4]int lookup. Alignment
// padding precedes the comparison; LEAQ 16(DX),DX locates the second half.
func TestSliceArraySplitLoad(t *testing.T) {
	const pc, header = 0x53c774, 0x76b700
	calls := map[uint64]string{0x47b240: "panicIndex"}
	code, err := hex.DecodeString(
		"488b0d8def22000f1f4400004839c8732c" + // MOVQ table+8(SB), CX; NOP; CMPQ; JAE
			"488b0d74ef220048c1e005488d1401" + // MOVQ table(SB), CX; SHLQ $5, AX; LEAQ (CX)(AX*1), DX
			"488d52104801c8" + // LEAQ 16(DX), DX; ADDQ CX, AX
			"0f10000f114424200f10020f11442430" + // MOVUPS from (AX) and (DX) to the stack
			"4883c4105dc3e88aeaf3ff90") // return; CALL runtime.panicIndex
	require.NoError(t, err)
	t.Run("prefilter", func(t *testing.T) {
		require.True(t, arrayCandidateX86(code, pc, calls))
	})
	want := PossibleStr{Addr: header, Size: 32, Header: true, Array: true}
	t.Run("tracker", func(t *testing.T) {
		ops := arrayDecodeX86(nil, code, pc)
		ref, ok := sliceArray(ops, 0, calls)
		require.True(t, ok)
		require.Equal(t, want, ref)
	})
	for _, m := range []struct {
		name  string
		pos   int
		value byte
	}{
		{"unrelated header", 3, 0x85},
		{"index clobbered", 7, 0x31},
		{"signed guard", 15, 0x7d},
		{"unchecked source", 31, 0x19},
		{"base without index", 34, 0x51},
		{"partial overlap", 35, 8},
		{"outside element", 35, 17},
		{"negative offset", 35, 0xf0},
		{"repeat first half", 49, 0},
	} {
		t.Run(m.name, func(t *testing.T) {
			bad := append([]byte(nil), code...)
			bad[m.pos] = m.value
			require.Empty(t, ArrayReferences(bad, pc, "amd64", calls))
		})
	}
	require.Equal(t, []PossibleStr{want}, ArrayReferences(code, pc, "amd64", calls))
}
