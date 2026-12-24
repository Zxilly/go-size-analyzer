package disasm

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSliceStackX86(t *testing.T) {
	for name, c := range map[string]struct {
		code []byte
		want sliceStackOp
	}{
		"MOVQ DX, 0xa0(SP)":     {[]byte{0x48, 0x89, 0x94, 0x24, 0xa0, 0, 0, 0}, sliceStackOp{off: 0xa0, size: 8, reg: 2, pair: -1, kind: sliceStackStore}},
		"MOVQ 0x30(SP), SI":     {[]byte{0x48, 0x8b, 0x74, 0x24, 0x30}, sliceStackOp{off: 0x30, size: 8, reg: 6, pair: -1, kind: sliceStackLoad}},
		"MOVL DX, 0x10(SP)":     {[]byte{0x89, 0x54, 0x24, 0x10}, sliceStackOp{off: 0x10, size: 4, reg: -1, pair: -1, kind: sliceStackStore}},
		"MOVUPS X15, 0x10(SP)":  {[]byte{0x44, 0x0f, 0x11, 0x7c, 0x24, 0x10}, sliceStackOp{off: 0x10, size: 16, reg: -1, pair: -1, kind: sliceStackStore}},
		"MOVQ $1, 8(SP)":        {[]byte{0x48, 0xc7, 0x44, 0x24, 8, 1, 0, 0, 0}, sliceStackOp{off: 8, size: 8, reg: -1, pair: -1, kind: sliceStackStore}},
		"PUSHQ BP":              {[]byte{0x55}, sliceStackOp{kind: sliceStackUnknown}},
		"SUBQ $32, SP":          {[]byte{0x48, 0x83, 0xec, 0x20}, sliceStackOp{kind: sliceStackUnknown}},
		"MOVQ SP, BP":           {[]byte{0x48, 0x89, 0xe5}, sliceStackOp{}},
		"MOVQ SP, AX":           {[]byte{0x48, 0x89, 0xe0}, sliceStackOp{kind: sliceStackAddress}},
		"LEAQ -8(SP), AX":       {[]byte{0x48, 0x8d, 0x44, 0x24, 0xf8}, sliceStackOp{kind: sliceStackAddress}},
		"LEAQ 24(SP)(CX*1), AX": {[]byte{0x48, 0x8d, 0x44, 0x0c, 0x18}, sliceStackOp{kind: sliceStackAddress}},
		"MOVB $0, 8(SP)(CX*1)":  {[]byte{0xc6, 0x44, 0x0c, 8, 0}, sliceStackOp{kind: sliceStackUnknown}},
		"CMPQ 8(SP), AX":        {[]byte{0x48, 0x39, 0x44, 0x24, 8}, sliceStackOp{}},
		"truncated":             {[]byte{0x48}, sliceStackOp{kind: sliceStackUnknown}},
	} {
		got := sliceStackX86(c.code)
		if c.want.kind == sliceStackNone || c.want.kind == sliceStackUnknown {
			got = sliceStackOp{kind: got.kind} // the other fields are not used
		}
		require.Equal(t, c.want, got, name)
	}
	lea := sliceStackX86([]byte{0x48, 0x8d, 0x44, 0x24, 0x18})
	require.Equal(t, sliceStackAddress, lea.kind)
	require.EqualValues(t, 0x18, lea.off)
}

func TestSliceStackA64(t *testing.T) {
	for name, c := range map[string]struct {
		ins  uint32
		want sliceStackOp
	}{
		"STR X2, [SP, #160]":    {0xf90053e2, sliceStackOp{off: 160, size: 8, reg: 2, pair: -1, kind: sliceStackStore}},
		"LDR X6, [SP, #48]":     {0xf9401be6, sliceStackOp{off: 48, size: 8, reg: 6, pair: -1, kind: sliceStackLoad}},
		"STP X1, X2, [SP, #16]": {0xa9010be1, sliceStackOp{off: 16, size: 16, reg: 1, pair: 2, kind: sliceStackStore}},
		"LDP X1, X2, [SP, #16]": {0xa9410be1, sliceStackOp{off: 16, size: 16, reg: 1, pair: 2, kind: sliceStackLoad}},
		"STR XZR, [SP, #8]":     {0xf90007ff, sliceStackOp{off: 8, size: 8, reg: -1, pair: -1, kind: sliceStackStore}},
		"STR W2, [SP, #8]":      {0xb9000be2, sliceStackOp{off: 8, size: 4, reg: -1, pair: -1, kind: sliceStackStore}},
		"STR Q0, [SP, #16]":     {0x3d8007e0, sliceStackOp{off: 16, size: 16, reg: -1, pair: -1, kind: sliceStackStore}},
		"STR X30, [SP, #-32]!":  {0xf81e0ffe, sliceStackOp{kind: sliceStackUnknown}},
		"ADD X0, SP, #24":       {0x910063e0, sliceStackOp{off: 24, kind: sliceStackAddress}},
		"SUB X29, SP, #8":       {0xd10023fd, sliceStackOp{}},
		"SUB #32 from SP":       {0xd10083ff, sliceStackOp{kind: sliceStackUnknown}},
		"STR X2, [X1]":          {0xf9000022, sliceStackOp{}},
		"STR X2, [SP, X3]":      {0xf8236be2, sliceStackOp{kind: sliceStackUnknown}},
	} {
		require.Equal(t, c.want, sliceStackA64(binary.LittleEndian.AppendUint32(nil, c.ins)), name)
	}
}

func TestSliceSlots(t *testing.T) {
	a, b := sliceSlot{8, sliceValue{a: 1, ma: 1}}, sliceSlot{16, sliceValue{a: 2, ma: 1}}
	slots := []sliceSlot{a, b}
	require.Equal(t, []sliceSlot{b}, dropSlots(slots, &sliceStackOp{off: 12, size: 4}))
	require.Equal(t, []sliceSlot{a, b}, slots, "states share the array")
	require.Equal(t, []sliceSlot{a}, meetSlots(slots, []sliceSlot{a, {16, a.value}}))
	require.Empty(t, meetSlots(slots, nil))
}
