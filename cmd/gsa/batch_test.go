//go:build !wasm

package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/alecthomas/kong"
	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/test/testutils"
)

func TestInvalidBatchDoesNotCreateDirectory(t *testing.T) {
	for _, mode := range []string{"format", "indent", "duplicate", "missing", "directory", "jobs"} {
		t.Run(mode, func(t *testing.T) {
			saved := Options
			t.Cleanup(func() { Options = saved })
			root := t.TempDir()
			Options.Binary = filepath.Join(root, "input")
			require.NoError(t, os.WriteFile(Options.Binary, []byte("data"), 0o600))
			Options.BatchDir = filepath.Join(root, "new", "reports")
			switch mode {
			case "format":
				format := "invalid"
				Options.Format = &format
			case "indent":
				n := -1
				Options.Indent = &n
			case "duplicate":
				Options.DiffTarget = filepath.Join(t.TempDir(), "input")
				require.NoError(t, os.WriteFile(Options.DiffTarget, []byte("other"), 0o600))
			case "missing":
				Options.DiffTarget = filepath.Join(root, "missing")
			case "directory":
				Options.DiffTarget = root
			case "jobs":
				Options.Jobs = -1
			default:
				t.Fatalf("unknown test mode %q", mode)
			}
			require.Error(t, run())
			require.NoDirExists(t, filepath.Join(root, "new"))
		})
	}
}

func TestBatchReports(t *testing.T) {
	saved := Options
	t.Cleanup(func() { Options = saved })
	root := t.TempDir()
	files, err := os.OpenRoot(root)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, files.Close()) })
	data, err := os.ReadFile(filepath.Join(testutils.GetProjectRoot(t), "testdata", "wasm", "test.wasm"))
	require.NoError(t, err)
	out := filepath.Join(root, "reports")
	args := []string{"--batch-dir", out, "--jobs", "2", "--batch-memory-mib", "512", "--compact"}
	for _, name := range []string{"first", "second", "third"} {
		require.NoError(t, files.WriteFile(name, data, 0o600))
		args = append(args, filepath.Join(root, name))
	}
	parser, err := kong.New(&Options, kong.Vars{"version": "test"})
	require.NoError(t, err)
	_, err = parser.Parse(args)
	require.NoError(t, err)
	require.NoError(t, run())
	for _, name := range []string{"first", "second", "third"} {
		raw, err := os.ReadFile(filepath.Join(out, name+".json"))
		require.NoError(t, err)
		var report struct {
			Name string
			Size int
		}
		require.NoError(t, json.Unmarshal(raw, &report))
		require.Equal(t, name, report.Name)
		require.Len(t, data, report.Size)
	}
	// A failed last input cannot publish a partially updated batch.
	first := filepath.Join(out, "first.json")
	require.NoError(t, os.WriteFile(first, []byte("old"), 0o600))
	require.NoError(t, files.WriteFile("third", nil, 0o600))
	Options.Jobs = 1
	require.Error(t, run())
	old, err := os.ReadFile(first)
	require.NoError(t, err)
	require.Equal(t, "old", string(old))
	reports, err := os.ReadDir(out)
	require.NoError(t, err)
	require.Len(t, reports, 3)
}

func TestBatchRejectsAliasedPaths(t *testing.T) {
	saved := Options
	t.Cleanup(func() { Options = saved })
	dir := t.TempDir()
	Options.Binary = filepath.Join(dir, "a")
	Options.DiffTarget = filepath.Join(dir, "b")
	Options.More = []string{Options.Binary + ".json"}
	Options.BatchDir = dir
	for _, p := range []string{Options.Binary, Options.DiffTarget, Options.More[0]} {
		require.NoError(t, os.WriteFile(p, []byte("data"), 0o600))
	}
	require.ErrorContains(t, run(), "refers to an input")
	Options.More = []string{Options.Binary}
	require.ErrorContains(t, run(), "duplicate output")
	Options.BatchDir = ""
	require.ErrorContains(t, run(), "require --batch-dir")
}

func TestWeightedAdmission(t *testing.T) {
	// An oversized job must run alone and release its entire reservation.
	var active, called atomic.Int32
	err := runWeighted([]int64{1, 1, 20, 1, 1}, 3, 2, func(i int) error {
		weight := int32(1)
		if i == 2 {
			weight = 2
		}
		n := active.Add(weight)
		defer active.Add(-weight)
		if n > 2 {
			return errors.New("exceeded budget")
		}
		called.Add(1)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, int32(5), called.Load())
	failed := errors.New("analysis failed")
	require.ErrorIs(t, runWeighted([]int64{3, 3, 3}, 2, 1, func(int) error { return failed }), failed)
}
