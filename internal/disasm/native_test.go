package disasm

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNativeReferenceOrder(t *testing.T) {
	const helper = substringHelp + 4
	sample := substringSample()
	sample.before = descX86{}.rax(descA).call(helper)
	code, addr := sample.assemble()
	end := substringPC + uint64(len(code))
	direct := PossibleStr{Addr: descB, Size: 8, Read: true}
	e := Extractor{
		text: code, textStart: substringPC, textEnd: end, goarch: "amd64",
		extractor: func([]byte, uint64) []PossibleStr { return []PossibleStr{direct} },
	}
	require.Equal(t, []PossibleStr{direct}, e.Extract(substringPC, end))
	e.runtimeCalls = map[uint64]string{helper: "typeAssert", substringHelp: "panicBounds"}
	want := []PossibleStr{
		direct,
		{Addr: descA, Helper: TypeAssert},
		{Addr: addr, Size: 300, PC: addr - 0x100, Read: true, Check: CheckStringData},
	}
	require.Equal(t, want, e.Extract(substringPC, end))
	require.Equal(t, want, e.ExtractRegion(substringPC, end, false))
}

type nativeSliceImage struct {
	TestFileWrapper
	header [24]byte
}

func (m *nativeSliceImage) ReadAddr(addr, size uint64) ([]byte, error) {
	if addr != 0x1000 || size != 24 {
		panic("unexpected slice read")
	}
	return m.header[:], nil
}

func TestNativeArraySuppressesSliceRead(t *testing.T) {
	// Both passes identify the same indexed load. The array pass resolves
	// the header to 0x3000 before the slice pass checks for duplicates.
	code := sliceReadBytes(t, "488b0d011000004839c8730c488b0ded0f0000488b04c1c3e8e31f0000")
	end := uint64(len(code))
	image := new(nativeSliceImage)
	binary.LittleEndian.PutUint64(image.header[:], 0x3000)
	binary.LittleEndian.PutUint64(image.header[8:], 4)
	binary.LittleEndian.PutUint64(image.header[16:], 4)
	e := Extractor{
		text: code, textEnd: end, goarch: "amd64", raw: image, size: 0x4000,
		extractor:      func([]byte, uint64) []PossibleStr { return nil },
		dataCheck:      func(uint64, uint64) bool { return true },
		resolvePointer: func(raw, _ uint64) uint64 { return raw },
		runtimeCalls:   map[uint64]string{0x2000: "panicBounds"},
	}
	headers := []PossibleStr{{Addr: 0x1000, Size: 8, Header: true, Array: true}}
	require.Equal(t, headers, ArrayReferences(code, 0, e.goarch, e.runtimeCalls))
	require.Equal(t, headers, SliceReadReferences(code, 0, e.goarch, e.runtimeCalls))
	e.SetSliceChecks(func(addr uint64) bool { return addr == 0x1000 }, func(uint64, uint64) bool { return true })
	require.Equal(t, []PossibleStr{{Addr: 0x3000, Size: 32, Array: true}}, e.Extract(0, end))
}
