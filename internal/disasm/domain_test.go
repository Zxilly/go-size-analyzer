package disasm

import (
	"encoding/binary"
	"encoding/hex"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func domainHex(t *testing.T, code ...string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(strings.Join(code, ""), " ", ""))
	require.NoError(t, err)
	return b
}

func TestDomainReferencesX86(t *testing.T) {
	const (
		load  = "440fb60c38" // MOVZX (AX)(DI*1), R9
		scale = "4f8d0c49"   // LEAQ (R9)(R9*2), R9
		base  = "4c8d1d00100000"
		read  = "4f8b3ccb 4f8b4ccb08" // MOVQ (R11)(R9*8), R15; MOVQ 8(R11)(R9*8), R9
		ret   = "c3"
		rest  = scale + base + read + ret
	)
	for _, tt := range []struct {
		name string
		code []byte
		base int // offset of the end of the LEAQ, zero if rejected
	}{
		{"direct", domainHex(t, load, rest), 16},
		{"copied", domainHex(t, load, "4589ca", "4589d1", rest), 22},                                   // MOVL R9, R10; MOVL R10, R9
		{"branch", domainHex(t, load, "4180fb01 7501 c3", rest), 23},                                   // CMPL R11, $1; JNE; RET
		{"compared", domainHex(t, load, "4183f910", rest), 0},                                          // CMPL R9, $16
		{"compared copy", domainHex(t, load, "4589ca 4183fa10", rest), 0},                              // MOVL R9, R10; CMPL R10, $16
		{"tested", domainHex(t, load, "4585c9", rest), 0},                                              // TESTL R9, R9
		{"masked", domainHex(t, load, "4183e10f", rest), 0},                                            // ANDL $15, R9
		{"saved", domainHex(t, load, "44884c242d", rest), 0},                                           // MOVB R9, 45(SP)
		{"restored", domainHex(t, "440fb64c2430", rest), 0},                                            // MOVZX 48(SP), R9
		{"signed", domainHex(t, "440fbe0c38", rest), 0},                                                // MOVSX
		{"word", domainHex(t, "440fb70c38 440fb6d0", rest), 0},                                         // MOVZX word
		{"call", domainHex(t, load, "e800000000", rest), 0},                                            // CALL
		{"joined", domainHex(t, "7505", load, rest), 0},                                                // JNE to the scaling
		{"displaced index", domainHex(t, load, "4d8d4901", rest), 0},                                   // LEAQ 1(R9), R9
		{"stride", domainHex(t, load, scale, base, "4f8b3c8b 4f8b4c8b08", ret), 0},                     // scale 4
		{"pointer only", domainHex(t, load, scale, base, "4f8b3ccb", ret), 0},                          // one word
		{"misplaced length", domainHex(t, load, scale, base, "4f8b3ccb 4f8b4ccb18", ret), 0},           // offset 24
		{"store", domainHex(t, load, scale, base, "4f893ccb 4f894ccb08", ret), 0},                      // MOVQ to the table
		{"other table", domainHex(t, load, scale, base, "4f8b3ccb 4c8d1d00200000 4f8b4ccb08"), 0},      // two bases
		{"dynamic base", domainHex(t, load, scale, "0f1f00", "4f8b3ccb 4f8b4ccb08", ret, ret, ret), 0}, // unknown R11
	} {
		t.Run(tt.name, func(t *testing.T) {
			const pc = 0x401000
			refs := DomainReferences(tt.code, pc, "amd64")
			if tt.base == 0 {
				require.Empty(t, refs)
				return
			}
			want := pc + uint64(tt.base) + 0x1000
			if want%8 != 0 { // the displacement selects an aligned table
				i := tt.base - 4
				fix := 8 - want%8
				binary.LittleEndian.PutUint32(tt.code[i:], uint32(0x1000+fix))
				require.Empty(t, refs, "unaligned table")
				refs, want = DomainReferences(tt.code, pc, "amd64"), want+fix
			}
			require.Equal(t, []PossibleStr{{Addr: want, Size: 6144, Array: true, Check: CheckSliceTable, PC: pc + uint64(tt.base)}}, refs)
			for n := range tt.code {
				_ = DomainReferences(tt.code[:n], pc, "amd64")
			}
			require.Empty(t, DomainReferences(tt.code, pc, "arm64"))
			require.Empty(t, DomainReferences(tt.code, pc, "wasm"))
			require.Empty(t, DomainReferences(tt.code, ^uint64(3), "amd64"))
		})
	}
}

func TestDomainReferencesARM(t *testing.T) {
	const load, shift, triple, page, low = 0x3863680f, 0xd37d1def, 0x8b0f05ef, 0xb0000011, 0x91010231
	// LDRB (R0)(R3), R15; UBFIZ $3, R15, $8; ADD R15<<1, R15; ADRP; ADD $64, R17
	// ADD R15, R17, R22; MOVD (R17)(R15), R13; MOVD 8(R22), R15; RET
	good := []uint32{load, shift, triple, page, low, 0x8b0f0236, 0xf86f6a2d, 0xf94006cf, 0xd65f03c0}
	insert := func(at int, ins ...uint32) []uint32 { return slices.Insert(slices.Clone(good), at, ins...) }
	replace := func(at int, ins uint32) []uint32 {
		c := slices.Clone(good)
		c[at] = ins
		return c
	}
	for _, tt := range []struct {
		name string
		code []uint32
		read int // index of the first element load, zero if rejected
	}{
		{"direct", good, 6},
		{"negative triple", []uint32{load, 0xcb0f09ef, page, low, 0xcb0f0e36, 0xa94006c0, 0xd65f03c0}, 5},
		{"wrong sign", []uint32{load, 0xcb0f09ef, page, low, 0x8b0f0e36, 0xa94006c0, 0xd65f03c0}, 0},
		{"wrong subtrahend", []uint32{load, 0xcb0e09ef, page, low, 0xcb0f0e36, 0xa94006c0, 0xd65f03c0}, 0},
		{"branch", insert(1, 0x710005bf, 0x54000041, 0xd65f03c0), 9}, // CMPW $1, R13; BNE; RET
		{"extended", insert(1, 0xd3401def), 7},                       // UXTB
		{"compared", insert(1, 0x710041ff), 0},                       // CMPW $16, R15
		{"zero check", insert(1, 0x3400004f), 0},                     // CBZW R15
		{"bit check", insert(1, 0x3600004f), 0},                      // TBZ $0, R15
		{"tested", insert(1, 0x72000dff), 0},                         // TSTW $15, R15
		{"masked", insert(1, 0x12000def), 0},                         // ANDW $15, R15
		{"saved", insert(1, 0x390003ef), 0},                          // MOVB R15, (RSP)
		{"restored", replace(0, 0x394003ef), 0},                      // MOVBU (RSP), R15
		{"signed", replace(0, 0x38e3680f), 0},                        // LDRSB
		{"call", insert(1, 0x94000004), 0},                           // BL
		{"joined", append([]uint32{0x54000041}, good...), 0},         // BNE to the shift
		{"narrow shift", replace(1, 0xd37d0def), 0},                  // UBFIZ of four bits
		{"stride", replace(1, 0xd37e1def), 0},                        // multiplied by 12
		{"misplaced length", replace(7, 0xf9400ecf), 0},              // MOVD 24(R22)
		{"store", replace(6, 0xf82f6a2d), 0},                         // MOVD to the table
	} {
		t.Run(tt.name, func(t *testing.T) {
			const pc = 0x401000
			var code []byte
			for _, ins := range tt.code {
				code = binary.LittleEndian.AppendUint32(code, ins)
			}
			refs := DomainReferences(code, pc, "arm64")
			if tt.read == 0 {
				require.Empty(t, refs)
				return
			}
			require.Equal(t, []PossibleStr{{Addr: 0x402040, Size: 6144, Array: true, Check: CheckSliceTable, PC: pc + uint64(4*tt.read)}}, refs)
			for n := range code {
				_ = DomainReferences(code[:n], pc, "arm64")
			}
		})
	}
}
