package knowninfo

import (
	"cmp"
	"encoding/binary"
	"log/slog"
	"slices"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

const (
	// The same table limit applies to string-key tables in disasm.
	stringTableMaxBytes = 1 << 20
	// Many functions can share one table. Bound the references they add.
	stringTableMaxRefs = 1 << 20
)

// CollectStringTables follows initialized string variables and string slices
// that instructions already read. It must run after Disasm. Each result is an
// additional reference by the reading function, never a definition.
//
// A slice header gives a count but no element size: []string and
// []struct{a, b string} have the same header, pointer mask and element
// contents. The backing array therefore needs an independent extent, from
// bounds-checked indexing in the same function, or from the loop of a function
// that receives the slice in a struct field; see fieldSliceTracer. The linker
// does not emit symbols for these arrays, so other uses are skipped.
func (k *KnownInfo) CollectStringTables() {
	if arch := k.Wrapper.GoArch(); arch != "amd64" && arch != "arm64" {
		return
	}
	fields, ok := k.RuntimeData()
	mask := k.DataMask()
	if !ok || k.runtime.md == nil || len(mask) == 0 || fields.Data%8 != 0 || fields.Edata < fields.Data || uint64(len(mask)) != (fields.Edata-fields.Data)/8 {
		return
	}
	c := &stringTableCollector{
		stringTableReader: stringTableReader{
			base: fields.Data, mask: mask,
			read: k.Wrapper.ReadAddr, resolve: k.ResolveDataPointer,
			isString:      k.stringTableTarget(fields, false),
			isReadOnly:    k.stringTableReadOnly(fields, true),
			sharedStrings: k.GoStringSymbol == nil && k.runtime.typePrefixEnd != 0,
		},
		budget: stringTableMaxRefs,
	}
	// Trie traversal order varies. Spend the shared decoding and header
	// budgets in address order so large inputs keep the same references.
	functions := slices.SortedFunc(k.Deps.Functions, func(a, b *entity.Function) int {
		if a.Addr != b.Addr {
			return cmp.Compare(a.Addr, b.Addr)
		}
		return cmp.Compare(a.FullName, b.FullName)
	})
	for _, fn := range functions {
		for ref := range fn.InstructionReferences {
			c.observe(entity.AddrValue{Function: fn, AddrPos: *ref.AddrPos, SourceType: ref.SourceType})
		}
		c.flush()
	}
	if k.VersionFlag.Meq118 { // both architectures pass arguments in registers
		c.followFields(k.newFieldSliceTracer(k.Wrapper.GoArch()))
	}
	// Publishing changes the evidence visited above, so it comes last.
	for _, use := range c.uses {
		if use.table.size != 0 {
			k.KnownAddr.InsertDisasm(use.table.addr, use.table.size, use.fn, entity.AddrSourceStaticArray)
		}
		for _, s := range use.strings {
			k.KnownAddr.InsertDisasm(s.addr, s.size, use.fn, use.source)
		}
	}
	slog.Info("String tables analyzed", "uses", len(c.uses), "fields", c.fields, "unproven", c.unproven, "truncated", c.truncated)
}

// stringTableTarget accepts only read-only bytes that can be string contents.
// Section order differs between formats, so writable data and metadata are
// excluded by range.
func (k *KnownInfo) stringTableTarget(fields RuntimeData, proven bool) func(addr, size uint64) bool {
	if s := k.GoStringSymbol; s != nil {
		return func(addr, size uint64) bool {
			return addr >= s.Addr && size <= s.Size && addr-s.Addr <= s.Size-size && k.Sects.IsData(addr, size)
		}
	}
	return k.stringTableReadOnly(fields, proven)
}

// stringTableReadOnly excludes writable data and metadata by range.
func (k *KnownInfo) stringTableReadOnly(fields RuntimeData, proven bool) func(addr, size uint64) bool {
	md := k.runtime.md
	types := md.Types()
	// Only independently bounded substrings and tables may use the
	// shared section. A pair of adjacent words alone is insufficient.
	prefix := types.Length
	if end := k.runtime.typePrefixEnd; proven && end > types.Address && end-types.Address < types.Length {
		prefix = end - types.Address
	}
	excluded := []stringTableRange{{fields.Data, fields.Edata - fields.Data}, {fields.BSS, fields.Ebss - fields.BSS}}
	excluded = append(excluded,
		stringTableRange{md.NoPtrData().Address, md.NoPtrData().Length},
		stringTableRange{types.Address, prefix},
		stringTableRange{k.PClnTabAddr, md.PCLNTab().Length})
	// External linking can add writable C data next to the Go variables.
	writable := k.Sects.FindSection(fields.Data, 1)
	return func(addr, size uint64) bool {
		if !k.Sects.IsData(addr, size) || writable != nil && k.Sects.FindSection(addr, size) == writable {
			return false
		}
		for _, r := range excluded {
			if addr < r.addr+r.size && r.addr < addr+size {
				return false
			}
		}
		if prefix < types.Length && addr >= types.Address && addr-types.Address < types.Length {
			if size > types.Length-(addr-types.Address) {
				return false
			}
			if _, overlap := k.KnownAddr.SymbolCovHas(addr, size); overlap {
				return false
			}
		}
		return !k.stringTableDescriptor(addr)
	}
}

// stringTableDescriptor recognizes function values and interface tables. A
// struct{f func(); n int} otherwise has the shape of a string: the pointer
// also leads to read-only data.
func (k *KnownInfo) stringTableDescriptor(addr uint64) bool {
	if addr%8 != 0 || !k.Sects.IsData(addr, 8) {
		return false
	}
	buf, err := k.Wrapper.ReadAddr(addr, 8)
	if err != nil || len(buf) != 8 {
		return true
	}
	raw := binary.LittleEndian.Uint64(buf)
	if raw == 0 {
		return false
	}
	target := k.ResolveDataPointer(raw, addr)
	types := k.runtime.md.Types()
	return k.Sects.IsText(target, 1) || target >= types.Address && target-types.Address < types.Length
}

type stringTableRange struct{ addr, size uint64 }

// stringTableReader decodes candidates in the pointer-bearing data segment.
type stringTableReader struct {
	base     uint64
	mask     []byte // one byte per word, 1 for pointers
	read     func(addr, size uint64) ([]byte, error)
	resolve  func(raw, slot uint64) uint64
	isString func(addr, size uint64) bool
	// isReadOnly applies to tables with a proven extent. The linker merges short
	// strings with equal read-only data, such as GC masks outside go:string.
	isReadOnly    func(addr, size uint64) bool
	sharedStrings bool
}

// shape compares the GC mask at a slot with the expected pointer words.
func (r *stringTableReader) shape(slot uint64, want ...byte) bool {
	if slot < r.base || (slot-r.base)%8 != 0 {
		return false
	}
	i, n := (slot-r.base)/8, uint64(len(r.mask))
	return i < n && uint64(len(want)) <= n-i && slices.Equal(r.mask[i:i+uint64(len(want))], want)
}

// words is only called for slots already checked against the mask.
func (r *stringTableReader) words(slot, count uint64) []byte {
	buf, err := r.read(slot, count*8)
	if err != nil || uint64(len(buf)) != count*8 {
		return nil
	}
	return buf
}

// text decodes one non-empty string header, including non-UTF-8 contents.
func (r *stringTableReader) text(buf []byte, slot uint64) (stringTableRange, bool) {
	return r.stringAt(buf, slot, r.isString)
}

func (r *stringTableReader) stringAt(buf []byte, slot uint64, valid func(addr, size uint64) bool) (stringTableRange, bool) {
	raw, size := binary.LittleEndian.Uint64(buf), binary.LittleEndian.Uint64(buf[8:])
	if raw == 0 || size == 0 {
		return stringTableRange{}, false
	}
	addr := r.resolve(raw, slot)
	if addr == 0 || size > ^uint64(0)-addr || !valid(addr, size) {
		return stringTableRange{}, false
	}
	return stringTableRange{addr, size}, true
}

// slice decodes a full static slice header. The returned size assumes string
// elements and must agree with an independent extent before use.
func (r *stringTableReader) slice(slot uint64) (stringTableRange, bool) {
	var none stringTableRange
	if !r.shape(slot, 1, 0, 0) {
		return none, false
	}
	buf := r.words(slot, 3)
	if buf == nil {
		return none, false
	}
	u := binary.LittleEndian.Uint64
	raw, count := u(buf), u(buf[8:])
	if raw == 0 || count == 0 || count != u(buf[16:]) || count > stringTableMaxBytes/16 {
		return none, false
	}
	addr := r.resolve(raw, slot)
	if addr < r.base || (addr-r.base)%8 != 0 {
		return none, false
	}
	if i, n := (addr-r.base)/8, uint64(len(r.mask)); i >= n || 2*count > n-i {
		return none, false
	}
	return stringTableRange{addr, 16 * count}, true
}

// The linker can reuse one byte of another read-only object for a single
// character. A larger length outside a known go:string.* range could instead
// be an unrelated count in a pointer/integer pair.
func (r *stringTableReader) tableTarget(addr, size uint64) bool {
	return r.isString(addr, size) || (size == 1 || r.sharedStrings) && r.isReadOnly(addr, size)
}

// elements validates every element before returning any of them.
func (r *stringTableReader) elements(table stringTableRange) ([]stringTableRange, bool) {
	start := (table.addr - r.base) / 8
	for i, bit := range r.mask[start : start+table.size/8] {
		if bit != byte(1-i%2) {
			return nil, false
		}
	}
	buf := r.words(table.addr, table.size/8)
	if buf == nil {
		return nil, false
	}
	u := binary.LittleEndian.Uint64
	var out []stringTableRange
	for off := uint64(0); off < table.size; off += 16 {
		if u(buf[off:]) == 0 && u(buf[off+8:]) == 0 {
			continue
		}
		s, ok := r.stringAt(buf[off:], table.addr+off, r.tableTarget)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

// stringTableUse is one function's reference to a string variable or table.
type stringTableUse struct {
	fn      *entity.Function
	table   stringTableRange // zero for a string variable
	strings []stringTableRange
	source  entity.AddrSourceType
}

type stringTableResult struct {
	strings []stringTableRange
	ok      bool
}

// stringTableCollector groups evidence by function. InstructionReferences yields a
// function's claims together and in address order, so no global index is kept.
type stringTableCollector struct {
	stringTableReader
	tables map[stringTableRange]stringTableResult

	fn        *entity.Function
	last      uint64 // previous 8-byte read of fn, if any
	headers   []uint64
	arrays    []stringTableRange
	uses      []stringTableUse
	budget    int
	pending   []fieldSliceHeader // headers of tables without an extent
	fields    int
	unproven  int
	truncated int
	checked   int
}

func (c *stringTableCollector) observe(a entity.AddrValue) {
	if a.Function == nil || a.SourceType != entity.AddrSourceStaticRead && a.SourceType != entity.AddrSourceStaticArray {
		return
	}
	if a.Addr < c.base || (a.Addr-c.base)/8 >= uint64(len(c.mask)) || (a.Addr-c.base)%8 != 0 {
		return
	}
	if a.Function != c.fn {
		c.flush()
		c.fn = a.Function
	}
	if a.SourceType == entity.AddrSourceStaticArray {
		c.arrays = append(c.arrays, stringTableRange{a.Addr, a.Size})
		return
	}
	// Both header words must be read. A wider read is a bulk copy whose
	// layout says nothing about the words inside it.
	switch a.Size {
	case 8:
		if c.last != 0 && c.last+8 == a.Addr {
			c.header(c.last)
		}
		c.last = a.Addr
	case 16:
		c.header(a.Addr)
	default:
	}
}

func (c *stringTableCollector) header(slot uint64) {
	if c.shape(slot, 1, 0) && !slices.Contains(c.headers[max(0, len(c.headers)-2):], slot) {
		c.headers = append(c.headers, slot)
	}
}

func (c *stringTableCollector) flush() {
	for _, slot := range c.headers {
		c.follow(slot)
	}
	c.fn, c.last, c.headers, c.arrays = nil, 0, c.headers[:0], c.arrays[:0]
}

func (c *stringTableCollector) follow(slot uint64) {
	buf := c.words(slot, 2)
	if buf == nil {
		return
	}
	if s, ok := c.text(buf, slot); ok {
		c.add(stringTableUse{fn: c.fn, strings: []stringTableRange{s}, source: entity.AddrSourceDisasm})
		return
	}
	table, ok := c.slice(slot)
	if !ok {
		return
	}
	if !slices.Contains(c.arrays, table) {
		c.unproven++
		if len(c.pending) < fieldSliceMaxHeaders {
			c.pending = append(c.pending, fieldSliceHeader{c.fn, slot, table})
		}
		return
	}
	c.table(c.fn, table)
}

// table publishes a table whose extent is proven, if its contents are valid.
func (c *stringTableCollector) table(fn *entity.Function, table stringTableRange) {
	if result := c.checkTable(table); result.ok {
		c.add(stringTableUse{fn: fn, table: table, strings: result.strings, source: entity.AddrSourceStaticArray})
	}
}

// checkTable caches the layout check independently of the element-size proof.
func (c *stringTableCollector) checkTable(table stringTableRange) stringTableResult {
	result, seen := c.tables[table]
	if !seen {
		// Invalid or empty tables otherwise bypass the output budget.
		count := int(table.size / 16)
		if count > stringTableMaxRefs-c.checked {
			c.truncated++
			return stringTableResult{}
		}
		c.checked += count
		result.strings, result.ok = c.elements(table)
		if c.tables == nil {
			c.tables = make(map[stringTableRange]stringTableResult)
		}
		c.tables[table] = result
	}
	return result
}

func (c *stringTableCollector) add(use stringTableUse) {
	cost := 1 + len(use.strings)
	if cost > c.budget {
		c.truncated++
		return
	}
	c.budget -= cost
	c.uses = append(c.uses, use)
}
