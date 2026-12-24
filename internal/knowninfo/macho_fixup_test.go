package knowninfo

import (
	"bytes"
	"debug/dwarf"
	"encoding/binary"
	"sync"
	"testing"

	"github.com/ZxillyFork/gore"
	"github.com/blacktop/go-macho"
	"github.com/blacktop/go-macho/types"
	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
)

type aggregateMemory struct {
	wrapper.RawFileWrapper
	data []byte
}

func (m aggregateMemory) GoArch() string { return "amd64" }
func (m aggregateMemory) ReadAddr(addr, size uint64) ([]byte, error) {
	if addr < 0x1000 || addr-0x1000+size > uint64(len(m.data)) {
		return nil, wrapper.ErrAddrNotFound
	}
	return m.data[addr-0x1000 : addr-0x1000+size], nil
}

func TestDWARFVariableWithCorruptStringAndRelocatedSibling(t *testing.T) {
	// A DWARF 4 CU containing uint8, int, *uint8, string, and a pair of strings.
	abbrev := []byte{
		1, 0x11, 1, 0, 0,
		2, 0x24, 0, 3, 8, 0x0b, 0x0b, 0x3e, 0x0b, 0, 0,
		3, 0x0f, 0, 0x49, 0x13, 0, 0,
		4, 0x13, 1, 3, 8, 0x0b, 0x0b, 0, 0,
		5, 0x0d, 0, 3, 8, 0x49, 0x13, 0x38, 0x0b, 0, 0, 0,
	}
	info := []byte{0, 0, 0, 0, 4, 0, 0, 0, 0, 0, 8, 1}
	base := func(name string, size, encoding byte) uint32 {
		off := uint32(len(info))
		info = append(info, 2)
		info = append(info, name...)
		info = append(info, 0, size, encoding)
		return off
	}
	u8 := base("uint8", 1, 7)
	i64 := base("int", 8, 5)
	ptr := uint32(len(info))
	info = binary.LittleEndian.AppendUint32(append(info, 3), u8)
	pair := func(name string, width byte, a, b string, first, second uint32) uint32 {
		off := uint32(len(info))
		info = append(info, 4)
		info = append(info, name...)
		info = append(info, 0, 2*width, 5)
		info = append(info, a...)
		info = binary.LittleEndian.AppendUint32(append(info, 0), first)
		info = append(info, 0, 5)
		info = append(info, b...)
		info = binary.LittleEndian.AppendUint32(append(info, 0), second)
		info = append(info, width, 0)
		return off
	}
	str := pair("string", 8, "str", "len", ptr, i64)
	root := pair("Pair", 16, "bad", "good", str, str)
	info = append(info, 0)
	binary.LittleEndian.PutUint32(info, uint32(len(info)-4))
	d, err := dwarf.New(abbrev, nil, nil, info, nil, nil, nil, nil)
	require.NoError(t, err)
	entry := &dwarf.Entry{Tag: dwarf.TagVariable, Field: []dwarf.Field{
		{Attr: dwarf.AttrType, Val: dwarf.Offset(root)},
		{Attr: dwarf.AttrName, Val: "main.Pair"},
		{Attr: dwarf.AttrLocation, Val: binary.LittleEndian.AppendUint64([]byte{3}, 0x1000)},
	}}
	data := make([]byte, 128)
	binary.LittleEndian.PutUint64(data[8:], ^uint64(0))
	binary.LittleEndian.PutUint64(data[16:], 0x30)
	binary.LittleEndian.PutUint64(data[24:], 4)
	store := entity.NewStore()
	store.Sections[".data"] = &entity.Section{Addr: 0x1000, Size: 128, FileSize: 128, ContentType: entity.SectionContentData}
	store.BuildCache()
	k := &KnownInfo{Wrapper: aggregateMemory{data: data}, Sects: store, Size: 128, KnownAddr: entity.NewKnownAddr(store)}
	k.runtime.md = fixtureModule{}
	pkg := entity.NewPackage()
	k.AddDwarfVariable(entry, d, pkg, 8, true)
	require.Len(t, pkg.Symbols, 2)
	require.Equal(t, "main.Pair", pkg.Symbols[0].Name)
	require.Equal(t, uint64(32), pkg.Symbols[0].Size)
	require.Equal(t, "main.Pair.good.string", pkg.Symbols[1].Name)
	require.Equal(t, uint64(0x1040), pkg.Symbols[1].Addr)
}

type fixtureModule struct{ gore.Moduledata }

func (fixtureModule) ResolvePointer(raw, slot uint64) uint64 { return raw + slot }
func (fixtureModule) Data() gore.ModuleDataSection {
	return gore.ModuleDataSection{Address: 1<<32 | 0x300, Length: 8}
}
func (fixtureModule) Bss() gore.ModuleDataSection {
	return gore.ModuleDataSection{Address: 1<<32 | 0x400, Length: 8}
}
func (fixtureModule) Types() gore.ModuleDataSection {
	return gore.ModuleDataSection{Address: 1<<32 | 0x500}
}

func TestMachOModuleResolution(t *testing.T) {
	const base = 1 << 32
	const next = 1 << 51
	k := &KnownInfo{Wrapper: wrapper.NewMachoWrapper(&macho.File{}), PClnTabAddr: base + 0x200}
	k.runtime.md = fixtureModule{}
	require.Equal(t, uint64(0x1234), k.ResolveDataPointer(0x34, 0x1200))

	// A non-leading moduledata record, with fixup bits on every pointer.
	buf := make([]byte, 1024)
	for i, target := range map[int]uint64{0: 0x200, 26: 0x300, 27: 0x308, 28: 0x400, 35: 0x600, 36: 0x700, 37: 0x500, 56: 0x800} {
		binary.LittleEndian.PutUint64(buf[136+i*8:], next|target)
	}
	binary.LittleEndian.PutUint64(buf[136+57*8:], 3)
	binary.LittleEndian.PutUint64(buf[136+58*8:], 3)
	var header bytes.Buffer
	for _, v := range []any{
		[8]uint32{0xfeedfacf, uint32(types.CPUAmd64), 3, 2, 2, 88},
		types.Segment64{LoadCmd: types.LC_SEGMENT_64, Len: 72, Name: [16]byte{'_', '_', 'T', 'E', 'X', 'T'}, Addr: base, Memsz: 4096, Filesz: 1024},
		[4]uint32{uint32(types.LC_DYLD_CHAINED_FIXUPS), 16, 896, 60},
	} {
		require.NoError(t, binary.Write(&header, binary.LittleEndian, v))
	}
	copy(buf, header.Bytes())
	// starts offset 28, single segment at +8, PTR_64_OFFSET, one page.
	copy(buf[896:], []byte{4: 28, 28: 1, 32: 8, 36: 24, 41: 16, 42: 6, 56: 1, 58: 136})
	f, err := macho.NewFile(bytes.NewReader(buf))
	require.NoError(t, err)
	w := wrapper.NewMachoWrapper(f)
	k.Wrapper = w
	k.Sects = entity.NewStore()
	k.Sects.Sections[".go.module"] = &entity.Section{Addr: base + 128, Size: 640, FileSize: 640}
	k.runtime.md = nil
	require.Equal(t, k.PClnTabAddr, k.ResolveDataPointer(next|0x200, base+136))
	k.runtime.md = fixtureModule{}
	k.scanModuleData(8, binary.LittleEndian, 35, 56)
	fields, ok := k.RuntimeData()
	require.True(t, ok)
	require.Equal(t, uint64(base+0x600), fields.GCData)
	require.Equal(t, uint64(base+0x800), fields.InitTasks)
	require.Equal(t, uint64(3), fields.InitTasksLen)
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			for range 1000 {
				if k.ResolveDataPointer(next|0x200, base+136) != k.PClnTabAddr || w.SlidePointer(next|0x200) != k.PClnTabAddr {
					t.Error("inconsistent pcHeader")
					return
				}
			}
		})
	}
	wg.Wait()
}
