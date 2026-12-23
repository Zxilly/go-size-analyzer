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
	for fn := range runtimePkg.Functions {
		for _, prefix := range []string{"panic", "goPanic", "gopanic", "gcWriteBarrier", "morestack", "throw", "block"} {
			if strings.HasPrefix(fn.Name, prefix) {
				calls[fn.Addr] = fn.Name
				break
			}
		}
	}

	budget := uint64(maxInitSliceBytes)
	headers := make(map[uint64]*initSlice)
	packages := make(map[*entity.Package]bool)
	for fn := range k.Deps.Functions {
		if fn.Package() == nil || !isPackageInit(fn) {
			continue
		}
		for _, s := range k.initSliceFacts(fn, arch, calls, &budget).Slices {
			if !k.Sects.IsData(s.Addr, s.Len) {
				continue
			}
			if old := headers[s.Header]; old != nil {
				old.conflict = true
			} else if len(headers) < maxInitSlices {
				headers[s.Header] = &initSlice{InitSlice: s, fn: fn}
				packages[fn.Package()] = true
			}
		}
	}

	params := make(map[initSliceParam][]disasm.SliceAccess)
	var uses []disasm.SliceCall
	for fn := range k.Deps.Functions {
		if !packages[fn.Package()] {
			continue
		}
		facts := k.initSliceFacts(fn, arch, calls, &budget)
		for _, a := range facts.Accesses {
			if a.Param {
				key := initSliceParam{fn.Addr, a.Reg}
				params[key] = append(params[key], a)
			} else {
				headers[a.Offset].access(a.Stride)
			}
		}
		uses = append(uses, facts.Calls...)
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
	var code entity.AddrPos
	regions := 0
	for region := range fn.CodeRegions {
		code = region
		regions++
	}
	// A branch from another part of the function would not be seen.
	if regions != 1 || code.Addr != fn.Addr || code.Size > *budget {
		return disasm.SliceFacts{}
	}
	*budget -= code.Size
	data, err := k.Wrapper.ReadAddr(code.Addr, code.Size)
	if err != nil || uint64(len(data)) != code.Size {
		return disasm.SliceFacts{}
	}
	facts, _ := disasm.InitSliceFacts(data, code.Addr, arch, calls)
	return facts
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
