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
			continue
		}
		for _, p := range e.Resolve(e.ExtractWasm(body)) {
			// A statically initialized pointer word can straddle sparse
			// segments. Its value is available in linear memory even when
			// the whole word is not represented in the file.
			if p.Read || p.Copy {
				k.RecordInterfaceLoad(p.Addr, p.Size, fn)
			}
			// Only exact loads can use partial backing. Keep the stricter
			// starting-byte check for inferred strings and bulk copies.
			if e.ValidateReference(p) || (p.Read && w.FileDataOverlaps(p.Addr, p.Size)) {
				source := entity.AddrSourceDisasm
				if p.Copy {
					source = entity.AddrSourceStaticCopy
				} else if p.Read {
					source = entity.AddrSourceStaticRead
				}
				k.KnownAddr.InsertDisasm(p.Addr, p.Size, fn, source)
				count++
			}
		}
	}
	slog.Info("Wasm static data references analyzed", "candidates", count)
}
