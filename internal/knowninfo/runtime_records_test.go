package knowninfo

import (
	"encoding/binary"
	"errors"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

const recordImageBase = 0x10000

// recordImage is a small data image. Offsets are relative to recordImageBase.
type recordImage struct {
	*runtimeRecordReader
	mem []byte
}

func newRecordImage(ptr uint64, order binary.ByteOrder, minor int, funcs map[uint64]*entity.Package) *recordImage {
	m := &recordImage{mem: make([]byte, 0x2000)}
	m.runtimeRecordReader = &runtimeRecordReader{
		read: func(addr, size uint64) ([]byte, error) {
			if addr < recordImageBase || addr+size > recordImageBase+uint64(len(m.mem)) {
				return nil, errors.New("out of range")
			}
			return m.mem[addr-recordImageBase:][:size], nil
		},
		resolve: func(raw, _ uint64) uint64 { return raw },
		valid:   func(_, _ uint64) bool { return true },
		funcPC:  directFuncPC, funcs: funcs,
		order: order, ptr: ptr, limit: 0x2000, minor: minor,
	}
	return m
}

func (m *recordImage) words(off uint64, values ...uint64) {
	for i, v := range values {
		b := m.mem[off+uint64(i)*m.ptr:]
		if m.ptr == 8 {
			m.order.PutUint64(b, v)
		} else {
			m.order.PutUint32(b, uint32(v))
		}
	}
}

func (m *recordImage) task(off uint64, state, count uint32, pcs ...uint64) {
	m.order.PutUint32(m.mem[off:], state)
	m.order.PutUint32(m.mem[off+4:], count)
	m.words(off+8, pcs...)
}

type recordType struct {
	size, ptrBytes, equal, gcData uint64
	flag, kind                    byte
}

func (m *recordImage) typ(off uint64, t recordType, body ...uint64) {
	m.words(off, t.size, t.ptrBytes)
	m.mem[off+2*m.ptr+4], m.mem[off+2*m.ptr+7] = t.flag, t.kind
	m.words(off+2*m.ptr+8, t.equal, t.gcData)
	m.words(off+4*m.ptr+16, body...)
}

func TestRuntimeRecordInitTasks(t *testing.T) {
	a, b := entity.NewPackage(), entity.NewPackage()
	funcs := map[uint64]*entity.Package{0x100: a, 0x200: a, 0x300: b}
	const first, mixed = recordImageBase + 0x100, recordImageBase + 0x140

	for _, arch := range []struct {
		ptr   uint64
		order binary.ByteOrder
	}{{8, binary.LittleEndian}, {4, binary.LittleEndian}, {4, binary.BigEndian}} {
		valid := func() *recordImage {
			m := newRecordImage(arch.ptr, arch.order, 27, funcs)
			m.words(0, first, mixed)
			m.task(0x100, 0, 2, 0x100, 0x200)
			m.task(0x140, 0, 2, 0x100, 0x300)
			return m
		}
		want := []runtimeRecord{{addr: first, size: 8 + 2*arch.ptr, pkg: a}}
		records, complete := valid().initTasks(recordImageBase, 2)
		require.True(t, complete)
		require.Equal(t, want, records, "a task with functions of two packages has no owner")

		for name, corrupt := range map[string]func(m *recordImage){
			"started":          func(m *recordImage) { m.task(0x140, 1, 1, 0x300) },
			"empty":            func(m *recordImage) { m.task(0x140, 0, 0) },
			"huge count":       func(m *recordImage) { m.task(0x140, 0, math.MaxUint32, 0x300) },
			"unknown function": func(m *recordImage) { m.task(0x140, 0, 1, 0x301) },
			"duplicate":        func(m *recordImage) { m.words(arch.ptr, first) },
			"nil task":         func(m *recordImage) { m.words(arch.ptr, 0) },
			"out of range":     func(m *recordImage) { m.words(arch.ptr, 0x90000) },
		} {
			m := valid()
			corrupt(m)
			records, complete = m.initTasks(recordImageBase, 2)
			assert.False(t, complete, name)
			assert.Equal(t, want, records, name)
		}
		for _, count := range []uint64{0, 0x2000, math.MaxUint64} {
			records, complete = valid().initTasks(recordImageBase, count)
			assert.False(t, complete)
			assert.Empty(t, records)
		}
	}
}

func TestRuntimeRecordFuncDescriptors(t *testing.T) {
	a, b := entity.NewPackage(), entity.NewPackage()
	m := newRecordImage(8, binary.LittleEndian, 27, map[uint64]*entity.Package{0x100: a, 0x200: a, 0x300: b, 0x400: nil})
	m.words(0, 0x100, 0x200, 0x300, 0x999, 0x400, 0x300)
	// The incomplete last word is ignored.
	require.Equal(t, []runtimeRecord{
		{addr: recordImageBase, size: 16, pkg: a},
		{addr: recordImageBase + 16, size: 8, pkg: b},
		{addr: recordImageBase + 40, size: 8, pkg: b},
	}, m.funcDescriptors(recordImageBase, 52))
	require.Empty(t, m.funcDescriptors(recordImageBase+0x1ff0, 0x100))
}

func TestRuntimeRecordTypeMasks(t *testing.T) {
	a, b := entity.NewPackage(), entity.NewPackage()
	const mask, equal = recordImageBase + 0x1000, recordImageBase + 0x1100
	types := []runtimeType{{recordImageBase, a}, {recordImageBase + 0x100, a}, {recordImageBase + 0x200, b}}
	for _, ptr := range []uint64{4, 8} {
		load := func(minor int, last recordType) ([]runtimeRecord, []runtimeRecord) {
			m := newRecordImage(ptr, binary.LittleEndian, minor, map[uint64]*entity.Package{0x100: b})
			m.words(0x1100, 0x100)
			m.mem[0x1000] = 0b101
			shared := recordType{size: 4 * ptr, ptrBytes: 3 * ptr, gcData: mask, equal: equal}
			m.typ(0, shared)
			m.typ(0x100, shared)
			m.typ(0x200, last)
			return m.typeRecords(types)
		}
		good := recordType{size: 3 * ptr, ptrBytes: 3 * ptr, gcData: mask}
		one := []runtimeRecord{{mask, ptr, a}}
		both := []runtimeRecord{{mask, ptr, a}, {mask, ptr, b}}

		masks, descriptors := load(27, good)
		require.Equal(t, both, masks, "one claim per package")
		require.Equal(t, []runtimeRecord{{equal, ptr, b}}, descriptors)

		// The same bits mean different things before and after Go 1.24.
		program, onDemand := good, good
		program.kind, onDemand.flag = kindGCProg, tflagGCMaskOnDemand
		for _, tt := range []struct {
			minor int
			typ   recordType
			want  []runtimeRecord
		}{{23, program, one}, {24, program, both}, {23, onDemand, both}, {24, onDemand, one}} {
			masks, _ = load(tt.minor, tt.typ)
			assert.Equal(t, tt.want, masks, "go1.%d", tt.minor)
		}

		for name, change := range map[string]func(r *recordType){
			"last bit clear":  func(r *recordType) { r.ptrBytes = 2 * ptr },
			"bits after last": func(r *recordType) { r.ptrBytes = ptr },
			"pointers > size": func(r *recordType) { r.size = 2 * ptr },
			"unaligned bytes": func(r *recordType) { r.ptrBytes-- },
			"no pointers":     func(r *recordType) { r.ptrBytes = 0 },
			"nil mask":        func(r *recordType) { r.gcData = 0 },
			"unaligned mask":  func(r *recordType) { r.gcData++ },
			"out of range":    func(r *recordType) { r.gcData = 0x90000 },
			"huge":            func(r *recordType) { r.size, r.ptrBytes = 1<<31, 1<<31 },
		} {
			bad := good
			change(&bad)
			masks, _ = load(27, bad)
			assert.Equal(t, one, masks, name)
		}
	}
}

func TestRuntimeRecordMapStorage(t *testing.T) {
	pkg := entity.NewPackage()
	const (
		group, slots, slot = recordImageBase + 0x400, recordImageBase + 0x500, recordImageBase + 0x600
		fields, mask       = recordImageBase + 0x700, recordImageBase + 0x1000
	)
	for _, ptr := range []uint64{4, 8} {
		load := func(count uint64) []runtimeRecord {
			m := newRecordImage(ptr, binary.LittleEndian, 27, nil)
			m.typ(0, recordType{kind: typeKindMap}, recordImageBase, recordImageBase, group)
			m.typ(0x400, recordType{size: ptr, ptrBytes: ptr, gcData: mask, kind: typeKindStruct}, 0, fields, count)
			// ctrl is a listed type. slots leads to a slot type that refers back.
			m.words(0x700, 0, recordImageBase, 0, 0, slots, 0)
			m.typ(0x500, recordType{size: ptr, ptrBytes: ptr, gcData: mask + 0x10, kind: typeKindArray}, slot)
			m.typ(0x600, recordType{size: ptr, ptrBytes: ptr, gcData: mask + 0x20, kind: typeKindArray}, slots)
			m.mem[0x1000], m.mem[0x1010], m.mem[0x1020] = 1, 1, 1
			masks, _ := m.typeRecords([]runtimeType{{recordImageBase, pkg}})
			return masks
		}
		require.Equal(t, []runtimeRecord{{mask, ptr, pkg}, {mask + 0x10, ptr, pkg}, {mask + 0x20, ptr, pkg}}, load(2))
		require.Equal(t, []runtimeRecord{{mask, ptr, pkg}}, load(maxMapStorageFields+1), "not a compiler-made struct")
	}
}

func TestRuntimeRecordVersions(t *testing.T) {
	for name, want := range map[string]int{
		"go1.21": 21, "go1.27.0": 27, "go1.28rc1": 28, "go1.27.1 X:nogreenteagc": 27, "go1.26.2-custom": 26,
		"": 0, "devel": 0, "go2.1": 0,
	} {
		assert.Equal(t, want, goMinorVersion(name), name)
	}
	for minor, encoded := range map[int]uint64{24: 0x1234, 25: 0x1234 << 16, 27: 0x1234 << 16, 28: 1<<63 | 0x1234<<16} {
		pc, ok := wasmFuncPC(minor)(encoded)
		assert.True(t, ok)
		assert.Equal(t, uint64(0x1234), pc, "go1.%d", minor)
	}
	_, ok := wasmFuncPC(27)(0x1234<<16 | 1)
	assert.False(t, ok, "a block inside a function is not a function value")
	_, ok = wasmFuncPC(28)(0x1234 << 16)
	assert.False(t, ok, "Go 1.28 sets the top bit")
}

func TestRuntimeTypesShadowedByDwarf(t *testing.T) {
	k := newMetadataAliasInfo()
	p, q := entity.NewPackage(), entity.NewPackage()
	p.Name, q.Name = "p", "q"
	for _, size := range []uint64{8, 16} {
		require.NotNil(t, k.KnownAddr.InsertSymbol(entity.NewSymbol("type:T", 0x1000, size, entity.AddrTypeData), p, entity.AddrSourceTyp))
	}
	require.NotNil(t, k.KnownAddr.InsertSymbolFromDWARF(entity.NewSymbol("other", 0x1000, 16, entity.AddrTypeData), q))
	require.Equal(t, entity.AddrSourceDwarf, k.KnownAddr.SymbolAddrSpace[0x1000].SourceType)
	require.Equal(t, []runtimeType{{addr: 0x1000, pkg: p}}, k.runtimeTypes())
}

func TestRuntimeDescriptorSectionOrder(t *testing.T) {
	p := entity.NewPackage()
	m := newRecordImage(8, binary.LittleEndian, 27, map[uint64]*entity.Package{0x123: p})
	m.words(0, 0x123, 0x123)
	sections := map[string]*entity.Section{
		"b":        {Name: "__go_func", Addr: recordImageBase + 8, Size: 8, FileSize: 8},
		"a":        {Name: ".go.func", Addr: recordImageBase, Size: 8, FileSize: 8},
		"overflow": {Name: ".go.func", Addr: math.MaxUint64 - 4, Size: 8, FileSize: 8},
		"empty":    {Name: ".go.func", Addr: 1, Size: 8},
	}
	require.Equal(t, []runtimeRecord{{addr: recordImageBase, size: 8, pkg: p}}, m.sectionDescriptors(sections, nil))
}
