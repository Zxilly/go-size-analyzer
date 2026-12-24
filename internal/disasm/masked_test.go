package disasm

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
)

func maskedWords(words ...uint32) []byte {
	var code []byte
	for _, word := range words {
		code = arrayLE.AppendUint32(code, word)
	}
	return code
}

func TestMaskedArray(t *testing.T) {
	// table[i & 511] in a leaf, with i in the first argument register.
	leaf, err := hex.DecodeString("25ff010000488d0df40f00008b0481c3")
	require.NoError(t, err)
	// A byte loop computes (h ^ b) * 16777619, then reads table[h & 511].
	loop, err := hex.DecodeString("554889e548894424104885db74104883fb197f0a90" +
		"31c9ba160ef784eb1331c05dc30fb6340831f269d29301000148ffc14839cb7fec" +
		"89d181e2ff010000488d35bb0f00008b1496")
	require.NoError(t, err)
	for _, tc := range []struct {
		name, arch string
		code       []byte
		pc         uint64
		changes    map[string][2]byte
	}{
		{"leaf", "amd64", leaf, 12, map[string][2]byte{
			"sparse mask": {1, 0xfe}, "index overwritten": {7, 5},
			"scale": {14, 0x41}, "index": {14, 0x91}, "tail": {15, 0x90},
		}},
		{"leaf", "arm64", maskedWords(0x92402001, 0xb0000002, 0x91000042, 0xb8617840, 0xd65f03c0), 12, map[string][2]byte{
			"wrong argument": {0, 0x21}, "scale": {13, 0x68}, "index": {14, 0x63}, "tail": {16, 0},
		}},
		{"loop", "amd64", loop, 69, map[string][2]byte{
			"length limited to one": {17, 1}, "initial jump": {29, 18},
			"even factor": {42, 0x92}, "loop edge": {53, 0xed}, "index": {71, 0x8e},
		}},
		{"loop", "arm64", maskedWords(
			0xf9400b90, 0xeb3063ff, 0x54000d49, 0xf81f0ffe, 0xf81f83fd, 0xd10023fd, 0xf9000fe0,
			0xb4000101, 0xf100643f, 0x540000cc, 0xd503201f, 0xaa1f03e2, 0x929e3d23, 0xf2b09ee3,
			0x1400000b, 0xaa1f03e0, 0xf85f83fd, 0xf84107fe, 0xd65f03c0, 0x38626804, 0xca040064,
			0xd2803265, 0xf2a02005, 0x1b057c83, 0x91000442, 0xeb02003f, 0x54ffff2c, 0x92402062,
			0xb0000004, 0x91000084, 0xb8627882,
		), 120, map[string][2]byte{
			"length limited to one": {33, 4}, "initial jump": {56, 10},
			"even factor": {84, 0x45}, "loop edge": {104, 0x4c}, "index": {122, 0x61},
		}},
	} {
		t.Run(tc.arch+"/"+tc.name, func(t *testing.T) {
			refs := ArrayReferences(tc.code, 0, tc.arch, nil)
			require.Equal(t, []PossibleStr{{Array: true, Addr: 4096, Size: 2048, PC: tc.pc}}, refs)
			for name, change := range tc.changes {
				bad := append([]byte(nil), tc.code...)
				bad[change[0]] = change[1]
				_, ok := maskedArray(bad, 0, tc.arch)
				require.False(t, ok, name)
			}
			for i := range tc.code {
				_, ok := maskedArray(tc.code[:i], 0, tc.arch)
				require.False(t, ok, "truncated at %d", i)
			}
		})
	}
}

func TestMaskedNarrowInput(t *testing.T) {
	// An earlier guard may make most of a mask unreachable. A second
	// AND with a wider mask must not expand the first mask's domain.
	code, err := hex.DecodeString("83e00725ff010000488d0df10f00008b0481c3")
	require.NoError(t, err)
	require.Empty(t, ArrayReferences(code, 0, "amd64", boundsCalls))
	code = maskedWords(0x92400800, 0x92402001, 0xb0000002, 0x91000042, 0xb8617840, 0xd65f03c0)
	require.Empty(t, ArrayReferences(code, 0, "arm64", boundsCalls))
}

func TestMaskedByteDomain(t *testing.T) {
	// Compare the shortcut with all two-byte inputs, including a multiplier
	// that only permutes the low byte and one that reaches every residue.
	for _, factor := range []uint64{1, 2, 3, 17, 257, 16777619} {
		for _, mask := range []uint64{15, 255, 511, 4095, 16383} {
			seen := make([]bool, mask+1)
			for i := range uint64(1 << 16) {
				h := (0x84f70e16 ^ (i >> 8)) * factor
				seen[((h^(i&255))*factor)&mask] = true
			}
			full := true
			for _, hit := range seen {
				full = full && hit
			}
			require.Equal(t, full, maskedByteDomain(mask, factor), "mask=%d factor=%d", mask, factor)
		}
	}
}
