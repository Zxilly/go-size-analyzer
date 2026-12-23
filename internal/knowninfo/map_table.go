package knowninfo

import (
	"encoding/binary"
	"reflect"

	"github.com/ZxillyFork/gore"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

// A map initializer can refer to a static table without indexing it:
//
//	var byName = map[string]*table{"a": first, "b": second}
//
// The map type gives the element widths of the slices in each table.
// Keep only a short contiguous prefix of slices, optionally followed by
// an int. The widths of these fields determine the offsets without padding.
type mapTableLayout struct {
	size    uint64
	strides []uint64
}

func (k *KnownInfo) mapTableLayouts(types []*gore.GoType, region gore.ModuleDataSection) map[uint64]mapTableLayout {
	arch := k.Wrapper.GoArch()
	if arch != "amd64" && arch != "arm64" {
		return nil
	}
	layouts := make(map[uint64]mapTableLayout)
	for _, m := range types {
		if m.Kind != reflect.Map || m.Key == nil || m.Key.Kind != reflect.String || m.Element == nil || m.Element.Kind != reflect.Pointer {
			continue
		}
		t := m.Element.Element
		if t == nil || t.Kind != reflect.Struct || len(t.Fields) == 0 || len(t.Fields) > 8 {
			continue
		}
		fields := t.Fields
		tail := uint64(0)
		if last := fields[len(fields)-1]; last != nil && last.Kind == reflect.Int {
			fields = fields[:len(fields)-1]
			tail = 8
		}
		if len(fields) == 0 || fields[0] == nil || fields[0].Kind != reflect.Slice {
			continue
		}
		obj := k.interfaceStorage(m.Element, region, 8, binary.LittleEndian)
		if !obj.direct || obj.size != 24*uint64(len(fields))+tail || obj.ptrBytes != 24*uint64(len(fields))-16 {
			continue
		}
		var strides []uint64
		for _, field := range fields {
			if field == nil || field.Kind != reflect.Slice {
				break
			}
			elem := k.interfaceStorage(field.Element, region, 8, binary.LittleEndian)
			if elem.size == 0 || elem.ptrBytes != 0 || elem.direct {
				break
			}
			strides = append(strides, elem.size)
		}
		if len(strides) == len(fields) {
			layouts[m.Addr] = mapTableLayout{obj.size, strides}
		}
	}
	return layouts
}

func (k *KnownInfo) collectMapTables(e *disasm.Extractor, emit func(*entity.Function, []disasm.PossibleStr)) {
	if len(k.mapTables) == 0 || k.runtime.md == nil || len(k.DataMask()) == 0 {
		return
	}
	for fn := range k.Deps.Functions {
		// A split function can have incoming branches from another region.
		if (fn.Receiver != "map.init" && fn.Name != "init") || fn.Package() == nil || len(fn.Ranges) > 1 {
			continue
		}
		for region := range fn.CodeRegions {
			if region.Addr != fn.Addr {
				continue
			}
			for _, store := range e.MapPointerStores(region.Addr, region.Addr+region.Size) {
				if layout, ok := k.mapTables[store.Type]; ok {
					emit(fn, k.mapTableArrays(store.Slot, layout))
				}
			}
		}
	}
}

// Follow just the pointer read by the generated store. Check the slot and
// every header against the GC bitmap. No scan for pointer-like words.
func (k *KnownInfo) mapTableArrays(slot uint64, layout mapTableLayout) []disasm.PossibleStr {
	data, noptr := k.runtime.md.Data(), k.runtime.md.NoPtrData()
	mask := k.DataMask()
	read := func(addr, size uint64, fields int) []byte {
		if addr%8 != 0 || addr < data.Address || size > data.Length || addr-data.Address > data.Length-size || size > ^uint64(0)-addr || !k.Sects.IsData(addr, size) {
			return nil
		}
		start := (addr - data.Address) / 8
		if start+size/8 > uint64(len(mask)) {
			return nil
		}
		for i, b := range mask[start : start+size/8] {
			if (b != 0) != (i%3 == 0 && i/3 < fields) {
				return nil
			}
		}
		b, err := k.Wrapper.ReadAddr(addr, size)
		if err != nil || uint64(len(b)) != size {
			return nil
		}
		return b
	}
	b := read(slot, 8, 1)
	if b == nil {
		return nil
	}
	obj := k.ResolveDataPointer(binary.LittleEndian.Uint64(b), slot)
	b = read(obj, layout.size, len(layout.strides))
	if b == nil {
		return nil
	}
	var out []disasm.PossibleStr
	for i, stride := range layout.strides {
		off := i * 24
		ptr := binary.LittleEndian.Uint64(b[off:])
		length := binary.LittleEndian.Uint64(b[off+8:])
		capacity := binary.LittleEndian.Uint64(b[off+16:])
		// Empty literals can point to runtime.zerobase. Neither form
		// has backing bytes, and adjacent fields may still have some.
		if length == 0 && capacity == 0 {
			continue
		}
		if ptr == 0 || length != capacity || stride == 0 || length > noptr.Length/stride {
			return nil
		}
		addr := k.ResolveDataPointer(ptr, obj+uint64(off))
		size := length * stride
		if !k.sliceBackingFits(noptr, addr, size) {
			return nil
		}
		out = append(out, disasm.PossibleStr{Addr: addr, Size: size, Array: true})
	}
	return out
}

// sliceBackingFits restricts inferred arrays to the pointer-free data
// segment. A known symbol boundary takes precedence over inferred sizes.
func (k *KnownInfo) sliceBackingFits(noptr gore.ModuleDataSection, addr, size uint64) bool {
	if size == 0 || addr < noptr.Address || size > noptr.Length || addr-noptr.Address > noptr.Length-size || size > ^uint64(0)-addr || !k.Sects.IsData(addr, size) {
		return false
	}
	if _, overlap := k.KnownAddr.SymbolCovHas(addr, size); overlap {
		sym, ok := k.KnownAddr.SymbolAddrSpace.Get(addr)
		return ok && sym.Size == size
	}
	return true
}
