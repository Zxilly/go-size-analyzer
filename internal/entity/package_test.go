package entity_test

import (
	"slices"
	"testing"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/stretchr/testify/require"
)

func TestPackagePrefersSizedSymbolsAndKeepsAddressEvidence(t *testing.T) {
	for _, size := range []uint64{8, 16} {
		for _, sizedFirst := range []bool{true, false} {
			p := entity.NewPackage()
			add := func(s *entity.Symbol) {
				p.AddSymbol(s, &entity.Addr{AddrPos: &entity.AddrPos{Addr: s.Addr, Size: s.Size, Type: s.Type}, Symbol: s, Boundary: s.Boundary})
			}
			sized := entity.NewSymbol("value", 100, size, entity.AddrTypeData)
			if sizedFirst {
				add(sized)
			}
			for _, addr := range []uint64{100, 200} {
				add(&entity.Symbol{Name: "value", Type: entity.AddrTypeData, Addr: addr, Boundary: "address"})
				if !sizedFirst && addr == 100 {
					require.Len(t, p.Symbols, 1)
				}
			}
			other := &entity.Symbol{Name: "value", Type: entity.AddrTypeText, Addr: 300, Boundary: "address"}
			add(other)
			if !sizedFirst {
				add(sized)
			}
			require.ElementsMatch(t, []*entity.Symbol{sized, other}, p.Symbols)
			require.Len(t, slices.Collect(p.SymbolAddresses), 4)
		}
	}
}

func TestPackageMergesSplitDWARFRangesIntoPclntabFunction(t *testing.T) {
	p := entity.NewPackage()
	fn := &entity.Function{Name: "f", FullName: "p.f", Addr: 100, CodeSize: 10, Source: entity.AddrSourceGoPclntab}
	require.True(t, p.AddFuncIfNotExists("original.go", fn))
	fn.MergeCodeRanges([]entity.AddrPos{{Addr: 102, Size: 5}, {Addr: 150}})
	require.Nil(t, fn.Ranges)
	dwarf := &entity.Function{Name: "other", Addr: 100, CodeSize: 30, Ranges: []entity.AddrPos{
		{Addr: 208, Size: 4}, {Addr: 100, Size: 8}, {Addr: 200, Size: 10}, {Addr: 212, Size: 4}, {Addr: 300},
	}}
	for range 2 {
		require.False(t, p.AddFuncIfNotExists("other.go", dwarf))
	}
	require.Len(t, p.Files, 1)
	require.Equal(t, "original.go", p.Files[0].FilePath)
	require.Same(t, fn, p.Files[0].Functions[0])
	require.Equal(t, "f", fn.Name)
	require.Equal(t, "p.f", fn.FullName)
	require.Equal(t, uint64(10), fn.CodeSize)
	require.Equal(t, []entity.AddrPos{
		{Addr: 100, Size: 10, Type: entity.AddrTypeText}, {Addr: 200, Size: 16, Type: entity.AddrTypeText},
	}, slices.Collect(fn.CodeRegions))
}

func TestPackageMergePreservesDistinctMethodAddresses(t *testing.T) {
	a, b := entity.NewPackage(), entity.NewPackage()
	a.Name = "example"
	b.Name = "example"
	require.True(t, a.AddFuncIfNotExists("types.go", &entity.Function{Name: "Read", Receiver: "A", Type: entity.FuncTypeMethod, Addr: 100, CodeSize: 10}))
	require.True(t, b.AddFuncIfNotExists("types.go", &entity.Function{Name: "Read", Receiver: "B", Type: entity.FuncTypeMethod, Addr: 200, CodeSize: 20}))
	a.Merge(b)
	require.Equal(t, 2, a.FuncCount())
	require.Equal(t, uint64(30), a.GetFunctionSizeRecursive())
	// DWARF and pclntab spell the same function differently; its address identifies it.
	require.False(t, a.AddFuncIfNotExists("other.go", &entity.Function{Name: "example.A.Read", Addr: 100, CodeSize: 10}))
	a.Merge(b)
	require.Len(t, a.Files, 1)
	require.Len(t, a.Files[0].Functions, 2)
	require.Equal(t, uint64(30), a.GetFunctionSizeRecursive())
}

func TestPackageKeepsSameNamedFunctionsInDifferentFiles(t *testing.T) {
	p := entity.NewPackage()
	require.True(t, p.AddFuncIfNotExists("a.c", &entity.Function{Name: "helper", Addr: 100, CodeSize: 10}))
	require.True(t, p.AddFuncIfNotExists("b.c", &entity.Function{Name: "helper", Addr: 200, CodeSize: 20}))
	require.Equal(t, 2, p.FuncCount())
}
