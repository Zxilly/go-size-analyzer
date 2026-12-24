package knowninfo

import (
	"cmp"
	"encoding/binary"
	"maps"
	"reflect"
	"slices"

	"github.com/ZxillyFork/gore"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

// A typed interface slot and the storage it references need not belong to
// the same package. Keep the slot until instruction analysis supplies any
// additional users, then record references only.
type interfaceTarget struct {
	slot, addr, size uint64
}

const maxInterfaceSlots = 1 << 16

func (k *KnownInfo) recordInterfaceSlot(addr uint64, pkg *entity.Package) {
	if pkg == nil {
		return
	}
	if k.interfaceSlots == nil {
		k.interfaceSlots = make(map[uint64][]*entity.Package)
	}
	owners := k.interfaceSlots[addr]
	if len(owners) == 0 && len(k.interfaceSlots) >= maxInterfaceSlots {
		// The type scanner visits slots by address. Use the same priority
		// for DWARF, regardless of the order in which it reports owners.
		first := k.interfaceSlotHeap == nil
		if first {
			k.interfaceSlotHeap = slices.Collect(maps.Keys(k.interfaceSlots))
		}
		dropped := keepLowest(k.interfaceSlotHeap, addr, cmp.Compare[uint64], first)
		if dropped == addr {
			return
		}
		delete(k.interfaceSlots, dropped)
	}
	// Workers can report the same shared value in any order. Once the
	// per-slot limit is reached, keep the first 64 distinct package names
	// in lexical order so a scheduling change cannot shift package sizes.
	i, found := slices.BinarySearchFunc(owners, pkg.Name, func(p *entity.Package, name string) int {
		return cmp.Compare(p.Name, name)
	})
	if found || i >= 64 {
		return
	}
	if len(owners) == 64 {
		owners = owners[:63]
	}
	k.interfaceSlots[addr] = slices.Insert(owners, i, pkg)
}

// RecordInterfaceLoad joins a verified instruction read/copy to the data
// word of an interface. Reading just its dynamic type proves no payload use.
func (k *KnownInfo) RecordInterfaceLoad(addr, size uint64, fn *entity.Function) {
	targets := k.interfaceTargets
	if len(targets) == 0 || fn == nil || size > ^uint64(0)-addr {
		return
	}
	ptr, _ := ptrSizeAndOrder(k.Wrapper.GoArch())
	word := uint64(ptr)
	if size < word || addr > targets[len(targets)-1].slot+word || addr+size < targets[0].slot+2*word {
		return
	}
	i, _ := slices.BinarySearchFunc(targets, addr, func(t interfaceTarget, a uint64) int {
		return cmp.Compare(t.slot+word, a)
	})
	// Bound the work induced by repeated large memory.copy instructions.
	for _, t := range targets[i:min(len(targets), i+256)] {
		if t.slot+2*word > addr+size {
			break
		}
		k.recordInterfaceSlot(t.slot, fn.Package())
	}
}

// AnalyzeInterfaceReferences materializes the intersection of validated
// interface values and identified slot users. Neither the dynamic type's
// package nor a neighboring symbol supplies evidence of a user.
func (k *KnownInfo) AnalyzeInterfaceReferences() {
	for _, t := range k.interfaceTargets {
		for _, pkg := range k.interfaceSlots[t.slot] {
			sym := entity.NewSymbol("interface.data", t.addr, t.size, entity.AddrTypeData)
			sym.Role, sym.Boundary = entity.AddrRoleReference, "encoded"
			if ap := k.KnownAddr.InsertSymbol(sym, pkg, entity.AddrSourceStaticInterface); ap != nil {
				pkg.AddSymbolCoverage(ap)
			}
		}
	}
	k.interfaceTargets = nil
	k.interfaceSlots = nil
	k.interfaceSlotHeap = nil
}

func (k *KnownInfo) findStaticInterfaces(md gore.Moduledata, types, itabs map[uint64]*gore.GoType) {
	data, noptr := md.Data(), md.NoPtrData()
	width, order := ptrSizeAndOrder(k.Wrapper.GoArch())
	word := uint64(width)
	if data.Length < 2*word || data.Length/word > 32<<20 || !k.Sects.IsData(data.Address, data.Length) {
		return
	}
	mask := k.DataMask()
	if len(mask) == 0 && len(k.interfaceSlots) == 0 {
		return
	}
	defer k.matchInterfaceSlots(word)
	// The compiler's typebits.Set marks only the second word of an
	// interface as a GC pointer. A matching bit pattern alone is never
	// sufficient: require an exact itab or runtime type and a slot user.
	layouts := make(map[uint64]interfaceLayout)
	for off := uint64(0); off+2*word <= data.Length; {
		// Include one extra word so headers spanning chunks are read once.
		n := min(uint64(1<<20), data.Length-off-word)
		buf, err := k.Wrapper.ReadAddr(data.Address+off, n+word)
		if err != nil || uint64(len(buf)) != n+word {
			return
		}
		for i := uint64(0); i+word <= n; i += word {
			slot := data.Address + off + i
			idx := (off + i) / word
			if len(mask) > 0 {
				if idx+1 >= uint64(len(mask)) || mask[idx] != 0 || mask[idx+1] != 1 {
					continue
				}
			} else if len(k.interfaceSlots[slot]) == 0 {
				continue
			}
			// ReadAddr already applies ELF relative relocations. Decode
			// Mach-O chained words from the buffer, avoiding one random
			// file read per scalar/pointer pair.
			raw := readPtr(buf, i, width, order)
			if raw == 0 {
				continue
			}
			tab := k.convertAddr(raw, slot)
			t := itabs[tab]
			if t == nil {
				t = types[tab]
			}
			if t == nil || tab == 0 {
				continue
			}
			rawTarget := readPtr(buf, i+word, width, order)
			if rawTarget == 0 {
				continue
			}
			target := k.convertAddr(rawTarget, slot+word)
			layout, ok := layouts[t.Addr]
			if !ok {
				layout = k.interfaceStorage(t, md.Types(), width, order)
				layouts[t.Addr] = layout
			}
			if target == 0 || layout.size == 0 || target%layout.align != 0 || !k.Sects.IsData(target, layout.size) {
				continue
			}
			// A pointer may address a scalar field inside an object with
			// pointers. Only boxed scalars must reside in noptrdata.
			inData := target >= data.Address && layout.size <= data.Length && target-data.Address <= data.Length-layout.size
			inNoptr := target >= noptr.Address && layout.size <= noptr.Length && target-noptr.Address <= noptr.Length-layout.size
			validStorage := inData && (layout.direct || layout.ptrBytes > 0) || inNoptr && layout.ptrBytes == 0
			if !validStorage {
				continue
			}
			k.interfaceTargets = append(k.interfaceTargets, interfaceTarget{slot, target, layout.size})
			if len(k.interfaceTargets) >= maxInterfaceSlots {
				return
			}
		}
		off += n
	}
}

// matchInterfaceSlots leaves room for every validated target before symbol
// and instruction users arrive. A discarded DWARF candidate must not evict
// a verified slot, even when the DWARF table itself was already full.
func (k *KnownInfo) matchInterfaceSlots(word uint64) {
	k.interfaceSlotHeap = nil
	if len(k.interfaceSlots)+len(k.interfaceTargets) > maxInterfaceSlots {
		for slot := range k.interfaceSlots {
			_, found := slices.BinarySearchFunc(k.interfaceTargets, slot, func(t interfaceTarget, addr uint64) int {
				return cmp.Compare(t.slot, addr)
			})
			if !found {
				delete(k.interfaceSlots, slot)
			}
		}
	}
	for _, t := range k.interfaceTargets {
		if len(k.interfaceSlots[t.slot]) != 0 {
			continue
		}
		if a, found := k.KnownAddr.SymbolAddrSpace.Get(t.slot); found && a.SourceType == entity.AddrSourceSymbol &&
			a.Boundary == "symbol" && a.Size == 2*word {
			k.recordInterfaceSlot(t.slot, a.Pkg)
		}
	}
}

type interfaceLayout struct {
	size, ptrBytes, align uint64
	direct                bool
}

// abi.Type.Size_ measures a value. GoType.FlatSize measures its descriptor.
// KindDirectIface moved to TFlagDirectIface; both use bit 5. Direct pointer
// values reference an element (possibly an interior field), not a boxed
// pointer. Other direct forms need additional runtime-specific layouts.
func (k *KnownInfo) interfaceStorage(t *gore.GoType, region gore.ModuleDataSection, width int, order binary.ByteOrder) interfaceLayout {
	word := uint64(width)
	header := 2*word + 8
	for depth := 0; depth < 2; depth++ {
		if t == nil || t.Addr < region.Address || header > region.Length || t.Addr-region.Address > region.Length-header {
			return interfaceLayout{}
		}
		buf, err := k.Wrapper.ReadAddr(t.Addr, header)
		if err != nil || uint64(len(buf)) != header || reflect.Kind(buf[header-1]&31) != t.Kind {
			return interfaceLayout{}
		}
		size := readPtr(buf, 0, width, order)
		ptrBytes := readPtr(buf, word, width, order)
		align := uint64(buf[header-3])
		if size == 0 || size > k.Size || ptrBytes > size || ptrBytes%word != 0 ||
			align == 0 || align > word || align&(align-1) != 0 || size%align != 0 {
			return interfaceLayout{}
		}
		direct := (buf[header-4]|buf[header-1])&32 != 0
		if direct != (size == word && ptrBytes == word) {
			return interfaceLayout{}
		}
		if depth == 1 || !direct {
			return interfaceLayout{size, ptrBytes, align, depth == 1}
		}
		if t.Kind != reflect.Pointer || size != word || ptrBytes != word {
			return interfaceLayout{}
		}
		t = t.Element
	}
	return interfaceLayout{}
}
