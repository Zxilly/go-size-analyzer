//go:build !js && !wasm

package disasm_test

import (
	"debug/elf"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
	"github.com/stretchr/testify/require"
)

// jumpCases emits cases with side effects, which the compiler cannot turn into
// a lookup table of constants.
func jumpCases(first, last int) string {
	var b strings.Builder
	for i := first; i <= last; i++ {
		fmt.Fprintf(&b, "case %d: sink[%d] += %d\n", i, i%7, i+100)
	}
	return b.String()
}

func jumpProgram() string {
	return `package main
import "os"
var sink [8]int
var handlers = [4]func(){func() { sink[0]++ }, func() { sink[1]++ }, func() { sink[2]++ }, func() { sink[3]++ }}
//go:noinline
func guard(x int) { switch x {` + jumpCases(0, 9) + `} }
//go:noinline
func offset(x int) { switch x {` + jumpCases(20, 36) + `} }
//go:noinline
func narrow(x uint8) { switch x {` + jumpCases(3, 14) + `} }
//go:noinline
func word(x uint32) { switch x {` + jumpCases(0, 10) + `} }
//go:noinline
func mask(x uint) { switch x & 15 {` + jumpCases(0, 15) + `} }
//go:noinline
func field(x uint32) { switch x >> 7 & 7 {` + jumpCases(0, 7) + `} }
//go:noinline
func fullByte(x *uint8) { switch *x {` + jumpCases(0, 255) + `} }
//go:noinline
func pair(x, y int) { switch x {` + jumpCases(0, 8) + `}; switch y {` + jumpCases(0, 12) + `} }
//go:noinline
func chained(x int) {
	switch x {
	case 0, 2, 4, 6, 8, 10: switch x {` + jumpCases(0, 11) + `}
	case 1: sink[1]--
	case 3: sink[3]--
	case 5: sink[5]--
	case 7: sink[7]--
	case 9: sink[2]--
	case 11: sink[4]--
	}
}
//go:noinline
func subset(x int) { if uint(x) < 7 { switch x {` + jumpCases(0, 9) + `} } }
//go:noinline
func loop(p []int) { for _, x := range p { switch x {` + jumpCases(0, 11) + `} } }
//go:noinline
func constants(x int) int {
	switch x { case 0: return 7; case 1: return 5; case 2: return 11; case 3: return 2
	case 4: return 19; case 5: return 3; case 6: return 23; case 7: return 1; case 8: return 31 }
	return 0
}
//go:noinline
func indirect(x int) { handlers[x&3]() }
func main() {
	n := len(os.Args); b := uint8(n)
	guard(n); offset(n); narrow(b); word(uint32(n)); mask(uint(n)); field(uint32(n)); fullByte(&b)
	pair(n, n); chained(n); subset(n); loop([]int{n}); indirect(n)
	println(constants(n), sink[n&7])
}
`
}

func TestCompilerJumpTables(t *testing.T) {
	// Entry counts follow from the case ranges above, in dispatch order.
	want := map[string][]uint64{
		"guard": {10}, "offset": {17}, "narrow": {12}, "word": {11}, "mask": {16}, "field": {8},
		"fullByte": {256}, "pair": {9, 13}, "chained": {12, 12}, "loop": {12}, "constants": nil, "indirect": nil,
		// The table has ten entries, but the only remaining check admits seven.
		"subset": {7},
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "main.go")
	require.NoError(t, os.WriteFile(source, []byte(jumpProgram()), 0o600))
	for _, arch := range []string{"amd64", "arm64"} {
		for _, mode := range []string{"exe", "pie"} {
			t.Run(arch+"/"+mode, func(t *testing.T) {
				path := filepath.Join(dir, arch+mode)
				cmd := exec.CommandContext(t.Context(), "go", "build", "-buildmode=exe", "-o", path, source)
				if mode == "pie" {
					cmd = exec.CommandContext(t.Context(), "go", "build", "-buildmode=pie", "-o", path, source)
				}
				cmd.Dir = dir
				cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, "%s", out)
				f, err := elf.Open(path)
				require.NoError(t, err)
				defer f.Close()
				raw := wrapper.NewWrapper(f)

				relocations := make(map[uint64]uint64)
				for _, section := range f.Sections {
					if section.Type != elf.SHT_RELA {
						continue
					}
					data, err := section.Data()
					require.NoError(t, err)
					for ; len(data) >= 24; data = data[24:] {
						relocations[binary.LittleEndian.Uint64(data)] = binary.LittleEndian.Uint64(data[16:])
					}
				}
				// Go also stores addends in place. Erase them, as other linkers
				// do, so that only resolve can recover a PIE target.
				read := func(addr, size uint64) ([]byte, error) {
					data, err := raw.ReadAddr(addr, size)
					data = append([]byte(nil), data...)
					for i := 0; i+8 <= len(data); i += 8 {
						if _, ok := relocations[addr+uint64(i)]; ok {
							clear(data[i : i+8])
						}
					}
					return data, err
				}
				resolve := func(stored, slot uint64) uint64 {
					if target, ok := relocations[slot]; ok {
						return target
					}
					return stored
				}

				symbols, err := f.Symbols()
				require.NoError(t, err)
				seen := 0
				for _, symbol := range symbols {
					name, ok := strings.CutPrefix(symbol.Name, "main.")
					counts, expected := want[name]
					if !ok || !expected {
						continue
					}
					seen++
					code, err := raw.ReadAddr(symbol.Value, symbol.Size)
					require.NoError(t, err)
					var got []uint64
					for _, table := range disasm.JumpReferences(code, symbol.Value, arch, read, resolve) {
						require.True(t, table.Jump)
						got = append(got, table.Size/8)
						for slot := table.Addr; slot < table.Addr+table.Size; slot += 8 {
							data, err := read(slot, 8)
							require.NoError(t, err)
							target := resolve(binary.LittleEndian.Uint64(data), slot)
							require.Greater(t, target, symbol.Value)
							require.Less(t, target, symbol.Value+symbol.Size)
							if mode == "pie" {
								require.Contains(t, relocations, slot)
							}
						}
					}
					require.Equal(t, counts, got, name)
					if mode == "pie" && counts != nil {
						require.Empty(t, disasm.JumpReferences(code, symbol.Value, arch, read, nil), name)
					}
				}
				require.Equal(t, len(want), seen, "fixture functions missing")
			})
		}
	}
}
