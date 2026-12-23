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

func TestSeparateJumpTables(t *testing.T) {
	first := PossibleStr{Addr: 0x2000, Size: 64, Jump: true}
	second := PossibleStr{Addr: 0x2040, Size: 80, Jump: true}
	loose := PossibleStr{Addr: 0x2000, Size: 128, Jump: true}
	require.Equal(t, []PossibleStr{second, first}, separateJumpTables([]PossibleStr{second, first, first}))
	require.Equal(t, []PossibleStr{second}, separateJumpTables([]PossibleStr{loose, second}))
}
