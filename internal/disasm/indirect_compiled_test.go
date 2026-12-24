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

const indirectProgram = `package main

import (
	"os"

	"golang.org/x/text/language"
)

func main() {
	base, _ := language.Make(os.Args[0]).Base()
	println(base.String())
}
`

// amd64 loads the second field of likelyScript through its own pointer.
func TestCompilerIndirectArray(t *testing.T) {
	source := filepath.Join(t.TempDir(), "main.go")
	require.NoError(t, os.WriteFile(source, []byte(indirectProgram), 0o600))
	const pkg = "golang.org/x/text/internal/language."
	for _, goos := range []string{"linux", "windows", "darwin"} {
		for _, arch := range []string{"amd64", "arm64"} {
			t.Run(goos+"-"+arch, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "binary")
				// Build from this directory: x/text comes from the module.
				build := exec.CommandContext(t.Context(), "go", "build", "-o", path, source)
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
				next := func(name string) (uint64, uint64) {
					require.Contains(t, seen, name)
					i := seen[name]
					start := syms[i].addr
					for i < len(syms)-1 && syms[i].addr == start {
						i++
					}
					return start, syms[i].addr
				}
				start, end := next(pkg + "addTags")
				table, limit := next(pkg + "likelyScript")
				var sizes []uint64
				for _, ref := range disasm.ArrayReferences(text[start-base:end-base], start, arch, calls) {
					if ref.Addr == table {
						sizes = append(sizes, ref.Size)
					}
				}
				require.Len(t, sizes, 1)
				require.LessOrEqual(t, table+sizes[0], limit)
				require.Less(t, limit-table-sizes[0], uint64(32), "only alignment follows the array")
			})
		}
	}
}
