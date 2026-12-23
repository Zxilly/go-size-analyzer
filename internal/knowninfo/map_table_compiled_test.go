//go:build !js && !wasm

package knowninfo

import (
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

const mapTableProgram = `package main

type small struct { lo, hi, step uint16 }
type large struct { lo, hi, step uint32 }
type table struct { a []small; b []large; skip int }
var first = &table{a: []small{{11,12,1},{21,22,1},{31,32,1}}, b: []large{{111,112,1},{121,122,1}}}
var second = &table{a: []small{}, b: []large{{211,212,1},{221,222,1},{231,232,1}}}
var truncated = &table{a: ([]small{{41,42,1},{51,52,1},{61,62,1},{71,72,1},{81,82,1}})[:4]}
var good = map[string]*table{"first": first, "second": second, "partial": truncated}

type fake struct { base *small; n, cap int }
var words = [...]small{{123,124,1},{125,126,1}}
var mimic = &fake{&words[0], 2, 2}
var bad = map[string]*fake{"fake":mimic}
type ptrs struct { list []*table }
var pointers = &ptrs{[]*table{first, second, first, second, first, second, first}}
var links = map[string]*ptrs{"links":pointers}
func main(){println(good["first"], bad["fake"], links["links"])}
`

func TestCompiledMapTables(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/maptable\n\ngo 1.21\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte(mapTableProgram), 0o600))
	for _, target := range []struct{ name, goos, arch, mode, ldflags string }{
		{"elf-amd64", "linux", "amd64", "exe", "-s -w"},
		{"elf-arm64", "linux", "arm64", "exe", "-s -w"},
		{"elf-symbols", "linux", "amd64", "exe", ""},
		{"pie-amd64", "linux", "amd64", "pie", "-s -w"},
		{"pie-arm64", "linux", "arm64", "pie", "-s -w"},
		{"pe-amd64", "windows", "amd64", "exe", "-s -w"},
		{"pe-arm64", "windows", "arm64", "exe", "-s -w"},
		{"macho-amd64", "darwin", "amd64", "exe", "-s -w"},
		{"macho-arm64", "darwin", "arm64", "exe", "-s -w"},
	} {
		t.Run(target.name, func(t *testing.T) {
			path := filepath.Join(dir, target.name)
			cmd := exec.CommandContext(t.Context(), "go", "build", "-buildmode="+target.mode, "-ldflags="+target.ldflags, "-o", path, ".") // #nosec G204 -- fixed Go build flags and test-owned paths.
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GOOS="+target.goos, "GOARCH="+target.arch, "CGO_ENABLED=0", "GOWORK=off")
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)
			k := loadNativeInfo(t, path, target.ldflags == "")
			require.NoError(t, k.AnalyzeTypes())
			require.NoError(t, k.Disasm())
			pkg, ok := k.Deps.GetPackage("main")
			require.True(t, ok)
			got := map[uint16]uint64{}
			for ref := range pkg.GetDisasmAddrSpace().All {
				if ref.SourceType != entity.AddrSourceStaticArray || ref.Function == nil || (ref.Function.Receiver != "map.init" && ref.Function.Name != "init") {
					continue
				}
				b, err := k.Wrapper.ReadAddr(ref.Addr, 2)
				require.NoError(t, err)
				got[binary.LittleEndian.Uint16(b)] = ref.Size
				require.Equal(t, entity.AddrRoleReference, ref.Role)
			}
			require.Equal(t, map[uint16]uint64{11: 18, 111: 24, 211: 36}, got)
		})
	}
}
