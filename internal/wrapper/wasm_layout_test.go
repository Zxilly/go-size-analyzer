package wrapper

import (
	"bytes"
	"os"
	"testing"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/stretchr/testify/require"
)

func TestWasmSparsePointerRead(t *testing.T) {
	w := &WasmWrapper{memory: make([]byte, 64)}
	w.addFileMapping(entity.FileMapping{Addr: 34, FileRange: entity.FileRange{Offset: 80, Size: 2}})
	require.False(t, w.FileDataContains(32, 8))
	require.True(t, w.FileDataOverlaps(32, 8))
	require.Equal(t, uint64(2), w.FileDataIntervals([]entity.AddrPos{{Addr: 32, Size: 8}}))
	require.False(t, w.FileDataOverlaps(26, 8))
	require.False(t, w.FileDataOverlaps(36, 8))
	require.False(t, w.FileDataOverlaps(32, 33))
	require.False(t, w.FileDataOverlaps(32, ^uint64(0)))
}

func TestWasmRawMappingsPreserveDuplicateCustomSections(t *testing.T) {
	data := []byte{0, 97, 115, 109, 1, 0, 0, 0, 0, 2, 1, 'x', 0, 2, 1, 'x', 11, 9, 1, 0, 0x41, 0x20, 0x0b, 3, 'a', 'b', 'c'}
	w := &WasmWrapper{}
	require.NoError(t, w.LoadRaw(bytes.NewReader(data), uint64(len(data))))
	require.Len(t, w.GetSections(0, 0), 3)
	require.Contains(t, w.sections, "x")
	require.Contains(t, w.sections, "x#2")
	require.Equal(t, []entity.FileMapping{{Addr: 32, FileRange: entity.FileRange{Offset: 24, Size: 3}}}, w.FileAddressMappings())
}

func TestWasmMappingsMatchMemoryInitializationOrder(t *testing.T) {
	w := &WasmWrapper{}
	expected := make([]uint64, 40)
	for i, span := range [][2]uint64{{20, 10}, {4, 3}, {10, 10}, {2, 5}, {6, 18}, {0, 1}, {25, 8}} {
		m := entity.FileMapping{Addr: span[0], FileRange: entity.FileRange{Offset: uint64(i+1) * 100, Size: span[1]}}
		w.addFileMapping(m)
		for j := uint64(0); j < m.Size; j++ {
			expected[m.Addr+j] = m.Offset + j
		}
	}
	actual := make([]uint64, len(expected))
	var previousEnd uint64
	for _, m := range w.FileAddressMappings() {
		require.GreaterOrEqual(t, m.Addr, previousEnd)
		previousEnd = m.Addr + m.Size
		for j := uint64(0); j < m.Size; j++ {
			actual[m.Addr+j] = m.Offset + j
		}
	}
	require.Equal(t, expected, actual)
}

func BenchmarkWasmRawLayout(b *testing.B) {
	data, err := os.ReadFile("../../scripts/bins/bin-js-1.27-wasm")
	if err != nil {
		b.Skipf("benchmark fixture unavailable: %v", err)
	}
	b.ReportAllocs()
	for b.Loop() {
		w := &WasmWrapper{}
		if err := w.LoadRaw(bytes.NewReader(data), uint64(len(data))); err != nil {
			b.Fatal(err)
		}
	}
}

func TestWasmLaterDataSegmentsReplaceAddressMappings(t *testing.T) {
	w := &WasmWrapper{}
	w.addFileMapping(entity.FileMapping{Addr: 100, FileRange: entity.FileRange{Offset: 10, Size: 20}})
	w.addFileMapping(entity.FileMapping{Addr: 105, FileRange: entity.FileRange{Offset: 50, Size: 5}})
	require.Equal(t, []entity.FileMapping{
		{Addr: 100, FileRange: entity.FileRange{Offset: 10, Size: 5}},
		{Addr: 105, FileRange: entity.FileRange{Offset: 50, Size: 5}},
		{Addr: 110, FileRange: entity.FileRange{Offset: 20, Size: 10}},
	}, w.FileAddressMappings())
}

func TestWasmRawGlobalOffsets(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		typ, op, mutable, index byte
		valid                   bool
	}{
		{"i32", 0x7f, 0x41, 0, 1, true},
		{"i64", 0x7e, 0x42, 0, 1, true},
		{"mutable", 0x7f, 0x41, 1, 1, false},
		{"missing", 0x7f, 0x41, 0, 2, false},
		{"cycle", 0x7f, 0x23, 0, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value := byte(32)
			if tc.op == 0x23 {
				value = 1
			}
			data := []byte{
				0, 97, 115, 109, 1, 0, 0, 0,
				6, 11, 2, tc.typ, tc.mutable, tc.op, value, 11, tc.typ, 0, 0x23, 0, 11,
				11, 9, 1, 0, 0x23, tc.index, 11, 3, 'a', 'b', 'c',
			}
			w := &WasmWrapper{}
			err := w.LoadRaw(bytes.NewReader(data), uint64(len(data)))
			require.NoError(t, err)
			if !tc.valid {
				require.Empty(t, w.FileAddressMappings())
				require.Empty(t, w.wasmDataSegmentRanges())
				return
			}
			require.Equal(t, []entity.FileMapping{{Addr: 32, FileRange: entity.FileRange{Offset: uint64(len(data) - 3), Size: 3}}}, w.FileAddressMappings())
			require.Equal(t, []addrInterval{{start: 32, end: 35}}, w.wasmDataSegmentRanges())
		})
	}
}

func TestWasmSkipsUnsupportedSegmentOffsetsWithoutAborting(t *testing.T) {
	// Segment 0: flags=2, memory=1 (non-zero memory), offset=0, payload="bad"
	// Segment 1: flags=0, offset=16, payload="ok"
	multiMem := []byte{
		0, 97, 115, 109, 1, 0, 0, 0,
		11, 17, 2,
		2, 1, 0x41, 0, 0x0b, 3, 'b', 'a', 'd',
		0, 0x41, 16, 0x0b, 2, 'o', 'k',
	}
	w := &WasmWrapper{memory: make([]byte, 32)}
	require.NoError(t, w.LoadRaw(bytes.NewReader(multiMem), uint64(len(multiMem))))
	require.Equal(t, []entity.FileMapping{{Addr: 16, FileRange: entity.FileRange{Offset: uint64(len(multiMem) - 2), Size: 2}}}, w.FileAddressMappings())

	// Segment 0: offset=64 (outside 32-byte memory), payload="bad"
	// Segment 1: offset=8, payload="ok"
	outOfRange := []byte{
		0, 97, 115, 109, 1, 0, 0, 0,
		11, 17, 2,
		0, 0x41, 0xc0, 0x00, 0x0b, 3, 'b', 'a', 'd',
		0, 0x41, 8, 0x0b, 2, 'o', 'k',
	}
	w = &WasmWrapper{memory: make([]byte, 32)}
	require.NoError(t, w.LoadRaw(bytes.NewReader(outOfRange), uint64(len(outOfRange))))
	require.Equal(t, []entity.FileMapping{{Addr: 8, FileRange: entity.FileRange{Offset: uint64(len(outOfRange) - 2), Size: 2}}}, w.FileAddressMappings())

	// Malformed encodings (invalid flags or missing end opcode) stay fatal.
	badFlags := []byte{0, 97, 115, 109, 1, 0, 0, 0, 11, 2, 1, 3}
	require.Error(t, (&WasmWrapper{}).LoadRaw(bytes.NewReader(badFlags), uint64(len(badFlags))))
	missingEnd := []byte{0, 97, 115, 109, 1, 0, 0, 0, 11, 5, 1, 0, 0x41, 0, 0x00}
	require.Error(t, (&WasmWrapper{}).LoadRaw(bytes.NewReader(missingEnd), uint64(len(missingEnd))))
}

func TestWasmDuplicateCodeAndDataRejected(t *testing.T) {
	for _, id := range []byte{10, 11} {
		data := []byte{0, 97, 115, 109, 1, 0, 0, 0, id, 1, 0, id, 1, 0}
		w := &WasmWrapper{}
		require.ErrorContains(t, w.LoadRaw(bytes.NewReader(data), uint64(len(data))), "duplicate")
	}
}
