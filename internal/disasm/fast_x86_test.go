package disasm

import (
	"math/rand/v2"
	"runtime"
	"testing"

	"golang.org/x/arch/x86/x86asm"
)

// checkFastX86 compares every field of the result with x86asm and reports
// whether the encoding was handled without it.
func checkFastX86(t *testing.T, code []byte) bool { //nolint:thelper // Calling t.Helper for every encoding dominates this exhaustive decoder test.
	var got x86asm.Inst
	if !fastDecodeX86(&got, code) {
		return false
	}
	want, err := x86asm.Decode(code, 64)
	if err != nil || got != want {
		t.Fatalf("% x:\n got %#v\nwant %#v, %v", code, got, want, err)
	}
	// Function ends and barrier blocks truncate the input.
	for n := range got.Len {
		var short x86asm.Inst
		if fastDecodeX86(&short, code[:n:n]) {
			t.Fatalf("% x: decoded a prefix of % x", code[:n], code[:got.Len])
		}
	}
	return true
}

// TestFastDecodeX86 covers every opcode with every REX prefix and ModR/M byte.
func TestFastDecodeX86(t *testing.T) {
	if testing.Short() || runtime.GOARCH == "wasm" {
		t.Skip("exhaustive decoder comparison")
	}
	tails := [][]byte{
		{0x81, 0x92, 0xa3, 0xb4, 0xc5, 0xd6, 0xe7, 0xf8},
		{0x71, 0x62, 0x53, 0x44, 0x35, 0x26, 0x17, 0x08},
		{0x78, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}, // operands in fastMem
	}
	handled, buf := 0, make([]byte, 0, 32)
	for rex := 0x3f; rex < 0x50; rex++ {
		for op := range 512 {
			var head []byte
			if rex >= 0x40 {
				head = append(head, byte(rex))
			}
			if op >= 256 {
				head = append(head, 0x0f)
			}
			head = append(head, byte(op))
			for modrm := range 256 {
				sibs := []byte{0x24}
				if modrm&7 == 4 && modrm < 0xc0 {
					sibs = []byte{0x24, 0x25, 0x65, 0xe5, 0xc8}
					if modrm>>3&7 == 0 {
						sibs = sibs[:0]
						for sib := range 256 {
							sibs = append(sibs, byte(sib))
						}
					}
				}
				for _, sib := range sibs {
					for _, tail := range tails {
						code := append(append(buf[:0], head...), byte(modrm))
						if len(sibs) > 1 {
							code = append(code, sib)
						}
						if checkFastX86(t, append(code, tail...)) {
							handled++
						}
					}
				}
			}
		}
	}
	if handled == 0 {
		t.Fatal("no encoding was handled")
	}
}

// Prefixed and arbitrary bytes must give what x86asm gives, or its failure.
func TestDecodeX86Arbitrary(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // A fixed seed makes decoder failures reproducible.
	prefixes := []byte{0x66, 0x67, 0xf0, 0xf2, 0xf3, 0x2e, 0x3e, 0x64, 0x65, 0xc4, 0xc5, 0x62, 0x48, 0x4f}
	count := 400_000
	if testing.Short() || runtime.GOARCH == "wasm" {
		count = 10_000
	}
	for i := range count {
		code := make([]byte, r.IntN(20))
		for j := range code {
			code[j] = byte(r.Uint32())
		}
		for j := 0; j < i%4 && j < len(code); j++ {
			code[j] = prefixes[r.IntN(len(prefixes))]
		}
		checkFastX86(t, code)
		var got x86asm.Inst
		ok := decodeX86(&got, code)
		want, err := x86asm.Decode(code, 64)
		if wantOK := err == nil && want.Len != 0 && want.Op != 0; ok != wantOK || ok && got != want {
			t.Fatalf("% x: got %#v, %v; want %#v, %v", code, got, ok, want, err)
		}
	}
}
