//go:build !js && !wasm

package knowninfo

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

// Keep one non-inlined function per package so both are independently
// identifiable from pclntab, even when the symbol table is stripped.
func TestInlineArrayReferenceAcrossPackages(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"go.mod": "module example.org/share\n\ngo 1.21\n",
		"owner/o.go": `package owner
var Table = [37]uint32{1, 2, 3, 4}
//go:noinline
func Use() uint32 { return Table[2] }
`,
		"accessor/a.go": `package accessor
import "example.org/share/owner"
func Load(i int) uint32 { return owner.Table[i] }
//go:noinline
func Keep() int { return 3 }
`,
		"main.go": `package main
import (
 "example.org/share/accessor"
 "example.org/share/owner"
)
//go:noinline
func work(i int) uint32 { return accessor.Load(i) }
func main() { println(work(accessor.Keep()), owner.Use()) }
`,
	} {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	for _, arch := range []string{"amd64", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "go", "build", "-p=4", "-ldflags=-s -w", "-o", "binary", ".")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0", "GOWORK=off", "GOFLAGS=")
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)
			k := loadEmbedKnownInfo(t, filepath.Join(dir, "binary"))
			var table uint64
			for _, tc := range []struct{ path, source string }{
				{"main", entity.AddrSourceStaticArray},
				{"example.org/share/accessor", entity.AddrSourceInline},
			} {
				p, ok := k.Deps.GetPackage(tc.path)
				require.True(t, ok, tc.path)
				var claims []entity.AddrValue
				for a := range p.OwnAddressValues {
					if a.SourceType == tc.source && a.Function != nil && a.Function.FullName == "main.work" {
						claims = append(claims, a)
					}
				}
				require.Len(t, claims, 1, tc.path)
				got := claims[0]
				require.Equal(t, entity.AddrRoleReference, got.Role)
				require.Equal(t, uint64(37*4), got.Size)
				if table == 0 {
					table = got.Addr
				}
				require.Equal(t, table, got.Addr)
			}
			data, err := k.Wrapper.ReadAddr(table, 16)
			require.NoError(t, err)
			require.Equal(t, []byte{1, 0, 0, 0, 2, 0, 0, 0, 3, 0, 0, 0, 4, 0, 0, 0}, data)
		})
	}
}
