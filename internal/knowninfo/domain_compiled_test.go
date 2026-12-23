//go:build !js && !wasm

package knowninfo

import (
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

const domainProgram = `package main

import "os"

type mixed struct {
	s string
	n int
}

var table = [256][]*int{3: {new(int)}, 200: {new(int), new(int)}, 255: {}}
type record struct { a, b, c, tail uint32 }
var shared = &record{51,52,53,54}
var nested = [256][]*record{1:{{11,12,13,14},{21,22,23,24}},200:{{31,32,33,34},{41,42,43,44},shared,shared}}

//go:noinline
func lookup(p []byte) uint32 {
    var n uint32
    for _,r := range nested[p[0]] {n += r.a*r.b+r.c}
    return n
}

var other = [256]mixed{5: {"five", 77}}

//go:noinline
func readTable(p []byte, i int) []*int { return table[p[i]] }

//go:noinline
func readOther(p []byte, i int) (string, int) {
	m := &other[p[i]]
	return m.s, m.n
}

func main() {
	p := []byte(os.Args[0])
	s, n := readOther(p, 0)
	println(len(readTable(p, 0)), s, n, lookup(p))
}
`

func TestCompiledDomainTables(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/domain\n\ngo 1.21\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte(domainProgram), 0o600))
	for _, target := range []struct{ name, os, arch, mode, ldflags, gcflags string }{
		{"elf-amd64", "linux", "amd64", "exe", "-s -w", ""},
		{"elf-arm64", "linux", "arm64", "exe", "-s -w", ""},
		{"elf-symbols", "linux", "amd64", "exe", "", ""},
		{"pie-amd64", "linux", "amd64", "pie", "-s -w", ""},
		{"pie-arm64", "linux", "arm64", "pie", "-s -w", ""},
		{"pe-amd64", "windows", "amd64", "exe", "-s -w", ""},
		{"pe-arm64", "windows", "arm64", "exe", "-s -w", ""},
		{"macho-amd64", "darwin", "amd64", "exe", "-s -w", ""},
		{"macho-arm64", "darwin", "arm64", "exe", "-s -w", ""},
		{"unchecked", "linux", "amd64", "exe", "-s -w", "-B"},
	} {
		t.Run(target.name, func(t *testing.T) {
			path := filepath.Join(dir, target.name)
			cmd := exec.CommandContext(t.Context(), "go", "build", "-buildmode="+target.mode, "-ldflags="+target.ldflags, "-gcflags="+target.gcflags, "-o", path, ".") // #nosec G204 -- fixed Go build flags and test-owned paths.
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GOOS="+target.os, "GOARCH="+target.arch, "CGO_ENABLED=0", "GOWORK=off")
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)

			k := loadEmbedKnownInfo(t, path)
			refs := domainTables(t, k)
			for _, name := range []string{"readTable", "readOther"} {
				require.Len(t, refs[name], 1, name)
			}
			table := refs["readTable"][0]
			require.Equal(t, target.gcflags == "", k.validDomain(table))
			require.False(t, k.validDomain(refs["readOther"][0]), "not a slice")

			for _, bad := range []func(*disasm.PossibleStr){
				func(r *disasm.PossibleStr) { r.Addr += 8 },
				func(r *disasm.PossibleStr) { r.Addr++ },
				func(r *disasm.PossibleStr) { r.Addr = 0 },
				func(r *disasm.PossibleStr) { r.Addr = ^uint64(7) },
				func(r *disasm.PossibleStr) { r.Size += domainStride },
				func(r *disasm.PossibleStr) { r.Header = true },
				func(r *disasm.PossibleStr) { r.Array = false },
			} {
				ref := table
				bad(&ref)
				require.Falsef(t, k.validDomain(ref), "%+v", ref)
			}
			checkPointerTable(t, k, refs["lookup"], target.gcflags == "")
			if target.gcflags != "" {
				return
			}
			if target.ldflags == "" {
				// Only symbols can detect a base displaced by whole elements. The
				// next variable may have the same shape. The base is therefore
				// proven by the instructions, not by the contents.
				ref := table
				ref.Addr += domainStride
				require.False(t, k.validDomain(ref))
			}
			// A symbol inside the table belongs to another variable.
			inside := table.Addr + 48
			k.KnownAddr.SymbolAddrSpace[inside] = &entity.Addr{AddrPos: &entity.AddrPos{Addr: inside, Size: 48}}
			require.False(t, k.validDomain(table))
			delete(k.KnownAddr.SymbolAddrSpace, inside)
			require.True(t, k.validDomain(table))
		})
	}
}

// domainTables returns the candidates in every function, by function name.
func domainTables(t *testing.T, k *KnownInfo) map[string][]disasm.PossibleStr {
	t.Helper()
	refs := make(map[string][]disasm.PossibleStr)
	for fn := range k.Deps.Functions {
		for region := range fn.CodeRegions {
			code, err := k.Wrapper.ReadAddr(region.Addr, region.Size)
			require.NoError(t, err)
			for _, ref := range disasm.DomainReferences(code, region.Addr, k.Wrapper.GoArch()) {
				name := fn.Name[strings.LastIndexByte(fn.Name, '.')+1:]
				refs[name] = append(refs[name], ref)
			}
		}
	}
	return refs
}

// The last field is never read. Neither it nor any linker padding belongs
// to the reference. Two slots alias the same object.
func checkPointerTable(t *testing.T, k *KnownInfo, roots []disasm.PossibleStr, checked bool) {
	t.Helper()
	require.Len(t, roots, 1)
	root := roots[0]

	pkg, ok := k.Deps.GetPackage("main")
	require.True(t, ok)
	var arrays []uint64
	var fields []uint32
	for r := range pkg.GetDisasmAddrSpace().All {
		if r.Function == nil || r.Function.Name != "lookup" {
			continue
		}
		switch r.SourceType {
		case entity.AddrSourceStaticArray:
			arrays = append(arrays, r.Size)
		case entity.AddrSourceStaticRead:
			require.Equal(t, uint64(12), r.Size)
			b, err := k.Wrapper.ReadAddr(r.Addr, 4)
			require.NoError(t, err)
			fields = append(fields, binary.LittleEndian.Uint32(b))
		default:
			continue
		}
	}
	if !checked {
		require.Empty(t, arrays)
		require.Empty(t, fields)
		return
	}
	require.ElementsMatch(t, []uint64{6144, 16, 32}, arrays)
	require.ElementsMatch(t, []uint32{11, 21, 31, 41, 51}, fields)
	require.Empty(t, k.pointerTable(root, 0))
	require.Empty(t, k.pointerTable(root, 65))
	refs := k.pointerTable(root, 12)
	require.Len(t, refs, 7)
	for _, ref := range refs {
		if !ref.Array {
			continue
		}
		mask := k.DataMask()
		last := (ref.Addr + ref.Size - 8 - k.runtime.md.Data().Address) / 8
		saved := mask[last]
		mask[last] = 0
		require.Empty(t, k.pointerTable(root, 12), "invalid final slot invalidates the whole graph")
		mask[last] = saved
	}
}
