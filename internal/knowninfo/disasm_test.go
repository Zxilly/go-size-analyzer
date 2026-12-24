package knowninfo

import (
	"encoding/binary"
	"io"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
)

type referenceWrapper struct{ wrapper.RawFileWrapper }

func (referenceWrapper) GoArch() string { return "amd64" }

func (referenceWrapper) ReadAddr(addr, size uint64) ([]byte, error) {
	if addr != 0x220 || size != 16 {
		return nil, io.EOF
	}
	// A single string header inside a static array.
	b := binary.LittleEndian.AppendUint64(nil, 0x280)
	return binary.LittleEndian.AppendUint64(b, 3), nil
}

func TestNativeReferenceConsumer(t *testing.T) {
	store := entity.NewStore()
	store.Sections["data"] = &entity.Section{Addr: 0x100, Size: 0x300, FileSize: 0x300, ContentType: entity.SectionContentData}
	store.BuildCache()
	k := &KnownInfo{Wrapper: referenceWrapper{}, Sects: store, KnownAddr: entity.NewKnownAddr(store)}
	k.Deps = NewDependencies(k)
	e := disasm.NewDataExtractor(k.Wrapper, 0x400, store.IsData, &entity.AddrPos{Addr: 0x100, Size: 0x80})
	e.SetRuntimeCalls(nil, k.ResolveDataPointer)
	c := k.prepareNativeReferences(e)
	pkg := entity.NewPackage()
	fn := &entity.Function{Addr: 0x1000, CodeSize: 64}
	fn.Init()
	pkg.AddFuncIfNotExists("main.go", fn)
	k.dictionaries = &dictionaryFacts{callees: map[uint64]dictionaryCallee{0x2000: {pkg: pkg}}, seen: make(map[dictionaryUse]struct{})}
	k.interfaceTargets = []interfaceTarget{{slot: 0x1b8}, {slot: 0x200}}

	// Without descriptors or extra layout evidence, even a candidate
	// with an otherwise valid size cannot be attributed.
	refs := []disasm.PossibleStr{
		{Addr: 0x180, Size: 8, Helper: disasm.WBMove},
		{Addr: 0x120, Size: 4, Check: disasm.CheckStringData},
		{Addr: 0x190, Size: 8, Array: true, Check: disasm.CheckSliceTable},
		{Addr: ^uint64(0) - 4, Size: 8, Read: true},
		{Addr: 0x300, DictCallee: 0x2000},
	}
	before := slices.Clone(refs)
	c.consume(fn, refs)
	require.Equal(t, before, refs)
	require.Equal(t, 4, c.rejected)
	require.Zero(t, c.added)
	require.Equal(t, []dictionaryUse{{addr: 0x300, callee: 0x2000, pkg: pkg}}, k.dictionaries.uses)

	c.stringData = func(addr, size uint64) bool { return addr == 0x100 && size == 4 }
	c.consume(fn, []disasm.PossibleStr{
		{Addr: 0x100, Size: 4, Check: disasm.CheckStringData},
		{Addr: 0x120, Size: 4, Check: disasm.CheckStringData},
		{Addr: 0x1a0, Size: 8, Jump: true},
		{Addr: 0x1c0, Size: 8, Copy: true},
		{Addr: 0x208, Size: 8, Read: true},
		{Addr: 0x220, Size: 16, Array: true, StringElements: true},
	})
	require.Equal(t, 5, c.rejected)
	require.Equal(t, 5, c.added)
	require.Equal(t, []*entity.Package{pkg}, k.interfaceSlots[0x1b8], "copy of the interface data word")
	require.Equal(t, []*entity.Package{pkg}, k.interfaceSlots[0x200])
	got := make(map[uint64]entity.AddrSourceType)
	for a := range fn.InstructionReferences {
		got[a.Addr] = a.SourceType
	}
	require.Equal(t, map[uint64]entity.AddrSourceType{
		0x100: entity.AddrSourceDisasm,
		0x1a0: entity.AddrSourceJumpTable,
		0x1c0: entity.AddrSourceStaticCopy,
		0x208: entity.AddrSourceStaticRead,
		0x220: entity.AddrSourceStaticArray,
		0x280: entity.AddrSourceStaticArray,
	}, got)
}
