package internal

import (
	"cmp"
	"io"
	"maps"
	"path/filepath"
	"runtime/debug"
	"slices"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/knowninfo"
	"github.com/Zxilly/go-size-analyzer/internal/result"
	"github.com/Zxilly/go-size-analyzer/internal/utils"
	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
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
	referencesAvailable := p.wasm == nil && slices.Contains(p.analyzers, entity.AnalyzerDisasm)
	_ = k.Deps.Trie.Walk(func(_ string, pkg *entity.Package) error {
		for fn := range pkg.Functions {
			fn.SetReferenceSummary(sections, p.options.CoverageDetails, referencesAvailable)
		}
		return nil
	})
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

// Native file coverage uses section mappings directly. Wasm needs a union
// of the actual file ranges of functions and mapped data segments.
func (p *pipeline) sections() ([]*entity.Section, error) {
	k := p.info
	if p.wasm == nil {
		if err := k.ValidateNativeCoverage(); err != nil {
			return nil, err
		}
		return utils.Collect(maps.Values(k.Sects.Sections)), nil
	}

	if err := k.CalculatePackageSize(); err != nil {
		return nil, err
	}

	codeSectUsed := wasmCodeSectUsed(k, p.wasm)
	if err := k.CollectCoverage(); err != nil {
		return nil, err
	}
	dataSpace := make(entity.AddrSpace, len(k.Coverage))
	for _, part := range k.Coverage {
		dataSpace.Insert(&entity.Addr{AddrPos: part.Pos})
	}
	dataSectUsed := p.wasm.ComputeDataSectUsed(dataSpace)
	return p.wasm.GetSections(codeSectUsed, dataSectUsed), nil
}

func wasmCodeSectUsed(k *knowninfo.KnownInfo, w *wrapper.WasmWrapper) uint64 {
	var ranges []entity.FileRange
	_ = k.Deps.Trie.Walk(func(_ string, pkg *entity.Package) error {
		for f := range pkg.Functions {
			if r, ok := w.FunctionFileRange(f.Addr, k.VersionFlag.Meq125); ok {
				ranges = append(ranges, r)
			}
		}
		return nil
	})
	return entity.UnionFileSize(ranges)
}
