package disasm

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMapPointerStore(t *testing.T) {
	// Materialize the type address in AX, call mapassign_faststr, load the
	// pointer in CX, branch around the write barrier, then store CX into (AX).
	const pc = 0x47dbb0
	code, err := hex.DecodeString("488d05f9920900e82492f8ff488b0d3dac0a00833db6ed0c0000740f488b10e82cd3ffff49890b49895308488908c3")
	require.NoError(t, err)
	calls := map[uint64]string{pc + 12 - 0x76ddc: "mapassign_faststr", pc + 36 - 0x2cd4: "gcWriteBarrier2"}
	find := func(b []byte) []MapPointerStore { return mapPointerStores(b, pc, "amd64", calls) }
	require.Equal(t, []MapPointerStore{{Type: pc + 7 + 0x992f9, Slot: pc + 19 + 0xaac3d}}, find(code))
	for _, tc := range []struct {
		name  string
		at    int
		value byte
	}{
		{"type in BX", 2, 0x1d},
		{"unresolved call", 8, 0x25},
		{"32-bit pointer load", 12, 0x40},
		{"overwrite returned slot", 14, 0x05},
		{"barrier skips the store", 27, 0x12},
		{"clobber CX on barrier path", 30, 0x08},
		{"unknown barrier", 32, 0x2d},
		{"store another register", 45, 0x10},
		{"store through BX", 45, 0x0b},
	} {
		bad := append([]byte(nil), code...)
		bad[tc.at] = tc.value
		require.Empty(t, find(bad), tc.name)
	}
	for i := range 46 {
		require.Empty(t, find(code[:i]), "truncated at %d", i)
	}
}
