//go:build !js && !wasm

package disasm_test

import (
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
)

const substringProgram = `package main

import "os"

type entry struct{ name, note string }

var (
	entries [64]entry
	counts  = []byte{3, 5, 7, 9}
	dynamic = "dynamic"
	buffer  [900]byte
)

//go:noinline
func cumulative() {
	a, b := 0, 0
	for i, n := range counts {
		c, d := a+int(n), b+int(n)*2
		entries[i&63] = entry{names[a:c], notes[b:d]}
		a, b = c, d
	}
}

//go:noinline
func between(lo, hi int) string { return names[lo:hi] }

//go:noinline
func tail(lo int) string { return names[lo:] }

//go:noinline
func fixed(hi int) string { return names[5:hi] }

//go:noinline
func byteLimit(lo, hi int) string { return limit127[lo:hi] }

//go:noinline
func wordLimit(lo, hi int) string { return limit128[lo:hi] }

//go:noinline
func large(lo, hi int) string { return huge[lo:hi] }

//go:noinline
func both(lo, hi int) (string, string) { return names[lo:hi], notes[lo:hi] }

//go:noinline
func hidden(p *[900]byte, lo, hi int) (string, []byte) {
	if hi <= 10 {
		b := p[lo:hi]
		return short[lo:hi], b
	}
	return "", nil
}

//go:noinline
func unused(p *[900]byte, lo, hi int) string {
	if hi <= 10 {
		_ = p[lo:hi]
		return short[lo:hi]
	}
	return ""
}

//go:noinline
func index(i int) byte { return names[i] }

//go:noinline
func parameter(s string, lo, hi int) string { return s[lo:hi] }

//go:noinline
func variable(lo, hi int) string { return dynamic[lo:hi] }

//go:noinline
func pointer(p *[900]byte, lo, hi int) []byte { return p[lo:hi] }

func main() {
	n := len(os.Args)
	cumulative()
	println(entries[n].name, entries[n].note, between(n, n+1), tail(n), fixed(n+5), byteLimit(n, n+1), wordLimit(n, n+1), large(n, n+1))
	println(both(n, n+1))
	println(index(n), parameter(dynamic, n, n+1), variable(n, n+1), len(pointer(&buffer, n, n+1)), unused(&buffer, n, n+1))
	s, b := hidden(&buffer, n, n+1)
	println(s, len(b))
}
`

func substringText(seed uint32, size int) string {
	var b strings.Builder
	for range size {
		seed = seed*1103515245 + 12345
		_ = b.WriteByte('a' + byte(seed>>16%26))
	}
	return b.String()
}

func TestCompilerSubstrings(t *testing.T) {
	texts := map[string]string{
		"names": substringText(1, 1000), "notes": substringText(2, 301), "short": substringText(3, 10),
		"limit127": substringText(4, 127), "limit128": substringText(5, 128), "huge": substringText(6, 70001),
	}
	program := substringProgram
	for name, text := range texts {
		program += fmt.Sprintf("\nconst %s = %q\n", name, text)
	}
	want := map[string][]string{
		"main.cumulative": {"names", "notes"}, "main.between": {"names"}, "main.tail": {"names"}, "main.fixed": {"names"},
		"main.byteLimit": {"limit127"}, "main.wordLimit": {"limit128"}, "main.large": {"huge"}, "main.both": {"names", "notes"},
		"main.hidden": nil, "main.unused": nil, "main.index": nil, "main.parameter": nil, "main.variable": nil, "main.pointer": nil,
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "main.go")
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
				read := substringData(t, target.goos, path)
				calls := make(map[uint64]string)
				for _, s := range syms {
					if name, ok := strings.CutPrefix(s.name, "runtime."); ok && (strings.HasPrefix(name, "panicSlice") || strings.HasPrefix(name, "panicBounds")) {
						calls[s.addr] = name
					}
				}
				require.NotEmpty(t, calls)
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
					var found []string
					for _, ref := range disasm.SubstringReferences(code, s.addr, arch, calls) {
						require.True(t, ref.Read)
						require.True(t, ref.PC >= s.addr && ref.PC < syms[next].addr)
						data := read(ref.Addr, ref.Size)
						name := fmt.Sprintf("%s: unknown %d bytes at %#x", s.name, ref.Size, ref.Addr)
						for candidate, value := range texts {
							if value == string(data) {
								name = candidate
							}
						}
						found = append(found, name)
					}
					require.ElementsMatch(t, expected, found, s.name)
					require.Empty(t, disasm.SubstringReferences(code, s.addr, arch, map[uint64]string{1: "panicBounds"}), s.name)
				}
				require.Equal(t, len(want), seen)
			})
		}
	}
}

// substringData returns a reader for the initialized data of the image.
func substringData(t *testing.T, goos, path string) func(addr, size uint64) []byte {
	t.Helper()
	type block struct {
		addr uint64
		data []byte
	}
	var blocks []block
	add := func(addr uint64, data []byte, err error) {
		require.NoError(t, err)
		blocks = append(blocks, block{addr, data})
	}
	switch goos {
	case "linux":
		f, err := elf.Open(path)
		require.NoError(t, err)
		defer f.Close()
		for _, s := range f.Sections {
			if s.Flags&elf.SHF_ALLOC != 0 && s.Type != elf.SHT_NOBITS {
				data, err := s.Data()
				add(s.Addr, data, err)
			}
		}
	case "windows":
		f, err := pe.Open(path)
		require.NoError(t, err)
		defer f.Close()
		header, ok := f.OptionalHeader.(*pe.OptionalHeader64)
		require.True(t, ok)
		for _, s := range f.Sections {
			data, err := s.Data()
			add(header.ImageBase+uint64(s.VirtualAddress), data, err)
		}
	default:
		f, err := macho.Open(path)
		require.NoError(t, err)
		defer f.Close()
		for _, s := range f.Sections {
			if s.Flags&0xff != 1 && s.Name != "__noptrbss" { // zero fill
				data, err := s.Data()
				add(s.Addr, data, err)
			}
		}
	}
	return func(addr, size uint64) []byte {
		for _, b := range blocks {
			if addr >= b.addr && addr-b.addr <= uint64(len(b.data)) && size <= uint64(len(b.data))-(addr-b.addr) {
				return b.data[addr-b.addr:][:size]
			}
		}
		return nil
	}
}
