//go:build !js && !wasm

package internal

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/result"
)

func TestParallelAnalyzeNative(t *testing.T) {
	// Linking fmt gives the fixture enough functions to exercise type
	// prefetch and batched PCLN decoding, including on a stripped binary.
	const source = `package main
import (
	"fmt"
	"os"
)
var names = [...]string{"north", "south", "east", "west"}
func main() { fmt.Println(names[len(os.Args)&3]) }
`
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte(source), 0o600))
	cmd := exec.CommandContext(t.Context(), "go", "build", "-p=2", "-ldflags=-s -w", "-o", "fixture", "main.go")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0", "GOWORK=off", "GOFLAGS=")
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	data, err := os.ReadFile(filepath.Join(dir, "fixture"))
	require.NoError(t, err)

	// This test runs sequentially with respect to other tests. Ensure even
	// a single-CPU builder enters the worker paths under the race detector.
	if runtime.GOMAXPROCS(0) == 1 {
		prev := runtime.GOMAXPROCS(2)
		t.Cleanup(func() { runtime.GOMAXPROCS(prev) })
	}
	analyze := func(workers int) (*result.Result, error) {
		return Analyze("fixture", bytes.NewReader(data), uint64(len(data)), Options{WorkerLimit: workers, CoverageDetails: true})
	}
	want, err := analyze(1)
	require.NoError(t, err)
	require.Contains(t, want.Analyzers, entity.AnalyzerTyp)
	require.Contains(t, want.Analyzers, entity.AnalyzerPclntabMeta)
	require.Contains(t, want.Analyzers, entity.AnalyzerDisasm)
	require.NotEmpty(t, want.Coverage.Regions)
	require.Positive(t, countSymbols(want.Packages))

	limits := [...]int{2, 4}
	var got [len(limits)]*result.Result
	var errs [len(limits)]error
	var wg sync.WaitGroup
	for i, workers := range limits {
		wg.Go(func() { got[i], errs[i] = analyze(workers) })
	}
	wg.Wait()
	for i, r := range got {
		require.NoError(t, errs[i])
		require.Equal(t, want.Analyzers, r.Analyzers)
		require.Equal(t, want.Coverage, r.Coverage)
		functions := assertParallelPackages(t, want.Packages, r.Packages)
		require.GreaterOrEqual(t, functions, 1024, "fixture must reach type prefetch and parallel PCLN decoding")
	}
}

func assertParallelPackages(t *testing.T, want, got entity.PackageMap) int {
	t.Helper()
	// Insertion order can change with scheduling. Preserve duplicate
	// symbols and provenance, including fields omitted from JSON.
	symbols := func(p *entity.Package) map[entity.Symbol]int {
		counts := make(map[entity.Symbol]int, len(p.Symbols))
		for _, s := range p.Symbols {
			counts[*s]++
		}
		return counts
	}
	count := 0
	require.Len(t, got, len(want))
	for key, p := range want {
		q := got[key]
		require.NotNil(t, q, key)
		require.Equal(t, p.Name, q.Name)
		require.Equal(t, p.Type, q.Type, p.Name)
		require.Equal(t, p.Size, q.Size, p.Name)
		require.Equal(t, p.MetadataSize, q.MetadataSize, p.Name)
		require.Equal(t, symbols(p), symbols(q), p.Name)
		functions := make(map[uint64]*entity.Function)
		for fn := range q.Functions {
			functions[fn.Addr] = fn
		}
		for fn := range p.Functions {
			count++
			actual := functions[fn.Addr]
			require.NotNil(t, actual, fn.FullName)
			require.Equal(t, fn.PclnBytes(), actual.PclnBytes(), fn.FullName)
			require.Equal(t, fn.PclnRanges, actual.PclnRanges, fn.FullName)
			require.Equal(t, fn.ReferencedBytes, actual.ReferencedBytes, fn.FullName)
			require.Equal(t, fn.ReferenceEvidenceCount, actual.ReferenceEvidenceCount, fn.FullName)
			require.Equal(t, fn.ReferenceEvidence, actual.ReferenceEvidence, fn.FullName)
			delete(functions, fn.Addr)
		}
		require.Empty(t, functions)
		count += assertParallelPackages(t, p.SubPackages, q.SubPackages)
	}
	return count
}
