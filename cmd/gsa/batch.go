//go:build !wasm

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"

	"github.com/Zxilly/go-size-analyzer/internal"
	"github.com/Zxilly/go-size-analyzer/internal/printer"
)

// The estimate includes the mapping, decoded records and report. It controls
// admission, not heap growth. An oversized input gets the whole budget alone.
func batchWeight(size int64, details bool) int64 {
	factor := int64(16)
	if details {
		factor = 24
	}
	return 128 + ((size>>20)+1)*factor
}

func runBatch(options internal.Options) error {
	if err := printer.ValidateJSONIndent(Options.Indent); err != nil {
		return err
	}
	if Options.Web || Options.Tui || len(Options.Output) != 0 {
		return errors.New("--batch-dir cannot be combined with --web, --tui or -o")
	}
	if Options.Jobs < 0 || Options.BatchMemoryMiB < 0 {
		return errors.New("--jobs and --batch-memory-mib cannot be negative")
	}
	format := printer.FormatJSON
	if Options.Format != nil {
		format = *Options.Format
	}
	if !printer.IsSupportedFormat(format) {
		return fmt.Errorf("invalid format %q", format)
	}
	ext := format
	if format == printer.FormatText {
		ext = "txt"
	}

	paths := []string{Options.Binary}
	if Options.DiffTarget != "" {
		paths = append(paths, Options.DiffTarget)
	}
	paths = append(paths, Options.More...)
	specs := make([]outputSpec, len(paths))
	weights := make([]int64, len(paths))
	for i, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("input %s is not a regular file", path)
		}
		input, err := os.Open(path)
		if err != nil {
			return err
		}
		if err := input.Close(); err != nil {
			return err
		}
		weights[i] = batchWeight(info.Size(), options.CoverageDetails)
		specs[i] = outputSpec{format: format, path: filepath.Join(Options.BatchDir, filepath.Base(path)+"."+ext)}
	}
	if err := validateOutputs(specs, paths...); err != nil {
		return err
	}
	if err := os.MkdirAll(Options.BatchDir, 0o755); err != nil {
		return err
	}
	defer closeAll(specs)

	jobs := Options.Jobs
	if jobs == 0 {
		jobs = 2
	}
	budget := Options.BatchMemoryMiB
	if budget == 0 {
		budget = max(1, debug.SetMemoryLimit(-1)>>20)
	}
	procs := runtime.GOMAXPROCS(0)
	jobs = min(jobs, len(paths), procs)
	options.WorkerLimit = procs / jobs
	err := runWeighted(weights, jobs, budget, func(i int) error {
		// Stage reports separately, retaining neither the analysis nor an
		// open descriptor after rendering. Publish only after every success.
		one := specs[i : i+1]
		if err := openOutputs(one); err != nil {
			return err
		}
		opts := options
		if weights[i] >= budget {
			opts.WorkerLimit = procs
		}
		if err := analyzeAndRender(paths[i], opts, one); err != nil {
			return err
		}
		err := one[0].file.Close()
		one[0].file = nil
		return err
	})
	if err != nil {
		return err
	}
	return commitOutputs(specs)
}

func runWeighted(weights []int64, jobs int, budget int64, run func(int) error) error {
	g, ctx := errgroup.WithContext(context.Background())
	g.SetLimit(jobs)
	mem := semaphore.NewWeighted(budget)
	for i, w := range weights {
		weight := min(w, budget)
		if err := mem.Acquire(ctx, weight); err != nil {
			break // the first worker error is returned by Wait
		}
		g.Go(func() error {
			defer mem.Release(weight)
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := run(i); err != nil {
				return fmt.Errorf("batch input %d: %w", i+1, err)
			}
			return nil
		})
	}
	return g.Wait()
}
