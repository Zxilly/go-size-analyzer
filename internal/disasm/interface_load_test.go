package disasm

import (
	"math"
	"testing"

	"github.com/ZxillyFork/gore"
	"github.com/eliben/watgo/wasmir"
	"github.com/stretchr/testify/require"
)

func TestWasmStaticLoads(t *testing.T) {
	for _, arch := range []string{"wasm", gore.ArchWASM32} {
		e := Extractor{goarch: arch}
		body := []wasmir.Instruction{
			{Kind: wasmir.InstrI32Const, I32Const: 64},
			{Kind: wasmir.InstrI64Load, MemoryOffset: 8},
		}
		require.Equal(t, []PossibleStr{{Addr: 72, Size: 8, Read: true}}, e.ExtractWasm(body))
		body[1].MemoryIndex = 1
		require.Empty(t, e.ExtractWasm(body))
		body[1].MemoryIndex = 0
		for _, offset := range []uint64{math.MaxUint64, math.MaxUint32 - 68, math.MaxUint32} {
			body[1].MemoryOffset = offset
			require.Empty(t, e.ExtractWasm(body))
		}
	}
}
