package knowninfo

import (
	"github.com/Zxilly/go-size-analyzer/internal/disasm"
	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

const (
	// Only functions with an unproven slice header, and the functions they
	// pass it to, are decoded again.
	fieldSliceMaxCode    = 8 << 20
	fieldSliceMaxHeaders = 1 << 16
)

// fieldSliceHeader is a static slice header that a function reads without
// evidence of the element size.
type fieldSliceHeader struct {
	fn    *entity.Function
	slot  uint64
	table stringTableRange
}

// fieldSliceTracer follows slice headers that a function copies into a struct
// and passes to another function. The element size comes from the code of that
// other function.
type fieldSliceTracer struct {
	arch      string
	code      func(*entity.Function) []byte
	functions func() map[uint64]*entity.Function
	budget    int

	entries      map[uint64]*entity.Function
	uses         map[uint64][]disasm.FieldSliceUse
	runtimeCalls disasm.FieldRuntime
}

func (k *KnownInfo) newFieldSliceTracer(arch string) *fieldSliceTracer {
	runtimeCalls := disasm.FieldRuntime{Entries: make(map[uint64]string)}
	if pkg, ok := k.Deps.GetPackage("runtime"); ok {
		for fn := range pkg.Functions {
			runtimeCalls.Entries[fn.Addr] = fn.Name
			if fn.Name != "duffzero" && fn.Name != "duffcopy" {
				continue
			}
			for region := range fn.CodeRegions {
				if region.Addr != fn.Addr || region.Size > disasm.FieldCodeLimit || !k.Sects.IsText(region.Addr, region.Size) {
					continue
				}
				if fn.Name == "duffzero" {
					runtimeCalls.DuffZero = region
				} else {
					runtimeCalls.DuffCopy = region
				}
				break
			}
		}
	}
	return &fieldSliceTracer{
		arch: arch, runtimeCalls: runtimeCalls, budget: fieldSliceMaxCode,
		code: func(fn *entity.Function) []byte {
			// Control flow between separate regions is not modeled.
			var region entity.AddrPos
			regions := 0
			for r := range fn.CodeRegions {
				region = r
				regions++
			}
			if regions != 1 || region.Addr != fn.Addr || region.Size > disasm.FieldCodeLimit || !k.Sects.IsText(region.Addr, region.Size) {
				return nil
			}
			code, err := k.Wrapper.ReadAddr(region.Addr, region.Size)
			if err != nil || uint64(len(code)) != region.Size {
				return nil
			}
			return code
		},
		functions: func() map[uint64]*entity.Function {
			entries := make(map[uint64]*entity.Function)
			for fn := range k.Deps.Functions {
				entries[fn.Addr] = fn
			}
			return entries
		},
	}
}

func (t *fieldSliceTracer) read(fn *entity.Function) []byte {
	if fn.CodeSize > disasm.FieldCodeLimit || fn.CodeSize > uint64(t.budget) {
		return nil
	}
	code := t.code(fn)
	if len(code) > t.budget {
		return nil
	}
	t.budget -= len(code)
	return code
}

// consumer returns the string slices that the function at addr reads through
// its parameters.
func (t *fieldSliceTracer) consumer(addr uint64) []disasm.FieldSliceUse {
	uses, seen := t.uses[addr]
	if seen {
		return uses
	}
	if t.entries == nil {
		t.entries = t.functions()
		t.uses = make(map[uint64][]disasm.FieldSliceUse)
	}
	if fn := t.entries[addr]; fn != nil {
		if code := t.read(fn); code != nil {
			uses = disasm.FieldSliceUses(code, addr, t.arch, t.runtimeCalls)
		}
	}
	t.uses[addr] = uses
	return uses
}

// trace reports the headers of one function that reach a typed consumer.
func (t *fieldSliceTracer) trace(fn *entity.Function, headers map[uint64]bool) map[uint64]bool {
	code := t.read(fn)
	if code == nil {
		return nil
	}
	proven := make(map[uint64]bool)
	calls := disasm.FieldSliceCalls(code, fn.Addr, t.arch, t.runtimeCalls, func(slot uint64) bool { return headers[slot] })
	for _, call := range calls {
		if proven[call.Slot] {
			continue
		}
		for _, use := range t.consumer(call.Target) {
			if fieldSliceMatches(call, use) {
				proven[call.Slot] = true
				break
			}
		}
	}
	return proven
}

// fieldSliceMatches checks that the header lies in the field that the callee
// reads. In an array it must belong to one of the elements passed.
func fieldSliceMatches(call disasm.FieldSliceCall, use disasm.FieldSliceUse) bool {
	if call.Arg != use.Arg || call.Offset < use.Field {
		return false
	}
	offset := call.Offset - use.Field
	if use.Stride == 0 {
		return offset == 0
	}
	return offset%use.Stride == 0 && offset/use.Stride < call.Count
}

// followFields traces only candidates that passed the cheaper table validation.
func (c *stringTableCollector) followFields(t *fieldSliceTracer) {
	for start := 0; start < len(c.pending); {
		fn := c.pending[start].fn
		end := start
		headers := make(map[uint64]bool)
		for ; end < len(c.pending) && c.pending[end].fn == fn; end++ {
			if h := c.pending[end]; c.checkTable(h.table).ok {
				headers[h.slot] = true
			}
		}
		if len(headers) == 0 {
			start = end
			continue
		}
		proven := t.trace(fn, headers)
		for _, h := range c.pending[start:end] {
			if proven[h.slot] {
				c.unproven--
				c.fields++
				c.table(h.fn, h.table)
			}
		}
		start = end
	}
	c.pending = nil
}
