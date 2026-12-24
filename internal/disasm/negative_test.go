package disasm

import (
	"encoding/binary"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNegativeStartX86(t *testing.T) {
	code, err := hex.DecodeString("48c7c1f4ffffffeb03" + // MOVQ $-12,CX; JMP compare
		"48ffc14881f9330100007d15" + // INCQ CX; CMPQ CX,$307; JGE done
		"4885c97c0d" + // TESTQ CX,CX; JL skip
		"488d1500100000488b1cca" + // LEAQ table,DX; MOVQ (DX)(CX*8),BX
		"ebe2ebe090c3") // JMP increment; skip: JMP increment; NOP; done: RET
	require.NoError(t, err)
	require.Equal(t, []PossibleStr{{Addr: 0x1021, Size: 307 * 8, Array: true}}, boundsRefs(code, "amd64"))
	for name, change := range map[string][2]byte{
		"positive start":      {6, 0},
		"wrong entry":         {8, 0},
		"decrement":           {11, 0xc9},
		"wrong sign register": {23, 0xc0},
		"narrow sign test":    {21, 0x40},
		"wrong condition":     {24, 0x7d},
		"skip misses jump":    {25, 15},
		"wrong index":         {36, 0xc2},
		"wrong scale":         {36, 0x8a},
		"overwritten index":   {35, 0x0c},
		"broken body edge":    {38, 0xe5},
		"broken skip edge":    {40, 0xe3},
	} {
		bad := append([]byte(nil), code...)
		bad[change[0]] = change[1]
		require.Empty(t, boundsRefs(bad, "amd64"), name)
	}
	require.Empty(t, boundsRefs(append([]byte{0xeb, 26}, code...), "amd64"), "another entry into the read")
}

func TestNegativeStartARM(t *testing.T) {
	var code []byte
	for _, word := range []uint32{
		0x92800161, 0x14000002, // MOVD $-12,R1; B compare
		0x91000421, 0xf104cc3f, 0x540000ea, // ADD $1; CMP $307; BGE done
		0xb7f800a1,                         // TBNZ $63,R1,skip
		0xb0000003, 0x91040063, 0xf8617864, // ADRP/ADD R3; MOVD (R3)(R1<<3),R4
		0x17fffff9, 0x17fffff8, 0xd65f03c0, // B increment; skip: B increment; done: RET
	} {
		code = binary.LittleEndian.AppendUint32(code, word)
	}
	require.Equal(t, []PossibleStr{{Addr: 0x1100, Size: 307 * 8, Array: true}}, boundsRefs(code, "arm64"))
	// The decoder folds ADRP and ADD into one op. Neither an entry at
	// the second instruction nor using the index as the pair is safe.
	jump := binary.LittleEndian.AppendUint32(nil, 0x14000008)
	require.Empty(t, boundsRefs(append(jump, code...), "arm64"), "branch into ADD")
	clobber := append([]byte(nil), code...)
	binary.LittleEndian.PutUint32(clobber[6*4:], 0xb0000001)
	binary.LittleEndian.PutUint32(clobber[7*4:], 0x91040021)
	binary.LittleEndian.PutUint32(clobber[8*4:], 0xf8617824)
	require.Empty(t, boundsRefs(clobber, "arm64"), "address overwrites index")
	for name, change := range map[string][2]uint32{
		"nonnegative start": {0, 0xd2800161},
		"nonunit increment": {2, 0x91000821},
		"wrong bit":         {5, 0xb7f000a1},
		"wrong register":    {5, 0xb7f800a2},
		"inverted sign":     {5, 0xb6f800a1},
		"wrong index":       {8, 0xf8627864},
		"index clobbered":   {8, 0xf8617861},
		"broken skip edge":  {10, 0x17fffff9},
	} {
		bad := append([]byte(nil), code...)
		binary.LittleEndian.PutUint32(bad[change[0]*4:], change[1])
		require.Empty(t, boundsRefs(bad, "arm64"), name)
	}
}
