package disasm

import (
	"testing"

	"github.com/eliben/watgo/wasmir"
	"github.com/stretchr/testify/require"
)

func TestWasmCopyBudget(t *testing.T) {
	var body []wasmir.Instruction
	for i := range int32(12) {
		body = append(body,
			wasmir.Instruction{Kind: wasmir.InstrI32Const},
			wasmir.Instruction{Kind: wasmir.InstrI32Const, I32Const: (i + 1) << 16},
			wasmir.Instruction{Kind: wasmir.InstrI32Const, I32Const: 1 << 16},
			wasmir.Instruction{Kind: wasmir.InstrMemoryCopy},
		)
	}
	e := Extractor{}
	got := e.ExtractWasm(body)
	require.Len(t, got, wasmCopyHeaderBudget+12)
	require.Equal(t, got, e.ExtractWasm(body))
}

func TestWasmRelativeStores(t *testing.T) {
	local := wasmir.Instruction{Kind: wasmir.InstrLocalGet, LocalIndex: 1023}
	global := wasmir.Instruction{Kind: wasmir.InstrGlobalGet, GlobalIndex: 0}
	ptr := wasmir.Instruction{Kind: wasmir.InstrI64Const, I64Const: 4096}
	length := wasmir.Instruction{Kind: wasmir.InstrI64Const, I64Const: 7}
	store := wasmir.Instruction{Kind: wasmir.InstrI64Store}
	next := wasmir.Instruction{Kind: wasmir.InstrI64Store, MemoryOffset: 8}
	e := Extractor{}
	want := PossibleStr{Addr: 4096, Size: 7}
	require.Empty(t, e.ExtractWasm([]wasmir.Instruction{local, ptr, store, global, length, next}))
	require.Contains(t, e.ExtractWasm([]wasmir.Instruction{local, ptr, store, local, length, next}), want)
	require.Contains(t, e.ExtractWasm([]wasmir.Instruction{local, {Kind: wasmir.InstrI32Const, I32Const: -8}, {Kind: wasmir.InstrI32Add}, ptr, store, local, length, store}), want)
}
