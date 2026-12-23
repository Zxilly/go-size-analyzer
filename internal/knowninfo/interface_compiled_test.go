//go:build !js && !wasm

package knowninfo_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal"
	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/utils"
)

func TestStaticInterfaceReferences(t *testing.T) {
	const mainSource = `package main
import "example.org/fixture/decl"
type Value interface { N() uint64 }
var Values = []Value{decl.Pair{A: 7, B: 11}, &decl.Global}
var Field any = &decl.Global.B
func main() { println(Values[0].N(), Values[1].N(), Field) }
`
	const declSource = `package decl
type Pair struct{ A, B uint64 }
func (p Pair) N() uint64 { return p.A }
var Global = Pair{17, 42}
`
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "decl"), 0o700))
	for path, contents := range map[string]string{
		"go.mod":       "module example.org/fixture\n\ngo 1.20\n",
		"main.go":      mainSource,
		"decl/decl.go": declSource,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, path), []byte(contents), 0o600))
	}
	for _, target := range []struct{ os, arch string }{
		{"linux", "amd64"}, {"linux", "mips"}, {"windows", "amd64"}, {"darwin", "arm64"},
	} {
		t.Run(target.os+"-"+target.arch, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "program")
			cmd := exec.CommandContext(t.Context(), "go", "build", "-o", bin, ".")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GOOS="+target.os, "GOARCH="+target.arch, "CGO_ENABLED=0")
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)
			f, err := utils.OpenBinary(bin)
			require.NoError(t, err)
			defer f.Close()
			r, err := internal.Analyze(bin, f, uint64(f.Len()), internal.Options{SkipDisasm: true, SkipSymbol: true})
			require.NoError(t, err)
			decl := findPackageByName(r.Packages, "example.org/fixture/decl")
			require.NotNil(t, decl)
			var global uint64
			for a := range decl.OwnAddressValues {
				if a.Symbol != nil && a.Symbol.Name == "example.org/fixture/decl.Global" {
					global = a.Addr
				}
			}
			require.NotZero(t, global)
			got := map[uint64]uint64{}
			for a := range r.Packages["main"].OwnAddressValues {
				if a.SourceType == entity.AddrSourceStaticInterface {
					require.Equal(t, entity.AddrRoleReference, a.Role)
					require.Equal(t, "encoded", a.Boundary)
					got[a.Addr] = a.Size
				}
			}
			require.Equal(t, uint64(16), got[global], "direct pointer")
			require.Equal(t, uint64(8), got[global+8], "pointer to field")
			delete(got, global)
			delete(got, global+8)
			require.Len(t, got, 1)
			for _, size := range got {
				require.Equal(t, uint64(16), size, "boxed struct")
			}
		})
	}
}
