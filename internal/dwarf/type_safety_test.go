package dwarf

import (
	"debug/dwarf"
	"encoding/binary"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTypeGraphLimits(t *testing.T) {
	qual := &dwarf.QualType{Qual: "const"}
	alias := &dwarf.TypedefType{Type: qual}
	qual.Type = alias
	array := &dwarf.ArrayType{Count: 1}
	array.Type = array
	st := &dwarf.StructType{CommonType: dwarf.CommonType{ByteSize: 8}}
	st.Field = []*dwarf.StructField{{Type: st}}
	ptr := &dwarf.PtrType{CommonType: dwarf.CommonType{ByteSize: 8}}
	ptr.Type = ptr
	fn := &dwarf.FuncType{}
	fn.ReturnType = fn
	huge := &dwarf.ArrayType{Count: 2, Type: &dwarf.ArrayType{Count: math.MaxInt64 / 8, Type: ptr}}
	badField := &dwarf.StructType{Field: []*dwarf.StructField{{ByteOffset: math.MaxInt64, Type: ptr}}}
	for _, typ := range []dwarf.Type{qual, alias, array, st, huge, badField} {
		_, ok := checkedTypeSize(typ, 0)
		require.False(t, ok)
	}
	for _, typ := range []dwarf.Type{qual, alias, array, st, ptr, fn} {
		require.Less(t, len(safeTypeString(typ)), 128)
	}
	n, ok := checkedTypeSize(ptr, 0)
	require.True(t, ok)
	require.Equal(t, int64(8), n)
}

func TestCheckedTypeSizeAllowsFlexibleArrayMemberAndDeepStructs(t *testing.T) {
	i64 := &dwarf.IntType{BasicType: dwarf.BasicType{CommonType: dwarf.CommonType{ByteSize: 8, Name: "int64"}}}
	u8 := &dwarf.UintType{BasicType: dwarf.BasicType{CommonType: dwarf.CommonType{ByteSize: 1, Name: "uint8"}}}

	// C/cgo struct with a flexible array member in tail padding (Count == -1).
	fam := &dwarf.StructType{
		CommonType: dwarf.CommonType{ByteSize: 16},
		StructName: "tail",
		Field: []*dwarf.StructField{
			{Name: "a", ByteOffset: 0, Type: i64},
			{Name: "n", ByteOffset: 8, Type: u8},
			{Name: "d", ByteOffset: 9, Type: &dwarf.ArrayType{Count: -1, Type: u8}},
		},
	}
	n, ok := checkedTypeSize(fam, 0)
	require.True(t, ok)
	require.Equal(t, int64(16), n)

	// Negative ByteSize and cyclic fields inside structs remain rejected.
	neg := &dwarf.StructType{CommonType: dwarf.CommonType{ByteSize: -1}}
	_, ok = checkedTypeSize(neg, 0)
	require.False(t, ok)
	cyc := &dwarf.TypedefType{}
	cyc.Type = cyc
	withCyc := &dwarf.StructType{CommonType: dwarf.CommonType{ByteSize: 8}, Field: []*dwarf.StructField{{Type: cyc}}}
	_, ok = checkedTypeSize(withCyc, 0)
	require.False(t, ok)

	// 20 levels of named structs (> maxTypeDepth=32 hops with TypedefType wrappers).
	var cur dwarf.Type = stringLayout(8, 16, 8)
	for range 20 {
		inner := &dwarf.StructType{
			CommonType: dwarf.CommonType{ByteSize: 16},
			Field:      []*dwarf.StructField{{Name: "inner", ByteOffset: 0, Type: cur}},
		}
		cur = &dwarf.TypedefType{Type: inner}
	}
	n, ok = checkedTypeSize(cur, 0)
	require.True(t, ok)
	require.Equal(t, int64(16), n)

	// At the depth guard itself, a StructType with valid ByteSize returns ByteSize.
	n, ok = checkedTypeSize(fam, maxTypeDepth)
	require.True(t, ok)
	require.Equal(t, int64(16), n)
	_, ok = checkedTypeSize(neg, maxTypeDepth)
	require.False(t, ok)
}

func TestReferencesAfterDepthCutoff(t *testing.T) {
	w := typedDataWalker{references: map[dwarf.Type]bool{}}
	typ := &dwarf.ArrayType{Count: 1, Type: &dwarf.QualType{Type: &dwarf.TypedefType{Type: stringLayout(8, 16, 8)}}}
	require.False(t, w.hasReferences(typ, maxTypeDepth-1))
	require.NotContains(t, w.references, typ)
	require.True(t, w.hasReferences(typ, 0))
}

func kindFixture(t *testing.T, cycle bool) *dwarf.Data {
	t.Helper()
	// CU, typedef with Go kind, const, struct with its own Go kind.
	abbrev := []byte{
		1, 0x11, 1, 0, 0,
		2, 0x16, 0, 0x49, 0x13, 0x80, 0x52, 0x0b, 0, 0,
		3, 0x26, 0, 0x49, 0x13, 0, 0,
		4, 0x13, 0, 0x0b, 0x0b, 0x80, 0x52, 0x0b, 0, 0, 0,
	}
	target := byte(23)
	if cycle {
		target = 12
	}
	info := []byte{
		23, 0, 0, 0, 4, 0, 0, 0, 0, 0, 8, 1,
		2, 18, 0, 0, 0, 24, 3, target, 0, 0, 0, 4, 16, 25, 0,
	}
	d, err := dwarf.New(abbrev, nil, nil, info, nil, nil, nil, nil)
	require.NoError(t, err)
	return d
}

func TestScanGoTypeKindsThroughQualifiers(t *testing.T) {
	d := kindFixture(t, false)
	kinds, err := ReadGoTypeKinds(d)
	require.NoError(t, err)
	for off, want := range map[dwarf.Offset]int64{12: 24, 18: 24, 23: 25} {
		typ, err := d.Type(off)
		require.NoError(t, err)
		require.Equal(t, want, kinds[typ])
	}
}

func TestCyclicRawTypedefRejectedBeforeStdlibFixups(t *testing.T) {
	d := kindFixture(t, true)
	_, err := ReadAnalysisEntries(d)
	require.ErrorContains(t, err, "cyclic")
	entry := &dwarf.Entry{Field: []dwarf.Field{{Attr: dwarf.AttrType, Val: dwarf.Offset(12)}}}
	_, _, err = SizeForDWARFVar(d, entry, 0, MemoryReader{})
	require.ErrorContains(t, err, "cyclic")
}

func embedLayout() *dwarf.StructType {
	word := dwarf.CommonType{ByteSize: 8}
	length := stringLayout(8, 16, 8).Field[1].Type
	file := &dwarf.TypedefType{CommonType: dwarf.CommonType{Name: "embed.file"}, Type: &dwarf.StructType{CommonType: dwarf.CommonType{ByteSize: 48}}}
	files := &dwarf.StructType{Kind: "struct", StructName: "[]embed.file", CommonType: dwarf.CommonType{ByteSize: 24}, Field: []*dwarf.StructField{
		{Name: "array", Type: &dwarf.PtrType{CommonType: word, Type: file}},
		{Name: "len", ByteOffset: 8, Type: length},
		{Name: "cap", ByteOffset: 16, Type: length},
	}}
	return &dwarf.StructType{StructName: "embed.FS", CommonType: word, Field: []*dwarf.StructField{
		{Name: "files", Type: &dwarf.PtrType{CommonType: word, Type: files}},
	}}
}

func TestEmbedResolvedOnceAndBadSiblings(t *testing.T) {
	data := make([]byte, 256)
	put := func(off int, v uint64) { binary.LittleEndian.PutUint64(data[off:], v) }
	put(0, 0x40)
	put(8, math.MaxUint64) // negative string length
	put(16, 0xf8)          // truncated embed header
	put(24, 0x40)
	put(32, 0xe0)
	put(40, 3)
	put(64, 0x60)
	put(72, 2)
	put(80, 2)
	// First entry has no name. The second starts at 144.
	put(104, 1)
	put(144, 0xd0)
	put(152, 1)
	put(160, 0xd8)
	put(168, 2)
	data[208] = 'a'
	m := pointerMemory(data, binary.LittleEndian)
	var calls [][2]uint64
	m.ResolveAt = func(raw, slot uint64) uint64 {
		require.Less(t, raw, uint64(256), "attempted to resolve a VM address")
		calls = append(calls, [2]uint64{raw, slot})
		return 0x1000 + raw
	}
	root := &dwarf.StructType{CommonType: dwarf.CommonType{ByteSize: 48}, Field: []*dwarf.StructField{
		{Name: "invalid", Type: stringLayout(8, 16, 8)},
		{Name: "missing", ByteOffset: 16, Type: embedLayout()},
		{Name: "files", ByteOffset: 24, Type: embedLayout()},
		{Name: "valid", ByteOffset: 32, Type: stringLayout(8, 16, 8)},
	}}
	w := typedDataWalker{memory: m, references: map[dwarf.Type]bool{}}
	w.walk(root, 0x1000, "", 0)
	require.NoError(t, w.err)
	require.Equal(t, [][2]uint64{{0xf8, 0x1010}, {0x40, 0x1018}, {0x60, 0x1040}, {0xd0, 0x1090}, {0xd8, 0x10a0}, {0xe0, 0x1020}}, calls)
	require.Equal(t, []Content{
		{Name: "files.embed:a.name", Addr: 0x10d0, Size: 1},
		{Name: "files.embed:a.data", Addr: 0x10d8, Size: 2},
		{Name: "files.embed:a.hash", Addr: 0x10b0, Size: 16},
		{Name: "valid.string", Addr: 0x10e0, Size: 3},
	}, w.contents)
	for _, off := range []int{24, 72, 152} {
		old := binary.LittleEndian.Uint64(data[off:])
		put(off, 0)
		if off == 72 {
			put(80, 0)
		}
		got, err := readEmbedFS(embedLayout(), 0x1018, m)
		require.NoError(t, err)
		require.Empty(t, got)
		put(off, old)
		put(80, 2)
	}
}
