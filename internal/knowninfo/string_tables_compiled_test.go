//go:build !js && !wasm

package knowninfo

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

const stringTableProgram = `package main

import "os"

type pair struct{ a, b string }
type call struct {
	f func(int) int
	n int
}

var names = []string{"names-first-5d1c", "names-\xff\xfe-second", "", "names-fourth-77a0"}
var pairs = []pair{{"pairs-a0-91ce", "pairs-b0-91ce"}, {"pairs-a1-91ce", "pairs-b1-91ce"}}
var ranged = []string{"ranged-first-03bb", "ranged-second-03bb"}
var blob = "blob-\x80\x81\xff-binary-e42f"
var hook = call{double, 3}

//go:noinline
func double(n int) int { return 2 * n }

//go:noinline
func readName(i int) string { return names[i] }

//go:noinline
func readPair(i int) pair { return pairs[i] }

//go:noinline
func readRanged() (n int) {
	for _, s := range ranged {
		n += len(s)
	}
	return n
}

//go:noinline
func readBlob() string { return blob }

//go:noinline
func readHook() (func(int) int, int) { return hook.f, hook.n }

func main() {
	if len(os.Args) > 9 {
		names = nil
		pairs = nil
		ranged = nil
		blob, hook = "", call{}
	}
	p := readPair(len(os.Args))
	f, n := readHook()
	println(readName(len(os.Args)), p.a, p.b, readRanged(), readBlob(), f(n))
}
`

func TestCompiledStringTables(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/tables\n\ngo 1.21\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte(stringTableProgram), 0o600))
	for _, target := range []struct{ name, os, arch, mode, ldflags string }{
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
			cmd.Env = append(os.Environ(), "GOOS="+target.os, "GOARCH="+target.arch, "CGO_ENABLED=0", "GOWORK=off")
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)

			k := loadEmbedKnownInfo(t, path)
			before := stringTableContents(t, k)
			k.CollectStringTables()
			after := stringTableContents(t, k)

			binary := "names-\xff\xfe-second"
			require.NotContains(t, before["main.readName"], binary)
			for _, name := range []string{"names-first-5d1c", binary, "names-fourth-77a0"} {
				require.Equal(t, entity.AddrSourceStaticArray, after["main.readName"][name], name)
			}
			require.Equal(t, entity.AddrSourceDisasm, after["main.readBlob"]["blob-\x80\x81\xff-binary-e42f"])

			// The stride of pairs is 32, hook only resembles a string, and a range
			// loop leaves no evidence of its stride.
			for fn := range after {
				for text := range after[fn] {
					if _, known := before[fn][text]; !known {
						require.NotContains(t, []string{"main.readPair", "main.readHook", "main.readRanged"}, fn, "%s: %q", fn, text)
					}
				}
			}

			// References are repeatable and never become definitions.
			k.CollectStringTables()
			require.Equal(t, after, stringTableContents(t, k))
		})
	}
}

// stringTableContents maps main functions to the short data they reference.
func stringTableContents(t *testing.T, k *KnownInfo) map[string]map[string]entity.AddrSourceType {
	t.Helper()
	result := make(map[string]map[string]entity.AddrSourceType)
	require.NoError(t, k.Deps.Trie.Walk(func(_ string, p *entity.Package) error {
		for a := range p.OwnAddressValues {
			if a.Function == nil || a.SourceType != entity.AddrSourceDisasm && a.SourceType != entity.AddrSourceStaticArray {
				continue
			}
			require.Equal(t, entity.AddrRoleReference, a.Role)
			name := a.Function.Name
			if p.Name != "main" && !strings.HasSuffix(p.Name, "/tables") || a.Size > 64 {
				continue
			}
			data, err := k.Wrapper.ReadAddr(a.Addr, a.Size)
			require.NoError(t, err)
			if !strings.HasPrefix(name, "main.") {
				name = "main." + name
			}
			if result[name] == nil {
				result[name] = make(map[string]entity.AddrSourceType)
			}
			result[name][string(data)] = a.SourceType
		}
		return nil
	}))
	return result
}
