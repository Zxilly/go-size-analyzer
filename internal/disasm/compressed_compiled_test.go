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

const compressedProgram = `package main

import "os"

type pair struct{ a, b uint64 }
type record struct{ a, b uint16; tag byte }

var (
	letters = [6214]byte{1, 2, 3}
	folding = [1650]rune{1, 2, 3}
	pairs   = [300]pair{{1, 2}}
	small   = [40]rune{1, 2, 3}
	records = [359]record{{1,2,3}}
	dynamic = []rune{1, 2, 3}
	counts  = "\x01\x02\x01"
	byRune  = map[rune][]rune{}
	byName  = map[string][]byte{}
)

//go:noinline
func spilled() {
	at := 0
	for i := range len(counts) {
		to := at + int(counts[i])
		byRune[rune(i)] = folding[at:to]
		at = to
	}
}

//go:noinline
func bytes(name string) {
	at := 0
	for i := range len(counts) {
		to := at + int(counts[i])
		byName[name[i:]] = letters[at:to]
		at = to
	}
}

//go:noinline
func wide(lo, hi int) []pair { return pairs[lo:hi] }

//go:noinline
func packed(lo, hi uint16) []record { return records[lo:hi] }

//go:noinline
func two(lo, hi int) ([]rune, []rune) { return folding[lo:hi], small[lo:hi] }

//go:noinline
func variable(lo, hi int) []rune { return dynamic[lo:hi] }

//go:noinline
func pointer(p *[1650]rune, lo, hi int) []rune { return p[lo:hi] }

//go:noinline
func bounded(lo, hi int) []rune {
	if uint(hi) > 30 {
		return nil
	}
	return small[lo:hi]
}

func main() {
	n := len(os.Args)
	spilled()
	println(len(packed(uint16(n), uint16(n+1))))
	bytes("name")
	a, b := two(n, n+1)
	println(len(byRune), len(byName), len(wide(n, n+1)), len(a), len(b), len(variable(n, n+1)), len(pointer(&folding, n, n+1)), len(bounded(n, n+1)))
}
`

func TestCompilerCompressedTables(t *testing.T) {
	want := map[string]map[string]uint64{
		"main.packed":  {"main.records": 2154},
		"main.spilled": {"main.folding": 6600}, "main.bytes": {"main.letters": 6214}, "main.wide": {"main.pairs": 4800},
		"main.two":      {"main.folding": 6600, "main.small": 160},
		"main.variable": {}, "main.pointer": {}, "main.bounded": {},
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "main.go")
	require.NoError(t, os.WriteFile(source, []byte(compressedProgram), 0o600))
	for _, target := range []struct{ goos, mode string }{{"linux", "exe"}, {"linux", "pie"}, {"windows", "pie"}, {"darwin", "pie"}} {
		for _, arch := range []string{"amd64", "arm64"} {
			t.Run(target.goos+"-"+target.mode+"-"+arch, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "binary")
				build := exec.CommandContext(t.Context(), "go", "build", "-buildmode=exe", "-o", path, source)
				if target.mode == "pie" {
					build = exec.CommandContext(t.Context(), "go", "build", "-buildmode=pie", "-o", path, source)
				}
				build.Dir = dir
				build.Env = append(os.Environ(), "GOOS="+target.goos, "GOARCH="+arch, "CGO_ENABLED=0")
				out, err := build.CombinedOutput()
				require.NoError(t, err, "%s", out)
				syms, text, base := boundsImage(t, target.goos, path)
				calls := make(map[uint64]string)
				names := make(map[uint64]string)
				for _, s := range syms {
					if name, ok := strings.CutPrefix(s.name, "runtime."); ok && (strings.HasPrefix(name, "panicSlice") || strings.HasPrefix(name, "panicBounds")) {
						calls[s.addr] = name
					}
					if strings.HasPrefix(s.name, "main.") {
						names[s.addr] = s.name
					}
				}
				seen := 0
				for i, s := range syms {
					expected, ok := want[s.name]
					if !ok {
						continue
					}
					seen++
					next := i + 1
					for next < len(syms) && syms[next].addr == s.addr {
						next++
					}
					require.Less(t, next, len(syms))
					code := text[s.addr-base : syms[next].addr-base]
					found := make(map[string]uint64)
					for _, ref := range disasm.SubstringReferences(code, s.addr, arch, calls) {
						if ref.Array {
							found[names[ref.Addr]] = ref.Size
						}
					}
					require.Equal(t, expected, found, s.name)
				}
				require.Equal(t, len(want), seen)
			})
		}
	}
}
