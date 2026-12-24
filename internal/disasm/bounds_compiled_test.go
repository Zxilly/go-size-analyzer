//go:build !js && !wasm

package disasm_test

import (
	"cmp"
	"debug/buildinfo"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
)

const boundsProgram = `package main

import "os"

type pair struct{ a, b uint64 }
type triple struct{ a, b, c uint16 }
type entry struct{ a, b uint16; tag byte }

var (
	bytes  = [40]byte{1}
	words  = [70001]uint16{1}
	quads  = [5000]uint64{1}
	floats = [50]float64{1}
	texts  = [60]string{"a", "b"}
	pairs  = [61]pair{{1, 2}}
	long   = [10]uint32{1}
	brief  = [5]uint32{1}
	wide   = [9][3]uint64{{1}}
	ranges = [513]struct{ low, high uint32 }{1: {12,16}, 400: {21,25}}
	keys   = [235]uint16{2: 17}
	values = [235]uint32{3: 21}
	longer = [422]byte{0: 13, 330: 32}
	triples = [901]triple{1: {10,22,39}}
	entries = [1330]entry{1: {1,2,3}}
)

//go:noinline
func lookup(k *uint16) int {
	if i := *k; i < 1330 {
		x := entries[i]
		return int(x.a)+int(x.b)+int(x.tag)
	}
	return 0
}

//go:noinline
func readTriple(i uint16) triple { return triples[i] }

//go:noinline
func linked(i int) uint32 { return values[i]+uint32(keys[i])+uint32(longer[i]) }

//go:noinline
func search(x uint32) bool {
	for lo, hi := 0, len(ranges); lo < hi; {
		m := int(uint(lo+hi) >> 1)
		r := ranges[m]
		if x < r.low {
			hi = m
		} else if x > r.high {
			lo = m+1
		} else {
			return true
		}
	}
	return false
}

//go:noinline
func readBytes(i int) byte { return bytes[i] }

//go:noinline
func readWords(i int) uint16 { return words[i] }

//go:noinline
func readQuads(i int) uint64 { return quads[i] }

//go:noinline
func readFloats(i int) float64 { return floats[i] }

//go:noinline
func readTexts(i int) string { return texts[i] }

//go:noinline
func readPairs(p *pair, i int) { *p = pairs[i] }

// The check of long makes the one of brief redundant.
//
//go:noinline
func readBoth(i int) uint32 { return long[i%5] + brief[i%5] }

//go:noinline
func readStack(i int) uint32 {
	var buf [10]uint32
	for j := range buf {
		buf[j] = uint32(j * i)
	}
	return buf[i%5] + brief[i%5]
}

//go:noinline
func readField(i int) uint64 { return wide[i][1] }

func main() {
	i := len(os.Args)
	var p pair
	readPairs(&p, i)
	println(search(uint32(i)))
	println(linked(i))
	println(readTriple(uint16(i)).a)
	k := uint16(i)
	println(lookup(&k))
	println(readBytes(i), readWords(i), readQuads(i), readFloats(i), readTexts(i), p.a, readBoth(i), readStack(i), readField(i))
}
`

type boundsSymbol struct {
	name string
	addr uint64
}

func boundsImage(t *testing.T, goos, path string) (syms []boundsSymbol, text []byte, base uint64) {
	t.Helper()
	switch goos {
	case "linux":
		f, err := elf.Open(path)
		require.NoError(t, err)
		defer f.Close()
		all, err := f.Symbols()
		require.NoError(t, err)
		for _, s := range all {
			syms = append(syms, boundsSymbol{s.Name, s.Value})
		}
		base = f.Section(".text").Addr
		text, err = f.Section(".text").Data()
		require.NoError(t, err)
	case "windows":
		f, err := pe.Open(path)
		require.NoError(t, err)
		defer f.Close()
		header, ok := f.OptionalHeader.(*pe.OptionalHeader64)
		require.True(t, ok)
		image := header.ImageBase
		for _, s := range f.Symbols {
			if s.SectionNumber > 0 {
				section := f.Sections[s.SectionNumber-1]
				syms = append(syms, boundsSymbol{s.Name, image + uint64(section.VirtualAddress) + uint64(s.Value)})
			}
		}
		base = image + uint64(f.Section(".text").VirtualAddress)
		text, err = f.Section(".text").Data()
		require.NoError(t, err)
	case "darwin":
		f, err := macho.Open(path)
		require.NoError(t, err)
		defer f.Close()
		for _, s := range f.Symtab.Syms {
			syms = append(syms, boundsSymbol{strings.TrimPrefix(s.Name, "_"), s.Value})
		}
		base = f.Section("__text").Addr
		text, err = f.Section("__text").Data()
		require.NoError(t, err)
	default:
		t.Fatalf("unsupported test OS %q", goos)
	}
	slices.SortStableFunc(syms, func(a, b boundsSymbol) int { return cmp.Compare(a.addr, b.addr) })
	return syms, text, base
}

func TestCompilerFixedArrays(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "main.go")
	require.NoError(t, os.WriteFile(source, []byte(boundsProgram), 0o600))
	want := map[string]struct {
		table string
		size  uint64
	}{
		"main.readBytes":  {"main.bytes", 40},
		"main.readWords":  {"main.words", 140002},
		"main.readQuads":  {"main.quads", 40000},
		"main.readFloats": {"main.floats", 400},
		"main.readTexts":  {"main.texts", 960},
		"main.readPairs":  {"main.pairs", 976},
		"main.search":     {"main.ranges", 4104},
		"main.readTriple": {"main.triples", 5406},
		"main.lookup":     {"main.entries", 7980},
	}
	reject := []string{"main.readBoth", "main.readStack", "main.readField"}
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
				info, err := buildinfo.ReadFile(path)
				require.NoError(t, err)
				calls, addrs := make(map[uint64]string), make(map[string]uint64)
				for _, s := range syms {
					addrs[s.name] = s.addr
					if name, ok := strings.CutPrefix(s.name, "runtime."); ok {
						calls[s.addr] = name
					}
				}
				seen := 0
				for i, s := range syms {
					expected, positive := want[s.name]
					if !positive && !slices.Contains(reject, s.name) && s.name != "main.linked" {
						continue
					}
					seen++
					next := i + 1
					for next < len(syms) && syms[next].addr == s.addr {
						next++
					}
					require.Less(t, next, len(syms))
					refs := disasm.ArrayReferences(text[s.addr-base:syms[next].addr-base], s.addr, arch, calls)
					// Go 1.25 emits a separate panicIndex guard for brief
					// even after checking i%5 against the larger array.
					if strings.HasPrefix(info.GoVersion, "go1.25") && (s.name == "main.readBoth" || s.name == "main.readStack" && arch == "arm64") {
						expected := []disasm.PossibleStr{{Addr: addrs["main.brief"], Size: 20, Array: true}}
						if s.name == "main.readBoth" {
							expected = append(expected, disasm.PossibleStr{Addr: addrs["main.long"], Size: 40, Array: true})
						}
						for j := range refs {
							refs[j].PC = 0
						}
						require.ElementsMatch(t, expected, refs)
						continue
					}
					if s.name == "main.linked" {
						for j := range refs {
							refs[j].PC = 0
						}
						require.ElementsMatch(t, []disasm.PossibleStr{
							{Addr: addrs["main.keys"], Size: 470, Array: true},
							{Addr: addrs["main.values"], Size: 940, Array: true},
							{Addr: addrs["main.longer"], Size: 235, Array: true},
						}, refs)
						continue
					}
					if !positive {
						require.Empty(t, refs, s.name)
						continue
					}
					require.Len(t, refs, 1, s.name)
					refs[0].PC = 0 // provenance
					require.Equal(t, disasm.PossibleStr{Addr: addrs[expected.table], Size: expected.size, Array: true}, refs[0], s.name)
				}
				require.Equal(t, len(want)+len(reject)+1, seen)
			})
		}
	}
}
