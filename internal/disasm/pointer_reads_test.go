package disasm

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPointerReadsX86(t *testing.T) {
	const (
		header = "488b1cca 488b4cca08" // BX = data, CX = len
		guard  = "4839ce 7c01 c3"      // SI < CX
		load   = "488b04f3"            // AX = (BX)(SI*8)
		spill  = "4889442408"
		reload = "488b442408"
		fields = "8b38 448b4004 037808"
	)
	for _, tt := range []struct {
		name, body string
		size       uint64
	}{
		{"three fields", guard + load + fields, 12},
		{"gap", guard + load + "8b38 037808", 4},
		{"no guard", load + fields, 0},
		{"different length", "4839d6 7c01 c3" + load + fields, 0},
		{"wrong edge", "4839ce 7d01 c3" + load + fields, 0},
		{"different index", guard + "488b04fb" + fields, 0},
		{"not pointers", guard + "488b04b3" + fields, 0},
		{"clobbered base", "31db" + guard + load + fields, 0},
		{"clobbered length", "31c9" + guard + load + fields, 0},
		{"clobbered leaf", guard + load + "31c0" + fields, 0},
		{"spill", guard + load + spill + "31c0" + reload + fields, 12},
		{"address taken", guard + load + spill + "488d542408" + reload + fields, 0},
		{"partial overwrite", guard + load + spill + "894c240c" + reload + fields, 0},
		{"call", guard + load + "e800000000" + fields, 0},
		{"write", guard + load + "8938", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			code := domainHex(t, header, tt.body, "c3")
			require.Equal(t, []uint64{tt.size}, tracePointerReads(code, 4096, "amd64", []uint64{4096}))
		})
	}
}

func TestPointerReadsARM(t *testing.T) {
	// LDP (R14), (R14, R15); CMP R15, R4; BLT +2; RET
	const header = "ce3d40a9 9f000feb 4b000054 c0035fd6"
	for _, tt := range []struct {
		name, body string
		size       uint64
	}{
		{"pair", "c07964f8 05184029 000840b9", 12}, // MOVD (R14)(R4<<3), R0; LDPW; MOVWU
		{"wrong scale", "c06964f8 05184029", 0},
		{"wrong index", "c07965f8 05184029", 0},
		{"wrong base", "207864f8 05184029", 0},
		{"clobbered", "c07964f8 e0031faa 05184029", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			code := domainHex(t, header, tt.body, "c0035fd6")
			require.Equal(t, []uint64{tt.size}, tracePointerReads(code, 4096, "arm64", []uint64{4096}))
		})
	}
}
