package internal

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"path/filepath"
	"runtime/debug"
	"slices"

	"github.com/ZxillyFork/gore"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/knowninfo"
	"github.com/Zxilly/go-size-analyzer/internal/result"
	"github.com/Zxilly/go-size-analyzer/internal/utils"
	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
)

type Options struct {
	CoverageDetails bool
	SkipSymbol      bool
	SkipDisasm      bool
	SkipDwarf       bool

	Imports bool
}

func Analyze(name string, reader io.ReaderAt, size uint64, options Options) (*result.Result, error) {
	slog.Info("Parsing binary...")

	file, err := gore.OpenReader(reader)
	if err != nil {
		return nil, err
	}

	slog.Info("Parsed binary")
	utils.WaitDebugger("Parsed binary")

	slog.Info("Finding build info...")

	rawWrapper := wrapper.NewWrapper(file.GetParsedFile())
	// A display name supplied with an in-memory upload is not a local path.
	if m, ok := rawWrapper.(*wrapper.MachoWrapper); ok && !options.SkipDwarf {
		if binary, ok := reader.(utils.BinaryFile); ok {
			m.BinaryPath = binary.Path()
		}
	}
	wasmWrapper, isWasm := rawWrapper.(*wrapper.WasmWrapper)
	if isWasm {
		if err = wasmWrapper.LoadRaw(reader, size); err != nil {
			return nil, err
		}
	}

	k := &knowninfo.KnownInfo{
		Size:               size,
		BuildInfo:          file.BuildInfo,
		SkipSymbolMetadata: options.SkipSymbol,

		Gore:    file,
		Wrapper: rawWrapper,
	}

	if isWasm && k.BuildInfo == nil {
		k.BuildInfo = &gore.BuildInfo{ModInfo: wasmWrapper.GetModInfo()}
	}

	slog.Info("Found build info")
	utils.WaitDebugger("Found build info")

	if err = k.LoadSectionMap(); err != nil {
		return nil, err
	}

	k.KnownAddr = entity.NewKnownAddr(k.Sects)

	if err = k.LoadGoreInfo(file, isWasm); err != nil {
		return nil, err
	}

	var sections []*entity.Section
	var analyzers []entity.Analyzer
	if isWasm {
		sections, analyzers, err = analyzeWasm(k, options)
	} else {
		sections, analyzers, err = analyzeNative(k, options)
	}
	if err != nil {
		return nil, err
	}

	slices.SortFunc(sections, func(a, b *entity.Section) int {
		return cmp.Compare(a.Name, b.Name)
	})

	slices.Sort(analyzers)

	utils.WaitDebugger("Analyze done")

	coverage, err := k.BuildFileCoverage(reader, sections, options.CoverageDetails)
	if err != nil {
		return nil, err
	}
	if options.SkipDisasm {
		coverage.Notes = append(coverage.Notes, "Instruction analysis disabled by option")
	} else if !slices.Contains(analyzers, entity.AnalyzerDisasm) {
		coverage.Notes = append(coverage.Notes, "Instruction analysis unavailable for "+k.Wrapper.GoArch())
	}
	if !isWasm && !options.SkipDwarf && !slices.Contains(analyzers, entity.AnalyzerDwarf) {
		hasDebug := slices.ContainsFunc(sections, func(s *entity.Section) bool { return s.Debug })
		if hasDebug && k.DwarfFailure != nil {
			coverage.Notes = append(coverage.Notes, "DWARF parsing failed: "+k.DwarfFailure.Error())
		} else {
			coverage.Notes = append(coverage.Notes, "DWARF information unavailable")
		}
	}
	if !isWasm && !options.SkipSymbol && !slices.Contains(analyzers, entity.AnalyzerSymbol) {
		coverage.Notes = append(coverage.Notes, "Native symbol table unavailable")
	}
	var buildInfo *debug.BuildInfo
	if k.BuildInfo != nil {
		buildInfo = k.BuildInfo.ModInfo
	}
	referencesAvailable := !isWasm && slices.Contains(analyzers, entity.AnalyzerDisasm)
	_ = k.Deps.Trie.Walk(func(_ string, pkg *entity.Package) error {
		for fn := range pkg.Functions {
			fn.SetReferenceSummary(sections, options.CoverageDetails, referencesAvailable)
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
		Analyzers: analyzers,
	}, nil
}

// runOptionalAnalyzer runs fn and appends tag to analyzers on success.
// If fn returns ErrNoGoVersionFound the error is logged and skipped.
func runOptionalAnalyzer(
	fn func() error,
	tag entity.Analyzer,
	analyzers *[]entity.Analyzer,
	warnMsg string,
) error {
	if err := fn(); err != nil {
		if errors.Is(err, gore.ErrNoGoVersionFound) {
			slog.Warn(warnMsg, "err", err)
			return nil
		}
		return err
	}
	*analyzers = append(*analyzers, tag)
	return nil
}

func analyzeWasm(k *knowninfo.KnownInfo, options Options) ([]*entity.Section, []entity.Analyzer, error) {
	wasmWrapper, ok := k.Wrapper.(*wrapper.WasmWrapper)
	if !ok {
		return nil, nil, fmt.Errorf("expected WebAssembly wrapper, got %T", k.Wrapper)
	}

	// Gore file is fully consumed after LoadGoreInfo for wasm (no DWARF step).
	debug.FreeOSMemory()
	utils.WaitDebugger("After force gc")

	analyzers := []entity.Analyzer{entity.AnalyzerPclntab}

	if err := runOptionalAnalyzer(k.AnalyzeTypes, entity.AnalyzerTyp, &analyzers, "Type analysis skipped: Go version not available in binary"); err != nil {
		return nil, nil, err
	}
	if err := runOptionalAnalyzer(k.AnalyzePclntabMeta, entity.AnalyzerPclntabMeta, &analyzers, "Pclntab meta analysis skipped: Go version not available in binary"); err != nil {
		return nil, nil, err
	}

	// All analyzers done; materialize the package tree.
	if !options.SkipDisasm {
		k.AnalyzeWasmStrings()
		analyzers = append(analyzers, entity.AnalyzerDisasm)
	}
	k.AnalyzeInterfaceReferences()
	k.AnalyzeRuntimeRecords()
	k.AnalyzeEmbed()
	k.Deps.FinishLoad(options.Imports)
	utils.WaitDebugger("All analyzers and deps done")
	k.Deps.ClearCaches()

	if err := k.CalculatePackageSize(); err != nil {
		return nil, nil, err
	}

	codeSectUsed := wasmCodeSectUsed(k)
	if err := k.CollectCoverage(); err != nil {
		return nil, nil, err
	}
	dataSpace := make(entity.AddrSpace, len(k.Coverage))
	for _, part := range k.Coverage {
		dataSpace.Insert(&entity.Addr{AddrPos: part.Pos})
	}
	dataSectUsed := wasmWrapper.ComputeDataSectUsed(dataSpace)
	sections := wasmWrapper.GetSections(codeSectUsed, dataSectUsed)

	return sections, analyzers, nil
}

func analyzeNative(k *knowninfo.KnownInfo, options Options) ([]*entity.Section, []entity.Analyzer, error) {
	analyzers := []entity.Analyzer{entity.AnalyzerPclntab}

	// fixme: add wasm dwarf support
	if !options.SkipDwarf {
		slog.Info("Parsing DWARF...")
		loaded, err := k.TryLoadDwarf()
		if err != nil {
			return nil, nil, err
		}
		if loaded {
			analyzers = append(analyzers, entity.AnalyzerDwarf)
			slog.Info("Parsed DWARF")
		} else {
			slog.Warn("DWARF parsing failed, fallback to symbol and disasm")
		}
	}

	// Gore file is fully consumed after DWARF parsing.
	debug.FreeOSMemory()
	utils.WaitDebugger("After force gc")

	// fixme: add data symbol support to go gc
	record := !options.SkipSymbol
	if err := k.AnalyzeSymbol(record); err != nil {
		if !errors.Is(err, wrapper.ErrNoSymbolTable) {
			return nil, nil, err
		}
		slog.Warn("No symbol table found, this can lead to inaccurate results")
	} else if record {
		analyzers = append(analyzers, entity.AnalyzerSymbol)
	}
	utils.WaitDebugger("Symbol done")

	if err := runOptionalAnalyzer(k.AnalyzeTypes, entity.AnalyzerTyp, &analyzers, "Type analysis skipped: Go version not available in binary"); err != nil {
		return nil, nil, err
	}
	if err := runOptionalAnalyzer(k.AnalyzePclntabMeta, entity.AnalyzerPclntabMeta, &analyzers, "Pclntab meta analysis skipped: Go version not available in binary"); err != nil {
		return nil, nil, err
	}

	if !options.SkipSymbol || !options.SkipDwarf {
		k.AnalyzeStaticHeaders()
	}
	if !options.SkipDisasm {
		if k.GoStringSymbol == nil {
			slog.Info("no go:string.* symbol found, false-positive rates may rise")
		}

		if err := k.Disasm(); err != nil {
			if !errors.Is(err, disasm.ErrArchNotSupported) {
				return nil, nil, err
			}
		} else {
			k.CollectInitSlices()
			k.CollectStringTables()
			analyzers = append(analyzers, entity.AnalyzerDisasm)
		}
	}

	// DWARF, symbol, type, pclntab-meta, and disasm analyzers can all create
	// new packages, so materialize the package tree only after they have all completed.
	k.AnalyzeInterfaceReferences()
	k.AnalyzeRuntimeRecords()
	k.AnalyzeEmbed()
	k.Deps.FinishLoad(options.Imports)
	utils.WaitDebugger("All analyzers and deps done")
	k.Deps.ClearCaches()

	if err := k.ValidateNativeCoverage(); err != nil {
		return nil, nil, err
	}

	sections := utils.Collect(maps.Values(k.Sects.Sections))
	return sections, analyzers, nil
}

// wasmCodeSectUsed sums the code size of all functions across all packages,
// used to compute KnownSize for the Wasm code section.
func wasmCodeSectUsed(k *knowninfo.KnownInfo) uint64 {
	w, ok := k.Wrapper.(*wrapper.WasmWrapper)
	if !ok {
		return 0
	}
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
