package knowninfo

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

func (k *KnownInfo) Disasm() error {
	k.KnownAddr.BuildSymbolCoverage()

	startTime := time.Now()
	slog.Info("Disassemble functions...")

	e, err := disasm.NewExtractor(k.Wrapper, k.Size, k.Sects.IsData, k.GoStringSymbol)
	if err != nil {
		if errors.Is(err, disasm.ErrArchNotSupported) {
			slog.Warn("Disassembler not supported on this architecture")
			return err
		}
		return err
	}
	descriptors := k.helperData()
	k.configureNativeCalls(e, descriptors != nil)

	var stringData func(uint64, uint64) bool
	if fields, ok := k.RuntimeData(); ok && k.runtime.md != nil {
		stringData = k.stringTableTarget(fields, true)
		e.SetStringDataCheck(stringData)
	}
	inline := k.inlineReferences()
	added, throw := 0, 0
	consume := func(fn *entity.Function, refs []disasm.PossibleStr) {
		for _, ref := range refs {
			if ref.DictCallee != 0 {
				k.RecordDictionaryArg(fn, ref.DictCallee, ref.Addr)
				continue
			}
			if ref.Helper != disasm.NoHelper {
				ref.Size = descriptors.resolveRef(ref)
				ref.Copy = ref.Helper == disasm.WBMove || ref.Helper == disasm.TypedMemMove
				ref.Read = !ref.Copy
			}
			if !e.ValidateReference(ref) ||
				ref.Check == disasm.CheckStringData && (stringData == nil || !stringData(ref.Addr, ref.Size)) ||
				ref.Check == disasm.CheckSliceTable && !k.validDomain(ref) {
				throw++
				continue
			}
			added++

			source := entity.AddrSourceDisasm
			if ref.Jump {
				source = entity.AddrSourceJumpTable
			} else if ref.Array {
				source = entity.AddrSourceStaticArray
				if ref.StringElements {
					e.VisitArrayStrings(ref, func(addr, size uint64) { k.KnownAddr.InsertDisasm(addr, size, fn, source) })
				}
			} else if ref.Copy {
				source = entity.AddrSourceStaticCopy
			} else if ref.Read {
				source = entity.AddrSourceStaticRead
				k.RecordInterfaceLoad(ref.Addr, ref.Size, fn)
			}
			k.KnownAddr.InsertDisasm(ref.Addr, ref.Size, fn, source)
			if ref.Array || ref.Copy {
				inline.record(fn, ref.PC, ref.Addr, ref.Size)
			}
		}
	}
	k.extractFunctions(e, consume)
	k.collectMapTables(e, consume)
	k.collectStdlibArray(consume)
	k.CollectDictionaries()

	slog.Info(fmt.Sprintf("Disassemble functions done, took %s, added %d, throw %d", time.Since(startTime), added, throw))

	return nil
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
	extract := func(fn *entity.Function, emit func(*entity.Function, []disasm.PossibleStr)) {
		for region := range fn.CodeRegions {
			if refs := e.ExtractRegion(region.Addr, region.Addr+region.Size, len(fn.Ranges) == 0); len(refs) > 0 {
				emit(fn, refs)
			}
		}
	}
	workers := k.workers(16)
	if workers == 1 {
		for fn := range k.Deps.Functions {
			extract(fn, consume)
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
		fn   *entity.Function
		refs []disasm.PossibleStr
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
			send := func(fn *entity.Function, refs []disasm.PossibleStr) {
				b.results[b.n] = result{fn, refs}
				b.n++
				count += len(refs)
				if b.n == len(b.results) || count >= 128 {
					results <- b
					b = batch{}
					count = 0
				}
			}
			for g := range jobs {
				for _, fn := range g.fns[:g.n] {
					extract(fn, send)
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
			consume(r.fn, r.refs)
		}
	}
}
