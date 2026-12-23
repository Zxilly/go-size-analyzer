package disasm

import (
	"encoding/binary"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sliceTestPC, sliceTestPanic = 0x1000, 0x9000

// sliceTestCode checks BX against the length at 8(AX), then runs body with the
// slice pointer in DX. The failing branch calls the panic helper.
func sliceTestCode(length, jump byte, body ...byte) []byte {
	code := []byte{0x48, 0x8b, 0x48, length, 0x48, 0x39, 0xcb, jump, byte(4 + len(body)), 0x48, 0x8b, 0x10}
	code = append(append(code, body...), 0xc3, 0xe8)
	return binary.LittleEndian.AppendUint32(code, uint32(sliceTestPanic-(sliceTestPC+len(code)+4)))
}

func TestInitSliceAccess(t *testing.T) {
	const jae = 0x73
	load := []byte{0x0f, 0xb6, 0x4c, 0x9a, 0x02} // MOVZX ECX, byte [RDX+RBX*4+2]
	good := sliceTestCode(8, jae, load...)
	calls := map[uint64]string{sliceTestPanic: "panicBounds"}
	want := []SliceAccess{{Stride: 4, Param: true}}

	facts, ok := InitSliceFacts(good, sliceTestPC, "amd64", calls)
	require.True(t, ok)
	assert.Equal(t, want, facts.Accesses)

	for name, test := range map[string]struct {
		code  []byte
		calls map[uint64]string
	}{
		"signed comparison":     {code: sliceTestCode(8, 0x7d, load...)},
		"inclusive comparison":  {code: sliceTestCode(8, 0x77, load...)},
		"capacity check":        {code: sliceTestCode(16, jae, load...)},
		"slice panic":           {code: good, calls: map[uint64]string{sliceTestPanic: "panicSliceB"}},
		"unknown callee":        {code: good, calls: map[uint64]string{}},
		"field past element":    {code: sliceTestCode(8, jae, 0x0f, 0xb6, 0x4c, 0x9a, 0x05)},
		"read past element":     {code: sliceTestCode(8, jae, 0x8b, 0x4c, 0x9a, 0x02)},
		"address only":          {code: sliceTestCode(8, jae, 0x48, 0x8d, 0x4c, 0x9a, 0x02)},
		"index changed":         {code: sliceTestCode(8, jae, append([]byte{0x89, 0xdb}, load...)...)},
		"pointer changed":       {code: sliceTestCode(8, jae, append([]byte{0x48, 0x8b, 0x12}, load...)...)},
		"scaled index compared": {code: sliceTestCode(8, jae, append(slices.Clone(load), 0x48, 0xc1, 0xe3, 0x02, 0x48, 0x39, 0xcb)...)},
		"loop head":             {code: sliceTestCode(8, jae, append(slices.Clone(load), 0xeb, 0xf9)...)},
		"indirect jump":         {code: sliceTestCode(8, jae, append(slices.Clone(load), 0xff, 0xe1)...)},
		"undecodable":           {code: append(slices.Clone(good), 0x06)},
	} {
		t.Run(name, func(t *testing.T) {
			if test.calls == nil {
				test.calls = calls
			}
			facts, _ := InitSliceFacts(test.code, sliceTestPC, "amd64", test.calls)
			assert.Empty(t, facts.Accesses)
		})
	}

	for n := range good {
		facts, _ := InitSliceFacts(good[:n], sliceTestPC, "amd64", calls)
		assert.Empty(t, facts.Accesses, "truncated to %d bytes", n)
	}
	_, ok = InitSliceFacts(good, ^uint64(0)-4, "amd64", calls)
	assert.False(t, ok)
	_, ok = InitSliceFacts(good, sliceTestPC, "386", calls)
	assert.False(t, ok)
}

func TestInitSliceStores(t *testing.T) {
	// code stores 0x2000 to 0x3000 and the given words behind it.
	code := func(words ...[2]uint64) []byte {
		out := []byte{0xb8, 0x00, 0x20, 0x00, 0x00} // MOV EAX, 0x2000
		disp := func(addr uint64) uint32 { return uint32(addr - (sliceTestPC + uint64(len(out)) + 11)) }
		for _, w := range words {
			out = append(out, 0x48, 0xc7, 0x05) // MOVQ imm32, disp32(RIP)
			rel := disp(w[0]) + 3
			out = binary.LittleEndian.AppendUint32(out, rel)
			out = binary.LittleEndian.AppendUint32(out, uint32(w[1]))
		}
		out = append(out, 0x48, 0x89, 0x05) // MOVQ RAX, disp32(RIP)
		out = binary.LittleEndian.AppendUint32(out, uint32(0x3000-(sliceTestPC+uint64(len(out))+4)))
		return append(out, 0xc3)
	}
	for name, test := range map[string]struct {
		words [][2]uint64
		want  []InitSlice
	}{
		"slice":           {words: [][2]uint64{{0x3008, 5}, {0x3010, 7}}, want: []InitSlice{{0x3000, 0x2000, 5}}},
		"length over cap": {words: [][2]uint64{{0x3008, 8}, {0x3010, 7}}},
		"empty":           {words: [][2]uint64{{0x3008, 0}, {0x3010, 7}}},
		"no capacity":     {words: [][2]uint64{{0x3008, 5}}},
		"written twice":   {words: [][2]uint64{{0x3008, 5}, {0x3010, 7}, {0x3008, 5}}},
		"unaligned":       {words: [][2]uint64{{0x3008, 5}, {0x3010, 7}, {0x300c, 1}}},
	} {
		t.Run(name, func(t *testing.T) {
			facts, ok := InitSliceFacts(code(test.words...), sliceTestPC, "amd64", nil)
			require.True(t, ok)
			assert.Equal(t, test.want, facts.Slices)
		})
	}
}

func TestInitSliceBranchCandidate(t *testing.T) {
	targets := map[uint64]bool{sliceTestPC - 4: true}
	for _, tc := range []struct {
		arch string
		code []byte
	}{
		{"amd64", []byte{0xe8, 0xf7, 0xff, 0xff, 0xff}},
		{"amd64", []byte{0xe9, 0xf7, 0xff, 0xff, 0xff}},
		{"amd64", []byte{0xeb, 0xfa}},
		{"arm64", []byte{0xff, 0xff, 0xff, 0x97}},
		{"arm64", []byte{0xff, 0xff, 0xff, 0x17}},
	} {
		assert.True(t, SliceBranchCandidate(tc.code, sliceTestPC, tc.arch, targets))
		assert.False(t, SliceBranchCandidate(tc.code, sliceTestPC+4, tc.arch, targets))
		assert.False(t, SliceBranchCandidate(tc.code[:len(tc.code)-1], sliceTestPC, tc.arch, targets))
	}
}
