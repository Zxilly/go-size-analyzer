package knowninfo

import (
	"bytes"
	"debug/pe"
	"encoding/binary"
	"io"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
)

func TestPartialMetadataRetainsCOFFTable(t *testing.T) {
	data := make([]byte, 128)
	k := &KnownInfo{Size: uint64(len(data)), Wrapper: wrapper.NewWrapper(&pe.File{
		FileHeader:     pe.FileHeader{PointerToSymbolTable: 64, NumberOfSymbols: 1},
		OptionalHeader: &pe.OptionalHeader64{},
	})}
	k.Deps = NewDependencies(k)
	// The following string table has an invalid length of zero.
	coverage, err := k.BuildFileCoverage(bytes.NewReader(data), nil, true)
	require.NoError(t, err)
	require.NotEmpty(t, coverage.Notes)
	require.Equal(t, uint64(18), coverage.Recognized)
}

func TestCoverageSeparatesCodeAndData(t *testing.T) {
	k, data, sections, p, _ := fileAccountingFixture(t)
	k.SkipSymbolMetadata = true
	sections = append(sections, &entity.Section{Name: ".text", Addr: 0x2000, Offset: 0x1c0, Size: 32, FileSize: 32, ContentType: entity.SectionContentText})
	for _, addr := range []uint64{0x1018, 0x2000} {
		fn := &entity.Function{Name: "f", Addr: addr, CodeSize: 8, Source: entity.AddrSourceDwarf}
		fn.Init()
		require.True(t, p.AddFuncIfNotExists("f.go", fn))
	}
	p.AddSymbolCoverage(&entity.Addr{AddrPos: &entity.AddrPos{Addr: 0x2010, Size: 8, Type: entity.AddrTypeData}, Pkg: p, SourceType: entity.AddrSourceSymbol})
	coverage, err := k.BuildFileCoverage(bytes.NewReader(data), sections, true)
	require.NoError(t, err)
	require.Equal(t, uint64(32), coverage.Attributed)
	require.Equal(t, uint64(24), sections[0].KnownSize)
	require.Equal(t, uint64(8), sections[len(sections)-1].KnownSize)
}

func TestDWARFCodeRequiresAllTextRanges(t *testing.T) {
	for _, ranges := range [][][2]uint64{
		{{200, 208}}, {{100, 108}, {200, 208}}, {{108, 120}}, {{100, 108}},
	} {
		d := dwarfRangeUnit(t, ranges, false)
		store := entity.NewStore()
		store.Sections[".text"] = &entity.Section{Addr: 100, Size: 16, FileSize: 16, ContentType: entity.SectionContentText}
		store.Sections[".data"] = &entity.Section{Addr: 200, Size: 16, FileSize: 16, ContentType: entity.SectionContentData}
		store.BuildCache()
		k := &KnownInfo{Wrapper: dwarfRangeWrapper{data: d}, Sects: store, KnownAddr: entity.NewKnownAddr(store)}
		k.Deps = NewDependencies(k)
		loaded, err := k.TryLoadDwarf()
		require.NoError(t, err)
		require.True(t, loaded)
		p, ok := k.Deps.GetPackage("main")
		require.True(t, ok)
		require.Equal(t, len(ranges) == 1 && ranges[0][0] == 100, p.FuncCount() == 1)
	}
}

func TestTruncatedELF64Header(t *testing.T) {
	for n := 52; n < 64; n++ {
		data := make([]byte, n)
		copy(data, "\x7fELF\x02\x01")
		binary.LittleEndian.PutUint16(data[40:], 52)
		ledger := entity.NewFileLedger(uint64(n))
		require.ErrorIs(t, addFileHeaders(ledger, bytes.NewReader(data), uint64(n)), io.ErrUnexpectedEOF)
		require.Zero(t, ledger.Finish(false).Recognized)
	}
}

func TestReleaseAnalysisCachesDropsInterfaceState(t *testing.T) {
	var k *KnownInfo
	k.ReleaseAnalysisCaches()
	k = &KnownInfo{interfaceSlots: map[uint64][]*entity.Package{1: nil}, interfaceSlotHeap: []uint64{1}, interfaceTargets: []interfaceTarget{{}}}
	k.ReleaseAnalysisCaches()
	require.Nil(t, k.interfaceSlots)
	require.Nil(t, k.interfaceSlotHeap)
	require.Nil(t, k.interfaceTargets)
}

func TestDWARFSplitRangesMergeIntoExistingPclntabFunction(t *testing.T) {
	d := dwarfRangeUnit(t, [][2]uint64{{100, 108}, {116, 124}}, false)
	store := entity.NewStore()
	store.Sections[".text"] = &entity.Section{Addr: 100, Size: 32, FileSize: 32, ContentType: entity.SectionContentText}
	store.BuildCache()
	k := &KnownInfo{Wrapper: dwarfRangeWrapper{data: d}, Sects: store, KnownAddr: entity.NewKnownAddr(store)}
	k.Deps = NewDependencies(k)

	p := entity.NewPackage()
	p.Name = "main"
	k.Deps.Trie.Put("main", p)
	orig := &entity.Function{Name: "orig", FullName: "main.orig", Addr: 100, CodeSize: 8, Source: entity.AddrSourceGoPclntab}
	orig.Init()
	require.True(t, p.AddFuncIfNotExists("orig.go", orig))
	k.KnownAddr.InsertTextFromPclnTab(orig.Addr, orig.CodeSize, orig)

	loaded, err := k.TryLoadDwarf()
	require.NoError(t, err)
	require.True(t, loaded)
	require.Equal(t, 1, p.FuncCount())
	require.Equal(t, "orig", orig.Name)
	require.Equal(t, "main.orig", orig.FullName)
	require.Equal(t, uint64(8), orig.CodeSize)
	require.Equal(t, []entity.AddrPos{
		{Addr: 100, Size: 8, Type: entity.AddrTypeText},
		{Addr: 116, Size: 8, Type: entity.AddrTypeText},
	}, slices.Collect(orig.CodeRegions))
	var addrs []entity.AddrPos
	for a := range p.OwnAddressValues {
		addrs = append(addrs, a.AddrPos)
	}
	require.Contains(t, addrs, entity.AddrPos{Addr: 100, Size: 8, Type: entity.AddrTypeText})
	require.Contains(t, addrs, entity.AddrPos{Addr: 116, Size: 8, Type: entity.AddrTypeText})
}

func TestDWARFCodeSkipsEmptyRanges(t *testing.T) {
	for _, tc := range []struct {
		name        string
		ranges      [][2]uint64
		wantCount   int
		wantSize    uint64
		wantRegions []entity.AddrPos
	}{
		{
			name:        "leading empty range skipped",
			ranges:      [][2]uint64{{100, 100}, {100, 108}},
			wantCount:   1,
			wantSize:    8,
			wantRegions: []entity.AddrPos{{Addr: 100, Size: 8, Type: entity.AddrTypeText}},
		},
		{
			name:      "middle empty range skipped in split function",
			ranges:    [][2]uint64{{100, 108}, {108, 108}, {116, 124}},
			wantCount: 1,
			wantSize:  16,
			wantRegions: []entity.AddrPos{
				{Addr: 100, Size: 8, Type: entity.AddrTypeText},
				{Addr: 116, Size: 8, Type: entity.AddrTypeText},
			},
		},
		{
			name:      "only empty ranges ignored",
			ranges:    [][2]uint64{{100, 100}},
			wantCount: 0,
		},
		{
			name:      "empty plus non-text rejected",
			ranges:    [][2]uint64{{100, 100}, {200, 208}},
			wantCount: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := dwarfRangeUnit(t, tc.ranges, false)
			store := entity.NewStore()
			store.Sections[".text"] = &entity.Section{Addr: 100, Size: 32, FileSize: 32, ContentType: entity.SectionContentText}
			store.Sections[".data"] = &entity.Section{Addr: 200, Size: 16, FileSize: 16, ContentType: entity.SectionContentData}
			store.BuildCache()
			k := &KnownInfo{Wrapper: dwarfRangeWrapper{data: d}, Sects: store, KnownAddr: entity.NewKnownAddr(store)}
			k.Deps = NewDependencies(k)
			loaded, err := k.TryLoadDwarf()
			require.NoError(t, err)
			require.True(t, loaded)
			p, ok := k.Deps.GetPackage("main")
			require.True(t, ok)
			require.Equal(t, tc.wantCount, p.FuncCount())
			if tc.wantCount > 0 {
				fn, ok := p.GetFunction(100)
				require.True(t, ok)
				require.Equal(t, tc.wantSize, fn.CodeSize)
				require.Equal(t, tc.wantRegions, slices.Collect(fn.CodeRegions))
			}
		})
	}
}
