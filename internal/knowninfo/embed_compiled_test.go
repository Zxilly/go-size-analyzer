//go:build !js && !wasm

package knowninfo

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ZxillyFork/gore"
	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/utils"
	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
)

// loadEmbedKnownInfo runs the analyzers preceding AnalyzeEmbed, without DWARF.
func loadEmbedKnownInfo(t *testing.T, path string) *KnownInfo {
	t.Helper()
	f, err := utils.OpenBinary(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.Close()) })
	file, err := gore.OpenReader(f)
	require.NoError(t, err)
	k := &KnownInfo{Size: uint64(f.Len()), BuildInfo: file.BuildInfo, Gore: file, Wrapper: wrapper.NewWrapper(file.GetParsedFile())}
	wasm, isWasm := k.Wrapper.(*wrapper.WasmWrapper)
	if isWasm {
		require.NoError(t, wasm.LoadRaw(f, k.Size))
	}
	require.NoError(t, k.LoadSectionMap())
	k.KnownAddr = entity.NewKnownAddr(k.Sects)
	require.NoError(t, k.LoadGoreInfo(file, isWasm))
	if isWasm {
		k.AnalyzeWasmStrings()
		return k
	}
	if err := k.AnalyzeSymbol(true); err != nil {
		require.ErrorIs(t, err, wrapper.ErrNoSymbolTable)
	}
	if err := k.Disasm(); err != nil {
		require.ErrorIs(t, err, disasm.ErrArchNotSupported)
	}
	return k
}

func TestCompiledEmbedFS(t *testing.T) {
	const source = `package main
import "embed"
//go:embed static top.txt
var assets embed.FS
//go:noinline
func read(name string) int { b, err := assets.ReadFile(name); if err != nil { panic(err) }; return len(b) }
func main() { println(read("top.txt"), read("static/over")) }
`
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":         "module example.com/embedded\n\ngo 1.21\n",
		"main.go":        source,
		"top.txt":        "top level content 5b2f",
		"static/empty":   "",
		"static/limit":   strings.Repeat("limit-7c1e ", 100)[:1024],
		"static/over":    strings.Repeat("over-93ab ", 110)[:1025],
		"static/copy":    "top level content 5b2f",
		"static/sub/bin": "\x00\xff\xfe binary 41d0",
	}
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	names := []string{"static/", "top.txt", "static/copy", "static/empty", "static/limit", "static/over", "static/sub/", "static/sub/bin"}

	for _, target := range []struct {
		name, goos, goarch string
		pie, strip         bool
		role               string // empty when no package can be proven
	}{
		{"linux", "linux", "amd64", false, false, entity.AddrRoleDefinition},
		{"linux-strip", "linux", "amd64", false, true, entity.AddrRoleReference},
		{"linux-pie-strip", "linux", "amd64", true, true, entity.AddrRoleReference},
		{"linux-arm64-strip", "linux", "arm64", false, true, entity.AddrRoleReference},
		{"windows", "windows", "amd64", false, false, entity.AddrRoleDefinition},
		{"windows-strip", "windows", "amd64", false, true, entity.AddrRoleReference},
		{"darwin", "darwin", "arm64", false, false, entity.AddrRoleDefinition},
		{"linux-386-strip", "linux", "386", false, true, ""},
		{"linux-s390x-strip", "linux", "s390x", false, true, ""},
		{"js-wasm", "js", "wasm", false, false, entity.AddrRoleReference},
		{"wasi", "wasip1", "wasm", false, true, entity.AddrRoleReference},
	} {
		t.Run(target.name, func(t *testing.T) {
			bin := filepath.Join(dir, "binary")
			cmd := exec.CommandContext(t.Context(), "go", "build", "-p=4", "-o", "binary", ".")
			if target.pie {
				cmd = exec.CommandContext(t.Context(), "go", "build", "-p=4", "-o", "binary", "-buildmode=pie", "-ldflags=-s -w", ".")
			} else if target.strip {
				cmd = exec.CommandContext(t.Context(), "go", "build", "-p=4", "-o", "binary", "-ldflags=-s -w", ".")
			}
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GOOS="+target.goos, "GOARCH="+target.goarch, "CGO_ENABLED=0", "GOWORK=off", "GOFLAGS=")
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", output)

			k := loadEmbedKnownInfo(t, bin)
			tables := k.findEmbedTables()
			require.Len(t, tables, 1)
			table := tables[0]
			var got []string
			for _, file := range table.files {
				got = append(got, file.name)
				if content := files[file.name]; content != "" {
					data, err := k.Wrapper.ReadAddr(file.data.addr, file.data.size)
					require.NoError(t, err)
					require.Equal(t, content, string(data))
				}
			}
			require.Equal(t, names, got)

			owners := k.embedOwners(tables)[table.addr]
			if target.role == "" {
				require.Empty(t, owners)
				k.AnalyzeEmbed()
				_, claimed := k.KnownAddr.SymbolAddrSpace.Get(table.addr)
				require.False(t, claimed, "a table without evidence must not gain an owner")
				return
			}
			require.Len(t, owners, 1)
			require.Equal(t, "main", owners[0].pkg.Name)
			require.Equal(t, target.role, owners[0].role)

			k.AnalyzeEmbed()
			roles := map[embedRange]map[string]bool{}
			for addr := range owners[0].pkg.OwnAddressValues {
				at := embedRange{addr.Addr, addr.Size}
				if roles[at] == nil {
					roles[at] = map[string]bool{}
				}
				roles[at][addr.Role] = true
			}
			require.True(t, roles[table.embedRange][target.role], "table is not attributed")
			for _, file := range table.files {
				require.True(t, roles[file.path][entity.AddrRoleReference], "path %s", file.name)
				if file.data.size > 0 {
					require.True(t, roles[file.data][entity.AddrRoleReference], "content %s", file.name)
				}
			}
		})
	}
}
