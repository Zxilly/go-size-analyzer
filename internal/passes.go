package internal

import (
	"errors"
	"log/slog"

	"github.com/ZxillyFork/gore"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/knowninfo"
	"github.com/Zxilly/go-size-analyzer/internal/utils"
)

// Metadata passes run after platform-specific symbols and before instruction
// analysis. A missing version skips only the affected pass. Publish its tag
// only once all its writes are complete.
func runMetadataPasses(k *knowninfo.KnownInfo, analyzers *[]entity.Analyzer) error {
	for _, pass := range [...]struct {
		tag     entity.Analyzer
		run     func() error
		warning string
	}{
		{entity.AnalyzerTyp, k.AnalyzeTypes, "Type analysis skipped: Go version not available in binary"},
		{entity.AnalyzerPclntabMeta, k.AnalyzePclntabMeta, "Pclntab meta analysis skipped: Go version not available in binary"},
	} {
		if err := pass.run(); err != nil {
			if !errors.Is(err, gore.ErrNoGoVersionFound) {
				return err
			}
			slog.Warn(pass.warning, "err", err)
			continue
		}
		*analyzers = append(*analyzers, pass.tag)
	}
	return nil
}

// Both native and WebAssembly passes can introduce new owners. Finalize the
// package tree only after all references and runtime records have been applied.
// No pass may add packages or use the function caches after this point.
func finishAttribution(k *knowninfo.KnownInfo, imports bool) {
	k.AnalyzeInterfaceReferences()
	k.AnalyzeRuntimeRecords()
	k.AnalyzeEmbed()
	k.Deps.FinishLoad(imports)
	utils.WaitDebugger("All analyzers and deps done")
	k.ReleaseAnalysisCaches()
}
