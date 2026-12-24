package disasm

import (
	"encoding/binary"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	substringPC   = 0x1000
	substringHelp = 0x9000
)

// substringX86 assembles code[lo:hi] with lo in CX, hi in BX and a length of
// 300. The caller replaces single parts to break one condition at a time.
type substringX86 struct {
	before, first, between, second, middle, mask, and, address, add, after []byte
}

func substringSample() substringX86 {
	return substringX86{
		first:   []byte{0x48, 0x81, 0xfb, 0x2c, 1, 0, 0, 0x77, 0}, // CMPQ BX, $300; JA
		second:  []byte{0x48, 0x39, 0xd9, 0x77, 0},                // CMPQ CX, BX; JA
		middle:  []byte{0x48, 0x89, 0xca, 0x48, 0x29, 0xda},       // MOVQ CX, DX; SUBQ BX, DX
		mask:    []byte{0x48, 0xc1, 0xfa, 0x3f},                   // SARQ $63, DX
		and:     []byte{0x48, 0x21, 0xca},                         // ANDQ CX, DX
		address: []byte{0x48, 0x8d, 0x05, 0, 1, 0, 0},             // LEAQ 0x100(IP), AX
		add:     []byte{0x48, 0x01, 0xd0},                         // ADDQ DX, AX
	}
}

func (s substringX86) assemble() (code []byte, addr uint64) {
	code = append(code, s.before...)
	code = append(code, s.first...)
	first := len(code)
	code = append(code, s.between...)
	code = append(code, s.second...)
	second := len(code)
	code = slices.Concat(code, s.middle, s.mask, s.and, s.address)
	addr = substringPC + uint64(len(code)) + 0x100
	code = append(append(append(code, s.add...), s.after...), 0xc3)
	for _, branch := range []int{first, second} {
		if branch == len(s.before) || branch == second && len(s.second) == 0 {
			continue
		}
		code[branch-1] = byte(len(code) - branch)
		at := len(code)
		code = append(code, 0xe8)
		code = binary.LittleEndian.AppendUint32(code, uint32(int64(substringHelp)-int64(substringPC+at+5)))
	}
	return code, addr
}

func TestCompressedSpillRequiresPrivateSlot(t *testing.T) {
	s := substringSample()
	s.middle = []byte{0x48, 0x8d, 0x91, 0xd4, 0xfe, 0xff, 0xff} // DX = CX - 300
	s.and = append(s.and,
		0x48, 0x89, 0x54, 0x24, 0x20, // MOVQ DX,32(SP)
		0xe8, 0, 0, 0, 0, // CALL
		0x48, 0x8b, 0x54, 0x24, 0x20) // MOVQ 32(SP),DX
	calls := map[uint64]string{substringHelp: "panicBounds"}
	code, _ := s.assemble()
	refs := SubstringReferences(code, substringPC, "amd64", calls)
	require.Len(t, refs, 1)
	require.True(t, refs[0].Array)
	for _, s.before = range [][]byte{
		{0x48, 0x8d, 0x44, 0x24, 0x20}, // LEAQ 32(SP),AX
		{0x48, 0x89, 0xe0},             // MOVQ SP,AX
	} {
		code, _ = s.assemble()
		require.Empty(t, SubstringReferences(code, substringPC, "amd64", calls))
	}
}

func TestSubstringReferencesX86(t *testing.T) {
	type sample = substringX86
	join := func(parts ...[]byte) []byte { return slices.Concat(parts...) }
	base := substringSample()
	for _, test := range []struct {
		name   string
		change func(*sample)
		found  bool
	}{
		{"plain", func(*sample) {}, true},
		{"negated length", func(s *sample) {
			s.middle = []byte{0x48, 0x89, 0xda, 0x48, 0x29, 0xca, 0x48, 0xf7, 0xda} // hi-lo; NEGQ
		}, true},
		{"swapped order check", func(s *sample) { s.second = []byte{0x48, 0x39, 0xcb, 0x72, 0} }, true},
		{"index check", func(s *sample) { s.first = []byte{0x48, 0x81, 0xfb, 0x2c, 1, 0, 0, 0x73, 0} }, false},
		{"signed check", func(s *sample) { s.first = []byte{0x48, 0x81, 0xfb, 0x2c, 1, 0, 0, 0x7f, 0} }, false},
		{"32-bit check", func(s *sample) { s.first = []byte{0x81, 0xfb, 0x2c, 1, 0, 0, 0x77, 0} }, false},
		{"zero length", func(s *sample) { s.first = []byte{0x48, 0x81, 0xfb, 0, 0, 0, 0, 0x77, 0} }, false},
		{"negative length", func(s *sample) { s.first = []byte{0x48, 0x81, 0xfb, 0, 0, 0, 0xff, 0x77, 0} }, false},
		{"no order check", func(s *sample) { s.second = nil }, false},
		{"order of other registers", func(s *sample) { s.second = []byte{0x48, 0x39, 0xf1, 0x77, 0} }, false},
		{"limit replaced", func(s *sample) { s.between = []byte{0x48, 0x89, 0xf3} }, false},
		{"offset replaced", func(s *sample) { s.middle = join([]byte{0x48, 0x89, 0xf1}, s.middle) }, false},
		{"no mask", func(s *sample) { s.mask = nil }, false},
		{"short shift", func(s *sample) { s.mask = []byte{0x48, 0xc1, 0xfa, 0x3e} }, false},
		{"logical shift", func(s *sample) { s.mask = []byte{0x48, 0xc1, 0xea, 0x3f} }, false},
		{"mask of other values", func(s *sample) { s.middle = []byte{0x48, 0x89, 0xca, 0x48, 0x29, 0xf2} }, false},
		{"reversed mask", func(s *sample) { s.middle = []byte{0x48, 0x89, 0xda, 0x48, 0x29, 0xca} }, false},
		{"masked other offset", func(s *sample) { s.and = []byte{0x48, 0x21, 0xf2} }, false},
		{"dynamic base", func(s *sample) { s.address = []byte{0x48, 0x8b, 0x05, 0, 1, 0, 0} }, false},
		{"second base", func(s *sample) { s.after = []byte{0x48, 0x8d, 0x05, 0, 2, 0, 0, 0x48, 0x01, 0xd0} }, false},
		{"second dynamic base", func(s *sample) { s.after = []byte{0x48, 0x01, 0xd6} }, false},
		{"condition before use", func(s *sample) { s.middle = join([]byte{0x48, 0x83, 0xfe, 5, 0x7f, 0xa0}, s.middle) }, false},
		{"known smaller limit", func(s *sample) { s.before = []byte{0x48, 0x83, 0xfb, 10, 0x7f, 0xa0} }, false},
		{"call before use", func(s *sample) { s.middle = join([]byte{0xe8, 0, 0, 0, 0}, s.middle) }, false},
		{"unknown instruction", func(s *sample) { s.middle = join([]byte{0x0f, 0xa2}, s.middle) }, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := base
			test.change(&s)
			code, addr := s.assemble()
			refs := SubstringReferences(code, substringPC, "amd64", map[uint64]string{substringHelp: "panicBounds"})
			if !test.found {
				require.Empty(t, refs)
				return
			}
			require.Len(t, refs, 1)
			require.Equal(t, PossibleStr{Addr: addr, Size: 300, PC: refs[0].PC, Read: true}, refs[0])
		})
	}
}

func TestSubstringReferencesInput(t *testing.T) {
	code, _ := substringSample().assemble()
	for _, name := range []string{"panicIndex", "panicSlice3Alen", "panicSliceConvert", "panicSliceB", "panicSliceAlen", "panicdivide", ""} {
		require.Empty(t, SubstringReferences(code, substringPC, "amd64", map[uint64]string{substringHelp: name}), name)
	}
	calls := map[uint64]string{substringHelp: "runtime.panicBounds"}
	require.Len(t, SubstringReferences(code, substringPC, "amd64", calls), 1)
	require.Empty(t, SubstringReferences(code, substringPC, "amd64", nil))
	require.Empty(t, SubstringReferences(code, substringPC, "wasm", calls))
	require.Empty(t, SubstringReferences(code, ^uint64(0)-8, "amd64", calls))
	require.Empty(t, SubstringReferences(make([]byte, substringCode+1), substringPC, "amd64", calls))
	for n := range code {
		for _, arch := range []string{"amd64", "arm64"} {
			require.NotPanics(t, func() { SubstringReferences(code[:n], substringPC, arch, calls) })
		}
	}
}

func FuzzSubstringReferences(f *testing.F) {
	code, _ := substringSample().assemble()
	f.Add(code, true)
	f.Add(code, false)
	f.Fuzz(func(t *testing.T, code []byte, x86 bool) {
		arch := "arm64"
		if x86 {
			arch = "amd64"
		}
		// The decoders must also withstand input the prefilter rejects.
		substringDecodeX86(nil, code, substringPC)
		substringDecodeARM(nil, code, substringPC)
		for _, ref := range SubstringReferences(code, substringPC, arch, map[uint64]string{substringHelp: "panicBounds"}) {
			require.True(t, ref.Read && ref.Size > 0 && ref.Size <= substringSize && ref.Addr+ref.Size > ref.Addr)
		}
	})
}
