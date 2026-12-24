package knowninfo

import (
	"encoding/binary"
	"reflect"
	"strings"

	"github.com/ZxillyFork/gore"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

// helperData validates operands of direct ABIInternal calls. Only the
// amd64 and arm64 instruction matchers produce these references.
type helperData struct {
	runtimeRecordReader
	base    uint64
	mask    []byte // one byte per pointer-sized word in moduledata.data
	cache   gore.ModuleDataSection
	symbols entity.AddrSpace
}

func (k *KnownInfo) helperData() *helperData {
	md := k.runtime.md
	if md == nil || len(k.DataMask()) == 0 {
		return nil
	}
	v, err := k.Gore.GetCompilerVersion()
	if err != nil || v == nil {
		return nil
	}
	minor := goMinorVersion(v.Name)
	if minor < runtimeRecordsMinGo || minor > runtimeRecordsMaxGo {
		return nil
	}
	return &helperData{
		runtimeRecordReader: runtimeRecordReader{read: k.Wrapper.ReadAddr, resolve: k.ResolveDataPointer, valid: k.Sects.IsData, order: binary.LittleEndian, ptr: 8, limit: k.Size, minor: minor},
		base:                md.Data().Address, mask: k.DataMask(), cache: md.NoPtrBss(), symbols: k.KnownAddr.SymbolAddrSpace,
	}
}

// Reuse AnalyzeTypes' descriptor boundaries. A pointer into the middle
// of a descriptor, an itab, or a type-shaped sequence of bytes is insufficient.
func (d *helperData) header(addr uint64) []byte {
	head, ok := d.symbols.Get(addr)
	if !ok || addr%8 != 0 {
		return nil
	}
	for a := range (entity.AddrSpace{addr: head}).All {
		if a.SourceType == entity.AddrSourceTyp && a.Symbol != nil && strings.HasPrefix(a.Symbol.Name, "type:") && a.Size >= 48 {
			return d.data(addr, 48)
		}
	}
	return nil
}

func (d *helperData) resolveRef(ref disasm.PossibleStr) uint64 {
	if d == nil || ref.Addr < d.base || ref.Addr%8 != 0 {
		return 0
	}
	first := (ref.Addr - d.base) / 8
	if first >= uint64(len(d.mask)) {
		return 0
	}
	mask := d.mask[first:]
	switch ref.Helper {
	case disasm.WBMove, disasm.TypedMemMove:
		return d.moveSize(ref.TypeAddr, mask)
	case disasm.TypeAssert, disasm.InterfaceSwitch:
		return d.switchSize(ref.Addr, ref.Helper == disasm.TypeAssert, mask)
	}
	return 0
}

// A barrier covers one typed destination, which may be a field or a
// single array element. Do not extend it to the containing object.
func (d *helperData) moveSize(typ uint64, mask []byte) uint64 {
	b := d.header(typ)
	if b == nil || b[20]&tflagGCMaskOnDemand != 0 || b[23]&kindGCProg != 0 {
		return 0
	}
	size, ptrBytes := d.word(b, 0), d.word(b, 8)
	if size == 0 || size%8 != 0 || size > 1<<20 || size/8 > uint64(len(mask)) || ptrBytes == 0 || ptrBytes > size || ptrBytes%8 != 0 {
		return 0
	}
	n := (ptrBytes/8 + 7) / 8
	if n > maxPtrmaskBytes || d.word(b, 32) == 0 {
		return 0
	}
	bits := d.data(d.resolve(d.word(b, 32), typ+32), n)
	if bits == nil {
		return 0
	}
	for i, bit := range mask[:size/8] {
		var want byte
		if uint64(i) < ptrBytes/8 {
			want = bits[i/8] >> (i % 8) & 1
		}
		if bit != want {
			return 0
		}
	}
	if mask[ptrBytes/8-1] != 1 {
		return 0
	}
	return size
}

// walk.makeTypeAssertDescriptor and walk's interface switch lowering
// both initialize Cache to an empty, pointer-free runtime cache in BSS.
func (d *helperData) switchSize(addr uint64, assertion bool, mask []byte) uint64 {
	if len(mask) < 3 || mask[0] != 1 {
		return 0
	}
	b := d.data(addr, 24)
	if b == nil || d.word(b, 0) == 0 {
		return 0
	}
	cache := d.resolve(d.word(b, 0), addr)
	cacheSize := uint64(32)
	if assertion {
		cacheSize = 24
	}
	if cache == 0 || cache%8 != 0 || cache < d.cache.Address || d.cache.Length < cacheSize || cache-d.cache.Address > d.cache.Length-cacheSize {
		return 0
	}
	isInterface := func(raw, slot uint64) bool {
		if raw == 0 {
			return false
		}
		t := d.header(d.resolve(raw, slot))
		return t != nil && reflect.Kind(t[23]&typeKindMask) == reflect.Interface
	}
	if assertion {
		if mask[1] != 1 || mask[2] != 0 || d.word(b, 16) > 1 || !isInterface(d.word(b, 8), addr+8) {
			return 0
		}
		return 24
	}
	n := d.word(b, 8)
	// The descriptor's ABI type has Cases [1]*InterfaceType. Only
	// Cases[0] has a GC bit, even when the compiler emits more cases.
	if n == 0 || n > 256 || n > uint64(len(mask)-2) || mask[1] != 0 || mask[2] != 1 {
		return 0
	}
	size := (n + 2) * 8
	if n > 1 {
		b = d.data(addr, size)
		if b == nil {
			return 0
		}
	}
	for i := uint64(2); i < 2+n; i++ {
		if i > 2 && mask[i] != 0 || !isInterface(d.word(b, i*8), addr+i*8) {
			return 0
		}
	}
	return size
}
