//go:build !js && !wasm

package disasm_test

import (
	"bytes"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
	"github.com/stretchr/testify/require"
)

// copyBinary returns the text section, its address, and all symbol addresses.
func copyBinary(t *testing.T, goos, path string) (text []byte, addr uint64, syms map[string]uint64) {
	t.Helper()
	syms = make(map[string]uint64)
	var err error
	switch goos {
	case "windows":
		f, openErr := pe.Open(path)
		require.NoError(t, openErr)
		defer f.Close()
		base := f.OptionalHeader.(*pe.OptionalHeader64).ImageBase
		for _, s := range f.Symbols {
			if s.SectionNumber > 0 {
				syms[s.Name] = base + uint64(f.Sections[s.SectionNumber-1].VirtualAddress) + uint64(s.Value)
			}
		}
		s := f.Section(".text")
		addr = base + uint64(s.VirtualAddress)
		text, err = s.Data()
	case "darwin":
		f, openErr := macho.Open(path)
		require.NoError(t, openErr)
		defer f.Close()
		for _, s := range f.Symtab.Syms {
			syms[strings.TrimPrefix(s.Name, "_")] = s.Value
		}
		s := f.Section("__text")
		addr = s.Addr
		text, err = s.Data()
	default:
		f, openErr := elf.Open(path)
		require.NoError(t, openErr)
		defer f.Close()
		all, symErr := f.Symbols()
		require.NoError(t, symErr)
		for _, s := range all {
			syms[s.Name] = s.Value
		}
		s := f.Section(".text")
		addr = s.Addr
		text, err = s.Data()
	}
	require.NoError(t, err)
	return text, addr, syms
}

func TestCompilerGeneratedCopies(t *testing.T) {
	// Every remainder of the 64-byte loop, then sizes around and above the
	// threshold for REP MOVSQ.
	var sizes []int
	for n := 256; n < 320; n++ {
		sizes = append(sizes, n)
	}
	sizes = append(sizes, 1408, 1600, 1603, 80000)
	dir := t.TempDir()
	var src, calls bytes.Buffer
	src.WriteString("package main\n")
	for _, n := range sizes {
		fmt.Fprintf(&src, "var v%d = [%d]byte{1, %d: 1}\n//go:noinline\nfunc copy%d(p *[%d]byte) { *p = v%d }\n", n, n, n-1, n, n, n)
		fmt.Fprintf(&calls, "copy%d(new([%d]byte))\n", n, n)
	}
	fmt.Fprintf(&src, "func main() {\n%s}\n", calls.String())
	source := filepath.Join(dir, "main.go")
	require.NoError(t, os.WriteFile(source, src.Bytes(), 0o600))

	for _, arch := range []string{"amd64", "arm64"} {
		for _, target := range [][2]string{{"linux", "exe"}, {"linux", "pie"}, {"windows", "exe"}, {"darwin", "pie"}} {
			name := arch + "-" + target[0] + "-" + target[1]
			t.Run(name, func(t *testing.T) {
				if testing.Short() && target != [2]string{"linux", "exe"} {
					t.Skip("one object format is enough in short mode")
				}
				t.Parallel()
				path := filepath.Join(t.TempDir(), "binary")
				cmd := exec.CommandContext(t.Context(), "go", "build", "-buildmode=exe", "-o", path, source)
				if target[1] == "pie" {
					cmd = exec.CommandContext(t.Context(), "go", "build", "-buildmode=pie", "-o", path, source)
				}
				cmd.Dir = dir
				cmd.Env = append(os.Environ(), "GOOS="+target[0], "GOARCH="+arch, "CGO_ENABLED=0", "GOWORK=off")
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, "%s", out)

				text, base, syms := copyBinary(t, target[0], path)
				starts := []uint64{base + uint64(len(text))}
				for _, a := range syms {
					starts = append(starts, a)
				}
				slices.Sort(starts)
				for _, n := range sizes {
					fn, v := syms[fmt.Sprintf("main.copy%d", n)], syms[fmt.Sprintf("main.v%d", n)]
					require.NotZero(t, fn)
					require.NotZero(t, v)
					next, _ := slices.BinarySearch(starts, fn+1)
					want := disasm.PossibleStr{Addr: v, Size: uint64(n), Copy: true}
					if arch == "amd64" && n > 1408 {
						// The first size%8 bytes are a separate load.
						want.Addr += uint64(n % 8)
						want.Size -= uint64(n % 8)
					}
					got := disasm.CopyReferences(text[fn-base:starts[next]-base], fn, arch)
					require.Equal(t, []disasm.PossibleStr{want}, got, "size %d", n)
				}
			})
		}
	}
}
