package wrapper

import (
	"bytes"
	"compress/zlib"
	"debug/dwarf"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"slices"
	"strings"

	"github.com/ZxillyFork/gore"
	"github.com/blacktop/go-macho"
	"github.com/blacktop/go-macho/pkg/fixupchains"
	"github.com/blacktop/go-macho/types"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

type MachoWrapper struct {
	BinaryPath     string // Set only for local files with possible .dSYM companions.
	file           *macho.File
	chainedFixedUp bool
	base           uint64
	fixups         fixupchains.DyldChainedFixups
	selfBinds      map[string]uint64
	formats        []segmentFormat
	memOnly        []addrInterval // sorted, merged memory-only ranges (zerofill/bss)
}

var _ RawFileWrapper = (*MachoWrapper)(nil)

type segmentFormat struct {
	addr, size uint64
	format     fixupchains.DCPtrKind
}

// isMemOnly reports whether [addr, addr+size) lies entirely in a memory-only range.
func (m *MachoWrapper) isMemOnly(addr, size uint64) bool {
	return containsAddrInterval(m.memOnly, addr, size)
}

func NewMachoWrapper(f *macho.File) *MachoWrapper {
	w := &MachoWrapper{
		file:           f,
		chainedFixedUp: f.HasDyldChainedFixups(),
	}
	if w.chainedFixedUp {
		// Slot-based go-macho reads change PointerFormat. Keep a private
		// snapshot after DyldChainedFixups has parsed starts and imports.
		dcf, err := f.DyldChainedFixups()
		if err != nil {
			slog.Warn("Failed to parse Mach-O chained fixups; leaving raw pointers unresolved", "error", err)
		} else if dcf != nil {
			w.base = f.GetBaseAddress()
			w.fixups = *dcf
			w.fixups.Imports = slices.Clone(dcf.Imports)
			for i, seg := range f.Segments() {
				if i >= len(dcf.Starts) {
					break
				}
				format := dcf.Starts[i].PointerFormat
				if format != 0 && format != w.fixups.PointerFormat {
					w.formats = append(w.formats, segmentFormat{seg.Addr, seg.Memsz, format})
				}
			}
			for _, imp := range dcf.Imports {
				if imp.LibOrdinal() == types.BIND_SPECIAL_DYLIB_SELF {
					if w.selfBinds == nil {
						w.selfBinds = make(map[string]uint64)
					}
					if addr, err := f.FindSymbolAddress(imp.Name); err == nil {
						w.selfBinds[imp.Name] = addr
					}
				}
			}
		}
	}
	// Precompute memory-only ranges (zerofill/bss/offset==0) for fast checks.
	ranges := make([]addrInterval, 0)
	for _, s := range f.Sections {
		if s.Size == 0 || s.Size > ^uint64(0)-s.Addr {
			continue
		}
		if machoSectionShouldIgnore(s) {
			ranges = append(ranges, addrInterval{start: s.Addr, end: s.Addr + s.Size})
		}
	}
	w.memOnly = mergeAddrIntervals(ranges)
	return w
}

func (m *MachoWrapper) HasChainedFixups() bool { return m.chainedFixedUp }

// SlidePointer accepts stored bits, never a previously resolved address.
func (m *MachoWrapper) SlidePointer(raw uint64) uint64 {
	return m.decodePointer(&m.fixups, raw)
}

func (m *MachoWrapper) SlidePointerAt(raw, slot uint64) uint64 {
	for _, seg := range m.formats {
		if slot >= seg.addr && slot-seg.addr < seg.size {
			decoder := m.fixups
			decoder.PointerFormat = seg.format
			return m.decodePointer(&decoder, raw)
		}
	}
	return m.SlidePointer(raw)
}

func (m *MachoWrapper) decodePointer(decoder *fixupchains.DyldChainedFixups, raw uint64) uint64 {
	if raw == 0 || decoder.PointerFormat == 0 {
		return raw
	}
	// IsRebase normalizes both absolute and offset encodings to offsets.
	if target, ok := decoder.IsRebase(raw, m.base); ok {
		return m.base + target
	}
	// IsBind's EnsureImports is read-only on our fully parsed snapshot.
	if bind, inlineAddend, ok := decoder.IsBind(raw); ok && bind.LibOrdinal() == types.BIND_SPECIAL_DYLIB_SELF {
		if addr, found := m.selfBinds[bind.Name]; found {
			return addr + bind.Addend() + uint64(inlineAddend)
		}
		return 0
	}
	return raw
}

const machoDWARFBudget = 1 << 30

func readMachoDWARFSection(reader io.ReaderAt, s *types.Section) ([]byte, error) {
	return readMachoDWARFLimited(reader, s, machoDWARFBudget)
}

func readMachoDWARFLimited(reader io.ReaderAt, s *types.Section, remaining uint64) ([]byte, error) {
	// DWARF sections may have no virtual-memory backing after external
	// linking. Section.Data reads through VM addresses in go-macho, so
	// use the section's physical file range instead.
	if s.Size > machoDWARFBudget || s.Size > uint64(math.MaxInt64)-uint64(s.Offset) {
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
		if dlen > remaining {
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
	} else if s.Size > remaining {
		return nil, fmt.Errorf("Mach-O DWARF section %q exceeds decompression limit", s.Name)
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
	return machoDWARFWithBudget(file, machoDWARFBudget)
}

func machoDWARFWithBudget(file *macho.File, remaining uint64) (*dwarf.Data, error) {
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
	seen := make(map[string]bool)
	var extra []string
	for _, s := range file.Sections {
		suffix := dwarfSuffix(s)
		if suffix == "" || seen[suffix] {
			continue
		}
		seen[suffix] = true
		b, err := readMachoDWARFLimited(file, s, remaining)
		if err != nil {
			return nil, err
		}
		remaining -= uint64(len(b))
		if _, ok := dat[suffix]; !ok {
			extra = append(extra, suffix)
		}
		dat[suffix] = b
	}

	d, err := dwarf.New(dat["abbrev"], nil, nil, dat["info"], dat["line"], nil, dat["ranges"], dat["str"])
	if err != nil {
		return nil, err
	}
	for _, suffix := range extra {
		if suffix == "types" {
			err = d.AddTypes("types", dat[suffix])
		} else {
			err = d.AddSection(".debug_"+suffix, dat[suffix])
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

	syms := make([]macho.Symbol, 0)
	for _, s := range m.file.Symtab.Syms {
		if ignoreSymbols.Contains(s.Name) {
			continue
		}
		if types.NType(s.Type)&types.N_STAB != 0 {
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

		if int(s.Sect) > len(m.file.Sections) {
			continue // broken index
		}
		sect := m.file.Sections[s.Sect-1]
		typ, _ := machoSectionAddrType(sect)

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

func machoCompilerMetadata(name string) bool {
	return strings.HasPrefix(name, "__go_") || name == "__gopclntab" || name == "__gosymtab" || name == "__typelink" || name == "__itablink"
}

func machoSectionAddrType(s *types.Section) (entity.AddrType, bool) {
	switch machoSectionType(s) {
	case entity.SectionContentText:
		return entity.AddrTypeText, true
	case entity.SectionContentData:
		return entity.AddrTypeData, true
	default:
		return entity.AddrTypeUnknown, false
	}
}

func machoSectionType(s *types.Section) entity.SectionContentType {
	switch {
	case s.Name == "__text":
		return entity.SectionContentText
	case machoCompilerMetadata(s.Name) || s.Name == "__const" || s.Name == "__cstring":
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

		d := isMachoDebugSection(s.Name)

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

	sectionType := sect.Flags & types.SectionType
	return sectionType == types.Zerofill || sectionType == types.GbZerofill || sectionType == types.ThreadLocalZerofill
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
	return readBacked(m.file, 0, off, size)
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
