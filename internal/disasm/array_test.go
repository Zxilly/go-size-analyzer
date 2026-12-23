package disasm

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestArrayIndexNeedsMatchingHeaderAndGuard(t *testing.T) {
	// MOVQ table+8(SB),CX; CMPQ AX,CX; JAE panic; MOVQ table(SB),CX;
	// MOVQ (CX)(AX*8),AX; RET; panic: CALL runtime.panicBounds
	code, err := hex.DecodeString("488b0d011000004839c8730c488b0ded0f0000488b04c1c3e8e31f0000")
	require.NoError(t, err)
	calls := map[uint64]string{0x2000: "panicBounds"}
	want := []PossibleStr{{Addr: 0x1000, Size: 8, Header: true, Array: true}}
	require.Equal(t, want, ArrayReferences(code, 0, "amd64", calls))
	for _, change := range [][2]byte{
		{3, 9},     // length and pointer loads from unrelated globals
		{9, 0xd0},  // compare an unrelated register
		{10, 0x7d}, // signed comparison
		{22, 0xd1}, // load using the unchecked index
		{22, 0x81}, // stride smaller than the load
		{25, 0xe4}, // unrelated call
	} {
		bad := append([]byte(nil), code...)
		bad[change[0]] = change[1]
		require.Empty(t, ArrayReferences(bad, 0, "amd64", calls), "change %v", change)
	}
	for i := range code {
		require.Empty(t, ArrayReferences(code[:i], 0, "amd64", calls))
	}
}

func TestArrayTraceNeedsWholeElement(t *testing.T) {
	var trace arrayTrace
	trace.regs[1] = arrayValue{addr: 0x1000}
	trace.regs[2] = arrayValue{stride: 16}
	load := arrayOp{kind: arrayLoad, base: 1, index: 2, scale: 1, width: 8}
	require.True(t, trace.step(load))
	require.False(t, trace.reads[0].complete())
	require.True(t, trace.step(load))
	require.False(t, trace.reads[0].complete())
	load.addr = 8
	require.True(t, trace.step(load))
	require.True(t, trace.reads[0].complete())
	load.addr = 9
	require.False(t, trace.step(load))
}
