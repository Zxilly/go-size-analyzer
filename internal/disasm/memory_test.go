package disasm

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStaticMemoryOperands(t *testing.T) {
	for _, tt := range []struct {
		arch, code string
		call       uint64
	}{
		// LEAQ src(SB),BX; MOVL $91872,CX; CALL helper
		{"amd64", "488d1df90f0000b9e0660100e8ef1f0000", 0x2000},
		// ADRP +1 page,R1; MOVZ $32,R2; BL helper
		{"arm64", "010000b0020480d2fe070094", 0x2000},
	} {
		t.Run(tt.arch, func(t *testing.T) {
			code, err := hex.DecodeString(tt.code)
			require.NoError(t, err)
			size := uint64(91872)
			if tt.arch == "arm64" {
				size = 32
			}
			e := Extractor{goarch: tt.arch}
			e.SetNativeCalls(nil, tt.call, 0)
			require.Contains(t, e.extractor(code, 0), PossibleStr{Addr: 0x1000, Size: size, Read: true})
			e.SetNativeCalls(nil, 0, tt.call)
			require.Contains(t, e.extractor(code, 0), PossibleStr{Addr: 0x1000, Size: size, Copy: true})
			e.SetNativeCalls(nil, 0, tt.call+4)
			for _, ref := range e.extractor(code, 0) {
				require.False(t, ref.Copy || ref.Read)
			}
		})
	}
}

func TestMemoryOperandsRejectDynamicLengthAndDestination(t *testing.T) {
	s := newWordTracker()
	s.set(0, trackedWord{kind: wordAddress, value: 100})
	s.set(1, trackedWord{kind: wordLoad, value: 200})
	s.set(2, trackedWord{kind: wordLoad, value: 8})
	s.memoryOperands(arm64ABI[:], false)
	require.Empty(t, s.result)
	s.set(2, trackedWord{kind: wordConstant, value: 8})
	s.memoryOperands(arm64ABI[:], true)
	require.Empty(t, s.result)
	s.memoryOperands(arm64ABI[:], false)
	require.Contains(t, s.result, PossibleStr{Addr: 100, Size: 8, Read: true})
}
