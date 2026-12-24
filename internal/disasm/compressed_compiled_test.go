//go:build !js && !wasm

package disasm_test

import (
	"debug/elf"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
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
	keys    = [301]rune{1, 2, 3}
	payload = [514]rune{1, 2, 3}
	lengths = "LENGTHS"
)

//go:noinline
func decode() {
	at := 0
	for i := 0; i < 257; i++ {
		to := at + int(lengths[i])
		entry := payload[at:to]
		byRune[keys[i]] = entry
		at = to
	}
}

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
	decode()
	println(len(packed(uint16(n), uint16(n+1))))
	bytes("name")
	a, b := two(n, n+1)
	println(len(byRune), len(byName), len(wide(n, n+1)), len(a), len(b), len(variable(n, n+1)), len(pointer(&folding, n, n+1)), len(bounded(n, n+1)))
}
`

func TestCompilerCompressedTables(t *testing.T) {
	want := map[string]map[string]uint64{
		"main.decode":  {"main.payload": 2056},
		"main.packed":  {"main.records": 2154},
		"main.spilled": {"main.folding": 6600}, "main.bytes": {"main.letters": 6214}, "main.wide": {"main.pairs": 4800},
		"main.two":      {"main.folding": 6600, "main.small": 160},
		"main.variable": {}, "main.pointer": {}, "main.bounded": {},
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "main.go")
	program := strings.Replace(compressedProgram, "LENGTHS", strings.Repeat("\\x02", 257), 1)
	require.NoError(t, os.WriteFile(source, []byte(program), 0o600))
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
					if name, ok := strings.CutPrefix(s.name, "runtime."); ok {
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
					if s.name == "main.decode" && target.goos == "linux" {
						checkKeyPrefix(t, path, s.addr, syms[next].addr, names, calls)
					}
				}
				require.Equal(t, len(want), seen)
			})
		}
	}
}

func checkKeyPrefix(t *testing.T, path string, start, end uint64, names, calls map[uint64]string) {
	t.Helper()
	f, err := elf.Open(path)
	require.NoError(t, err)
	defer f.Close()
	stat, err := os.Stat(path)
	require.NoError(t, err)
	raw := wrapper.NewWrapper(f)
	sections := raw.LoadSections()
	sections.BuildCache()
	e, err := disasm.NewExtractor(raw, uint64(stat.Size()), sections.IsData, nil)
	require.NoError(t, err)
	e.SetRuntimeCalls(calls, func(raw, _ uint64) uint64 { return raw })
	e.SetSliceChecks(nil, sections.IsData)
	sizes := func() []uint64 {
		var found []uint64
		for _, ref := range e.Extract(start, end) {
			if ref.Array && names[ref.Addr] == "main.keys" {
				found = append(found, ref.Size)
			}
		}
		return found
	}
	e.SetStringDataCheck(func(_, _ uint64) bool { return false })
	require.Empty(t, sizes())
	e.SetStringDataCheck(sections.IsData)
	require.Equal(t, []uint64{257 * 4}, sizes())
}
