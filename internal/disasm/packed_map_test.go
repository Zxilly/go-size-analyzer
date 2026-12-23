package disasm

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPackedMapLoop(t *testing.T) {
	// The loop starts at zero, calls mapassign, restores the offset,
	// advances by eight, checks the length and copies the next word.
	for _, tc := range []struct {
		arch, code                      string
		step, limit, slot, branch, load int
	}{
		{"amd64", "31c0eb0ee8f71f0000488b4424284883c008483d101000007d254889442428488d15da0f0000488d3402488d7c241c4839f774d0488b1402488954241cebc5c3", 17, 20, 30, 51, 52},
		{"arm64", "e0031faa04000014fe070094e31b40f960200091030282d21f0003eb6a010054e01b00f9040000b0840000918500008be6930091df0005eb80feff54846860f8e44302f8f1ffff17c0035fd6", 17, 20, 33, 57, 60},
	} {
		t.Run(tc.arch, func(t *testing.T) {
			code, err := hex.DecodeString(tc.code)
			require.NoError(t, err)
			calls := map[uint64]string{0x2000: "mapassign_fast32"}
			expected := PossibleStr{Addr: 0x1000, Size: 0x1010, Array: true, PC: uint64(tc.load)}
			require.Equal(t, []PossibleStr{expected}, ArrayReferences(code, 0, tc.arch, calls))
			require.Empty(t, ArrayReferences(code, 0, tc.arch, map[uint64]string{0x2000: "panicBounds"}))
			for _, at := range []int{tc.step, tc.limit, tc.slot, tc.branch, tc.load} {
				code[at] ^= 1
				require.Empty(t, ArrayReferences(code, 0, tc.arch, calls), "mutated byte %d", at)
				code[at] ^= 1
			}
			for n := range len(code) {
				require.Empty(t, ArrayReferences(code[:n], 0, tc.arch, calls))
			}
		})
	}
}
