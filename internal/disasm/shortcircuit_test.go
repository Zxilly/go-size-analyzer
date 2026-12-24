package disasm

import (
	"encoding/binary"
	"encoding/hex"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// shortX86 prefixes a bounds-checked body with the definition of its index.
func shortX86(t *testing.T, def, body string) []PossibleStr {
	t.Helper()
	prefix, err := hex.DecodeString(strings.ReplaceAll(def, " ", ""))
	require.NoError(t, err)
	code := append(prefix, boundsX86(t, body, 0, 0x2000-uint64(len(prefix)))...)
	return boundsRefs(code, "amd64")
}

func TestShortCircuitX86(t *testing.T) {
	const (
		def   = "8b442410 "                 // MOVL 16(SP), AX
		first = boundsLEA + "0fb61401 85d2" // LEAQ a, CX; MOVBLZX (CX)(AX*1), DX; TESTL DX, DX
		out   = " 750d "                    // JNE to the RET
		next  = "488d3d00200000 "           // LEAQ b, DI
		load  = "0fb63407 85f6"             // MOVBLZX (DI)(AX*1), SI; TESTL SI, SI
	)
	a := PossibleStr{Addr: 4 + 10 + 7 + 0x1000, Size: 40, Array: true}
	b := PossibleStr{Addr: 4 + 10 + 22 + 0x2000, Size: 40, Array: true}
	require.Equal(t, []PossibleStr{a, b}, shortX86(t, def, first+out+next+load))
	for name, def := range map[string]string{
		"byte load":           "0fb64010",
		"word load":           "0fb74010",
		"register":            "89d8",
		"definition then nop": "89d8 6690",
		"copied":              "89c3 4889d8",
	} {
		refs := shortX86(t, def, first+out+next+load)
		require.Len(t, refs, 2, name)
		require.EqualValues(t, 40, refs[1].Size, name)
	}
	for name, test := range map[string]struct{ def, body string }{
		"no definition":            {"90909090", first + out + next + load},
		"signed index":             {"4863c0 90", first + out + next + load},
		"full word index":          {"488b4010", first + out + next + load},
		"definition before a call": {"89d8 ffd3", first + out + next + load},
		"index compared":           {def, boundsLEA + "0fb61401 83f805 7d0d " + next + load},
		"index compared again":     {def, first + " 83f805 7d0d " + next + load},
		"flags of the index":       {def, boundsLEA + "0fb61401 85c0 750d " + next + load},
		"element not loaded last":  {def, boundsLEA + "0fb61401 89da 85d2 750d " + next + load},
		"compared with a register": {def, boundsLEA + "0fb61401 39da 750d " + next + load},
		"element overwritten":      {def, boundsLEA + "0fb61401 49f7e0 85d2 750d " + next + load},
		"unconditional":            {def, first + " eb0d " + next + load},
		"branch into second":       {def, first + " 7500 " + next + load},
		"loop back into second":    {def, first + out + next + load + "75f1"},
		"index changed":            {def, first + " 750f ffc0 " + next + load},
		"low byte changed":         {def, first + " 750f b001 " + next + load},
		"another index":            {def, first + out + next + "0fb6341f 85f6"},
		"next element":             {def, first + " 750e " + next + "0fb6740701 85f6"},
		"incomplete element":       {def, first + out + next + "0fb634c7 85f6"},
		"address only":             {def, first + out + next + "85f6"},
		"overlap":                  {def, first + out + "488d3df50f0000 " + load},
	} {
		require.Equal(t, []PossibleStr{a}, shortX86(t, test.def, test.body), name)
	}
}

func shortARM(words []uint32) []byte {
	var code []byte
	for _, word := range words {
		code = binary.LittleEndian.AppendUint32(code, word)
	}
	return code
}

func TestShortCircuitARM(t *testing.T) {
	valid := []uint32{
		0xb943e7e2, // MOVWU 996(RSP), R2
		0xaa0203e4, // MOVD R2, R4
		0xf117f89f, // CMP $1534, R4
		0x54000162, // BHS panic
		0xb0000005, // ADRP
		0x910780a5, // ADD $480, R5, R5
		0x386468a6, // MOVBU (R5)(R4), R6
		0x37000086, // TBNZ $0, R6, done
		0xb0000006, // ADRP
		0x911f80c6, // ADD $2016, R6, R6
		0x386468c4, // MOVBU (R6)(R4), R4
		0xd65f03c0, // done: RET
		0xd503201f, // NOP
		0xd503201f, // NOP
		0,          // panic: BL panicBounds
	}
	valid[14] = 0x94000000 | (0x2000-14*4)/4
	want := []PossibleStr{{Addr: 0x11e0, Size: 1534, Array: true}, {Addr: 0x17e0, Size: 1534, Array: true}}
	require.Equal(t, want, boundsRefs(shortARM(valid), "arm64"))
	for _, def := range []uint32{0xd3407c44, 0x2a0203e4, 0x53003c44, 0x39400044, 0x79400044} { // unsigned register extensions and loads
		narrow := slices.Clone(valid)
		narrow[1] = def
		require.Equal(t, want, boundsRefs(shortARM(narrow), "arm64"))
	}
	flags := slices.Insert(slices.Clone(valid), 7, 0x710004df) // CMPW $1, R6
	flags[3] += 1 << 5
	flags[8] = 0x54000080 // BEQ done
	flags[15]--
	require.Equal(t, want, boundsRefs(shortARM(flags), "arm64"))
	flags[8] = 0xb5000084 // CBNZ R4, done
	require.Equal(t, want[:1], boundsRefs(shortARM(flags), "arm64"))
	flags[8] = 0x54000080
	flags[7] = 0x7100049f // CMPW $1, R4
	require.Equal(t, want[:1], boundsRefs(shortARM(flags), "arm64"))
	for name, change := range map[string]struct {
		at   int
		word uint32
	}{
		"signed load":           {0, 0xb983e7e2}, // MOVW
		"full word load":        {0, 0xf941f3e2}, // MOVD
		"other definition":      {1, 0x91000444}, // ADD $1, R2, R4
		"sign extension":        {1, 0x93407c44}, // MOVW R2, R4
		"index decides":         {7, 0x37000084}, // TBNZ $0, R4
		"unrelated value":       {7, 0x37000087}, // TBNZ $0, R7
		"unrelated flags":       {7, 0x54000081}, // BNE
		"unconditional":         {7, 0x14000004}, // B
		"branch to second load": {7, 0x37000026}, // TBNZ $0, R6, +4
		"different index":       {10, 0x386368c4},
		"index overwritten":     {8, 0xd2800024}, // MOVD $1, R4
		"wider element":         {10, 0x786468c4},
	} {
		bad := slices.Clone(valid)
		bad[change.at] = change.word
		require.Equal(t, want[:1], boundsRefs(shortARM(bad), "arm64"), name)
	}
}
