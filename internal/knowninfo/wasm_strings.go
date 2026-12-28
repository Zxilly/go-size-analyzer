package knowninfo

import (
	"log/slog"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
)

func (k *KnownInfo) AnalyzeWasmStrings() {
	w, ok := k.Wrapper.(*wrapper.WasmWrapper)
	if !ok {
		return
	}
	e := disasm.NewDataExtractor(w, k.Size, w.FileDataContains, nil)
	k.KnownAddr.BuildSymbolCoverage()
	count := 0
	for fn := range k.Deps.Functions {
		body, ok := w.FunctionInstructions(fn.Addr, k.VersionFlag.Meq125)
		if !ok {
			fn.MarkReferencesScanned(false)
			continue
		}
		fn.MarkReferencesScanned(true)
		for _, p := range e.Resolve(e.ExtractWasm(body)) {
			if k.recordWasmReference(w, e, fn, p) {
				count++
			}
		}
	}
	slog.Info("Wasm static data references analyzed", "candidates", count)
}

func (k *KnownInfo) recordWasmReference(w *wrapper.WasmWrapper, e *disasm.Extractor, fn *entity.Function, p disasm.PossibleStr) bool {
	// Only exact loads can straddle sparse segments. Inferred strings
	// and bulk copies need the stricter starting-byte check.
	if !e.ValidateReference(p) && (!p.Read || !w.FileDataOverlaps(p.Addr, p.Size)) {
		return false
	}
	if p.Read || p.Copy {
		k.RecordInterfaceLoad(p.Addr, p.Size, fn)
	}
	source := entity.AddrSourceDisasm
	if p.Copy {
		source = entity.AddrSourceStaticCopy
	} else if p.Read {
		source = entity.AddrSourceStaticRead
	}
	k.KnownAddr.InsertDisasm(p.Addr, p.Size, fn, source)
	return true
}
