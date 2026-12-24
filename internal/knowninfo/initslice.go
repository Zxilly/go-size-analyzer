package knowninfo

import (
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

const (
	maxInitSlices     = 1 << 16
	maxInitSliceBytes = 64 << 20
)

type initSlice struct {
	disasm.InitSlice
	fn       *entity.Function
	stride   uint64
	conflict bool
}

type initSliceParam struct {
	callee uint64
	reg    uint8
}

// CollectInitSlices attributes arrays whose slice header is only filled in at
// run time, such as
//
//	var table = blocks{values: array[:]}
//
// The package initializer supplies the address and length. The element width
// must come from bounds-checked accesses in the same package, either through
// the header's own address or in a function that is called with a pointer to
// the enclosing variable. Accesses that disagree on the width reject the
// header. Run it after Disasm; it adds references only.
func (k *KnownInfo) CollectInitSlices() {
	if k.Deps == nil || k.KnownAddr == nil || k.Wrapper == nil || k.Sects == nil {
		return
	}
	arch := k.Wrapper.GoArch()
	if arch != "amd64" && arch != "arm64" {
		return
	}
	runtimePkg, ok := k.Deps.GetPackage("runtime")
	if !ok {
		return
	}
	calls := make(map[uint64]string)
	panics := make(map[uint64]bool)
	for fn := range runtimePkg.Functions {
		for _, prefix := range []string{"panic", "goPanic", "gopanic", "gcWriteBarrier", "morestack", "throw", "block"} {
			if strings.HasPrefix(fn.Name, prefix) {
				calls[fn.Addr] = fn.Name
				if disasm.IsIndexPanic(fn.Name) {
					panics[fn.Addr] = true
				}
				break
			}
		}
	}

	// Reserve zero as the exhausted marker, allowing an exact fit.
	budget := uint64(maxInitSliceBytes + 1)
	initializers := make(map[*entity.Function]disasm.SliceFacts)
	headers := make(map[uint64]*initSlice)
	functions := slices.SortedFunc(k.Deps.Functions, compareFunctionAddress)
	for _, fn := range functions {
		if fn.Package() == nil || !isPackageInit(fn) {
			continue
		}
		facts := k.initSliceFacts(fn, arch, calls, &budget)
		if budget == 0 {
			return
		}
		if len(facts.Accesses)+len(facts.Calls) > 0 {
			initializers[fn] = facts
		}
		for _, s := range facts.Slices {
			if !k.addInitSlice(headers, fn, s) {
				return
			}
		}
	}

	// Choose packages only after all initializers have been checked, so
	// conflicting writes cannot change which functions spend the budget.
	packages := make(map[*entity.Package]bool)
	for _, s := range headers {
		if !s.conflict {
			packages[s.fn.Package()] = true
		}
	}
	if len(packages) == 0 || len(panics) == 0 {
		return
	}
	params := make(map[initSliceParam][]disasm.SliceAccess)
	var uses []disasm.SliceCall
	type deferredCaller struct {
		pc   uint64
		code []byte
	}
	var pending []deferredCaller
	callees := make(map[uint64]bool)
	for _, fn := range functions {
		if !packages[fn.Package()] {
			continue
		}
		facts := initializers[fn]
		if !isPackageInit(fn) {
			code := k.initSliceCode(fn, &budget)
			if budget == 0 {
				return
			}
			if len(code) == 0 {
				continue
			}
			// An access requires a branch to an index panic. Other functions
			// can only contribute arguments to a proven parameter access.
			if !disasm.SliceBranchCandidate(code, fn.Addr, arch, panics) {
				pending = append(pending, deferredCaller{fn.Addr, code})
				continue
			}
			facts, _ = disasm.InitSliceFacts(code, fn.Addr, arch, calls)
		}
		for _, a := range facts.Accesses {
			if a.Param {
				callees[fn.Addr] = true
				key := initSliceParam{fn.Addr, a.Reg}
				params[key] = append(params[key], a)
			} else {
				headers[a.Offset].access(a.Stride)
			}
		}
		uses = append(uses, facts.Calls...)
	}
	if len(callees) > 0 {
		for _, caller := range pending {
			if disasm.SliceBranchCandidate(caller.code, caller.pc, arch, callees) {
				facts, _ := disasm.InitSliceFacts(caller.code, caller.pc, arch, calls)
				uses = append(uses, facts.Calls...)
			}
		}
	}
	for _, use := range uses {
		for _, a := range params[initSliceParam{use.Callee, use.Reg}] {
			headers[use.Value+a.Offset].access(a.Stride)
		}
	}

	count := 0
	for _, header := range slices.Sorted(maps.Keys(headers)) {
		s := headers[header]
		// The capacity is not used: a string followed by an integer has the
		// same three words, and only the length is meaningful for both.
		if s.conflict || s.stride == 0 || s.Len > k.Size/s.stride || !k.Sects.IsData(s.Addr, s.Len*s.stride) {
			continue
		}
		k.KnownAddr.InsertDisasm(s.Addr, s.Len*s.stride, s.fn, entity.AddrSourceStaticArray)
		count++
	}
	slog.Info("Initialized slices analyzed", "headers", len(headers), "references", count)
}

// Keep non-data writes as conflicts too, even when they precede the
// first file-backed initializer for this header.
func (k *KnownInfo) addInitSlice(headers map[uint64]*initSlice, fn *entity.Function, s disasm.InitSlice) bool {
	if old := headers[s.Header]; old != nil {
		old.conflict = true
		return true
	}
	if len(headers) >= maxInitSlices {
		return false
	}
	headers[s.Header] = &initSlice{InitSlice: s, fn: fn, conflict: !k.Sects.IsData(s.Addr, s.Len)}
	return true
}

func (s *initSlice) access(stride uint64) {
	if s == nil {
		return
	}
	if s.stride != 0 && s.stride != stride {
		s.conflict = true
	}
	s.stride = stride
}

func (k *KnownInfo) initSliceFacts(fn *entity.Function, arch string, calls map[uint64]string, budget *uint64) disasm.SliceFacts {
	facts, _ := disasm.InitSliceFacts(k.initSliceCode(fn, budget), fn.Addr, arch, calls)
	return facts
}

// Exhausting the budget invalidates all pending claims. Unseen functions
// could contain conflicting widths or additional stores to the same header.
func (k *KnownInfo) initSliceCode(fn *entity.Function, budget *uint64) []byte {
	var code entity.AddrPos
	regions := 0
	for region := range fn.CodeRegions {
		code = region
		regions++
	}
	// A branch from another part of the function would not be seen.
	if regions != 1 || code.Addr != fn.Addr {
		return nil
	}
	if code.Size >= *budget {
		*budget = 0
		return nil
	}
	*budget -= code.Size
	data, err := k.Wrapper.ReadAddr(code.Addr, code.Size)
	if err != nil || uint64(len(data)) != code.Size {
		*budget = 0
		return nil
	}
	return data
}

// isPackageInit matches the generated initializer and declared init functions.
// The latter are compiled as init.0, init.1 and so on, which the name parser
// splits like a method. No type can be named init.
func isPackageInit(fn *entity.Function) bool {
	if fn.Receiver == "" {
		return fn.Name == "init"
	}
	return fn.Receiver == "init" && strings.Trim(fn.Name, "0123456789") == ""
}
