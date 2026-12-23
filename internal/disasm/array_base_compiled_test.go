//go:build !js && !wasm

package disasm_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
)

const arrayBaseProgram = `package main

import "os"

var (
	index = [2496]uint16{1}
	other = [300]uint16{1}
)

// The first level needs no check; the second one reuses the table address.
//
//go:noinline
func lookup(a, b byte) uint16 {
	i := index[a]
	return index[uint32(i)<<6+uint32(b)]
}

// A range check in the source is no evidence of the array length.
//
//go:noinline
func ranged(a byte, i uint) uint16 {
	v := other[a]
	if i < 100 {
		v += other[i]
	}
	return v
}

func main() {
	n := len(os.Args)
	println(lookup(byte(n), byte(n)), ranged(byte(n), uint(n)))
}
`

func TestCompilerArrayBaseBeforeCheck(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "main.go")
	require.NoError(t, os.WriteFile(source, []byte(arrayBaseProgram), 0o600))
	for _, goos := range []string{"linux", "windows", "darwin"} {
		for _, arch := range []string{"amd64", "arm64"} {
			t.Run(goos+"-"+arch, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "binary")
				build := exec.CommandContext(t.Context(), "go", "build", "-o", path, source)
				build.Dir = dir
				build.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+arch, "CGO_ENABLED=0")
				out, err := build.CombinedOutput()
				require.NoError(t, err, "%s", out)
				syms, text, base := boundsImage(t, goos, path)
				calls, seen := make(map[uint64]string), make(map[string]int)
				for i, s := range syms {
					seen[s.name] = i
					if name, ok := strings.CutPrefix(s.name, "runtime."); ok {
						calls[s.addr] = name
					}
				}
				refs := func(name string) []disasm.PossibleStr {
					require.Contains(t, seen, name)
					next, start := seen[name], syms[seen[name]].addr
					for next < len(syms)-1 && syms[next].addr == start {
						next++
					}
					found := disasm.ArrayReferences(text[start-base:syms[next].addr-base], start, arch, calls)
					for i := range found {
						found[i].PC = 0 // provenance
					}
					return found
				}
				require.Contains(t, seen, "main.index")
				want := []disasm.PossibleStr{{Addr: syms[seen["main.index"]].addr, Size: 4992, Array: true}}
				require.Equal(t, want, refs("main.lookup"))
				require.Empty(t, refs("main.ranged"))
			})
		}
	}
}
