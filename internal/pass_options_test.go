//go:build !js && !wasm

package internal

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/test/testutils"
)

func TestAnalyzePassOptions(t *testing.T) {
	// Use the same program for all three targets. The stripped 386 image
	// has neither native metadata source nor a supported disassembler.
	fixture := filepath.Join(testutils.GetProjectRoot(t), "testdata", "wasm")
	build := func(arch string, flags ...string) []byte {
		t.Helper()
		dir := t.TempDir()
		args := append([]string{"build", "-p=2", "-o", "fixture"}, flags...)
		cmd := exec.CommandContext(t.Context(), "go", append(args, filepath.Join(fixture, "main.go"))...) // #nosec G204 -- fixed test targets and repository fixture.
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0", "GOWORK=off", "GOFLAGS=")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		data, err := os.ReadFile(filepath.Join(dir, "fixture"))
		require.NoError(t, err)
		return data
	}
	native := build("amd64")
	stripped := build("386", "-ldflags=-s -w")
	wasm, err := os.ReadFile(filepath.Join(fixture, "test.wasm"))
	require.NoError(t, err)

	metadata := []string{"pclntab", "pclntab_meta", "type"}
	disabled := []string{"Instruction analysis disabled by option"}
	for _, tc := range []struct {
		name    string
		data    []byte
		options Options
		tags    []string
		notes   []string
	}{
		{"native/all", native, Options{CoverageDetails: true}, []string{"disasm", "dwarf", "pclntab", "pclntab_meta", "symbol", "type"}, nil},
		{"native/no-symbols", native, Options{SkipSymbol: true}, []string{"disasm", "dwarf", "pclntab", "pclntab_meta", "type"}, nil},
		{"native/symbols", native, Options{SkipDwarf: true, SkipDisasm: true}, []string{"pclntab", "pclntab_meta", "symbol", "type"}, disabled},
		{"stripped/unavailable", stripped, Options{}, metadata, []string{
			"Instruction analysis unavailable for 386", "DWARF information unavailable", "Native symbol table unavailable",
		}},
		{"stripped/disabled", stripped, Options{SkipDisasm: true, SkipDwarf: true, SkipSymbol: true}, metadata, disabled},
		{"wasm/all", wasm, Options{}, []string{"disasm", "pclntab", "pclntab_meta", "type"}, nil},
		{"wasm/metadata", wasm, Options{SkipDisasm: true}, metadata, disabled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := Analyze(tc.name, bytes.NewReader(tc.data), uint64(len(tc.data)), tc.options)
			require.NoError(t, err)
			require.Equal(t, tc.tags, r.Analyzers)
			require.Equal(t, tc.notes, r.Coverage.Notes)
			require.Equal(t, r.Size, r.Coverage.Attributed+r.Coverage.Recognized+r.Coverage.Unclassified)
			require.Equal(t, tc.options.CoverageDetails, len(r.Coverage.Regions) != 0)
			for _, source := range []string{"disasm", "dwarf", "pclntab", "symbol", "type"} {
				require.Equal(t, slices.Contains(tc.tags, source), r.Coverage.BySource[source] > 0, source)
			}
			require.Equal(t, slices.Contains(tc.tags, entity.AnalyzerSymbol), r.Coverage.BySource["symbol_table"] > 0)
			require.NotNil(t, r.Packages["main"])
			for fn := range r.Packages["main"].Functions {
				if fn.FullName != "main.main" {
					continue
				}
				require.NotEmpty(t, fn.PclnRanges)
				// Wasm string attribution does not produce native references.
				require.Equal(t, bytes.Equal(tc.data, wasm), fn.Wasm)
				require.Equal(t, slices.Contains(tc.tags, entity.AnalyzerDisasm) && !fn.Wasm, fn.ReferencedBytes != nil)
				return
			}
			t.Fatal("missing main.main")
		})
	}
}
