package disasm

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"
)

// boundsARM assembles head (ending in a comparison of R0); B.HS panic; body;
// RET; panic: BL.
func boundsARM(head, body []uint32, pad int) []byte {
	words := append([]uint32(nil), head...)
	words = append(words, 0x54000002|uint32(len(body)+pad+2)<<5)
	words = append(words, body...)
	words = append(words, 0xd65f03c0)
	for range pad {
		words = append(words, 0xd503201f)
	}
	words = append(words, 0x94000000|uint32(0x2000/4-len(words)))
	var code []byte
	for _, w := range words {
		code = binary.LittleEndian.AppendUint32(code, w)
	}
	return code
}

func TestBoundsARM(t *testing.T) {
	const adrp, add = 0xb0000001, 0x91008021 // R1 = 0x1020
	short := []uint32{0xf100a01f}            // CMP $40,R0
	for name, test := range map[string]struct {
		head, body []uint32
		size       uint64
	}{
		"byte":          {short, []uint32{adrp, add, 0x38606820}, 40},
		"word":          {short, []uint32{adrp, add, 0x78607820}, 80},
		"signed":        {short, []uint32{adrp, add, 0x78a07820}, 80},
		"quad":          {short, []uint32{adrp, add, 0xf8607820}, 320},
		"float":         {short, []uint32{adrp, add, 0xfc607821}, 320},
		"pair":          {short, []uint32{adrp, add, 0x8b001021, 0xa9400420}, 640},
		"two loads":     {short, []uint32{adrp, add, 0x8b001021, 0xf9400022, 0xf9400423}, 640},
		"shifted limit": {[]uint32{0xf140041f}, []uint32{adrp, add, 0x38606820}, 4096},
		"MOVD limit":    {[]uint32{0xd2827102, 0xeb02001f}, []uint32{adrp, add, 0x78607820}, 10000},
		"MOVK limit":    {[]uint32{0xd2822e22, 0xf2a00022, 0xeb02001f}, []uint32{adrp, add, 0x78607820}, 140002},
		"spill":         {short, []uint32{0xf90013e3, adrp, add, 0x78607822, 0xf94013e3}, 80},
	} {
		t.Run(name, func(t *testing.T) {
			want := []PossibleStr{{Addr: 0x1020, Size: test.size, Array: true}}
			for _, pad := range []int{0, 1000} {
				require.Equal(t, want, boundsRefs(boundsARM(test.head, test.body, pad), "arm64"))
			}
		})
	}
	word := []uint32{adrp, add, 0x78607820}
	for name, test := range map[string][2][]uint32{
		"32-bit comparison":     {{0x7100a01f}, word},
		"other register":        {{0xf100a05f}, word},
		"unknown limit":         {{0xeb02001f}, word},
		"overwritten limit":     {{0xd2827102, 0xf94003e2, 0xeb02001f}, word},
		"limit from other path": {{0xd2827102, 0xb4000023, 0xeb02001f}, word},
		"index changed":         {short, {0x91000400, adrp, add, 0x78607820}},
		"index extended":        {short, {adrp, add, 0x78605820}},
		"wider stride":          {short, {adrp, add, 0x8b000c21, 0x79400020}},
		"next element":          {short, {adrp, add, 0x8b000421, 0x79400420}},
		"first word":            {short, {adrp, add, 0x8b001021, 0xf9400020}},
		"base changed":          {short, {adrp, add, 0xf94003e1, 0x78607820}},
		"writeback":             {short, {adrp, add, 0xf8408422, 0x78607820}},
		"stack array too":       {short, {adrp, add, 0x78607822, 0x910043e3, 0xf8607863}},
		"second table":          {short, {adrp, add, 0x78607822, 0xb0000003, 0x91040063, 0x78607863}},
		"control flow first":    {short, {0xb4000023, adrp, add, 0x78607820}},
		"atomic":                {short, {adrp, add, 0x78607822, 0xc8dffc64}},
	} {
		t.Run(name, func(t *testing.T) {
			require.Empty(t, ArrayReferences(boundsARM(test[0], test[1], 0), 0, "arm64", boundsCalls))
		})
	}
}

func TestSliceArrayKeepsUnrelatedRegisters(t *testing.T) {
	// Reloads of another register separate the header words from their uses,
	// and the panic is more than 128 instructions away.
	ops := []arrayOp{
		{kind: arrayGlobal, dst: 2, addr: 0x1008},
		{kind: arrayRestore, dst: 4},
		{kind: arrayCmp, base: 1, index: 2},
		{kind: arrayHS, addr: 400},
		{kind: arrayGlobal, dst: 2, addr: 0x1000},
		{kind: arrayRestore, dst: 4},
		{kind: arrayLoad, dst: 1, base: 2, index: 1, scale: 8, width: 8},
	}
	for len(ops) < 400 {
		ops = append(ops, arrayOp{kind: arrayPass})
	}
	ops = append(ops, arrayOp{kind: arrayCall, addr: 0x2000})
	for i := range ops {
		ops[i].pc = uint64(i)
	}
	ref, ok := sliceArray(ops, 0, boundsCalls)
	require.True(t, ok)
	require.Equal(t, PossibleStr{Addr: 0x1000, Size: 8, Header: true, Array: true}, ref)
	for _, i := range []int{1, 5} { // reload the length or the pointer itself
		ops[i].dst = 2
		_, ok = sliceArray(ops, 0, boundsCalls)
		require.False(t, ok)
		ops[i].dst = 4
	}
	ops[3].addr++ // not the start of the panic block
	_, ok = sliceArray(ops, 0, boundsCalls)
	require.False(t, ok)
}
