package internal

import (
	"cmp"
	"io"
	"maps"
	"path/filepath"
	"runtime/debug"
	"slices"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/result"
	"github.com/Zxilly/go-size-analyzer/internal/utils"
)

// Accounting reads the finalized package tree. It must not use discovery
// caches or run checks that introduce new owners.
func (p *pipeline) buildResult(name string, reader io.ReaderAt) (*result.Result, error) {
	k := p.info
	sections, err := p.sections()
	if err != nil {
		return nil, err
	}
	slices.SortFunc(sections, func(a, b *entity.Section) int {
		return cmp.Compare(a.Name, b.Name)
	})

	slices.Sort(p.analyzers)

	utils.WaitDebugger("Analyze done")

	coverage, err := k.BuildFileCoverage(reader, sections, p.options.CoverageDetails)
	if err != nil {
		return nil, err
	}
	p.addCoverageNotes(coverage, sections)

	var buildInfo *debug.BuildInfo
	if k.BuildInfo != nil {
		buildInfo = k.BuildInfo.ModInfo
	}
	p.setReferenceSummaries(sections)
	return &result.Result{
		BuildInfo: buildInfo,
		Coverage:  coverage,
		Name:      filepath.Base(name),
		Size:      k.Size,
		Packages:  k.Deps.TopPkgs,
		Sections:  sections,
		Analyzers: p.analyzers,
	}, nil
}

func (p *pipeline) setReferenceSummaries(sections []*entity.Section) {
	available := p.wasm == nil && slices.Contains(p.analyzers, entity.AnalyzerDisasm)
	// Older analyzers report availability only for the binary. Once any scan
	// is recorded, functions without a status were skipped.
	perFunction := false
	if available {
		for fn := range p.info.Deps.Functions {
			if fn.HasReferenceScanStatus() {
				perFunction = true
				break
			}
		}
	}
	for fn := range p.info.Deps.Functions {
		fn.SetReferenceSummary(sections, p.options.CoverageDetails, available && (!perFunction || fn.ReferencesScanned()))
	}
}

func (p *pipeline) addCoverageNotes(coverage *entity.FileCoverage, sections []*entity.Section) {
	k := p.info
	if p.options.SkipDisasm {
		coverage.Notes = append(coverage.Notes, "Instruction analysis disabled by option")
	} else if !slices.Contains(p.analyzers, entity.AnalyzerDisasm) {
		coverage.Notes = append(coverage.Notes, "Instruction analysis unavailable for "+k.Wrapper.GoArch())
	}
	if p.wasm != nil {
		return
	}
	if !p.options.SkipDwarf && !slices.Contains(p.analyzers, entity.AnalyzerDwarf) {
		hasDebug := slices.ContainsFunc(sections, func(s *entity.Section) bool { return s.Debug })
		if hasDebug && k.DwarfFailure != nil {
			coverage.Notes = append(coverage.Notes, "DWARF parsing failed: "+k.DwarfFailure.Error())
		} else {
			coverage.Notes = append(coverage.Notes, "DWARF information unavailable")
		}
	}
	if !p.options.SkipSymbol && !slices.Contains(p.analyzers, entity.AnalyzerSymbol) {
		coverage.Notes = append(coverage.Notes, "Native symbol table unavailable")
	}
}

// Native and Wasm package sizes and section KnownSize are computed from the
// physical file ledger in BuildFileCoverage; Wasm still needs each function's
// mapped pclntab byte count for Function.PclnBytes.
func (p *pipeline) sections() ([]*entity.Section, error) {
	k := p.info
	if err := k.ValidateNativeCoverage(); err != nil {
		return nil, err
	}
	if p.wasm == nil {
		return utils.Collect(maps.Values(k.Sects.Sections)), nil
	}

	for fn := range k.Deps.Functions {
		size := p.wasm.FileDataIntervals(fn.PclnRanges)
		fn.PclnFileSize = &size
	}
	return p.wasm.GetSections(0, 0), nil
}
