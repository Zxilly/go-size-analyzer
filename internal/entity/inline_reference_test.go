package entity

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRecordInlineReferenceRequiresExistingInstruction(t *testing.T) {
	physical, inlined := NewPackage(), NewPackage()
	physical.Name, inlined.Name = "host", "callee"
	fn := &Function{pkg: physical}
	fn.Init()
	store := NewStore()
	store.Sections["data"] = &Section{Addr: 100, Size: 100, FileSize: 100, ContentType: SectionContentData}
	store.BuildCache()
	known := NewKnownAddr(store)
	known.InsertDisasm(100, 8, fn, AddrSourceStaticCopy)
	known.InsertDisasm(100, 16, fn, AddrSourceStaticArray)
	known.InsertDisasm(100, 32, fn, AddrSourceDisasm)
	fn.RecordInlineReference(inlined, 100, 32) // heuristic
	fn.RecordInlineReference(inlined, 100, 9)  // no matching range
	fn.RecordInlineReference(inlined, 104, 4)
	fn.RecordInlineReference(physical, 100, 8)
	require.Empty(t, inlined.symbolAddrSpace)
	require.Empty(t, physical.symbolAddrSpace)
	fn.RecordInlineReference(inlined, 100, 8)
	fn.RecordInlineReference(inlined, 100, 8)
	var got []AddrValue
	for a := range inlined.OwnAddressValues {
		got = append(got, a)
	}
	require.Len(t, got, 1)
	require.Equal(t, AddrValue{
		AddrPos: AddrPos{Addr: 100, Size: 8, Type: AddrTypeData},
		Pkg:     inlined, Function: fn, SourceType: AddrSourceInline, Role: AddrRoleReference, Boundary: "instruction",
	}, got[0])
	require.Empty(t, inlined.Symbols)
	require.Len(t, fn.disasm.ToDirtyCoverage(), 3)
}
