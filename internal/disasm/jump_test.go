package disasm

import (
	"encoding/binary"
	"errors"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	jumpTestCode  = 0x1000
	jumpTestTable = 0x2000
)

// jumpSample is one hand-assembled dispatch over a three-entry table.
type jumpSample struct {
	arch    string
	code    []byte
	targets []uint64
	inside  uint64 // an address that is not an instruction boundary
	unguard func(code []byte)
	bypass  func(code []byte) // adds a path that skips the guard
}

func jumpSamples() []jumpSample {
	var arm []byte
	for _, word := range []uint32{
		0xf100081f,                         // CMP $2, R0
		0x540000a8,                         // BHI 5(PC)
		0xb0000001,                         // ADRP 4096(PC), R1
		0x91000021,                         // ADD $0, R1, R1
		0xf860783b,                         // MOVD (R1)(R0<<3), R27
		0xd61f0360,                         // JMP (R27)
		0xd65f03c0, 0xd65f03c0, 0xd65f03c0, // RET
	} {
		arm = binary.LittleEndian.AppendUint32(arm, word)
	}
	return []jumpSample{
		{
			arch: "amd64",
			code: []byte{
				0x48, 0x83, 0xf8, 0x02, // CMPQ AX, $2
				0x77, 0x0b, // JA 17
				0x48, 0x8d, 0x0d, 0xf3, 0x0f, 0x00, 0x00, // LEAQ 0x2000, CX
				0xff, 0x24, 0xc1, // JMP (CX)(AX*8)
				0xc3, 0xc3, // RET; RET
				0x31, 0xc0, // XORL AX, AX
				0xc3, // RET
			},
			targets: []uint64{0x1010, 0x1011, 0x1012},
			inside:  0x1013,
			unguard: func(code []byte) { copy(code, []byte{0x0f, 0x1f, 0x40, 0x00}) },
			bypass:  func(code []byte) { copy(code[18:], []byte{0xeb, 0xf2}) },
		},
		{
			arch:    "arm64",
			code:    arm,
			targets: []uint64{0x1018, 0x101c, 0x1020},
			inside:  0x101e,
			unguard: func(code []byte) { binary.LittleEndian.PutUint32(code, 0xd503201f) },
			bypass:  func(code []byte) { binary.LittleEndian.PutUint32(code[32:], 0x17fffffa) },
		},
	}
}

func jumpReader(entries []uint64) func(addr, size uint64) ([]byte, error) {
	var data []byte
	for _, entry := range entries {
		data = binary.LittleEndian.AppendUint64(data, entry)
	}
	return func(addr, size uint64) ([]byte, error) {
		if addr < jumpTestTable || addr-jumpTestTable+size > uint64(len(data)) {
			return nil, errors.New("unmapped")
		}
		return data[addr-jumpTestTable:][:size], nil
	}
}

func TestJumpReferences(t *testing.T) {
	want := []PossibleStr{{Addr: jumpTestTable, Size: 24, Jump: true}}
	for _, s := range jumpSamples() {
		t.Run(s.arch, func(t *testing.T) {
			// Valid-looking words after the table must not extend it.
			adjacent := jumpReader(append(slices.Clone(s.targets), s.targets...))
			require.Equal(t, want, JumpReferences(s.code, jumpTestCode, s.arch, adjacent, nil))

			// Each word encodes its own slot, so the right one must be passed.
			var encoded []uint64
			for i, target := range s.targets {
				encoded = append(encoded, target^uint64(jumpTestTable+8*i)<<16)
			}
			decode := func(raw, slot uint64) uint64 { return raw ^ slot<<16 }
			require.Equal(t, want, JumpReferences(s.code, jumpTestCode, s.arch, jumpReader(encoded), decode))
			require.Empty(t, JumpReferences(s.code, jumpTestCode, s.arch, jumpReader(encoded), nil))
		})
	}
}

func TestJumpReferencesRejects(t *testing.T) {
	for _, s := range jumpSamples() {
		t.Run(s.arch, func(t *testing.T) {
			end := uint64(jumpTestCode + len(s.code))
			for name, bad := range map[string]uint64{
				"inside instruction": s.inside, "function entry": jumpTestCode,
				"before function": jumpTestCode - 4, "after function": end, "zero": 0,
			} {
				entries := slices.Clone(s.targets)
				entries[2] = bad
				require.Empty(t, JumpReferences(s.code, jumpTestCode, s.arch, jumpReader(entries), nil), name)
			}

			full := jumpReader(append(slices.Clone(s.targets), s.targets...))
			short := jumpReader(s.targets[:2])
			require.Empty(t, JumpReferences(s.code, jumpTestCode, s.arch, short, nil), "table not readable")
			require.Empty(t, JumpReferences(s.code, jumpTestCode, s.arch, nil, nil), "no reader")
			require.Empty(t, JumpReferences(s.code, jumpTestCode, "386", full, nil), "unsupported architecture")

			for name, change := range map[string]func([]byte){"no guard": s.unguard, "guard bypassed": s.bypass} {
				code := slices.Clone(s.code)
				change(code)
				require.Empty(t, JumpReferences(code, jumpTestCode, s.arch, full, nil), name)
			}
			for n := range s.code {
				require.NotPanics(t, func() { JumpReferences(s.code[:n], jumpTestCode, s.arch, full, nil) })
				require.NotPanics(t, func() { JumpReferences(s.code[n:], jumpTestCode, s.arch, full, nil) })
			}
		})
	}
}

func TestJumpReferencesRejectsGuardBypassJRCXZ(t *testing.T) {
	s := jumpSamples()[0]
	// Start two bytes earlier to keep the LEAQ and return targets in place.
	code := append([]byte{0xe3, 0x06}, s.code...) // JRCXZ to LEAQ
	require.Empty(t, JumpReferences(code, jumpTestCode-2, s.arch, jumpReader(s.targets), nil))
	code[1] = 0 // Both paths now pass through CMPQ and JA.
	require.Equal(t, []PossibleStr{{Addr: jumpTestTable, Size: 24, Jump: true}},
		JumpReferences(code, jumpTestCode-2, s.arch, jumpReader(s.targets), nil))
}

func TestArm64JumpSignedGuard(t *testing.T) {
	s := jumpSamples()[1]
	binary.LittleEndian.PutUint32(s.code[4:], 0x540000ac) // B.GT 5(PC) permits negative X0.
	require.Empty(t, JumpReferences(s.code, jumpTestCode, s.arch, jumpReader(s.targets), nil))

	// A preceding LDRB clears the sign bit of X0 at the comparison.
	code := append(descA64{0x38626820}.bytes(), s.code...)
	require.Equal(t, []PossibleStr{{Addr: jumpTestTable, Size: 24, Jump: true}},
		JumpReferences(code, jumpTestCode-4, s.arch, jumpReader(s.targets), nil))

	// Masking W0 with #7 clears the sign bit even for a 32-bit comparison.
	code = append(descA64{0x12000800, 0x7100081f}.bytes(), s.code[4:]...)
	require.Equal(t, []PossibleStr{{Addr: jumpTestTable, Size: 24, Jump: true}},
		JumpReferences(code, jumpTestCode-4, s.arch, jumpReader(s.targets), nil))
}

func TestSeparateJumpTables(t *testing.T) {
	first := PossibleStr{Addr: 0x2000, Size: 64, Jump: true}
	second := PossibleStr{Addr: 0x2040, Size: 80, Jump: true}
	loose := PossibleStr{Addr: 0x2000, Size: 128, Jump: true}
	require.Equal(t, []PossibleStr{second, first}, separateJumpTables([]PossibleStr{second, first, first}))
	require.Equal(t, []PossibleStr{second}, separateJumpTables([]PossibleStr{loose, second}))
}

func TestArm64JumpLoadExtension(t *testing.T) {
	for ins, width := range map[uint32]uint8{
		0x38626820: 8, 0x78626820: 16, // LDRB, LDRH
		0x38e26820: 0, 0x78e26820: 0, // LDRSB W, LDRSH W
	} {
		// Load X0, then dispatch on X0. Only zero-extending narrow loads bound X0.
		f := newJumpFlow(descA64{ins, 0xf860783b, 0xd61f0360}.bytes(), jumpTestCode, "arm64")
		f.link()
		n, ok := f.entryCount(len(f.cfg.Ops) - 1)
		if width != 0 {
			require.True(t, ok, "%#x", ins)
			require.Equal(t, uint64(1)<<width, n, "%#x", ins)
		} else {
			require.False(t, ok, "%#x", ins)
		}
		f.release()
	}
}

func TestArm64JumpSpillClobbers(t *testing.T) {
	for ins, valid := range map[uint32]bool{
		0x29010be1: false,                    // STP W1,W2,[SP,#8]
		0xa8008be1: false,                    // STNP X1,X2,[SP,#8]
		0xa8000be1: false,                    // STNP X1,X2,[SP] (second word)
		0x2d010be1: false,                    // STP S1,S2,[SP,#8]
		0x6d000be1: false,                    // STP D1,D2,[SP]
		0xad000be1: false,                    // STP Q1,Q2,[SP]
		0xf800c3e1: false,                    // STUR X1,[SP,#12]
		0xb80063e1: false,                    // STUR W1,[SP,#6]
		0x910043ff: false, 0xd10043ff: false, // ADD/SUB SP,SP,#16
		0x29000be1: true, 0xf80103e1: true, // adjacent stores
	} {
		// Guard X0, spill it to [SP,#8], overwrite, reload and dispatch.
		f := newJumpFlow(descA64{0xf100081f, 0x54000108, 0xf90007e0, ins, 0xf94007e0, 0xf860783b, 0xd61f0360}.bytes(), jumpTestCode, "arm64")
		f.link()
		n, ok := f.entryCount(len(f.cfg.Ops) - 1)
		require.Equal(t, valid, ok, "%#x", ins)
		if ok {
			require.Equal(t, uint64(3), n)
		}
		f.release()
	}
}

func TestAmd64JumpSpillClobbers(t *testing.T) {
	for name, middle := range map[string]string{
		"push": "50", "pop": "59", "add sp": "4883c410", "sub sp": "4883ec10", "lea sp": "488d642410", "leave": "c9",
		"add slot": "4801442408", "inc slot": "48ff442408", "and slot": "488364240801",
		"byte": "8844240f", "word": "6689442407", "dword": "8944240c", "immediate": "c644240901",
		"indexed": "4889040c", "adjacent": "89442410",
	} {
		// CMP RAX,2; JA outside; MOV [RSP+8],RAX; ...; MOV RAX,[RSP+8]; JMP [RCX+RAX*8]
		code := sliceReadBytes(t, "4883f802777f4889442408"+middle+"488b442408ff24c1")
		f := newJumpFlow(code, jumpTestCode, "amd64")
		f.link()
		n, ok := f.entryCount(len(f.cfg.Ops) - 1)
		require.Equal(t, name == "adjacent", ok, name)
		if ok {
			require.Equal(t, uint64(3), n)
		}
		f.release()
	}
}

func TestAmd64JumpSignedTableSize(t *testing.T) {
	three := []PossibleStr{{Addr: jumpTestTable, Size: 24, Jump: true}}
	for _, tc := range []struct {
		name, prefix string
		want         []PossibleStr
	}{
		{"mask", "83e00783f8027f7f", three}, // AND EAX, 7; CMP EAX, 2; JG outside
		// MOVZX EAX, [RDX]; CMP EAX, 2; JG outside; CMP AL, 7; JA outside
		{"competing guards", "0fb60283f8027f7f3c07777f", three},
		// AND ECX, 7; MOV EAX, ECX precedes the guards on EAX and AL.
		{"copy signed", "83e10789c883f8027f7f", three},
		{"copy unsigned byte", "83e10789c83c02777f", three},
		{"copy competing guards", "83e10789c883f8027f7f3c05777f", three},
		{"self copy signed", "83e00789c083f8027f7f", three},
		// MOV ECX, [RDX]; MOVZX EAX, CL; CMP AL, 2; JG still permits 0xff.
		{"copy signed byte", "8b0a0fb6c13c027f7f", nil},
		// MOVZX EAX, AL after JG cannot prove the copied EAX was nonnegative.
		{"truncate after signed guard", "8b0a89c883f8027f7f0fb6c0", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Keep LEA and JMP at the sample's addresses, followed by eight RETs.
			code := sliceReadBytes(t, tc.prefix)
			pc := uint64(jumpTestCode + 6 - len(code))
			code = append(code, jumpSamples()[0].code[6:16]...)
			var targets []uint64
			for range 8 {
				targets = append(targets, pc+uint64(len(code)))
				code = append(code, 0xc3)
			}
			for name, n := range map[string]int{"exact": 3, "valid adjacent words": 8} {
				t.Run(name, func(t *testing.T) {
					got := JumpReferences(code, pc, "amd64", jumpReader(targets[:n]), nil)
					require.Equal(t, tc.want, got)
				})
			}
		})
	}
}

func TestAmd64JumpExtensionBounds(t *testing.T) {
	for prefix, want := range map[string]uint64{
		"660fb6c1": 0, "660fb601": 0, "660fb60424": 0, // MOVZX AX, byte
		"0fb601":                   256, // MOVZX EAX, byte
		"0fb6023c027f7f":           256, // MOVZX EAX, [RDX]; CMP AL, 2; JG permits 0xff
		"0fb6023c037d7f":           256, // JGE outside
		"0fb6023c037c02eb7f":       256, // JL to dispatch
		"0fb6023c027e02eb7f":       256, // JLE to dispatch
		"0fb6023c027f7f3c04777f":   5,   // JA still bounds AL despite a tighter signed guard
		"0fb6023c02777f":           3,   // JA excludes 0xff
		"0fb60283f8027f7f":         3,   // CMP EAX, 2; JG after a byte load
		"4825ff0000003c027f7f":     256, // AND RAX, 0xff leaves AL's sign bit unknown
		"48257f0000003c027f7f":     3,   // AND RAX, 0x7f clears AL's sign bit
		"4825ff0000003c02777f":     3,   // CMP AL covers all bits left by the mask
		"4825ff0100003c02777f":     512, // CMP AL misses bit 8
		"0fb60283f8057f7f3c027f7f": 6,   // Only the wider signed guard is proven
		"0fb6023c027f7f83f8057f7f": 6,   // Guard order does not affect the proof
		"83e07f83f8057f7f3c027f7f": 3,   // Both signed guards are proven
		"0fb70283f805777f3c02777f": 6,   // Only the wider unsigned guard covers a word
		"0fb60283f805777f3c02777f": 3,   // Both unsigned guards cover a byte
		"83f8027f7f0fb6c0":         256, // MOVZX after JG cannot prove EAX was nonnegative
		"83f9027f7f0fb6c1":         256, // likewise when copying CL to EAX
		"0fb601483d00040000777f":   256, // wider guard after load
		"0fb701483d00000200777f":   65536,
		"0fb601483d02000000777f":   3,
		"4881f900040000777f0fb6c1": 256, // wider guard before copy
		// Copy CL to EAX before comparing ECX. Only a byte load into ECX
		// proves the signed guard, while the unsigned guard always covers CL.
		"0fb60a0fb6c183f9027f7f80f907777f": 3,
		"8b0a0fb6c183f9027f7f80f907777f":   8,
	} {
		f := newJumpFlow(sliceReadBytes(t, prefix+"ff24c1"), jumpTestCode, "amd64")
		f.link()
		n, ok := f.entryCount(len(f.cfg.Ops) - 1)
		require.Equal(t, want != 0, ok, prefix)
		require.Equal(t, want, n, prefix)
		f.release()
	}
}

func TestAmd64JumpImplicitWrite(t *testing.T) {
	// MULQ [RSP+8] changes RAX even though the memory operand is read-only.
	f := newJumpFlow(sliceReadBytes(t, "4883f802777f48f7642408ff24c1"), jumpTestCode, "amd64")
	defer f.release()
	f.link()
	_, ok := f.entryCount(len(f.cfg.Ops) - 1)
	require.False(t, ok)
}
