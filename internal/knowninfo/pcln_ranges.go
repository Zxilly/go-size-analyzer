package knowninfo

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

// pclnSpans follows cmd/link/internal/ld/pcln.go and runtime._func. Offsets
// remain relative to the original pclntab so shared PC programs stay shared.
type pclnSpans struct {
	funcData                                           func(uint64, uint64, uint64, int64) []entity.AddrPos
	stackMap                                           func(uint64, uint64) (entity.AddrPos, bool)
	data                                               []byte
	order                                              binary.ByteOrder
	base, ptr, field, header, names, pcs, funcs, count uint64
	version                                            int
	programs                                           map[uint32]pcProgram
}

type pcProgram struct {
	size    uint64
	maximum int64
}

func newPclnSpans(data []byte, base uint64) (*pclnSpans, error) {
	if len(data) < 16 {
		return nil, errors.New("short pclntab header")
	}
	p := &pclnSpans{data: data, base: base, ptr: uint64(data[7]), order: binary.LittleEndian, programs: make(map[uint32]pcProgram)}
	version := func(m uint32) int {
		switch m {
		case 0xfffffffb:
			return 12
		case 0xfffffffa:
			return 116
		case 0xfffffff0:
			return 118
		case 0xfffffff1:
			return 120
		default:
		}
		return 0
	}
	p.version = version(p.order.Uint32(data))
	if p.version == 0 {
		p.order = binary.BigEndian
		p.version = version(p.order.Uint32(data))
	}
	if p.version == 0 || (p.ptr != 4 && p.ptr != 8) {
		return nil, errors.New("unsupported pclntab header")
	}
	p.field = p.ptr
	p.header = 8 + p.ptr
	if p.version >= 118 {
		p.field = 4
		p.header = 8 + 8*p.ptr
	} else if p.version >= 116 {
		p.header = 8 + 7*p.ptr
	}
	if _, err := p.slice(0, p.header); err != nil {
		return nil, err
	}
	word := func(i uint64) uint64 {
		off := 8 + i*p.ptr
		if p.ptr == 4 {
			return uint64(p.order.Uint32(data[off:]))
		}
		return p.order.Uint64(data[off:])
	}
	p.count = word(0)
	if p.version >= 118 {
		p.names = word(3)
		p.pcs = word(6)
		p.funcs = word(7)
	} else if p.version >= 116 {
		p.names = word(2)
		p.pcs = word(5)
		p.funcs = word(6)
	}
	for _, offset := range []uint64{p.names, p.pcs, p.funcs} {
		if _, err := p.slice(offset, 0); err != nil {
			return nil, err
		}
	}
	ftab := p.funcs
	if p.version == 12 {
		ftab = p.header
	}
	if p.count > uint64(len(data))/p.field/2 {
		return nil, errors.New("pclntab function count exceeds file")
	}
	// The file-length bound above makes the product safe. Validate the
	// virtual address of the entire table, including its final sentinel.
	if _, err := p.span(ftab, (p.count*2+1)*p.field); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *pclnSpans) slice(off, size uint64) ([]byte, error) {
	if off > uint64(len(p.data)) || size > uint64(len(p.data))-off {
		return nil, fmt.Errorf("pclntab range out of bounds: %d+%d", off, size)
	}
	return p.data[off : off+size], nil
}

func (p *pclnSpans) span(off, size uint64) (entity.AddrPos, error) {
	if _, err := p.slice(off, size); err != nil {
		return entity.AddrPos{}, err
	}
	if p.base > ^uint64(0)-off-size {
		return entity.AddrPos{}, errors.New("pclntab address overflow")
	}
	return entity.AddrPos{Addr: p.base + off, Size: size, Type: entity.AddrTypeData}, nil
}

func (p *pclnSpans) pcSize(off uint32) (uint64, error) {
	if off == 0 {
		return 0, nil
	}
	if program, ok := p.programs[off]; ok {
		return program.size, nil
	}
	start := p.pcs + uint64(off)
	_, err := p.slice(start, 0)
	if err != nil {
		return 0, err
	}
	position := start
	limit := uint64(len(p.data))
	if p.version >= 116 {
		if p.funcs > limit || start >= p.funcs {
			return 0, errors.New("PC program outside pctab")
		}
		limit = p.funcs
	}
	current, maximum := int64(-1), int64(-1)
	first := true
	for position < limit {
		value, n := binary.Uvarint(p.data[position:limit])
		if n <= 0 || value > uint64(^uint32(0)) {
			return 0, errors.New("invalid PC value varint")
		}
		position += uint64(n)
		if value == 0 && !first {
			size := position - start
			p.programs[off] = pcProgram{size: size, maximum: maximum}
			return size, nil
		}
		current += int64(value>>1) ^ -int64(value&1)
		if current < -1<<31 || current > 1<<31-1 {
			return 0, errors.New("PC value overflow")
		}
		maximum = max(maximum, current)
		_, n = binary.Uvarint(p.data[position:limit])
		if n <= 0 {
			return 0, errors.New("invalid PC delta varint")
		}
		position += uint64(n)
		first = false
	}
	return 0, errors.New("unterminated PC table")
}

func (p *pclnSpans) function(i uint64, spans []entity.AddrPos) ([]entity.AddrPos, entity.PclnSymbolSize, error) {
	sizes := entity.NewEmptyPclnSymbolSize()
	if i >= p.count {
		return nil, sizes, errors.New("function index outside pclntab")
	}
	add := func(off, size uint64) error {
		if size == 0 {
			return nil
		}
		r, err := p.span(off, size)
		if err == nil {
			spans = append(spans, r)
		}
		return err
	}
	ftab := p.funcs
	if p.version == 12 {
		ftab = p.header
	}
	entry := ftab + i*2*p.field
	if err := add(entry, 2*p.field); err != nil {
		return nil, sizes, err
	}
	sizes.Ftab = 2 * p.field
	var off uint64
	if p.field == 4 {
		off = uint64(p.order.Uint32(p.data[entry+p.field:]))
	} else {
		off = p.order.Uint64(p.data[entry+p.field:])
	}
	if off > uint64(len(p.data))-p.funcs {
		return nil, sizes, errors.New("function metadata offset outside pclntab")
	}
	off += p.funcs
	lastField := uint64(8)
	if p.version >= 120 {
		lastField = 10
	} else if p.version >= 116 {
		lastField = 9
	}
	headSize := p.field + lastField*4
	h, err := p.slice(off, headSize)
	if err != nil {
		return nil, sizes, err
	}
	field := func(n uint64) uint32 { return p.order.Uint32(h[p.field+(n-1)*4:]) }
	npc, nfd := uint64(field(7)), uint64(h[len(h)-1])
	dataWidth := p.ptr
	if p.version >= 118 {
		dataWidth = 4
	}
	arrayEnd := headSize + npc*4
	if p.version < 118 {
		arrayEnd = (arrayEnd + p.ptr - 1) &^ (p.ptr - 1)
	}
	if err = add(off, arrayEnd+nfd*dataWidth); err != nil {
		return nil, sizes, err
	}
	sizes.Header = headSize
	sizes.FuncData = nfd * dataWidth
	name := p.names + uint64(field(1))
	if _, err = p.slice(name, 0); err != nil {
		return nil, sizes, err
	}
	n := bytes.IndexByte(p.data[name:], 0)
	if n < 0 {
		return nil, sizes, errors.New("unterminated function name")
	}
	sizes.Name = uint64(n + 1)
	if err = add(name, sizes.Name); err != nil {
		return nil, sizes, err
	}
	pc := func(offset uint32) (uint64, error) {
		size, err := p.pcSize(offset)
		if err != nil {
			return 0, err
		}
		return size, add(p.pcs+uint64(offset), size)
	}
	if sizes.PCSP, err = pc(field(4)); err != nil {
		return nil, sizes, err
	}
	if sizes.PCFile, err = pc(field(5)); err != nil {
		return nil, sizes, err
	}
	if sizes.PCLN, err = pc(field(6)); err != nil {
		return nil, sizes, err
	}
	for index := uint64(0); index < npc; index++ {
		offset := p.order.Uint32(p.data[off+headSize+index*4:])
		size, err := pc(offset)
		if err != nil {
			return nil, sizes, err
		}
		keys := [...]string{"pcdata-0", "pcdata-1", "pcdata-2", "pcdata-3"}
		if index < uint64(len(keys)) {
			sizes.PCData[keys[index]] = int(size + 4)
		} else {
			sizes.PCData[fmt.Sprintf("pcdata-%d", index)] = int(size + 4)
		}
	}
	if p.stackMap != nil {
		for index := uint64(0); index < min(nfd, 2); index++ {
			cell := off + arrayEnd + index*dataWidth
			var value uint64
			if dataWidth == 4 {
				value = uint64(p.order.Uint32(p.data[cell:]))
			} else {
				value = p.order.Uint64(p.data[cell:])
			}
			if r, ok := p.stackMap(value, p.base+cell); ok {
				spans = append(spans, r)
				sizes.GCMaps += r.Size
			}
		}
	}
	if p.funcData != nil && p.version >= 120 {
		for index := uint64(2); index < nfd; index++ {
			cell := off + arrayEnd + index*dataWidth
			value := uint64(p.order.Uint32(p.data[cell:]))
			maximum := int64(-1)
			if index == 3 && npc > 2 {
				offset := p.order.Uint32(p.data[off+headSize+2*4:])
				if offset != 0 {
					maximum = p.programs[offset].maximum
				}
			}
			ranges := p.funcData(index, value, p.base+cell, maximum)
			if len(ranges) == 0 {
				continue
			}
			spans = append(spans, ranges...)
			if sizes.AuxData == nil {
				sizes.AuxData = map[string]uint64{}
			}
			if len(ranges) == 1 {
				sizes.AuxData[funcDataKind(index)] = ranges[0].Size
				continue
			}
			var parts []entity.FileRange
			for _, r := range ranges {
				parts = append(parts, entity.FileRange{Offset: r.Addr, Size: r.Size})
			}
			sizes.AuxData[funcDataKind(index)] = entity.UnionFileSize(parts)
		}
	}
	return spans, sizes, nil
}

func (k *KnownInfo) loadExactPclnRanges() error {
	// LoadPackages already decoded this table. Asking GoRE for it again
	// rebuilds every gosym.Func, line index and function name.
	entries := k.Deps.pclnEntries
	if len(entries) == 0 {
		return nil
	}
	p, err := newPclnSpans(k.Deps.pclnData, k.PClnTabAddr)
	if err != nil {
		return err
	}
	if p.count != uint64(len(entries)) {
		return errors.New("pclntab function count mismatch")
	}
	md, err := k.Gore.Moduledata()
	if err != nil {
		return err
	}
	workers := 1
	// Older tables need GoRE's pointer resolver, which can seek on the
	// underlying file. Newer tables only need relative offsets and ReadAt.
	if p.version >= 118 {
		workers = k.workers(4)
	}
	base := md.GoFuncValue()
	newReader := func() *pclnSpans {
		return k.pclnReader(*p, base, md.ResolvePointer)
	}
	// Most entries have just one owner. Store aliases separately so we
	// don't need a slice allocation for every function.
	owners := make(map[uint64]*entity.Function, len(entries))
	aliases := make(map[uint64][]*entity.Function)
	for _, fn := range slices.SortedFunc(k.Deps.Functions, compareFunctionAddress) {
		if owners[fn.Addr] == nil {
			owners[fn.Addr] = fn
		} else {
			aliases[fn.Addr] = append(aliases[fn.Addr], fn)
		}
	}
	if err := decodePclnEntries(entries, owners, aliases, workers, newReader); err != nil {
		return err
	}
	pkg := k.getOrCreateVirtualPackage("runtime/pclntab", entity.PackageTypeGenerated)
	k.attributeGeneratedData(pkg, "pclntab:header", p.base, p.header)
	ftab := p.funcs
	if p.version == 12 {
		ftab = p.header
	}
	k.attributeGeneratedData(pkg, "pclntab:ftab-sentinel", p.base+ftab+p.count*2*p.field, p.field)
	return nil
}

// Each reader shares the immutable table bytes but owns all three caches.
func (k *KnownInfo) pclnReader(table pclnSpans, base uint64, resolve func(uint64, uint64) uint64) *pclnSpans {
	p := &table
	p.programs = make(map[uint32]pcProgram)
	aux := &functionDataReader{p: p, read: k.Wrapper.ReadAddr, valid: k.Sects.IsData, limit: k.Size, base: base, cache: map[functionDataKey][]entity.AddrPos{}}
	p.funcData = aux.ranges
	mapSizes := map[uint64]uint64{}
	p.stackMap = func(value, cell uint64) (entity.AddrPos, bool) {
		var addr uint64
		if p.version >= 118 {
			if value == 0xffffffff || base == 0 || value > ^uint64(0)-base {
				return entity.AddrPos{}, false
			}
			addr = base + value
		} else {
			addr = resolve(value, cell)
		}
		if addr == 0 {
			return entity.AddrPos{}, false
		}
		if size, ok := mapSizes[addr]; ok {
			return entity.AddrPos{Addr: addr, Size: size, Type: entity.AddrTypeData}, size > 0
		}
		mapSizes[addr] = 0
		h, err := k.Wrapper.ReadAddr(addr, 8)
		if err != nil || len(h) != 8 {
			return entity.AddrPos{}, false
		}
		n, bits := int32(p.order.Uint32(h)), int32(p.order.Uint32(h[4:]))
		if n < 0 || bits < 0 {
			return entity.AddrPos{}, false
		}
		size := 8 + uint64(n)*((uint64(bits)+7)/8)
		if size > k.Size || addr+size < addr || !k.Sects.IsData(addr, size) {
			return entity.AddrPos{}, false
		}
		mapSizes[addr] = size
		return entity.AddrPos{Addr: addr, Size: size, Type: entity.AddrTypeData}, true
	}
	return p
}

type pclnResult struct {
	owner  *entity.Function
	ranges []entity.AddrPos
	sizes  entity.PclnSymbolSize
	err    error
}

func (r *pclnResult) decode(p *pclnSpans, i int, owner *entity.Function) {
	r.owner = owner
	if owner != nil {
		r.ranges, r.sizes, r.err = p.function(uint64(i), r.ranges[:0])
	}
}

func (r *pclnResult) apply(aliases map[uint64][]*entity.Function) error {
	if r.owner == nil {
		return nil
	}
	if r.err != nil {
		return fmt.Errorf("function %s metadata: %w", r.owner.FullName, r.err)
	}
	// SetPclnRanges takes a private copy so the next batch can reuse ranges.
	set := func(fn *entity.Function) {
		fn.PclnSize = r.sizes
		if len(fn.PclnRanges) == 0 {
			fn.SetPclnRanges(r.ranges)
		} else {
			fn.SetPclnRanges(append(fn.PclnRanges, r.ranges...))
		}
	}
	set(r.owner)
	for _, fn := range aliases[r.owner.Addr] {
		set(fn)
	}
	return nil
}

const pclnBatchSize = 128

func decodePclnEntries(entries []uint64, owners map[uint64]*entity.Function, aliases map[uint64][]*entity.Function, limit int, newReader func() *pclnSpans) error {
	// Amortize private caches and scheduling over at least four batches.
	workers := min(limit, max(1, len(entries)/(4*pclnBatchSize)))
	if workers == 1 {
		p := newReader()
		var row pclnResult
		for i, entry := range entries {
			row.decode(p, i, owners[entry])
			if err := row.apply(aliases); err != nil {
				return err
			}
		}
		return nil
	}

	// At most one uncommitted batch per reader. Only the caller writes
	// functions, in table order, including repeated PCs and partial failures.
	type batch struct {
		wg     sync.WaitGroup
		reader *pclnSpans
		rows   [pclnBatchSize]pclnResult
	}
	slots := make([]batch, workers)
	var stopped atomic.Bool
	start := func(b *batch, first int) {
		b.wg.Go(func() {
			for j, entry := range entries[first:min(first+pclnBatchSize, len(entries))] {
				if stopped.Load() {
					return
				}
				b.rows[j].decode(b.reader, first+j, owners[entry])
				if b.rows[j].err != nil {
					return
				}
			}
		})
	}
	for i := range slots {
		slots[i].reader = newReader()
		start(&slots[i], i*pclnBatchSize)
	}
	for first := 0; first < len(entries); first += pclnBatchSize {
		b := &slots[first/pclnBatchSize%workers]
		b.wg.Wait()
		for j := range min(pclnBatchSize, len(entries)-first) {
			if err := b.rows[j].apply(aliases); err != nil {
				stopped.Store(true)
				for i := range slots {
					slots[i].wg.Wait()
				}
				return err
			}
		}
		if next := first + workers*pclnBatchSize; next < len(entries) {
			start(b, next)
		}
	}
	return nil
}
