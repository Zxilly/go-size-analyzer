//go:build !wasm

package knowninfo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"time"

	"github.com/samber/lo"
	"golang.org/x/sync/errgroup"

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
	if runtimePkg, ok := k.Deps.GetPackage("runtime"); ok {
		var calls []uint64
		helpers := make(map[uint64]string)
		for fn := range runtimePkg.Functions {
			if strings.HasPrefix(fn.Name, "mapassign") || strings.HasPrefix(fn.Name, "panicBounds") || strings.HasPrefix(fn.Name, "panicIndex") {
				helpers[fn.Addr] = fn.Name
			}
			suffix := strings.TrimPrefix(fn.Name, "gcWriteBarrier")
			if len(suffix) == 1 && suffix[0] >= '1' && suffix[0] <= '8' {
				calls = append(calls, fn.Addr)
			}
		}
		e.SetWriteBarrierCalls(calls)
		e.SetRuntimeCalls(helpers, k.ResolveDataPointer)
	}

	type result struct {
		ref disasm.PossibleStr
		fn  *entity.Function
	}

	resultChan := make(chan result, 32)

	resultProcess, resultDone := context.WithCancel(context.Background())

	added := 0
	throw := 0

	go func() {
		defer resultDone()
		for r := range resultChan {
			if !e.ValidateReference(r.ref) {
				throw++
				continue
			}
			added++

			source := entity.AddrSourceDisasm
			if r.ref.Jump {
				source = entity.AddrSourceJumpTable
			} else if r.ref.Array {
				source = entity.AddrSourceStaticArray
				if r.ref.StringElements {
					e.VisitArrayStrings(r.ref, func(addr, size uint64) { k.KnownAddr.InsertDisasm(addr, size, r.fn, source) })
				}
			} else if r.ref.Read {
				source = entity.AddrSourceStaticRead
				k.RecordInterfaceLoad(r.ref.Addr, r.ref.Size, r.fn)
			}
			k.KnownAddr.InsertDisasm(r.ref.Addr, r.ref.Size, r.fn, source)
		}
	}()

	var (
		maxWorkers = runtime.NumCPU()
		eg         = errgroup.Group{}
	)
	eg.SetLimit(maxWorkers)

	for fn := range k.Deps.Functions {
		eg.Go(func() error {
			for region := range fn.CodeRegions {
				candidates := e.Extract(region.Addr, region.Addr+region.Size)
				lo.ForEach(candidates, func(p disasm.PossibleStr, _ int) {
					resultChan <- result{
						ref: p,
						fn:  fn,
					}
				})
			}

			return nil
		})
	}

	if err = eg.Wait(); err != nil {
		slog.Error(fmt.Sprintf("Disassemble functions failed: %v", err))
		return err
	}

	close(resultChan)
	<-resultProcess.Done()

	slog.Info(fmt.Sprintf("Disassemble functions done, took %s, added %d, throw %d", time.Since(startTime), added, throw))

	return nil
}
