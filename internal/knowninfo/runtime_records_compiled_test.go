//go:build !js && !wasm

package knowninfo

import (
	"debug/elf"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ZxillyFork/gore"
	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/utils"
	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
)

const runtimeRecordsSource = `package main

import (
	"errors"
	"os"
)

type node struct {
	id    int
	name  string
	next  *node
	extra [3]any
}

var errFirst = errors.New(os.Args[0])

func init() { println(errFirst.Error()) }

func main() {
	var v any = &node{id: len(os.Args), name: "x"}
	var w any = node{id: 1}
	println(v == w)
}
`

func buildRuntimeRecordsBinary(t *testing.T, goos, goarch string, strip bool) string {
	t.Helper()
	dir := t.TempDir()
	src, bin := filepath.Join(dir, "main.go"), filepath.Join(dir, "binary")
	require.NoError(t, os.WriteFile(src, []byte(runtimeRecordsSource), 0o600))
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", "binary", "main.go")
	if strip {
		cmd = exec.CommandContext(t.Context(), "go", "build", "-ldflags=-s -w", "-o", "binary", "main.go")
	}
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch, "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	return bin
}

// loadRuntimeRecords runs the type analysis and the runtime record analysis.
func loadRuntimeRecords(t *testing.T, path string) (*KnownInfo, *utils.BinaryFile) {
	t.Helper()
	f, err := utils.OpenBinary(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.Close()) })
	gf, err := gore.OpenReader(f)
	require.NoError(t, err)

	k := &KnownInfo{Size: uint64(f.Len()), BuildInfo: gf.BuildInfo, Gore: gf, Wrapper: wrapper.NewWrapper(gf.GetParsedFile()), SkipSymbolMetadata: true}
	w, isWasm := k.Wrapper.(*wrapper.WasmWrapper)
	if isWasm {
		require.NoError(t, w.LoadRaw(f, k.Size))
	}
	require.NoError(t, k.LoadSectionMap())
	k.KnownAddr = entity.NewKnownAddr(k.Sects)
	require.NoError(t, k.LoadGoreInfo(gf, isWasm))
	require.NoError(t, k.AnalyzeTypes())
	require.NoError(t, k.AnalyzePclntabMeta())
	k.AnalyzeRuntimeRecords()
	return k, &f
}

func runtimeClaims(k *KnownInfo, source string) map[uint64][]entity.AddrValue {
	claims := map[uint64][]entity.AddrValue{}
	_ = k.Deps.Trie.Walk(func(_ string, p *entity.Package) error {
		for addr := range p.OwnAddressValues {
			if addr.SourceType == source {
				claims[addr.Addr] = append(claims[addr.Addr], addr)
			}
		}
		return nil
	})
	return claims
}

func TestRuntimeRecordsMatchLinkerSymbols(t *testing.T) {
	bin := buildRuntimeRecordsBinary(t, "linux", "amd64", false)
	k, f := loadRuntimeRecords(t, bin)

	ef, err := elf.Open(bin)
	require.NoError(t, err)
	defer ef.Close()
	syms, err := ef.Symbols()
	require.NoError(t, err)

	tasks := runtimeClaims(k, addrSourceInitTask)
	matched := 0
	for _, s := range syms {
		// The runtime's own tasks run from a separate list.
		claims, ok := tasks[s.Value]
		if !ok || !strings.HasSuffix(s.Name, "..inittask") {
			continue
		}
		require.Len(t, claims, 1, s.Name)
		require.Equal(t, s.Size, claims[0].Size, s.Name)
		require.Equal(t, entity.AddrRoleDefinition, claims[0].Role)
		require.Equal(t, strings.TrimSuffix(s.Name, "..inittask"), strings.ReplaceAll(claims[0].Pkg.Name, ".", "%2e"))
		matched++
	}
	require.Positive(t, matched)
	require.Len(t, tasks, matched)

	masks := runtimeClaims(k, addrSourceGCMask)
	require.NotEmpty(t, masks)
	for _, claims := range masks {
		for _, claim := range claims {
			require.Equal(t, entity.AddrRoleReference, claim.Role)
			require.Equal(t, "encoded", claim.Boundary)
			require.Equal(t, claims[0].Size, claim.Size)
		}
	}
	require.NotEmpty(t, runtimeClaims(k, addrSourceFuncDesc))

	// Shared masks are claimed by several packages. All accounting passes must
	// accept that, including the physical file ledger.
	k.Deps.FinishLoad(false)
	require.NoError(t, k.CalculatePackageSize())
	require.NoError(t, k.CollectCoverage())
	require.NoError(t, k.CalculateSectionSize())
	sections := make([]*entity.Section, 0, len(k.Sects.Sections))
	for _, s := range k.Sects.Sections {
		sections = append(sections, s)
	}
	coverage, err := k.BuildFileCoverage(*f, sections, false)
	require.NoError(t, err)
	require.Equal(t, k.Size, coverage.Attributed+coverage.Recognized+coverage.Unclassified)
	for _, source := range []string{addrSourceInitTask, addrSourceFuncDesc, addrSourceGCMask} {
		require.Positive(t, coverage.BySource[source], source)
	}
}

func TestRuntimeRecordsAcrossFormats(t *testing.T) {
	for _, target := range [][2]string{{"linux", "386"}, {"linux", "mips"}, {"windows", "amd64"}, {"darwin", "arm64"}, {"js", "wasm"}} {
		t.Run(target[0]+"-"+target[1], func(t *testing.T) {
			k, _ := loadRuntimeRecords(t, buildRuntimeRecordsBinary(t, target[0], target[1], true))
			compiler, err := k.Gore.GetCompilerVersion()
			require.NoError(t, err)
			types := k.runtime.md.Types()
			var typeRanges []recognizedRange
			for _, r := range k.runtime.recognized {
				if r.source == "runtime:types" {
					typeRanges = append(typeRanges, r)
				}
			}
			if minor := goMinorVersion(compiler.Name); minor == 27 || minor == 28 {
				require.Equal(t, []recognizedRange{{types.Address, types.Length, "runtime:types"}}, typeRanges)
			} else {
				require.Empty(t, typeRanges, "earlier runtime.types ranges can include arbitrary rodata")
			}
			for _, claims := range runtimeClaims(k, addrSourceInitTask) {
				require.Len(t, claims, 1)
			}
			var mainTask bool
			for _, claims := range runtimeClaims(k, addrSourceInitTask) {
				mainTask = mainTask || claims[0].Pkg.Name == "main"
			}
			require.True(t, mainTask, "main has an init function")
			require.NotEmpty(t, runtimeClaims(k, addrSourceGCMask))
			require.NotEmpty(t, runtimeClaims(k, addrSourceFuncDesc))
		})
	}
}
