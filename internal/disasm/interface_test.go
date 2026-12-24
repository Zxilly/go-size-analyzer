package disasm

import (
	"debug/dwarf"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
)

type TestFileWrapper struct {
	arch string

	textStart uint64
	text      []byte
	textErr   error
}

func (TestFileWrapper) LoadSymbols(func(name string, addr uint64, size uint64, typ entity.AddrType), func(addr uint64, size uint64)) error {
	panic("not reachable")
}

func (TestFileWrapper) DWARF() (*dwarf.Data, error) {
	panic("not reachable")
}

func (t TestFileWrapper) Text(_ uint64) (textStart uint64, text []byte, err error) {
	return t.textStart, t.text, t.textErr
}

func (t TestFileWrapper) GoArch() string {
	return t.arch
}

func (TestFileWrapper) ReadAddr(_, _ uint64) ([]byte, error) {
	panic("not reachable")
}

func (TestFileWrapper) LoadSections() *entity.Store {
	panic("not reachable")
}

var _ wrapper.RawFileWrapper = TestFileWrapper{}

func TestNewExtractorNoText(t *testing.T) {
	w := TestFileWrapper{textErr: errors.New("text error")}
	_, err := NewExtractor(w, 0, nil, nil)
	assert.Error(t, err)
}

func TestNewExtractorNoGoArch(t *testing.T) {
	w := TestFileWrapper{}
	_, err := NewExtractor(w, 0, nil, nil)
	assert.ErrorIs(t, err, ErrArchNotSupported)
}

func TestNewExtractorNoExtractor(t *testing.T) {
	w := TestFileWrapper{arch: "unsupported"}
	_, err := NewExtractor(w, 0, nil, nil)
	assert.ErrorIs(t, err, ErrArchNotSupported)
}

func TestExtractor_Extract(t *testing.T) {
	t.Run("start before text", func(t *testing.T) {
		extractor := Extractor{textStart: 0x100, textEnd: 0x200}
		result := extractor.Extract(0x50, 0x100)
		assert.Nil(t, result)
	})

	t.Run("end after text", func(t *testing.T) {
		extractor := Extractor{textStart: 0x100, textEnd: 0x200}
		result := extractor.Extract(0x150, 0x250)
		assert.Nil(t, result)
	})

	t.Run("start after end", func(t *testing.T) {
		extractor := Extractor{textStart: 0x100, textEnd: 0x200}
		result := extractor.Extract(0x180, 0x150)
		assert.Nil(t, result)
	})
}

func TestExtractSplitFunction(t *testing.T) {
	leaf, err := hex.DecodeString("25ff010000488d0df40f00008b0481c3")
	require.NoError(t, err)
	loop, err := hex.DecodeString("48c7c1f4ffffffeb0348ffc14881f9330100007d154885c97c0d488d1500100000488b1ccaebe2ebe090c3")
	require.NoError(t, err)
	frame := []byte{0x55, 0x48, 0x89, 0xe5}
	parallel := append(frame, boundsX86(t, boundsLEA+"8b1481 488d0d00200000 8b0481", 0, 0x2000-uint64(len(frame)))...)
	for _, tc := range []struct {
		name               string
		code               []byte
		complete, fragment int
	}{
		{"masked argument", leaf, 1, 0},
		{"loop entries", loop, 1, 0},
		{"shared argument", parallel, 2, 0},
		{"local panic guard", boundsX86(t, boundsLEA+"8b0481", 0, 0x2000), 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			end := uint64(len(tc.code))
			e := Extractor{
				text: tc.code, textEnd: end, size: 1 << 16, goarch: "amd64",
				runtimeCalls: boundsCalls,
				dataCheck:    func(uint64, uint64) bool { return true },
				extractor:    func([]byte, uint64) []PossibleStr { return nil },
			}
			require.Len(t, e.Extract(0, end), tc.complete)
			require.Len(t, e.ExtractRegion(0, end, false), tc.fragment)
		})
	}
}

func TestExtractor_LoadAddrString(t *testing.T) {
	t.Run("size <= 0", func(t *testing.T) {
		extractor := Extractor{}
		ok := extractor.checkAddrString(0, 0)
		assert.False(t, ok)
	})

	t.Run("size > file size", func(t *testing.T) {
		extractor := Extractor{size: 10}
		ok := extractor.checkAddrString(0, 20)
		assert.False(t, ok)
	})
}
