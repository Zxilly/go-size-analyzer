package disasm

import (
	"encoding/binary"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

var boundsCalls = map[uint64]string{0x2000: "panicBounds"}

// boundsRefs drops the provenance of each result.
func boundsRefs(code []byte, arch string) []PossibleStr {
	refs := ArrayReferences(code, 0, arch, boundsCalls)
	for i := range refs {
		refs[i].PC = 0
	}
	return refs
}

// boundsX86 assembles CMPQ AX,$n; JAE panic; body; RET; panic: CALL. The
// near branch lets the body and the padding before the panic have any size.
func boundsX86(t *testing.T, body string, pad int, call uint64) []byte {
	t.Helper()
	middle, err := hex.DecodeString(strings.ReplaceAll(body, " ", ""))
	require.NoError(t, err)
	middle = append(middle, 0xc3)
	for range pad {
		middle = append(middle, 0x90)
	}
	code := append([]byte{0x48, 0x83, 0xf8, 0x28, 0x0f, 0x83}, binary.LittleEndian.AppendUint32(nil, uint32(len(middle)))...)
	code = append(code, middle...)
	code = append(code, 0xb9, 0x28, 0, 0, 0, 0xe8) // MOVL $40,CX; CALL
	return binary.LittleEndian.AppendUint32(code, uint32(call-uint64(len(code))-4))
}

const boundsLEA = "488d0d00100000 " // LEAQ table(SB),CX

func TestWordGuard(t *testing.T) {
	// MOVZX (AX),AX; CMPW AX,$1330; JAE end; LEAQ table,CX; MOVZX (CX)(AX),AX
	code, err := hex.DecodeString("0fb700663d3205730b488d0d001000000fb60401c3")
	require.NoError(t, err)
	require.Equal(t, []PossibleStr{{Addr: 0x1010, Size: 1330, Array: true}}, boundsRefs(code, "amd64"))
	small, err := hex.DecodeString("0fb7006683f828730b488d0d001000000fb60401c3")
	require.NoError(t, err)
	require.Equal(t, []PossibleStr{{Addr: 0x1010, Size: 40, Array: true}}, boundsRefs(small, "amd64"))
	for name, change := range map[string][2]byte{
		"signed":           {7, 0x7d},
		"source changed":   {2, 0x08},
		"byte load":        {1, 0xb6},
		"unrelated index":  {19, 0x11},
		"branch into read": {8, 7},
		"outside function": {8, 60},
	} {
		bad := append([]byte(nil), code...)
		bad[change[0]] = change[1]
		require.Empty(t, boundsRefs(bad, "amd64"), name)
	}
}

func TestBoundsRejectStackPointer(t *testing.T) {
	var code []byte
	// ADRP/ADD; CMP SP,#40; B.HS panic; RET; BL panicBounds
	for _, word := range []uint32{0x90000001, 0x91040021, 0xf100a3ff, 0x54000042, 0xd65f03c0, 0x94000001} {
		code = binary.LittleEndian.AppendUint32(code, word)
	}
	require.Empty(t, ArrayReferences(code, 0x1000, "arm64", map[uint64]string{0x1018: "panicBounds"}))
}

func TestBoundsX86(t *testing.T) {
	// LEAQ is the first instruction of the body unless a prefix precedes it.
	for name, test := range map[string]struct {
		body   string
		before uint64 // bytes before LEAQ
		size   uint64
	}{
		"byte":                 {boundsLEA + "0fb60401", 0, 40},
		"word":                 {boundsLEA + "0fb70441", 0, 80},
		"quad":                 {boundsLEA + "488b04c1", 0, 320},
		"float":                {boundsLEA + "f20f1004c1", 0, 320},
		"address in register":  {boundsLEA + "488d0cc1 488b01", 0, 320},
		"compare low endpoint": {boundsLEA + "488d14c1 8b5cc104 393a", 0, 320},
		"copied index":         {"4889c2 " + boundsLEA + "0fb70451", 3, 80},
		"spills and global":    {"44889c2450000000 4c896c2478 4c8b1d00300000 " + boundsLEA + "0fb70441 4885d2", 20, 80},
		"two words":            {"48c1e004 " + boundsLEA + "488b1401 488b5c0108", 4, 640},
		"two words, add":       {"48c1e004 " + boundsLEA + "488b1401 4803540108", 4, 640},
		"one wide load":        {"48c1e004 " + boundsLEA + "0f100401", 4, 640},
	} {
		t.Run(name, func(t *testing.T) {
			want := []PossibleStr{{Addr: 10 + test.before + 7 + 0x1000, Size: test.size, Array: true}}
			for _, pad := range []int{0, 1000} {
				require.Equal(t, want, boundsRefs(boundsX86(t, test.body, pad, 0x2000), "amd64"))
			}
		})
	}
	for name, body := range map[string]string{
		"no load":                boundsLEA,
		"other index":            boundsLEA + "0fb70451",
		"wider stride":           boundsLEA + "0fb704c1",
		"narrow stride":          boundsLEA + "488b0441",
		"next element":           boundsLEA + "0fb7444102",
		"index changed":          "ffc0 " + boundsLEA + "0fb70441",
		"low byte changed":       "b001 " + boundsLEA + "0fb70441",
		"index reloaded":         "488b442410 " + boundsLEA + "0fb70441",
		"base reloaded":          boundsLEA + "488b4c2410 0fb70441",
		"conditional index":      "480f44c2 " + boundsLEA + "0fb70441",
		"first word":             "48c1e004 " + boundsLEA + "488b1401",
		"same word twice":        "48c1e004 " + boundsLEA + "488b1401 488b1c01",
		"crosses the element":    "48c1e004 " + boundsLEA + "488b1401 488b5c010c",
		"store only":             boundsLEA + "66891441",
		"stack array too":        boundsLEA + "0fb70c41 488b54c410",
		"second table":           boundsLEA + "0fb70c41 488d1500500000 0fb71442",
		"second table, unknown":  boundsLEA + "0fb70c41 488d1500500000 0fb7147a",
		"control flow first":     "7500 " + boundsLEA + "0fb70441",
		"unknown instruction":    "0fa2 " + boundsLEA + "0fb70441",
		"locked":                 boundsLEA + "0fb70c41 f0480fc111",
		"index overwritten, DIV": "48f7f3 " + boundsLEA + "0fb70441",
	} {
		t.Run(name, func(t *testing.T) {
			require.Empty(t, ArrayReferences(boundsX86(t, body, 0, 0x2000), 0, "amd64", boundsCalls))
		})
	}
}

func TestBoundsX86NeedsGuard(t *testing.T) {
	code := boundsX86(t, boundsLEA+"0fb70441", 0, 0x2000)
	require.Len(t, ArrayReferences(code, 0, "amd64", boundsCalls), 1)
	require.Empty(t, ArrayReferences(boundsX86(t, boundsLEA+"0fb70441", 0, 0x2010), 0, "amd64", boundsCalls), "unrelated call")
	for name, change := range map[string][2]byte{
		"32-bit comparison": {0, 0x40},
		"signed branch":     {5, 0x8d},
		"inverted branch":   {5, 0x82},
		"inclusive branch":  {5, 0x86},
		"one element":       {3, 1},
		"negative limit":    {3, 0xff},
	} {
		bad := append([]byte(nil), code...)
		bad[change[0]] = change[1]
		require.Empty(t, ArrayReferences(bad, 0, "amd64", boundsCalls), name)
	}
	for i := range code {
		require.Empty(t, ArrayReferences(code[:i], 0, "amd64", boundsCalls))
	}
	// JMP to the LEAQ after the return: the check no longer dominates it.
	joined := boundsX86(t, boundsLEA+"0fb70441 c3 ebf2", 0, 0x2000)
	require.Empty(t, ArrayReferences(joined, 0, "amd64", boundsCalls), "join")
	// A long straight-line block exceeds the budget.
	long := boundsX86(t, strings.Repeat("90", boundsWindow)+boundsLEA+"0fb70441", 0, 0x2000)
	require.Empty(t, ArrayReferences(long, 0, "amd64", boundsCalls), "budget")
}
