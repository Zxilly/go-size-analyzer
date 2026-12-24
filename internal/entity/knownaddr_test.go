package entity

import (
	"math"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRejectedTextDoesNotCreateSyntheticClaims(t *testing.T) {
	known := NewKnownAddr(testEvidenceStore())
	p := NewPackage()
	fn := &Function{Addr: 100, CodeSize: 8}
	p.AddFuncIfNotExists("bad.go", fn)
	known.InsertTextFromDWARF(100, 8, fn)
	require.Empty(t, slices.Collect(p.OwnAddresses))
	require.Empty(t, slices.Collect(p.OwnAddressValues))
	require.Empty(t, slices.Collect(fn.CodeRegions))
	known.InsertTextFromDWARF(2000, 4, fn)
	require.Equal(t, []AddrPos{{Addr: 2000, Size: 4, Type: AddrTypeText}}, slices.Collect(fn.CodeRegions))
}

func TestRejectedPclntabDoesNotClaimPendingDWARFRanges(t *testing.T) {
	known := NewKnownAddr(testEvidenceStore())
	p := NewPackage()
	fn := &Function{Addr: 100, CodeSize: 8}
	p.AddFuncIfNotExists("bad.go", fn)
	known.InsertTextFromPclnTab(100, 8, fn)
	// Registration can populate CodeRegions before the DWARF pass validates it.
	p.AddFuncIfNotExists("other.go", &Function{Addr: 100, Ranges: []AddrPos{{Addr: 2000, Size: 8}}})
	require.NotEmpty(t, slices.Collect(fn.CodeRegions))
	require.Empty(t, slices.Collect(p.OwnAddresses))
	require.Empty(t, slices.Collect(p.OwnAddressValues))
	known.InsertTextFromDWARF(2000, 8, fn)
	require.Len(t, slices.Collect(p.OwnAddresses), 1)
	require.Len(t, slices.Collect(p.OwnAddressValues), 1)
}

func TestSplitRangesExcludeRejectedDWARFText(t *testing.T) {
	for _, rejectFirst := range []bool{true, false} {
		known := NewKnownAddr(testEvidenceStore())
		p := NewPackage()
		fn := &Function{Addr: 2000, CodeSize: 8}
		p.AddFuncIfNotExists("f.go", fn)
		known.InsertTextFromPclnTab(2000, 8, fn)
		ranges := []AddrPos{{Addr: 2000, Size: 4}, {Addr: 2100, Size: 8}, {Addr: 100, Size: 8}}
		require.False(t, p.AddFuncIfNotExists("split.go", &Function{Addr: 2000, Ranges: ranges}))
		if rejectFirst {
			slices.Reverse(ranges)
		}
		for _, r := range ranges {
			known.InsertTextFromDWARF(r.Addr, r.Size, fn)
		}
		known.InsertTextFromDWARF(2200, 4, fn)
		require.Equal(t, []AddrPos{
			{Addr: 2000, Size: 8, Type: AddrTypeText}, {Addr: 2100, Size: 8, Type: AddrTypeText}, {Addr: 2200, Size: 4, Type: AddrTypeText},
		}, slices.Collect(fn.CodeRegions))
		require.Len(t, slices.Collect(p.OwnAddresses), 4)
		for a := range p.OwnAddressValues {
			require.NotEqual(t, uint64(100), a.Addr)
		}
	}
}

func TestSymbolCoverageIgnoresZeroSizedSymbols(t *testing.T) {
	for _, addr := range []uint64{0x1000, 0x1004, 0x100f} {
		for _, positive := range []uint64{0xfff, 0x1002} {
			known := NewKnownAddr(nil)
			known.SymbolAddrSpace.Insert(&Addr{AddrPos: &AddrPos{Addr: addr, Type: AddrTypeText}})
			known.BuildSymbolCoverage()
			require.Empty(t, known.SymbolCoverage)
			_, ok := known.SymbolCovHas(0x1000, 16)
			require.False(t, ok)
			known.SymbolAddrSpace.Insert(&Addr{AddrPos: &AddrPos{Addr: positive, Size: 2, Type: AddrTypeData}})
			known.BuildSymbolCoverage()
			require.Len(t, known.SymbolCoverage, 1)
			typ, ok := known.SymbolCovHas(0x1000, 16)
			require.True(t, ok)
			require.Equal(t, AddrTypeData, typ)
		}
	}
}

func TestDisasmCandidatesRespectEnclosingSymbolsAndBounds(t *testing.T) {
	store := NewStore()
	store.Sections["data"] = &Section{Addr: 100, Size: 1000, FileSize: 1000, ContentType: SectionContentData}
	store.BuildCache()
	known := NewKnownAddr(store)
	known.InsertSymbol(NewSymbol("outer", 100, 200, AddrTypeData), nil)
	known.InsertSymbol(NewSymbol("inner", 150, 10, AddrTypeData), nil)
	known.BuildSymbolCoverage()
	for _, tc := range []struct {
		name       string
		addr, size uint64
		accepted   bool
	}{
		{"inside enclosing symbol after alias", 200, 8, false},
		{"overlaps enclosing symbol tail", 299, 2, false},
		{"starts after enclosing symbol", 300, 8, true},
		{"empty", 400, 0, false},
		{"address overflow", 400, math.MaxUint64, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fn := &Function{}
			fn.Init()
			known.InsertDisasm(tc.addr, tc.size, fn)
			require.Equal(t, tc.accepted, len(fn.disasm) != 0)
		})
	}
}
