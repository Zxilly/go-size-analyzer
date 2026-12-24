package disasm

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"
)

type lengthImage struct {
	TestFileWrapper
	lengths []byte
}

func (m lengthImage) ReadAddr(addr, size uint64) ([]byte, error) {
	if addr == 0x1000 && size == 16 {
		buf := binary.LittleEndian.AppendUint64(nil, 0x2000)
		return binary.LittleEndian.AppendUint64(buf, 3), nil
	}
	return m.lengths, nil
}

func TestCompressedLengths(t *testing.T) {
	e := Extractor{
		raw:            lengthImage{lengths: []byte{1, 3, 2}},
		resolvePointer: func(raw, _ uint64) uint64 { return raw + 0x4000 },
		dataCheck:      func(addr, size uint64) bool { return addr == 0x1000 && size == 16 },
		stringData:     func(addr, size uint64) bool { return addr == 0x6000 && size == 3 },
	}
	require.True(t, e.checkLengths(0x1000, 3, 6))
	require.False(t, e.checkLengths(0x1000, 2, 6))
	require.False(t, e.checkLengths(0x1000, 3, 5))
	require.False(t, e.checkLengths(0x1000, 3, 7))
	e.raw = lengthImage{lengths: []byte{3, 3}}
	require.False(t, e.checkLengths(0x1000, 3, 6))
}
