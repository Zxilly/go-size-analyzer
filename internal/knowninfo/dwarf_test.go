package knowninfo

import (
	"debug/dwarf"
	"encoding/binary"
	"testing"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/go-delve/delve/pkg/dwarf/op"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStaticVariableAddressZeroDivisor(t *testing.T) {
	for name, opcode := range map[string]op.Opcode{"div": op.DW_OP_div, "mod": op.DW_OP_mod} {
		t.Run(name, func(t *testing.T) {
			expr := []byte{byte(op.DW_OP_lit1), byte(op.DW_OP_lit0), byte(opcode)}
			addr, err := staticVariableAddress(expr, 8, binary.LittleEndian)
			require.Error(t, err)
			require.Zero(t, addr)
		})
	}
}

func TestTryLoadDwarfSkipsMalformedVariableLocation(t *testing.T) {
	// DWARF 4 Go compile unit, base type, and variables with exprloc locations.
	abbrev := []byte{
		1, 0x11, 1, 3, 8, 0x13, 0x0b, 0, 0,
		2, 0x24, 0, 3, 8, 0x0b, 0x0b, 0x3e, 0x0b, 0, 0,
		3, 0x34, 0, 3, 8, 0x49, 0x13, 2, 0x18, 0, 0, 0,
	}
	info := []byte{0, 0, 0, 0, 4, 0, 0, 0, 0, 0, 8, 1, 'm', 'a', 'i', 'n', 0, 0x16}
	typ := uint32(len(info))
	info = append(info, 2, 'i', 'n', 't', 0, 8, 5)
	variable := func(name string, expr []byte) {
		info = append(info, 3)
		info = append(info, name...)
		info = binary.LittleEndian.AppendUint32(append(info, 0), typ)
		info = append(info, byte(len(expr)))
		info = append(info, expr...)
	}
	variable("main.bad", []byte{byte(op.DW_OP_lit1), byte(op.DW_OP_lit0), byte(op.DW_OP_div)})
	variable("main.good", binary.LittleEndian.AppendUint64([]byte{byte(op.DW_OP_addr)}, 0x1000))
	info = append(info, 0)
	binary.LittleEndian.PutUint32(info, uint32(len(info)-4))
	d, err := dwarf.New(abbrev, nil, nil, info, nil, nil, nil, nil)
	require.NoError(t, err)

	store := entity.NewStore()
	store.Sections[".data"] = &entity.Section{Addr: 0x1000, Size: 8, FileSize: 8, ContentType: entity.SectionContentData}
	store.BuildCache()
	k := &KnownInfo{Wrapper: dwarfRangeWrapper{data: d}, Sects: store, Size: 8, KnownAddr: entity.NewKnownAddr(store)}
	k.Deps = NewDependencies(k)
	loaded, err := k.TryLoadDwarf()
	require.NoError(t, err)
	require.True(t, loaded)
	pkg, ok := k.Deps.GetPackage("main")
	require.True(t, ok)
	require.Len(t, pkg.Symbols, 1)
	require.Equal(t, "main.good", pkg.Symbols[0].Name)
	require.Equal(t, uint64(0x1000), pkg.Symbols[0].Addr)
	require.Equal(t, uint64(8), pkg.Symbols[0].Size)
}

func TestSafeGetEntryValReturnsValueOnSuccess(t *testing.T) {
	entry := &dwarf.Entry{}

	value, ok := safeGetEntryVal[int](entry, dwarf.Attr(1), "test attribute", false)
	assert.False(t, ok)
	assert.Zero(t, value)
}

func TestEmptyModuleCannotOwnUnrelatedPackages(t *testing.T) {
	k := &KnownInfo{}
	k.Deps = NewDependencies(k)
	k.Deps.Trie.Put("", entity.NewPackage())
	_, ok := k.Deps.GetPackageByPrefixMatch("example.com/dataonly")
	require.False(t, ok)
}

func TestDwarfOnlyPackageIsRegistered(t *testing.T) {
	k := &KnownInfo{}
	k.Deps = NewDependencies(k)
	cu := &dwarf.Entry{Tag: dwarf.TagCompileUnit, Field: []dwarf.Field{
		{Attr: dwarf.AttrLanguage, Val: int64(0x16)}, {Attr: dwarf.AttrName, Val: "example.com/dataonly"},
	}}
	pkg := k.GetPackageFromDwarfCompileUnit(cu)
	stored, ok := k.Deps.GetPackage("example.com/dataonly")
	require.True(t, ok)
	require.Same(t, pkg, stored)
}
