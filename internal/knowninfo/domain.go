package knowninfo

import (
	"slices"
	"strings"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
)

const (
	domainStride = 24  // size of a slice header
	domainCount  = 256 // values of a byte
)

// validDomain checks a table found by disasm.DomainReferences. All elements
// must have the pointer mask and the contents of a statically initialized
// slice, and no other known variable may begin inside the table.
//
// Without symbols this cannot exclude a two-element table, indexed by a bool,
// that is followed by 254 more slices. Depending on the compiler version, the
// machine code can be the same. The contents also do not prove the base of the
// table, which comes from the instructions.
func (k *KnownInfo) validDomain(ref disasm.PossibleStr) bool {
	const size = domainStride * domainCount
	fields, ok := k.RuntimeData()
	mask := k.DataMask()
	if !ok || k.runtime.md == nil || !ref.Array || ref.Header || ref.Size != size || ref.Addr%8 != 0 || k.domainUnchecked() {
		return false
	}
	if fields.Data%8 != 0 || fields.Edata < fields.Data || uint64(len(mask)) != (fields.Edata-fields.Data)/8 {
		return false
	}
	if ref.Addr < fields.Data || ref.Addr > fields.Edata || fields.Edata-ref.Addr < size || !k.Sects.IsData(ref.Addr, size) {
		return false
	}
	mask = mask[(ref.Addr-fields.Data)/8:][:size/8]
	for i, pointer := range mask {
		if (pointer != 0) != (i%3 == 0) {
			return false
		}
	}
	if !k.domainSymbols(ref.Addr, size) {
		return false
	}
	buf, err := k.Wrapper.ReadAddr(ref.Addr, size)
	if err != nil || len(buf) != size {
		return false
	}
	// A bool selects the first two elements. Require contents beyond them.
	filled := false
	width, order := ptrSizeAndOrder(k.Wrapper.GoArch())
	for off := uint64(0); off < size; off += domainStride {
		word := func(i uint64) uint64 { return readPtr(buf, off+8*i, width, order) }
		length := word(1)
		if length != word(2) || length > k.Size {
			return false
		}
		target := k.ResolveDataPointer(word(0), ref.Addr+off)
		if length == 0 {
			// A nil slice, or an empty one pointing to runtime.zerobase.
			if target != 0 && !k.domainTarget(fields, target, 1) {
				return false
			}
			continue
		}
		if target == 0 || !k.domainTarget(fields, target, length) {
			return false
		}
		filled = filled || off >= 2*domainStride
	}
	return filled
}

// domainTarget accepts variables with initial contents and those in BSS, where
// an initialization function fills the backing array.
func (k *KnownInfo) domainTarget(fields RuntimeData, addr, size uint64) bool {
	inside := func(start, length uint64) bool {
		return addr >= start && size <= length && addr-start <= length-size
	}
	bss := k.runtime.md.NoPtrBss()
	return inside(fields.BSS, fields.Ebss-fields.BSS) || inside(bss.Address, bss.Length) || k.Sects.IsData(addr, size)
}

// domainSymbols reports whether the symbols that are present allow a single
// variable to occupy the range.
func (k *KnownInfo) domainSymbols(addr, size uint64) bool {
	if s, ok := k.KnownAddr.SymbolAddrSpace.Get(addr); ok && s.Size < size {
		return false
	}
	for off := uint64(8); off < size; off += 8 {
		if _, ok := k.KnownAddr.SymbolAddrSpace.Get(addr + off); ok {
			return false
		}
	}
	return true
}

// domainUnchecked reports whether the program was built without any bounds
// checks. A missing check then proves nothing about the size of a table.
func (k *KnownInfo) domainUnchecked() bool {
	if k.BuildInfo == nil || k.BuildInfo.ModInfo == nil {
		return false
	}
	for _, s := range k.BuildInfo.ModInfo.Settings {
		if s.Key != "-gcflags" {
			continue
		}
		flags := strings.FieldsFunc(s.Value, func(r rune) bool { return strings.ContainsRune(" \t=,'\"", r) })
		if slices.Contains(flags, "-B") || slices.Contains(flags, "--B") {
			return true
		}
	}
	return false
}
