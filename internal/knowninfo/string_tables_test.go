package knowninfo

import (
	"encoding/binary"
	"errors"
	"testing"

	"github.com/ZxillyFork/gore"
	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

const (
	stringTableTestBase = 0x1000
	stringTableTestText = 0x9000
)

// newStringTableTest places data at stringTableTestBase. Addresses from
// stringTableTestText up to 0xa000 are the only valid string contents.
func newStringTableTest(mask []byte, data ...uint64) *stringTableCollector {
	mem := make([]byte, 8*len(data))
	for i, v := range data {
		binary.LittleEndian.PutUint64(mem[8*i:], v)
	}
	return &stringTableCollector{
		stringTableReader: stringTableReader{
			base: stringTableTestBase, mask: mask,
			read: func(addr, size uint64) ([]byte, error) {
				if addr < stringTableTestBase || addr-stringTableTestBase+size > uint64(len(mem)) {
					return nil, errors.New("out of range")
				}
				return mem[addr-stringTableTestBase:][:size], nil
			},
			resolve:    func(raw, _ uint64) uint64 { return raw },
			isString:   func(addr, size uint64) bool { return addr >= stringTableTestText && addr+size <= 0xa000 },
			isReadOnly: func(addr, size uint64) bool { return addr >= stringTableTestText && addr+size <= 0xa000 },
		},
		budget: 1 << 10,
	}
}

func stringTableClaim(fn *entity.Function, source entity.AddrSourceType, addr, size uint64) entity.AddrValue {
	return entity.AddrValue{AddrPos: entity.AddrPos{Addr: addr, Size: size, Type: entity.AddrTypeData}, Function: fn, SourceType: source}
}

func stringTableReads(c *stringTableCollector, fn *entity.Function, slots ...uint64) {
	for _, slot := range slots {
		c.observe(stringTableClaim(fn, entity.AddrSourceStaticRead, slot, 8))
	}
}

func TestStringTablesGlobal(t *testing.T) {
	const h, text = uint64(stringTableTestBase), uint64(stringTableTestText)
	a, b := &entity.Function{Name: "a"}, &entity.Function{Name: "b"}
	want := []stringTableRange{{text, 5}}
	for name, tc := range map[string]struct {
		mask  []byte
		data  []uint64
		visit func(*stringTableCollector)
		uses  int
	}{
		"both words":      {[]byte{1, 0}, []uint64{text, 5}, func(c *stringTableCollector) { stringTableReads(c, a, h, h+8) }, 1},
		"one wide load":   {[]byte{1, 0}, []uint64{text, 5}, func(c *stringTableCollector) { c.observe(stringTableClaim(a, entity.AddrSourceStaticRead, h, 16)) }, 1},
		"two readers":     {[]byte{1, 0}, []uint64{text, 5}, func(c *stringTableCollector) { stringTableReads(c, a, h, h+8); stringTableReads(c, b, h, h+8) }, 2},
		"split readers":   {[]byte{1, 0}, []uint64{text, 5}, func(c *stringTableCollector) { stringTableReads(c, a, h); stringTableReads(c, b, h+8) }, 0},
		"pointer only":    {[]byte{1, 0}, []uint64{text, 5}, func(c *stringTableCollector) { stringTableReads(c, a, h) }, 0},
		"bulk copy":       {[]byte{1, 0, 0, 0}, []uint64{text, 5, 0, 0}, func(c *stringTableCollector) { c.observe(stringTableClaim(a, entity.AddrSourceStaticRead, h, 32)) }, 0},
		"two integers":    {[]byte{0, 0}, []uint64{text, 5}, func(c *stringTableCollector) { stringTableReads(c, a, h, h+8) }, 0},
		"interface":       {[]byte{0, 1}, []uint64{text, 5}, func(c *stringTableCollector) { stringTableReads(c, a, h, h+8) }, 0},
		"writable target": {[]byte{1, 0}, []uint64{h, 5}, func(c *stringTableCollector) { stringTableReads(c, a, h, h+8) }, 0},
		"empty":           {[]byte{1, 0}, []uint64{text, 0}, func(c *stringTableCollector) { stringTableReads(c, a, h, h+8) }, 0},
		"overflow":        {[]byte{1, 0}, []uint64{text, ^uint64(0)}, func(c *stringTableCollector) { stringTableReads(c, a, h, h+8) }, 0},
		"past contents":   {[]byte{1, 0}, []uint64{text, 0x1001}, func(c *stringTableCollector) { stringTableReads(c, a, h, h+8) }, 0},
		"no mask":         {nil, []uint64{text, 5}, func(c *stringTableCollector) { stringTableReads(c, a, h, h+8) }, 0},
	} {
		t.Run(name, func(t *testing.T) {
			c := newStringTableTest(tc.mask, tc.data...)
			tc.visit(c)
			c.flush()
			require.Len(t, c.uses, tc.uses)
			for _, use := range c.uses {
				require.Zero(t, use.table)
				require.Equal(t, want, use.strings)
				require.Equal(t, entity.AddrSourceDisasm, use.source)
			}
		})
	}
}

func TestStringTablesSlice(t *testing.T) {
	const h, text = uint64(stringTableTestBase), uint64(stringTableTestText)
	const array = h + 24
	fn := &entity.Function{Name: "f"}
	pair := []byte{1, 0, 0, 1, 0, 1, 0, 1, 0, 1, 0}
	pairData := []uint64{array, 2, 2, text, 3, text + 3, 4, text + 7, 5, text + 12, 6}
	valid := []stringTableRange{{text, 3}, {text + 3, 4}}
	for name, tc := range map[string]struct {
		mask     []byte
		data     []uint64
		array    stringTableRange // static_array evidence
		strings  []stringTableRange
		unproven int
	}{
		"indexed": {pair[:7], pairData[:7], stringTableRange{array, 32}, valid, 0},
		"empty element": {
			pair[:7],
			[]uint64{array, 2, 2, 0, 0, text + 3, 4},
			stringTableRange{array, 32},
			valid[1:], 0,
		},
		// The header alone, as in a range loop, does not reveal the stride.
		"header only": {pair[:7], pairData[:7], stringTableRange{}, nil, 1},
		// []struct{a, b string} of two elements passes every per-word check.
		"struct of strings": {pair, pairData, stringTableRange{array, 64}, nil, 1},
		// []struct{s string; n int} with a single element.
		"string and integer": {
			[]byte{1, 0, 0, 1, 0, 0},
			[]uint64{array, 1, 1, text, 3, 9},
			stringTableRange{array, 24},
			nil, 1,
		},
		// struct{p *[2]string; a, b int}{&names, 1, 1} is not a slice of one.
		"pointer and equal integers": {
			pair[:7],
			[]uint64{array, 1, 1, text, 3, text + 3, 4},
			stringTableRange{array, 32},
			nil, 1,
		},
		"length and capacity differ": {pair[:7], []uint64{array, 2, 3, text, 3, text + 3, 4}, stringTableRange{array, 32}, nil, 0},
		"pointer without length":     {pair[:7], []uint64{array, 2, 2, text, 3, text + 3, 0}, stringTableRange{array, 32}, nil, 0},
		"length without pointer":     {pair[:7], []uint64{array, 2, 2, text, 3, 0, 4}, stringTableRange{array, 32}, nil, 0},
		"writable element":           {pair[:7], []uint64{array, 2, 2, text, 3, h, 4}, stringTableRange{array, 32}, nil, 0},
		"element mask": {
			[]byte{1, 0, 0, 1, 0, 0, 0},
			pairData[:7],
			stringTableRange{array, 32},
			nil, 0,
		},
		"capacity is a pointer": {
			[]byte{1, 0, 1, 1, 0, 1, 0},
			pairData[:7],
			stringTableRange{array, 32},
			nil, 0,
		},
		"past data":      {pair[:7], []uint64{array, 3, 3, text, 3, text + 3, 4}, stringTableRange{array, 48}, nil, 0},
		"count overflow": {pair[:7], []uint64{array, 1 << 60, 1 << 60, text, 3, text + 3, 4}, stringTableRange{array, 0}, nil, 0},
		"misaligned":     {pair[:7], []uint64{array + 4, 1, 1, text, 3, text + 3, 4}, stringTableRange{array + 4, 16}, nil, 0},
	} {
		t.Run(name, func(t *testing.T) {
			c := newStringTableTest(tc.mask, tc.data...)
			stringTableReads(c, fn, h, h+8)
			if tc.array.size != 0 {
				c.observe(stringTableClaim(fn, entity.AddrSourceStaticArray, tc.array.addr, tc.array.size))
			}
			c.flush()
			require.Equal(t, tc.unproven, c.unproven)
			if tc.strings == nil {
				require.Empty(t, c.uses)
				return
			}
			require.Equal(t, []stringTableUse{{fn, stringTableRange{array, 32}, tc.strings, entity.AddrSourceStaticArray}}, c.uses)
		})
	}
}

func TestStringTablesEvidenceIsPerFunction(t *testing.T) {
	const h, text = uint64(stringTableTestBase), uint64(stringTableTestText)
	data := []uint64{h + 24, 2, 2, text, 3, text + 3, 4}
	a, b := &entity.Function{Name: "a"}, &entity.Function{Name: "b"}
	build := func() *stringTableCollector {
		c := newStringTableTest([]byte{1, 0, 0, 1, 0, 1, 0}, data...)
		stringTableReads(c, a, h, h+8)
		c.observe(stringTableClaim(a, entity.AddrSourceStaticArray, h+24, 32))
		return c
	}
	// Indexing in one function does not prove what another function does.
	c := build()
	stringTableReads(c, b, h, h+8)
	c.flush()
	require.Len(t, c.uses, 1)
	require.Equal(t, a, c.uses[0].fn)
	require.Equal(t, 1, c.unproven)

	c = build()
	c.budget = 2
	c.flush()
	require.Empty(t, c.uses)
	require.Equal(t, 1, c.truncated)
}

func TestTableElementOutsideStringRange(t *testing.T) {
	for _, size := range []uint64{1, 2, 8, 1024} {
		c := newStringTableTest([]byte{1, 0}, stringTableTestText, size)
		c.isString = func(uint64, uint64) bool { return false }
		_, ok := c.elements(stringTableRange{stringTableTestBase, 16})
		require.Equal(t, size == 1, ok)
	}
}

type stringRangeModule struct{ gore.Moduledata }

func (stringRangeModule) Types() gore.ModuleDataSection {
	return gore.ModuleDataSection{Address: 0x1007}
}

func (stringRangeModule) NoPtrData() gore.ModuleDataSection {
	return gore.ModuleDataSection{Address: 0x1006}
}
func (stringRangeModule) PCLNTab() gore.ModuleDataSection { return gore.ModuleDataSection{} }

func TestStringTableEmptyExcludedRanges(t *testing.T) {
	k := newMetadataAliasInfo()
	k.runtime.md = stringRangeModule{}
	k.PClnTabAddr = 0x1008
	for _, end := range []uint64{0x1003, 0x1004, 0x1005} {
		fields := RuntimeData{Data: 0x1004, Edata: end, BSS: 0x1004, Ebss: end}
		require.Equal(t, end <= 0x1004, k.stringTableReadOnly(fields, false)(0x1001, 9))
	}
}
