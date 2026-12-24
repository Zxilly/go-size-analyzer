package internal

import (
	"errors"
	"log/slog"
	"runtime/debug"

	"github.com/ZxillyFork/gore"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/knowninfo"
	"github.com/Zxilly/go-size-analyzer/internal/utils"
	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
)

// Each input owns its pipeline. Only the caller runs passes and publishes
// their results. A pass may parallelize work but must join it before returning.
type pipeline struct {
	info    *knowninfo.KnownInfo
	options Options
	wasm    *wrapper.WasmWrapper // nil for native inputs

	analyzers []entity.Analyzer
}

// runPasses starts after package and function discovery. Keep the dependency
// order common to both targets, including the point at which ownership freezes.
func (p *pipeline) runPasses() error {
	k := p.info
	if p.wasm != nil {
		// Wasm has no native DWARF step. Retain its existing GC boundary.
		debug.FreeOSMemory()
		utils.WaitDebugger("After force gc")
	} else if err := p.nativeSymbols(); err != nil {
		return err
	}

	if err := p.metadata(entity.AnalyzerTyp, k.AnalyzeTypes); err != nil {
		return err
	}
	if err := p.metadata(entity.AnalyzerPclntabMeta, k.AnalyzePclntabMeta); err != nil {
		return err
	}

	// Headers consume symbol and type evidence even when instructions are off.
	if p.wasm == nil && (!p.options.SkipSymbol || !p.options.SkipDwarf) {
		k.AnalyzeStaticHeaders()
	}
	if !p.options.SkipDisasm {
		if err := p.instructions(); err != nil {
			return err
		}
	}

	p.finishAttribution()
	return nil
}

func (p *pipeline) nativeSymbols() error {
	k := p.info
	if !p.options.SkipDwarf {
		slog.Info("Parsing DWARF...")
		loaded, err := k.TryLoadDwarf()
		if err != nil {
			return err
		}
		if loaded {
			p.analyzers = append(p.analyzers, entity.AnalyzerDwarf)
			slog.Info("Parsed DWARF")
		} else {
			slog.Warn("DWARF parsing failed, fallback to symbol and disasm")
		}
	}

	// Even when symbol attribution is disabled, locate go:string.* so
	// instruction checks can validate their candidate ranges.
	record := !p.options.SkipSymbol
	if err := k.AnalyzeSymbol(record); err != nil {
		if !errors.Is(err, wrapper.ErrNoSymbolTable) {
			return err
		}
		slog.Warn("No symbol table found, this can lead to inaccurate results")
	} else if record {
		p.analyzers = append(p.analyzers, entity.AnalyzerSymbol)
	}
	utils.WaitDebugger("Symbol done")
	return nil
}

// A missing version skips only the affected metadata pass. Publish its
// analyzer tag only once all writes have succeeded.
func (p *pipeline) metadata(tag entity.Analyzer, run func() error) error {
	if err := run(); err != nil {
		if !errors.Is(err, gore.ErrNoGoVersionFound) {
			return err
		}
		slog.Warn("Metadata analysis skipped: Go version not available in binary", "analyzer", tag, "err", err)
		return nil
	}
	p.analyzers = append(p.analyzers, tag)
	return nil
}

func (p *pipeline) instructions() error {
	k := p.info
	if p.wasm != nil {
		k.AnalyzeWasmStrings()
	} else {
		if k.GoStringSymbol == nil {
			slog.Info("no go:string.* symbol found, false-positive rates may rise")
		}
		if err := k.Disasm(); err != nil {
			if errors.Is(err, disasm.ErrArchNotSupported) {
				return nil
			}
			return err
		}
		k.CollectInitSlices()
		k.CollectStringTables()
	}
	p.analyzers = append(p.analyzers, entity.AnalyzerDisasm)
	return nil
}

// No pass may add packages or use the function caches after this point.
func (p *pipeline) finishAttribution() {
	k := p.info
	k.AnalyzeInterfaceReferences()
	k.AnalyzeRuntimeRecords()
	k.AnalyzeEmbed()
	k.Deps.FinishLoad(p.options.Imports)
	utils.WaitDebugger("All analyzers and deps done")
	k.ReleaseAnalysisCaches()
}
