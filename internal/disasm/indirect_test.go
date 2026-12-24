package disasm

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The table holds 40 four-byte elements. DX is the element address and AX
// receives the interior pointer, as in x/text/internal/language.addTags.
func TestIndirectArrayX86(t *testing.T) {
	const elements = boundsLEA + "488d1481 488d0481 " // LEAQ (CX)(AX*4),DX; LEAQ (CX)(AX*4),AX
	for name, body := range map[string]string{
		"materialized field": elements + "488d4002 0fb700 0fb71a",
		"add immediate":      elements + "4883c002 0fb700 0fb71a",
		"combined address":   boundsLEA + "488d1481 488d448102 0fb700 0fb71a",
		"constant undone":    elements + "488d4002 0fb718 4883c0fe 0fb718",
		"byte fields":        elements + "488d4002 0fb618 0fb65801 0fb71a",
	} {
		t.Run(name, func(t *testing.T) {
			want := []PossibleStr{{Addr: 0x1011, Size: 160, Array: true}}
			require.Equal(t, want, boundsRefs(boundsX86(t, body, 0, 0x2000), "amd64"))
		})
	}
	for name, body := range map[string]string{
		"one field":            elements + "488d4002 0fb700",
		"next element":         elements + "488d4004 0fb700 0fb71a",
		"previous element":     elements + "488d40fe 0fb700 0fb71a",
		"crosses element":      elements + "488d4002 8b00 0fb71a",
		"index plus constant":  boundsLEA + "4883c002 8b0481",
		"interior indexed":     elements + "488d4002 0fb70418 0fb71a",
		"narrow addition":      elements + "83c002 0fb700 0fb71a",
		"interior incremented": elements + "488d4002 48ffc0 0fb700 0fb71a",
		"another table":        boundsLEA + "488d3500500000 488d1481 488d0486 488d4002 0fb700 0fb71a",
	} {
		t.Run(name, func(t *testing.T) {
			require.Empty(t, ArrayReferences(boundsX86(t, body, 0, 0x2000), 0, "amd64", boundsCalls))
		})
	}
}

func TestIndirectCheckedCopyARM(t *testing.T) {
	// MOVD R9,R0; CMP $263,R0. The high field uses R0, the low field
	// uses R9 after UBFIZ $2,R9,$16,R9.
	head := []uint32{0xaa0903e0, 0xf1041c1f}
	body := []uint32{0xb000000a, 0x9100014a, 0x8b00094b, 0x7940056b, 0xd37e3d29, 0x78696949}
	want := []PossibleStr{{Addr: 0x1000, Size: 1052, Array: true}}
	require.Equal(t, want, boundsRefs(boundsARM(head, body, 0), "arm64"))
	for _, op := range []uint32{0xd37e1d29, 0xd37e3d49} { // eight bits, or a different source
		bad := append([]uint32(nil), body...)
		bad[4] = op
		require.Empty(t, boundsRefs(boundsARM(head, bad, 0), "arm64"))
	}
	bad := append([]uint32{0xd2800009}, body...) // overwrite R9
	require.Empty(t, boundsRefs(boundsARM(head, bad, 0), "arm64"))
}

func TestIndirectArrayARM(t *testing.T) {
	head := []uint32{0xb0000001, 0x91008021, 0xf100a01f} // R1 = 0x1020; CMP $40,R0
	const (
		element = 0x8b000822 // ADD R0<<2, R1, R2
		field   = 0x91000843 // ADD $2, R2, R3
		second  = 0x79400064 // MOVHU (R3), R4
		first   = 0x79400045 // MOVHU (R2), R5
	)
	want := []PossibleStr{{Addr: 0x1020, Size: 160, Array: true}}
	require.Equal(t, want, boundsRefs(boundsARM(head, []uint32{element, field, second, first}, 0), "arm64"))
	for name, body := range map[string][]uint32{
		"one field":       {element, field, second},
		"next element":    {element, 0x91001043, second, first},
		"crosses element": {element, field, 0xb9400064, first},
	} {
		t.Run(name, func(t *testing.T) {
			require.Empty(t, ArrayReferences(boundsARM(head, body, 0), 0, "arm64", boundsCalls))
		})
	}
}
