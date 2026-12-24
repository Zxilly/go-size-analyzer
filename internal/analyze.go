package internal

import (
	"io"
	"log/slog"

	"github.com/ZxillyFork/gore"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/knowninfo"
	"github.com/Zxilly/go-size-analyzer/internal/result"
	"github.com/Zxilly/go-size-analyzer/internal/utils"
	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
)

type Options struct {
	// WorkerLimit is a per-file cap for callers analyzing several files.
	WorkerLimit     int
	CoverageDetails bool
	SkipSymbol      bool
	SkipDisasm      bool
	SkipDwarf       bool

	Imports bool
}

func Analyze(name string, reader io.ReaderAt, size uint64, options Options) (*result.Result, error) {
	p, err := loadPipeline(reader, size, options)
	if err != nil {
		return nil, err
	}
	if err := p.runPasses(); err != nil {
		return nil, err
	}
	return p.buildResult(name, reader)
}

func loadPipeline(reader io.ReaderAt, size uint64, options Options) (*pipeline, error) {
	slog.Info("Parsing binary...")

	file, err := gore.OpenReader(reader)
	if err != nil {
		return nil, err
	}

	slog.Info("Parsed binary")
	utils.WaitDebugger("Parsed binary")

	slog.Info("Finding build info...")

	k := &knowninfo.KnownInfo{
		WorkerLimit:        options.WorkerLimit,
		Size:               size,
		BuildInfo:          file.BuildInfo,
		SkipSymbolMetadata: options.SkipSymbol,
		Gore:               file,
		Wrapper:            wrapper.NewWrapper(file.GetParsedFile()),
	}
	p := &pipeline{info: k, options: options}
	switch w := k.Wrapper.(type) {
	case *wrapper.MachoWrapper:
		// A display name supplied with an in-memory upload is not a local path.
		if binary, ok := reader.(utils.BinaryFile); ok && !options.SkipDwarf {
			w.BinaryPath = binary.Path()
		}
	case *wrapper.WasmWrapper:
		if err := w.LoadRaw(reader, size); err != nil {
			return nil, err
		}
		if k.BuildInfo == nil {
			k.BuildInfo = &gore.BuildInfo{ModInfo: w.GetModInfo()}
		}
		p.wasm = w
	default:
		// ELF and PE wrappers already have all their input.
	}

	slog.Info("Found build info")
	utils.WaitDebugger("Found build info")

	if err := k.LoadSectionMap(); err != nil {
		return nil, err
	}

	k.KnownAddr = entity.NewKnownAddr(k.Sects)

	if err := k.LoadGoreInfo(file, p.wasm != nil); err != nil {
		return nil, err
	}
	p.analyzers = append(p.analyzers, entity.AnalyzerPclntab)
	return p, nil
}
