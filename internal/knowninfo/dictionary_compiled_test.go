//go:build !js && !wasm

package knowninfo

import (
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ZxillyFork/gore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/utils"
	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
)

const dictionaryLibSource = `package lib
import "fmt"
//go:noinline
func Box[T any](v T) any { return v }
//go:noinline
func Outer[T fmt.Stringer](v T) string { return fmt.Sprint(Box([]T{v}), v.String(), fmt.Stringer(v)) }
//go:noinline
func Never[T any](v T) T { return v }
//go:noinline
func Ptr[T any](p *T) T { return *p }
type M[K comparable, V any] struct{ m map[K]V }
//go:noinline
func (m *M[K, V]) Put(k K, v V) { if m.m == nil { m.m = map[K]V{} }; m.m[k] = v; if len(m.m) > 9 { panic(k) } }
//go:noinline
func (m *M[K, V]) Get(k K) any { return m.m[k] }
type Val[T any] struct{ A, B, C T }
//go:noinline
func (v Val[T]) Any(i int) any { if i > 1 { return v.A }; return v.C }
`

// The function values and the interface keep unshaped wrappers alive.
const dictionaryMainSource = `package main
import ("fmt"; "os"; "slices"; "example.com/dict/lib")
type A struct{ x int }
func (a A) String() string { return "a" }
type getter interface{ Get(string) any }
type table struct{ a, b, c *int }
var one = 1
var static = table{&one, &one, &one}
var fn, ptr = lib.Box[int], lib.Ptr[table]
var get getter = &lib.M[string, int]{}
func main() {
	n := len(os.Args)
	fmt.Println(lib.Box(n), lib.Box("x"), lib.Outer(A{n}), fn(n), get.Get("b"), ptr(&static), lib.Ptr(&static))
	s := []A{{n}, {1}}
	slices.SortFunc(s, func(a, b A) int { return a.x - b.x })
	m := &lib.M[string, int]{}
	m.Put("a", n)
	fmt.Println(m.Get("a"), lib.Never(n), lib.Val[int]{n, 2, 3}.Any(n))
}
`

type dictionaryTruth struct {
	name string
	size uint64 // zero if the format has no symbol sizes
}

// dictionaryTruths returns the symbol names at each address.
func dictionaryTruths(t *testing.T, path string) map[uint64][]dictionaryTruth {
	t.Helper()
	truths := map[uint64][]dictionaryTruth{}
	add := func(name string, addr, size uint64) { truths[addr] = append(truths[addr], dictionaryTruth{name, size}) }
	if f, err := elf.Open(path); err == nil {
		defer f.Close()
		symbols, err := f.Symbols()
		require.NoError(t, err)
		for _, s := range symbols {
			add(s.Name, s.Value, s.Size)
		}
	} else if f, err := macho.Open(path); err == nil {
		defer f.Close()
		for _, s := range f.Symtab.Syms {
			add(s.Name, s.Value, 0)
		}
	} else {
		f, err := pe.Open(path)
		require.NoError(t, err)
		defer f.Close()
		header, ok := f.OptionalHeader.(*pe.OptionalHeader64)
		require.True(t, ok)
		base := header.ImageBase
		for _, s := range f.Symbols {
			if s.SectionNumber > 0 {
				add(s.Name, base+uint64(f.Sections[s.SectionNumber-1].VirtualAddress)+uint64(s.Value), 0)
			}
		}
	}
	return truths
}

func loadNativeInfo(tb testing.TB, path string, symbols bool) *KnownInfo {
	tb.Helper()
	f, err := utils.OpenBinary(path)
	require.NoError(tb, err)
	tb.Cleanup(func() { require.NoError(tb, f.Close()) })
	file, err := gore.OpenReader(f)
	require.NoError(tb, err)
	k := &KnownInfo{Size: uint64(f.Len()), BuildInfo: file.BuildInfo, Gore: file, Wrapper: wrapper.NewWrapper(file.GetParsedFile())}
	require.NoError(tb, k.LoadSectionMap())
	k.KnownAddr = entity.NewKnownAddr(k.Sects)
	require.NoError(tb, k.LoadGoreInfo(file, false))
	if symbols {
		require.NoError(tb, k.AnalyzeSymbol(true))
	}
	k.KnownAddr.BuildSymbolCoverage()
	return k
}

func TestCompiledDictionaries(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"go.mod":     "module example.com/dict\n\ngo 1.26\n",
		"main.go":    dictionaryMainSource,
		"lib/lib.go": dictionaryLibSource,
	} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}

	for _, target := range []struct {
		name, goos, goarch string
		flags              []string
		symbols, stripped  bool
	}{
		{name: "elf", goos: "linux", goarch: "amd64"},
		{name: "elf-symbols", goos: "linux", goarch: "amd64", symbols: true},
		{name: "elf-pie", goos: "linux", goarch: "amd64", flags: []string{"-buildmode=pie"}},
		{name: "elf-arm64", goos: "linux", goarch: "arm64"},
		{name: "elf-stripped", goos: "linux", goarch: "amd64", flags: []string{"-ldflags=-s -w"}, stripped: true},
		{name: "pe", goos: "windows", goarch: "amd64"},
		{name: "macho-arm64", goos: "darwin", goarch: "arm64"},
	} {
		t.Run(target.name, func(t *testing.T) {
			args := append([]string{"build", "-p=4", "-o", "binary"}, target.flags...)
			cmd := exec.CommandContext(t.Context(), "go", append(args, ".")...) // #nosec G204 -- fixed Go build flags and test-owned paths.
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GOOS="+target.goos, "GOARCH="+target.goarch, "CGO_ENABLED=0", "GOWORK=off", "GOFLAGS=")
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", output)
			path := filepath.Join(dir, "binary")

			k := loadNativeInfo(t, path, target.symbols)
			callees := k.findDictionaryCallees()
			require.NotEmpty(t, callees)
			require.NoError(t, k.Disasm())

			claims := map[string]*entity.Addr{} // by package and dictionary
			var count, claimed uint64
			var truths map[uint64][]dictionaryTruth
			if !target.stripped {
				truths = dictionaryTruths(t, path)
				for callee := range callees {
					assert.True(t, truthContains(truths[callee], "[go.shape."), "%#x %v", callee, truths[callee])
				}
			}
			_ = k.Deps.Trie.Walk(func(_ string, pkg *entity.Package) error {
				for claim := range pkg.SymbolAddresses {
					if claim.SourceType != addrSourceDictionary {
						continue
					}
					count++
					claimed += claim.Size
					assert.Equal(t, entity.AddrRoleReference, claim.Role)
					if target.stripped {
						continue
					}
					found := false
					for _, truth := range truths[claim.Addr] {
						_, dictionary, ok := strings.Cut(truth.name, "..dict.")
						if !ok || (truth.size == 0 && target.goos == "linux") {
							continue
						}
						found = true
						if truth.size != 0 {
							assert.LessOrEqual(t, claim.Size, truth.size, truth.name)
							if target.symbols {
								assert.Equal(t, truth.size, claim.Size, truth.name)
							}
						}
						claims[pkg.Name+" "+dictionary] = claim
					}
					assert.True(t, found, "%#x is not a dictionary: %v", claim.Addr, truths[claim.Addr])
				}
				return nil
			})
			t.Logf("%d callees, %d references, %d bytes", len(callees), count, claimed)
			require.NotZero(t, count)
			if target.stripped {
				return
			}
			// Without symbol sizes only the loaded prefix is provable.
			for name, sizes := range map[string][2]uint64{
				"main Box[int]":                      {8, 16},
				"main Box[string]":                   {8, 16},
				"main Outer[main.A]":                 {8, 32},
				"example.com/dict/lib Box[[]main.A]": {8, 16},
				"main M[string,int]":                 {8, 1 << 16},
			} {
				claim := claims[name]
				if claim == nil && target.symbols && strings.HasPrefix(name, "example.com/dict/lib ") {
					// The symbol must already charge its own package.
					lib, ok := k.Deps.GetPackage("example.com/dict/lib")
					require.True(t, ok)
					for own := range lib.SymbolAddresses {
						if own.SourceType != addrSourceDictionary && truthContains(truths[own.Addr], "lib..dict.Box[[]main.A]") {
							claim = own
						}
					}
				}
				if assert.NotNil(t, claim, name) {
					assert.GreaterOrEqual(t, claim.Size, sizes[0], name)
					assert.LessOrEqual(t, claim.Size, sizes[1], name)
				}
			}
			assert.NotContains(t, claims, "main Box[[]main.A]", "only lib passes it")
			assert.NotContains(t, claims, "main Never[int]", "nothing loads from it")
			assert.NotContains(t, claims, "main Val[int]", "value receiver")
		})
	}
}

func truthContains(truths []dictionaryTruth, part string) bool {
	for _, truth := range truths {
		if strings.Contains(truth.name, part) {
			return true
		}
	}
	return false
}
