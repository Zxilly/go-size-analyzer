package disasm

import (
	"encoding/hex"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	copyRepHex   = "488d3500010000 b9c8000000 f348a5"
	copyLoopHex  = "488d0d00010000 ba04000000" + copyLoopBody
	copyLoopBody = "440f1031 440f1130 440f107110 440f117010 440f107120 440f117020 440f107130 440f117030" +
		"4883c140 4883c040 ffca 75ce"
	copyLoopTail = "440f1031 440f1130 440f107110 440f117010 440f10711c 440f11701c"
)

func copyHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	require.NoError(t, err)
	return b
}

func copyWords(words ...uint32) []byte {
	var b []byte
	for _, w := range words {
		b = arrayLE.AppendUint32(b, w)
	}
	return b
}

func TestCopyReferencesAmd64(t *testing.T) {
	for _, tt := range []struct {
		name, code string
		want       []PossibleStr
	}{
		{"rep", copyRepHex, []PossibleStr{{Addr: 0x1107, Size: 1600, Copy: true}}},
		{"rep negative displacement", "90 488d35f8ffffff b901000000 f348a5", []PossibleStr{{Addr: 0x1000, Size: 8, Copy: true}}},
		{"loop", copyLoopHex + "c3", []PossibleStr{{Addr: 0x1107, Size: 256, Copy: true}}},
		{"loop overlapping tail", copyLoopHex + copyLoopTail, []PossibleStr{{Addr: 0x1107, Size: 300, Copy: true}}},
		{"loop longest tail", copyLoopHex + "440f1031 440f1130 440f107110 440f117010 440f107120 440f117020 440f10712f 440f11702f", []PossibleStr{{Addr: 0x1107, Size: 319, Copy: true}}},
		{"tail load without store", copyLoopHex + "440f1031 440f1131", []PossibleStr{{Addr: 0x1107, Size: 256, Copy: true}}},
		{"tail with a gap", copyLoopHex + "440f107110 440f117010", []PossibleStr{{Addr: 0x1107, Size: 256, Copy: true}}},
		// R12 needs a SIB byte, R13 a displacement, and R8 a longer MOVL and DECL.
		{
			"extended registers", "4c8d2500010000 41b805000000" +
				"450f103424 450f117500 450f10742410 450f117510 450f10742420 450f117520 450f10742430 450f117530" +
				"4983c440 4983c540 41ffc8 75c8 450f107424f9 450f1175f9",
			[]PossibleStr{{Addr: 0x1107, Size: 329, Copy: true}},
		},
		{"both", copyLoopHex + copyRepHex, []PossibleStr{{Addr: 0x1107, Size: 256, Copy: true}, {Addr: 0x1145, Size: 1600, Copy: true}}},

		{"inside immediate", "b8" + copyRepHex, nil},
		{"loop inside immediate", "b8" + copyLoopHex, nil},
		{"after undecodable byte", "06" + copyRepHex, nil},
		{"zero words", "488d3500010000 b900000000 f348a5", nil},
		{"zero iterations", "488d0d00010000 ba00000000" + copyLoopBody, nil},
		{"wrong source register", "488d3d00010000 b9c8000000 f348a5", nil},
		{"source not static", "488d7608 90909090 b9c8000000 f348a5", nil},
		{"count not constant", "488d3500010000 4889c19090 f348a5", nil},
		{"interrupted", "488d3500010000 b9c8000000 90 f348a5", nil},
		{"rep stos", "488d3500010000 b9c8000000 f348ab", nil},
		{"rep movsb", "488d3500010000 b9c8000000 f3a4", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, CopyReferences(copyHex(t, tt.code), 0x1000, "amd64"))
		})
	}
	t.Run("altered loop", func(t *testing.T) {
		code := copyHex(t, copyLoopHex)
		for i := range code {
			require.Empty(t, CopyReferences(code[:i], 0x1000, "amd64"), "truncated at %d", i)
			if i >= 3 && i < 7 || i >= 8 && i < 12 {
				continue // address and count
			}
			for bit := range 8 {
				bad := slices.Clone(code)
				bad[i] ^= 1 << bit
				require.Empty(t, CopyReferences(bad, 0x1000, "amd64"), "byte %d bit %d", i, bit)
			}
		}
	})
	t.Run("address overflow", func(t *testing.T) {
		code := copyHex(t, copyRepHex)
		require.Empty(t, CopyReferences(code, ^uint64(0)-3, "amd64"))
		require.Empty(t, CopyReferences(code, ^uint64(0)-0x110, "amd64"))
	})
	t.Run("decode limit", func(t *testing.T) {
		code := append(slices.Repeat([]byte{0x90}, maxCopyDecode), copyHex(t, copyRepHex)...)
		require.Len(t, CopyReferences(code, 0x1000, "amd64"), 1)
		require.Empty(t, CopyReferences(append([]byte{0x90}, code...), 0x1000, "amd64"))
	})
}

// Compiler output for *p = v, with v at page 0x3000+0x4c0 and p in R0.
var (
	copyArmAddr = []uint32{0xd0000001, 0x91130021}
	copyArmLoop = []uint32{0xacc14430, 0xac814410, 0xacc14430, 0xac814410, 0xd1000718, 0xb5ffff78}
	// 44 bytes: FLDPQ 0, MOVD 32, MOVD 36.
	copyArmTail   = []uint32{0xad404430, 0xad004410, 0xf9401039, 0xf9001019, 0xf8424039, 0xf8024019}
	copyArmLegacy = []uint32{0xd0000010, 0x91130210, 0xd0000001, 0x912c0021, 0xa8c16e19, 0xa8816e39, 0xeb01021f, 0x54ffffad}
)

func TestCopyReferencesArm64(t *testing.T) {
	loop := func(count ...uint32) []uint32 { return slices.Concat(copyArmAddr, count, copyArmLoop) }
	ref := func(size uint64) []PossibleStr { return []PossibleStr{{Addr: 0x34c0, Size: size, Copy: true}} }
	for _, tt := range []struct {
		name string
		code []uint32
		want []PossibleStr
	}{
		{"movz", loop(0xd2800338), ref(25 * 64)},
		{"orr", loop(0xb27e03f8), ref(4 * 64)},
		{"movz movk", loop(0xd28ab998, 0xf2a00038), ref(700000 * 8)},
		{"unaligned tail", slices.Concat(loop(0xb27e03f8), copyArmTail), ref(300)},
		{"overlapping tail", append(loop(0xd2800338), 0xf85fb039, 0xf81fb019), ref(1603)},
		{"tail load without store", append(loop(0xd2800338), 0xf85fb039, 0xf81fb01a), ref(1600)},
		{"tail with a gap", append(loop(0xd2800338), 0xf9401039, 0xf9001019), ref(1600)},
		{"relaxed address", append([]uint32{0xd503201f, 0x100125e1, 0xd2800338}, copyArmLoop...), ref(1600)},
		{"relaxed address first", append([]uint32{0x10012601, 0xd503201f, 0xd2800338}, copyArmLoop...), ref(1600)},
		{"legacy", copyArmLegacy, ref(1616)},

		{"zero iterations", loop(0xd2800018), nil},
		{"count not constant", loop(0xaa0203f8), nil},
		{"movk without base", loop(0xf2800338), nil},
		{"address in another register", slices.Concat([]uint32{0xd0000002, 0x91130042, 0xd2800338}, copyArmLoop), nil},
		{"address pair mismatch", slices.Concat([]uint32{0xd0000002, 0x91130021, 0xd2800338}, copyArmLoop), nil},
		{"address not static", slices.Concat([]uint32{0xaa0203e1, 0x91130021, 0xd2800338}, copyArmLoop), nil},
		{"interrupted", loop(0xd2800338, 0xd503201f), nil},
		{"source is destination", slices.Concat(copyArmAddr, []uint32{0xd2800338, 0xacc14430, 0xac814430, 0xacc14430, 0xac814430, 0xd1000718, 0xb5ffff78}), nil},
		{"legacy bound before source", slices.Concat([]uint32{0xd0000010, 0x912c0210, 0xd0000001, 0x91130021}, copyArmLegacy[4:]), nil},
		{"legacy misaligned bound", slices.Concat(copyArmLegacy[:3], []uint32{0x912c0421}, copyArmLegacy[4:]), nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, CopyReferences(copyWords(tt.code...), 0x1000, "arm64"))
		})
	}
	for name, words := range map[string][]uint32{"loop": loop(0xd2800338), "legacy": copyArmLegacy} {
		t.Run("altered "+name, func(t *testing.T) {
			code, body := copyWords(words...), 4*(len(words)-4)
			if name == "loop" {
				body = 4 * 3
			}
			require.Len(t, CopyReferences(code, 0x1000, "arm64"), 1)
			for n := range len(code) {
				require.Empty(t, CopyReferences(code[:n], 0x1000, "arm64"), "truncated at %d", n)
			}
			for bit := body * 8; bit < len(code)*8; bit++ {
				bad := slices.Clone(code)
				bad[bit/8] ^= 1 << (bit % 8)
				require.Empty(t, CopyReferences(bad, 0x1000, "arm64"), "bit %d", bit)
			}
		})
	}
	code := copyWords(loop(0xd2800338)...)
	require.Empty(t, CopyReferences(code, 0x1002, "arm64"), "misaligned function")
	require.Empty(t, CopyReferences(append([]byte{0, 0}, code...), 0x1000, "arm64"), "misaligned sequence")
	require.Empty(t, CopyReferences(code, 0x1000, "wasm"))
}

func TestCopyReferencesRejectsWithoutAllocating(t *testing.T) {
	x86 := copyHex(t, strings.Repeat("488d0d00010000 ffca 75ce f348a5 e800000000", 200))
	arm := copyWords(slices.Repeat([]uint32{0xb5ffff78, 0x54ffffad}, 500)...)
	require.Zero(t, testing.AllocsPerRun(20, func() {
		CopyReferences(x86, 0x1000, "amd64")
		CopyReferences(arm, 0x1000, "arm64")
	}))
}
