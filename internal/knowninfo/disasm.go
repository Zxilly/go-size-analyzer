package knowninfo

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

// compareFunctionAddress keeps budgeted scans and same-address aliases stable.
func compareFunctionAddress(a, b *entity.Function) int {
	if a.Addr != b.Addr {
		return cmp.Compare(a.Addr, b.Addr)
	}
	if a.FullName != b.FullName {
		return cmp.Compare(a.FullName, b.FullName)
	}
	if a.Name != b.Name {
		return cmp.Compare(a.Name, b.Name)
	}
	return cmp.Compare(packageNameOf(a.Package()), packageNameOf(b.Package()))
}

func packageNameOf(p *entity.Package) string {
	if p == nil {
		return ""
	}
	return p.Name
}

// Disasm extracts native instruction candidates in parallel. The caller
// consumes every batch and all follow-up references on this goroutine.
func (k *KnownInfo) Disasm() error {
	k.KnownAddr.BuildSymbolCoverage()

	startTime := time.Now()
	slog.Info("Disassemble functions...")

	e, err := disasm.NewExtractor(k.Wrapper, k.Size, k.Sects.IsData, k.GoStringSymbol)
	if err != nil {
		if errors.Is(err, disasm.ErrArchNotSupported) {
			slog.Warn("Disassembler not supported on this architecture")
		}
		return err
	}

	consumer := k.prepareNativeReferences(e)
	consume := consumer.consume
	k.extractFunctions(e, consume)
	k.collectMapTables(e, consume)
	k.collectStdlibArray(consume)
	k.CollectDictionaries()

	slog.Info(fmt.Sprintf("Disassemble functions done, took %s, added %d, throw %d", time.Since(startTime), consumer.added, consumer.rejected))
	return nil
}

// Workers read the configured extractor and emit candidates. The inline
// cache, counters and writes to function and package evidence belong to
// one consumer.
type nativeReferenceConsumer struct {
	k               *KnownInfo
	extractor       *disasm.Extractor
	descriptors     *helperData
	stringData      func(uint64, uint64) bool
	inline          *inlineReader
	added, rejected int
}

func (k *KnownInfo) prepareNativeReferences(e *disasm.Extractor) nativeReferenceConsumer {
	descriptors := k.helperData()
	k.configureNativeCalls(e, descriptors != nil)
	var stringData func(uint64, uint64) bool
	if fields, ok := k.RuntimeData(); ok && k.runtime.md != nil {
		stringData = k.stringTableTarget(fields, true)
		e.SetStringDataCheck(stringData)
	}
	return nativeReferenceConsumer{
		k: k, extractor: e, descriptors: descriptors,
		stringData: stringData, inline: k.inlineReferences(),
	}
}

func (c *nativeReferenceConsumer) consume(fn *entity.Function, refs []disasm.PossibleStr) {
	for _, ref := range refs {
		// Dictionary sizes are established later from the callee's loads.
		if ref.DictCallee != 0 {
			c.k.RecordDictionaryArg(fn, ref.DictCallee, ref.Addr)
			continue
		}
		if !c.validate(&ref) {
			c.rejected++
			continue
		}
		c.added++
		c.record(fn, &ref)
	}
}

// Resolve helper operands on the local candidate before checking bounds.
func (c *nativeReferenceConsumer) validate(ref *disasm.PossibleStr) bool {
	if ref.Helper != disasm.NoHelper {
		ref.Size = c.descriptors.resolveRef(*ref)
		ref.Copy = ref.Helper == disasm.WBMove || ref.Helper == disasm.TypedMemMove
		ref.Read = !ref.Copy
	}
	if !c.extractor.ValidateReference(*ref) {
		return false
	}
	switch ref.Check {
	case disasm.CheckStringData:
		return c.stringData != nil && c.stringData(ref.Addr, ref.Size)
	case disasm.CheckSliceTable:
		return c.k.validDomain(*ref)
	default:
		return true
	}
}

func (c *nativeReferenceConsumer) record(fn *entity.Function, ref *disasm.PossibleStr) {
	k := c.k
	var source entity.AddrSourceType
	switch {
	case ref.Jump:
		source = entity.AddrSourceJumpTable
	case ref.Array:
		source = entity.AddrSourceStaticArray
		if ref.StringElements {
			c.extractor.VisitArrayStrings(*ref, func(addr, size uint64) { k.KnownAddr.InsertDisasm(addr, size, fn, source) })
		}
	case ref.Copy:
		source = entity.AddrSourceStaticCopy
		k.RecordInterfaceLoad(ref.Addr, ref.Size, fn)
	case ref.Read:
		source = entity.AddrSourceStaticRead
		k.RecordInterfaceLoad(ref.Addr, ref.Size, fn)
	default:
		source = entity.AddrSourceDisasm
	}
	k.KnownAddr.InsertDisasm(ref.Addr, ref.Size, fn, source)
	if ref.Array || ref.Copy {
		c.inline.record(fn, ref.PC, ref.Addr, ref.Size)
	}
}

// Resolve the runtime and shaped function entry points once per binary.
// The extractor only reads these maps while decoding functions in parallel.
func (k *KnownInfo) configureNativeCalls(e *disasm.Extractor, hasDescriptors bool) {
	if k.runtime.md != nil && len(k.DataMask()) != 0 && !k.domainUnchecked() {
		data, noptr := k.runtime.md.Data(), k.runtime.md.NoPtrData()
		mask := k.DataMask()
		e.SetPointerTable(k.pointerTable)
		e.SetSliceChecks(func(header uint64) bool {
			if header < data.Address || header%8 != 0 || data.Length < 24 || header-data.Address > data.Length-24 {
				return false
			}
			i := (header - data.Address) / 8
			return i+3 <= uint64(len(mask)) && mask[i] != 0 && mask[i+1] == 0 && mask[i+2] == 0
		}, func(addr, size uint64) bool {
			return k.sliceBackingFits(noptr, addr, size)
		})
	}
	if runtimePkg, ok := k.Deps.GetPackage("runtime"); ok {
		var calls []uint64
		var equal, move uint64
		helpers := make(map[uint64]string)
		for fn := range runtimePkg.Functions {
			if strings.HasPrefix(fn.Name, "mapassign") || strings.HasPrefix(fn.Name, "panicBounds") || strings.HasPrefix(fn.Name, "panicIndex") || strings.HasPrefix(fn.Name, "panicSlice") {
				helpers[fn.Addr] = fn.Name
			}
			switch fn.Name {
			case "memequal":
				if k.VersionFlag.Meq118 {
					equal = fn.Addr
				}
			case "memmove":
				if k.VersionFlag.Meq118 {
					move = fn.Addr
				}
			case "typeAssert", "interfaceSwitch", "wbMove", "typedmemmove", "gopanic", "throw", "block":
				if hasDescriptors {
					helpers[fn.Addr] = fn.Name
				}
			default:
				suffix := strings.TrimPrefix(fn.Name, "gcWriteBarrier")
				if len(suffix) == 1 && suffix[0] >= '1' && suffix[0] <= '8' {
					calls = append(calls, fn.Addr)
					helpers[fn.Addr] = fn.Name
				}
			}
		}
		e.SetNativeCalls(calls, equal, move, k.DictionaryCallees())
		e.SetRuntimeCalls(helpers, k.ResolveDataPointer)
	}
}

// Batch references by code region and serialize updates to the evidence maps.
// A single-threaded host (including the browser) needs no worker queues.
func (k *KnownInfo) extractFunctions(e *disasm.Extractor, consume func(*entity.Function, []disasm.PossibleStr)) {
	extract := func(fn *entity.Function, emit func(*entity.Function, []disasm.PossibleStr)) bool {
		hasRegions := false
		complete := true
		for region := range fn.CodeRegions {
			hasRegions = true
			if region.Size == 0 || region.Size > ^uint64(0)-region.Addr || !e.CanExtractRegion(region.Addr, region.Addr+region.Size) {
				complete = false
				continue
			}
			if refs := e.ExtractRegion(region.Addr, region.Addr+region.Size, len(fn.Ranges) == 0); len(refs) > 0 {
				emit(fn, refs)
			}
		}
		return hasRegions && complete
	}
	workers := k.workers(16)
	if workers == 1 {
		for fn := range k.Deps.Functions {
			fn.MarkReferencesScanned(extract(fn, consume))
		}
		return
	}

	// Amortize queue operations over small functions. A large function
	// should not delay the rest of a batch or pin a long list of references.
	type group struct {
		fns [32]*entity.Function
		n   int
	}
	type result struct {
		fn        *entity.Function
		refs      []disasm.PossibleStr
		hasStatus bool
		scanned   bool
	}
	type batch struct {
		results [16]result
		n       int
	}
	jobs := make(chan group, workers)
	results := make(chan batch, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			var b batch
			count := 0
			push := func(r result) {
				b.results[b.n] = r
				b.n++
				count += len(r.refs)
				if b.n == len(b.results) || count >= 128 {
					results <- b
					b = batch{}
					count = 0
				}
			}
			send := func(fn *entity.Function, refs []disasm.PossibleStr) {
				push(result{fn: fn, refs: refs})
			}
			for g := range jobs {
				for _, fn := range g.fns[:g.n] {
					complete := extract(fn, send)
					push(result{fn: fn, hasStatus: true, scanned: complete})
				}
			}
			if b.n != 0 {
				results <- b
			}
		})
	}
	go func() {
		var g group
		var bytes uint64
		for fn := range k.Deps.Functions {
			g.fns[g.n] = fn
			g.n++
			bytes += fn.CodeSize
			if g.n == len(g.fns) || bytes >= 32<<10 {
				jobs <- g
				g = group{}
				bytes = 0
			}
		}
		if g.n != 0 {
			jobs <- g
		}
		close(jobs)
		wg.Wait()
		close(results)
	}()
	for b := range results {
		for _, r := range b.results[:b.n] {
			if len(r.refs) > 0 {
				consume(r.fn, r.refs)
			}
			if r.hasStatus {
				r.fn.MarkReferencesScanned(r.scanned)
			}
		}
	}
}
