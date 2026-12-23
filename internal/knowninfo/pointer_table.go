package knowninfo

import (
	"cmp"
	"encoding/binary"
	"slices"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
)

// The root is an indexed range of []*T headers, not a run discovered by
// scanning data. The GC bitmap must alternate pointer and two scalar words
// there, then mark every word of each backing array as a pointer. Resolve
// both edges at their own virtual slots (including PIE and chained fixups).
func (k *KnownInfo) pointerTable(root disasm.PossibleStr, prefix uint64) []disasm.PossibleStr {
	const maxPointers = 1 << 14
	if prefix == 0 || prefix > 64 || !k.validDomain(root) {
		return nil
	}
	data, noptr := k.runtime.md.Data(), k.runtime.md.NoPtrData()
	mask := k.DataMask()
	read := func(addr, size uint64) []byte {
		if addr%8 != 0 || addr < data.Address || size > data.Length || addr-data.Address > data.Length-size || addr+size < addr || !k.Sects.IsData(addr, size) {
			return nil
		}
		start := (addr - data.Address) / 8
		if start+size/8 > uint64(len(mask)) {
			return nil
		}
		for _, b := range mask[start : start+size/8] {
			if b == 0 {
				return nil
			}
		}
		if _, overlap := k.KnownAddr.SymbolCovHas(addr, size); overlap {
			sym, ok := k.KnownAddr.SymbolAddrSpace.Get(addr)
			if !ok || sym.Size != size {
				return nil
			}
		}
		b, err := k.Wrapper.ReadAddr(addr, size)
		if err != nil || uint64(len(b)) != size {
			return nil
		}
		return b
	}
	headers, err := k.Wrapper.ReadAddr(root.Addr, root.Size)
	if err != nil || uint64(len(headers)) != root.Size {
		return nil
	}
	var refs []disasm.PossibleStr
	word := binary.LittleEndian.Uint64
	remaining := uint64(maxPointers)
	for off := uint64(0); off < root.Size; off += domainStride {
		ptr, n, capacity := word(headers[off:]), word(headers[off+8:]), word(headers[off+16:])
		if ptr == 0 && n == 0 && capacity == 0 {
			continue
		}
		if ptr == 0 || n == 0 || n != capacity || n > remaining {
			return nil
		}
		remaining -= n
		arr := k.ResolveDataPointer(ptr, root.Addr+off)
		if arr < root.Addr+root.Size && arr+n*8 > root.Addr {
			return nil
		}
		slots := read(arr, n*8)
		if slots == nil {
			return nil
		}
		refs = append(refs, disasm.PossibleStr{Addr: arr, Size: n * 8, Array: true})
		for i := uint64(0); i < n*8; i += 8 {
			raw := word(slots[i:])
			if raw == 0 {
				return nil
			}
			addr := k.ResolveDataPointer(raw, arr+i)
			// Only claim bytes the instructions read. A larger symbol or
			// linker alignment may leave an unread tail after this prefix.
			if addr == 0 || addr < noptr.Address || prefix > noptr.Length || addr-noptr.Address > noptr.Length-prefix || addr+prefix < addr || !k.Sects.IsData(addr, prefix) {
				return nil
			}
			if _, overlap := k.KnownAddr.SymbolCovHas(addr, prefix); overlap {
				sym, ok := k.KnownAddr.SymbolAddrSpace.Get(addr)
				if !ok || sym.Size < prefix {
					return nil
				}
			}
			refs = append(refs, disasm.PossibleStr{Addr: addr, Size: prefix, Read: true})
		}
	}
	// Validate the entire graph before publishing anything. Exact aliases
	// are common. Partial overlaps are ambiguous, even in stripped binaries.
	slices.SortFunc(refs, func(a, b disasm.PossibleStr) int { return cmp.Compare(a.Addr, b.Addr) })
	unique := refs[:0]
	for _, ref := range refs {
		if len(unique) != 0 {
			prev := unique[len(unique)-1]
			if prev.Addr == ref.Addr && prev.Size == ref.Size {
				continue
			}
			if prev.Addr+prev.Size > ref.Addr {
				return nil
			}
		}
		unique = append(unique, ref)
	}
	return unique
}
