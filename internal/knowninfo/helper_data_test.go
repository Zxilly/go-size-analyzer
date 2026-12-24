package knowninfo

import (
	"encoding/binary"
	"testing"

	"github.com/ZxillyFork/gore"
	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

func TestHelperReferences(t *testing.T) {
	const (
		base  = 128
		typ   = 256
		cache = 1024
	)
	data := make([]byte, 512)
	put := func(addr int, v uint64) { binary.LittleEndian.PutUint64(data[addr:], v) }
	d := helperData{
		runtimeRecordReader: runtimeRecordReader{
			limit: uint64(len(data)), ptr: 8, order: binary.LittleEndian, minor: 27,
			valid:   func(a, n uint64) bool { return a+n <= uint64(len(data)) },
			read:    func(a, n uint64) ([]byte, error) { return data[a : a+n], nil },
			resolve: func(v, _ uint64) uint64 { return v },
		},
		base: base, cache: gore.ModuleDataSection{Address: cache, Length: 32},
		symbols: entity.AddrSpace{typ: {AddrPos: &entity.AddrPos{Addr: typ, Size: 80}, Symbol: entity.NewSymbol("type:T", typ, 80, entity.AddrTypeData), SourceType: entity.AddrSourceTyp}},
	}
	t.Run("typeAssert", func(t *testing.T) {
		ref := disasm.PossibleStr{Addr: base, Helper: disasm.TypeAssert}
		put(base, cache)
		put(base+8, typ)
		put(base+16, 1)
		data[typ+23] = 20
		d.mask = []byte{1, 1, 0}
		require.EqualValues(t, 24, d.resolveRef(ref))
		put(base+16, 2)
		require.Zero(t, d.resolveRef(ref))
		put(base+16, 0)
		put(base, cache+16)
		require.Zero(t, d.resolveRef(ref))
		put(base, cache)
		data[typ+23] = 25
		require.Zero(t, d.resolveRef(ref))
	})
	t.Run("interfaceSwitch", func(t *testing.T) {
		ref := disasm.PossibleStr{Addr: base, Helper: disasm.InterfaceSwitch}
		put(base, cache)
		put(base+8, 2)
		put(base+16, typ)
		put(base+24, typ)
		data[typ+23] = 20
		d.mask = []byte{1, 0, 1, 0}
		require.EqualValues(t, 32, d.resolveRef(ref))
		put(base+24, typ+8)
		require.Zero(t, d.resolveRef(ref))
		put(base+8, ^uint64(0))
		require.Zero(t, d.resolveRef(ref))
		put(base+8, 1)
		d.mask = d.mask[:2]
		require.Zero(t, d.resolveRef(ref))
	})
	t.Run("typed destinations", func(t *testing.T) {
		ref := disasm.PossibleStr{Addr: base + 8, TypeAddr: typ, Helper: disasm.WBMove}
		d.mask = []byte{0, 1, 0, 1, 0}
		put(typ, 32)
		put(typ+8, 24)
		put(typ+32, 400)
		data[typ+23] = 25
		data[400] = 5
		require.EqualValues(t, 32, d.resolveRef(ref))
		ref.Helper = disasm.TypedMemMove
		require.EqualValues(t, 32, d.resolveRef(ref))
		d.mask[4] = 1
		require.Zero(t, d.resolveRef(ref), "scalar tail cannot contain a GC pointer")
		d.mask[4] = 0
		data[typ+20] = tflagGCMaskOnDemand
		require.Zero(t, d.resolveRef(ref))
		data[typ+20] = 0
		put(typ, ^uint64(7))
		require.Zero(t, d.resolveRef(ref))
		put(typ, 32)
		ref.Addr += 8
		require.Zero(t, d.resolveRef(ref))
		ref.Addr = 0
		require.Zero(t, d.resolveRef(ref))
	})
}

func TestHelperHeaderShadowedByDwarf(t *testing.T) {
	m := newRecordImage(8, binary.LittleEndian, 27, nil)
	d := helperData{runtimeRecordReader: *m.runtimeRecordReader, symbols: make(entity.AddrSpace)}
	pos := &entity.AddrPos{Addr: recordImageBase, Size: 48, Type: entity.AddrTypeData}
	d.symbols.Insert(&entity.Addr{AddrPos: pos, Symbol: entity.NewSymbol("type:T", pos.Addr, pos.Size, pos.Type), SourceType: entity.AddrSourceTyp})
	d.symbols.Insert(&entity.Addr{AddrPos: pos, SourceType: entity.AddrSourceDwarf})
	require.Equal(t, entity.AddrSourceDwarf, d.symbols[pos.Addr].SourceType)
	require.Len(t, d.header(pos.Addr), 48)
}
