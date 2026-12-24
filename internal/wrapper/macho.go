package wrapper

import (
	"bytes"
	"compress/zlib"
	"debug/dwarf"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"

	"github.com/ZxillyFork/gore"
	"github.com/blacktop/go-macho"
	"github.com/blacktop/go-macho/types"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

type MachoWrapper struct {
	BinaryPath     string // Set only for local files with possible .dSYM companions.
	file           *macho.File
	chainedFixedUp bool
	memOnly        []addrRange // sorted, merged memory-only ranges (zerofill/bss)
}

var _ RawFileWrapper = (*MachoWrapper)(nil)

type addrRange struct{ start, end uint64 }

func mergeRanges(rs []addrRange) []addrRange {
	if len(rs) == 0 {
		return rs
	}
	slices.SortFunc(rs, func(a, b addrRange) int {
		switch {
		case a.start < b.start:
			return -1
		case a.start > b.start:
			return 1
		default:
			if a.end < b.end {
				return -1
			}
			if a.end > b.end {
				return 1
			}
			return 0
		}
	})
	out := rs[:0]
	cur := rs[0]
	for i := 1; i < len(rs); i++ {
		r := rs[i]
		if r.start <= cur.end { // overlap or touch
			if r.end > cur.end {
				cur.end = r.end
			}
			continue
		}
		out = append(out, cur)
		cur = r
	}
	out = append(out, cur)
	return out
}

func contains(r addrRange, addr, size uint64) bool {
	return r.start <= addr && addr+size <= r.end
}

// isMemOnly reports whether [addr, addr+size) lies entirely in a memory-only range.
func (m *MachoWrapper) isMemOnly(addr, size uint64) bool {
	if len(m.memOnly) == 0 || size == 0 {
		return false
	}
	// Binary search by start; candidate container can only be the previous one.
	i, _ := slices.BinarySearchFunc(m.memOnly, addr, func(r addrRange, v uint64) int {
		if r.start <= v {
			if r.start == v {
				return 0
			}
			return -1
		}
		return 1
	})
	if i > 0 {
		if contains(m.memOnly[i-1], addr, size) {
			return true
		}
	}
	// If BinarySearchFunc found exact start, i points to first >= addr; check that as well.
	if i < len(m.memOnly) && contains(m.memOnly[i], addr, size) {
		return true
	}
	return false
}

func NewMachoWrapper(f *macho.File) *MachoWrapper {
	w := &MachoWrapper{
		file:           f,
		chainedFixedUp: f.HasDyldChainedFixups(),
	}
	// Precompute memory-only ranges (zerofill/bss/offset==0) for fast checks.
	ranges := make([]addrRange, 0)
	for _, s := range f.Sections {
		if s.Size == 0 {
			continue
		}
		if machoSectionShouldIgnore(s) {
			ranges = append(ranges, addrRange{start: s.Addr, end: s.Addr + s.Size})
		}
	}
	w.memOnly = mergeRanges(ranges)
	return w
}

func (m *MachoWrapper) SlidePointer(addr uint64) uint64 {
	if !m.chainedFixedUp {
		return addr
	}
	return m.file.SlidePointer(addr) + m.file.GetBaseAddress()
}

func readMachoDWARFSection(reader io.ReaderAt, s *types.Section) ([]byte, error) {
	// DWARF sections may have no virtual-memory backing after external
	// linking. Section.Data reads through VM addresses in go-macho, so
	// use the section's physical file range instead.
	if s.Size > uint64(math.MaxInt64)-uint64(s.Offset) {
		return nil, fmt.Errorf("DWARF section %s exceeds the file-offset range", s.Name)
	}
	b, err := io.ReadAll(io.NewSectionReader(reader, int64(s.Offset), int64(s.Size)))
	if err != nil {
		return nil, fmt.Errorf("read DWARF section %s: %w", s.Name, err)
	}
	if uint64(len(b)) != s.Size {
		return nil, fmt.Errorf("read DWARF section %s: %w", s.Name, io.ErrUnexpectedEOF)
	}

	if len(b) >= 12 && string(b[:4]) == "ZLIB" {
		dlen := binary.BigEndian.Uint64(b[4:12])
		// A generous per-section limit protects both native and browser
		// analysis from hostile expansion without trusting the ZLIB header.
		const maxDWARFSectionSize = 1 << 30
		if dlen > maxDWARFSectionSize {
			return nil, fmt.Errorf("Mach-O DWARF section %q exceeds decompression limit", s.Name)
		}
		r, err := zlib.NewReader(bytes.NewBuffer(b[12:]))
		if err != nil {
			return nil, err
		}
		dbuf, err := io.ReadAll(io.LimitReader(r, int64(dlen)+1))
		closeErr := r.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
		if uint64(len(dbuf)) != dlen {
			return nil, fmt.Errorf("Mach-O DWARF section %q has incorrect decompressed size", s.Name)
		}
		b = dbuf
	}
	return b, nil
}

// DWARF prefers embedded data. Only the DWARF reader uses the companion,
// so offsets and section sizes always refer to the original executable.
func (m *MachoWrapper) DWARF() (*dwarf.Data, error) {
	d, err := machoDWARF(m.file)
	if err == nil || m.BinaryPath == "" {
		return d, err
	}
	companion, openErr := gore.OpenMachODSYM(m.BinaryPath, m.file)
	if openErr != nil {
		return nil, errors.Join(err, openErr)
	}
	d, err = machoDWARF(companion)
	return d, errors.Join(err, companion.Close())
}

func machoDWARF(file *macho.File) (*dwarf.Data, error) {
	dwarfSuffix := func(s *types.Section) string {
		name := s.Name
		var prefix int
		switch {
		case strings.HasPrefix(name, "__debug_"):
			prefix = 8
		case strings.HasPrefix(name, "__zdebug_"):
			prefix = 9
		default:
			return ""
		}
		// Mach-O stores only 16 bytes of a section name. Restore the DWARF
		// names before passing their contents to debug/dwarf.AddSection.
		for _, full := range []string{
			"__debug_str_offsets", "__zdebug_line_str", "__zdebug_loclists",
			"__zdebug_pubnames", "__zdebug_pubtypes", "__zdebug_rnglists", "__zdebug_str_offsets",
		} {
			if name == full[:16] {
				name = full
				break
			}
		}
		return name[prefix:]
	}

	// There are many other DWARF sections, but these
	// are the ones the debug/dwarf package uses.
	// Don't bother loading others.
	dat := map[string][]byte{"abbrev": nil, "info": nil, "str": nil, "line": nil, "ranges": nil}
	for _, s := range file.Sections {
		suffix := dwarfSuffix(s)
		if suffix == "" {
			continue
		}
		if _, ok := dat[suffix]; !ok {
			continue
		}
		b, err := readMachoDWARFSection(file, s)
		if err != nil {
			return nil, err
		}
		dat[suffix] = b
	}

	d, err := dwarf.New(dat["abbrev"], nil, nil, dat["info"], dat["line"], nil, dat["ranges"], dat["str"])
	if err != nil {
		return nil, err
	}

	// Look for DWARF4 .debug_types sections and DWARF5 sections.
	for i, s := range file.Sections {
		suffix := dwarfSuffix(s)
		if suffix == "" {
			continue
		}
		if _, ok := dat[suffix]; ok {
			// Already handled.
			continue
		}

		b, err := readMachoDWARFSection(file, s)
		if err != nil {
			return nil, err
		}

		if suffix == "types" {
			err = d.AddTypes(fmt.Sprintf("types-%d", i), b)
		} else {
			err = d.AddSection(".debug_"+suffix, b)
		}
		if err != nil {
			return nil, err
		}
	}

	return d, nil
}

func (m *MachoWrapper) LoadSymbols(marker func(name string, addr uint64, size uint64, typ entity.AddrType), goStrSymCb func(addr, size uint64)) error {
	if m.file.Symtab == nil || len(m.file.Symtab.Syms) == 0 {
		return ErrNoSymbolTable
	}

	const stabTypeMask = 0xe0

	syms := make([]macho.Symbol, 0)
	for _, s := range m.file.Symtab.Syms {
		if ignoreSymbols.Contains(s.Name) {
			continue
		}
		if s.Type&stabTypeMask != 0 {
			continue // skip stab debug info
		}

		syms = append(syms, s)
	}

	var addrs []uint64
	for _, s := range syms {
		addrs = append(addrs, s.Value)
	}
	slices.Sort(addrs)
	addrs = slices.Compact(addrs) // deduplicate

	for _, s := range syms {
		i, ok := slices.BinarySearch(addrs, s.Value)
		if !ok || i+1 >= len(addrs) {
			// last symbol or not found, no way to get the size
			continue
		}
		size := addrs[i+1] - s.Value

		if s.Sect == 0 {
			continue // unknown
		}

		typ := entity.AddrTypeUnknown
		if int(s.Sect) > len(m.file.Sections) {
			continue // broken index
		}
		sect := m.file.Sections[s.Sect-1]

		switch machoSectionType(sect) {
		case entity.SectionContentData:
			typ = entity.AddrTypeData
		case entity.SectionContentText:
			typ = entity.AddrTypeText
		default:
		}

		if machoSectionShouldIgnore(sect) {
			continue // bss section, skip
		}

		if s.Value < sect.Addr || s.Value-sect.Addr >= sect.Size {
			continue
		}
		size = min(size, sect.Size-(s.Value-sect.Addr))
		if s.Name == GoStringSymbol {
			goStrSymCb(s.Value, size)
			if marker == nil {
				return nil
			}
			continue
		}
		if marker != nil {
			// nlist only records a start. Keep it for symbol metadata.
			if typ == entity.AddrTypeData {
				size = 0
			}
			marker(s.Name, s.Value, size, typ)
		}
	}

	return nil
}

func machoSectionType(s *types.Section) entity.SectionContentType {
	switch {
	case s.Name == "__text":
		return entity.SectionContentText
	case strings.HasPrefix(s.Name, "__go_") || s.Name == "__gopclntab" || s.Name == "__gosymtab" || s.Name == "__const" || s.Name == "__cstring" || s.Name == "__typelink" || s.Name == "__itablink":
		return entity.SectionContentData
	case strings.HasSuffix(s.Name, "bss") || strings.Contains(s.Name, "data"):
		return entity.SectionContentData
	default:
		return entity.SectionContentOther
	}
}

func (m *MachoWrapper) LoadSections() *entity.Store {
	ret := entity.NewStore()
	var names sectionNames

	for _, s := range m.file.Sections {
		if s.Size == 0 {
			continue
		}

		d := strings.HasPrefix(s.Name, "__debug_") || strings.HasPrefix(s.Name, "__zdebug_")

		if machoSectionShouldIgnore(s) {
			name := names.unique(s.Name)
			// seems like .bss section
			ret.Sections[name] = &entity.Section{
				Name:         name,
				Addr:         s.Addr,
				AddrEnd:      s.Addr + s.Size,
				OnlyInMemory: true,
				Debug:        d,
				ContentType:  machoSectionType(s),
			}
			continue
		}

		name := names.unique(s.Name + " " + s.Seg)

		ret.Sections[name] = &entity.Section{
			Name:         name,
			Size:         s.Size,
			FileSize:     s.Size,
			Offset:       uint64(s.Offset),
			End:          uint64(s.Offset) + s.Size,
			Addr:         s.Addr,
			AddrEnd:      s.Addr + s.Size,
			OnlyInMemory: false,
			Debug:        d,
			ContentType:  machoSectionType(s),
		}
	}
	return ret
}

func machoSectionShouldIgnore(sect *types.Section) bool {
	if sect.Seg == "__DATA" && (sect.Name == "__bss" || sect.Name == "__noptrbss") {
		return true
	}

	if sect.Offset == 0 {
		return true
	}

	const sZeroFill = 0x1
	const sGBZeroFill = 0xc
	const sThreadLocalZeroFill = 0x12
	sectionType := sect.Flags & 0xff
	return sectionType == sZeroFill || sectionType == sGBZeroFill || sectionType == sThreadLocalZeroFill
}

func (m *MachoWrapper) ReadAddr(addr, size uint64) ([]byte, error) {
	if size > ^uint64(0)-addr {
		return nil, ErrAddrNotFound
	}
	// DWARF/on-disk addresses use unslid VM addresses; do not apply dyld slide here.
	// Quick reject for memory-only (zerofill) ranges using precomputed intervals.
	if m.isMemOnly(addr, size) {
		return nil, ErrAddrNotFound
	}
	if size == 0 {
		return nil, nil
	}
	// GetOffset validates only the starting address against Memsz. Require
	// the complete range to fit a file-backed segment before allocating.
	backed := false
	var expectedOffset uint64
	for _, seg := range m.file.Segments() {
		if addr >= seg.Addr && addr-seg.Addr < seg.Memsz {
			delta := addr - seg.Addr
			if seg.Memsz <= ^uint64(0)-seg.Addr && delta <= seg.Filesz && size <= seg.Filesz-delta && delta <= ^uint64(0)-seg.Offset {
				backed = true
				expectedOffset = seg.Offset + delta
			}
			// GetOffset uses the first matching segment. A later overlapping
			// segment must not authorize a read through that first mapping.
			break
		}
	}
	if !backed || size > uint64(int(^uint(0)>>1)) {
		return nil, ErrAddrNotFound
	}
	off, err := m.file.GetOffset(addr)
	if err != nil || off != expectedOffset || off > math.MaxInt64 || size > math.MaxInt64-off {
		return nil, ErrAddrNotFound
	}
	// Segment lengths are also untrusted: reject truncated physical backing
	// with a one-byte probe before making the requested allocation.
	var last [1]byte
	if n, err := m.file.ReadAt(last[:], int64(off+size-1)); n != 1 || err != nil {
		return nil, ErrAddrNotFound
	}
	b := make([]byte, size)
	n, err := m.file.ReadAt(b, int64(off))
	if err != nil {
		return nil, err
	}
	if n != len(b) {
		return nil, io.ErrUnexpectedEOF
	}
	return b, nil
}

func (m *MachoWrapper) Text(_ uint64) (textStart uint64, text []byte, err error) {
	var sect *types.Section
	for _, s := range m.file.Sections {
		if s.Name == "__text" {
			sect = s
			break
		}
	}
	if sect == nil {
		return 0, nil, errors.New("text section not found")
	}
	textStart = sect.Addr
	text, err = sect.Data()
	return textStart, text, err
}

func (m *MachoWrapper) GoArch() string {
	switch m.file.CPU {
	case types.CPUI386:
		return "386"
	case types.CPUAmd64:
		return "amd64"
	case types.CPUArm:
		return "arm"
	case types.CPUArm64:
		return "arm64"
	case types.CPUPpc64:
		return "ppc64"
	}
	return ""
}
