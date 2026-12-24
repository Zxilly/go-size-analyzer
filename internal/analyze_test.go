package internal

import (
	"bytes"
	"errors"
	"fmt"
	goversion "go/version"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/ZxillyFork/gore"
	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/test/testutils"
	"github.com/Zxilly/go-size-analyzer/internal/utils"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
	analysisresult "github.com/Zxilly/go-size-analyzer/internal/result"
)

func FuzzAnalyze(f *testing.F) {
	f.Fuzz(func(t *testing.T, name string, data []byte) {
		require.NotPanics(t, func() {
			reader := bytes.NewReader(data)
			_, err := Analyze(name, reader, uint64(len(data)), Options{})
			if err != nil {
				t.Logf("Error: %v", err)
			}
		})
	})
}

func GetCurrentRunningBinary(t *testing.T) string {
	t.Helper()

	path, err := os.Executable()
	require.NoError(t, err)

	return path
}

func TestAnalyzeImports(t *testing.T) {
	bin := GetCurrentRunningBinary(t)

	f, err := utils.OpenBinary(bin)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, f.Close())
	}()

	result, err := Analyze(bin, f, uint64(f.Len()), Options{
		SkipDisasm:      true,
		SkipDwarf:       true,
		SkipSymbol:      true,
		Imports:         true,
		CoverageDetails: true,
	})
	require.NoError(t, err)

	require.NotNil(t, result)
	assertFileCoverage(t, result)

	testingPkg := result.Packages["testing"]
	require.NotNil(t, testingPkg)

	require.Contains(t, testingPkg.ImportedBy, "github.com/Zxilly/go-size-analyzer/internal")
}

func TestAnalyzeWASM(t *testing.T) {
	loc := filepath.Join(testutils.GetProjectRoot(t), "testdata", "wasm", "test.wasm")
	data, err := os.ReadFile(loc)
	require.NoError(t, err)

	b := bytes.NewReader(data)

	result, err := Analyze("test.wasm", b, uint64(len(data)), Options{CoverageDetails: true})
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.Packages["main"])
	assertFileCoverage(t, result)
	require.Contains(t, result.Analyzers, entity.AnalyzerTyp)
	require.Contains(t, result.Analyzers, entity.AnalyzerPclntabMeta)
	require.Positive(t, countSymbols(result.Packages))

	for _, section := range result.Sections {
		require.Falsef(t, section.OnlyInMemory, "section %s should be file-backed in wasm output", section.Name)
	}
}

func TestAnalyzeMachOSplitDWARF(t *testing.T) {
	if runtime.GOOS == "js" || goversion.Compare(runtime.Version(), "go1.28") < 0 {
		t.Skip("requires a Go 1.28+ host compiler")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "main")
	src := filepath.Join(dir, "main.go")
	require.NoError(t, os.WriteFile(src, []byte("package main\nfunc main(){println(42)}"), 0o600))
	cmd := exec.CommandContext(t.Context(), "go", "build", "-ldflags=-splitdwarf", "-o", path, src)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS=darwin", "GOARCH=arm64", "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	f, err := utils.OpenBinary(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.Close()) })
	size := uint64(f.Len())
	opts := Options{CoverageDetails: true, SkipDisasm: true}
	r, err := Analyze(path, f, size, opts)
	require.NoError(t, err)
	require.Contains(t, r.Analyzers, entity.AnalyzerDwarf)
	require.Equal(t, size, r.Size)
	assertFileCoverage(t, r)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	upload, err := Analyze(path, bytes.NewReader(data), size, opts)
	require.NoError(t, err)
	require.NotContains(t, upload.Analyzers, entity.AnalyzerDwarf)
	skipped, err := Analyze(path, f, size, Options{SkipDwarf: true, SkipDisasm: true})
	require.NoError(t, err)
	require.NotContains(t, skipped.Analyzers, entity.AnalyzerDwarf)

	require.NoError(t, os.Rename(path+".dSYM", path+".saved"))
	missing, err := Analyze(path, f, size, opts)
	require.NoError(t, err)
	require.NotContains(t, missing.Analyzers, entity.AnalyzerDwarf)
	require.Len(t, missing.Sections, len(r.Sections))
	for i, section := range r.Sections {
		require.Equal(t, missing.Sections[i].Name, section.Name)
		require.Equal(t, missing.Sections[i].Offset, section.Offset)
		require.Equal(t, missing.Sections[i].FileSize, section.FileSize)
	}
	assertFileCoverage(t, missing)
}

func TestAnalyzeWASM32(t *testing.T) {
	if runtime.GOOS == "js" || goversion.Compare(runtime.Version(), "go1.28") < 0 {
		t.Skip("requires a Go 1.28+ host compiler")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "main.wasm")
	src := filepath.Join(dir, "main.go")
	require.NoError(t, os.WriteFile(src, []byte(`package main
func main() { println("wasm32") }
`), 0o600))
	cmd := exec.CommandContext(t.Context(), "go", "build", "-ldflags=-s -w -T 0xe0001240", "-o", path, src)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm32", "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	r, err := Analyze(path, bytes.NewReader(data), uint64(len(data)), Options{CoverageDetails: true})
	require.NoError(t, err)
	assertFileCoverage(t, r)
	require.Contains(t, r.Analyzers, entity.AnalyzerTyp)
	require.Contains(t, r.Analyzers, entity.AnalyzerPclntabMeta)
	require.Contains(t, r.Analyzers, entity.AnalyzerDisasm)
	require.NotNil(t, r.Packages["main"])
	for fn := range r.Packages["main"].Functions {
		if fn.FullName == "main.main" {
			require.True(t, fn.Wasm)
			require.GreaterOrEqual(t, fn.Addr, uint64(0xe0001240))
			require.Positive(t, fn.CodeSize)
			require.NotEmpty(t, fn.PclnRanges)
			return
		}
	}
	t.Fatal("missing main.main")
}

func BenchmarkAnalyzeWasm(b *testing.B) {
	for _, version := range []string{"1.25", "1.27"} {
		b.Run(version, func(b *testing.B) {
			path := "../scripts/bins/bin-js-" + version + "-wasm"
			data, err := os.ReadFile(path)
			if err != nil {
				b.Skipf("benchmark fixture unavailable: %v", err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := Analyze(path, bytes.NewReader(data), uint64(len(data)), Options{}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func assertFileCoverage(t *testing.T, r *analysisresult.Result) {
	t.Helper()
	require.NotNil(t, r.Coverage)
	c := r.Coverage
	require.Equal(t, r.Size, c.Attributed+c.Recognized+c.Unclassified)
	require.LessOrEqual(t, c.Shared, c.Attributed)
	var offset uint64
	for _, part := range c.Regions {
		require.Equal(t, offset, part.Offset)
		require.Positive(t, part.Size)
		offset += part.Size
		require.Contains(t, []string{"attributed", "recognized", "unclassified"}, part.Class)
		if part.Class == "attributed" {
			require.NotEmpty(t, part.Owners)
		}
	}
	require.Equal(t, r.Size, offset)
}

func TestAnalyzeWASMPclntabRangesAreBounded(t *testing.T) {
	loc := filepath.Join(testutils.GetProjectRoot(t), "testdata", "wasm", "test.wasm")
	data, err := os.ReadFile(loc)
	require.NoError(t, err)

	result, err := Analyze("test.wasm", bytes.NewReader(data), uint64(len(data)), Options{})
	require.NoError(t, err)

	gf, err := gore.OpenReader(bytes.NewReader(data))
	require.NoError(t, err)

	table, err := gf.PCLNTab()
	require.NoError(t, err)

	require.Contains(t, result.Analyzers, entity.AnalyzerPclntabMeta)
	wasmInfo, ok := gf.GetParsedFile().(gore.WasmInfo)
	require.True(t, ok)
	base := uint64(0)
	end := uint64(len(wasmInfo.Memory))
	require.NotEmpty(t, table.Funcs)
	count := 0
	var check func(entity.PackageMap)
	check = func(packages entity.PackageMap) {
		for _, pkg := range packages {
			for fn := range pkg.Functions {
				require.NotEmpty(t, fn.PclnRanges)
				count++
				for _, r := range fn.PclnRanges {
					require.GreaterOrEqual(t, r.Addr, base)
					require.LessOrEqual(t, r.Addr+r.Size, end)
				}
			}
			check(pkg.SubPackages)
		}
	}
	check(result.Packages)
	require.Greater(t, count, 100)
}

func TestMetadataPassOutcome(t *testing.T) {
	var p pipeline
	err := p.metadata(entity.AnalyzerTyp, func() error {
		return fmt.Errorf("type analysis: %w", gore.ErrNoGoVersionFound)
	})
	require.NoError(t, err)
	require.Empty(t, p.analyzers)

	err = p.metadata(entity.AnalyzerPclntabMeta, func() error { return nil })
	require.NoError(t, err)
	require.Equal(t, []entity.Analyzer{entity.AnalyzerPclntabMeta}, p.analyzers)

	failed := errors.New("malformed metadata")
	err = p.metadata(entity.AnalyzerTyp, func() error { return failed })
	require.ErrorIs(t, err, failed)
	require.Equal(t, []entity.Analyzer{entity.AnalyzerPclntabMeta}, p.analyzers)
}

func countSymbols(pkgs entity.PackageMap) int {
	total := 0
	for _, pkg := range pkgs {
		total += len(pkg.Symbols)
		total += countSymbols(pkg.SubPackages)
	}
	return total
}
