package disasm

import (
	"encoding/binary"
	"testing"

	"golang.org/x/arch/arm64/arm64asm"
)

// Compare every logical-immediate encoding with the general decoder, which
// may only be called serially because it updates global coverage counters.
func TestArmLogicalImmediate(t *testing.T) {
	for _, base := range []uint32{0x12000020, 0x92000020} { // AND W0,W1 and AND X0,X1
		accepted := 0
		for field := range uint32(1 << 13) {
			ins := base | field<<10
			got, valid := armLogicalImmediate(ins)
			// x/arch also returns constants for some reserved encodings
			// (e.g. all ones). Only compare architectural immediates.
			if !valid {
				continue
			}
			accepted++
			var buf [4]byte
			binary.LittleEndian.PutUint32(buf[:], ins)
			inst, err := arm64asm.Decode(buf[:])
			if err != nil {
				t.Fatalf("encoding %#x: %v", ins, err)
			}
			var want uint64
			switch v := inst.Args[2].(type) {
			case arm64asm.Imm:
				want = uint64(v.Imm)
			case arm64asm.Imm64:
				want = v.Imm
			default:
				t.Fatalf("unexpected argument for %#x: %T", ins, v)
			}
			if got != want {
				t.Fatalf("encoding %#x: got %#x, want %#x", ins, got, want)
			}
		}
		// Each element size admits (width-1) run lengths and 64
		// rotation encodings, including duplicate rotations.
		expected := 64 * (1 + 3 + 7 + 15 + 31)
		if base>>31 != 0 {
			expected += 64 * 63
		}
		if accepted != expected {
			t.Fatalf("accepted %d fields, want %d", accepted, expected)
		}
	}
}
