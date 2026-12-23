package knowninfo

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGCProgram(t *testing.T) {
	// Three literal bits, two overlapping copies, then a long-form repeat.
	program := []byte{3, 5, 0x83, 2, 0x80, 2, 1, 0, 99}
	got, n := decodeGCProgram(program, 11, true)
	require.Equal(t, []byte{1, 0, 1, 1, 0, 1, 1, 0, 1, 0, 1}, got)
	require.Equal(t, 8, n)
	mask, size := decodeGCProgram(program, 11, false)
	require.Nil(t, mask)
	require.Equal(t, n, size)
	for i := range n {
		_, size = decodeGCProgram(program[:i], 11, true)
		require.Zero(t, size)
	}
	for _, bad := range [][]byte{
		{0x81, 11, 0},
		{0x80, 0, 1, 0},
		{1, 0, 0x81, 0, 0},
		{12, 0, 0, 0},
		{1, 1, 0},
		{1, 1, 0x81, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 1, 0},
	} {
		_, size = decodeGCProgram(bad, 11, true)
		require.Zero(t, size)
	}
}

func FuzzGCProgram(f *testing.F) {
	f.Add([]byte{2, 3, 0x82, 3, 0}, uint16(8))
	f.Fuzz(func(t *testing.T, buf []byte, words uint16) {
		mask, n := decodeGCProgram(buf, uint64(words), true)
		_, size := decodeGCProgram(buf, uint64(words), false)
		if n != size || n > len(buf) || n > 0 && len(mask) != int(words) {
			t.Fatal("inconsistent GC program bounds")
		}
	})
}
