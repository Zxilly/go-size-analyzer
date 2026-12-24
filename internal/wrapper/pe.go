package wrapper

import (
	"debug/dwarf"
	"debug/pe"
	"errors"
	"slices"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

type PeWrapper struct {
	file      *pe.File
	imageBase uint64
}

var _ RawFileWrapper = (*PeWrapper)(nil)

func (p *PeWrapper) DWARF() (*dwarf.Data, error) {
	return p.file.DWARF()
}

func (p *PeWrapper) LoadSymbols(marker func(name string, addr uint64, size uint64, typ entity.AddrType), goSCb func(addr, size uint64)) error {
	if len(p.file.Symbols) == 0 {
		return ErrNoSymbolTable
	}

	const (
		nUndef = 0
		nAbs   = -1
		nDebug = -2
	)

	type sym struct {
		Name string
		Addr uint64
		Typ  entity.AddrType
		End  uint64
	}

	peSyms := make([]*pe.Symbol, 0)
	for _, s := range p.file.Symbols {
		if s.SectionNumber == nDebug || s.SectionNumber == nAbs || s.SectionNumber == nUndef {
			continue // not addr, skip
		}
		if s.SectionNumber < 0 || len(p.file.Sections) < int(s.SectionNumber) {
			return errors.New("invalid section number in symbol table")
		}
		if ignoreSymbols.Contains(s.Name) {
			continue
		}
		peSyms = append(peSyms, s)
	}

	syms := make([]sym, 0)
	addrs := make([]uint64, 0)

	for _, s := range peSyms {
		sect := p.file.Sections[s.SectionNumber-1]

		base := p.imageBase + uint64(sect.VirtualAddress)
		backed := peBacking(sect)
		if base < p.imageBase || backed > ^uint64(0)-base || uint64(s.Value) > backed || backed == 0 {
			continue
		}
		a := base + uint64(s.Value)

		typ, ok := peSectionAddrType(sect)
		if !ok {
			continue // not text/data, skip
		}

		syms = append(syms, sym{
			Name: s.Name,
			Addr: a,
			Typ:  typ,
			End:  base + backed,
		})

		addrs = append(addrs, a)
	}

	slices.Sort(addrs)
	addrs = slices.Compact(addrs) // deduplicate

	for _, s := range syms {
		i, ok := slices.BinarySearch(addrs, s.Addr)
		if !ok || i+1 >= len(addrs) {
			// last symbol or not found, skip — no way to get the size
			continue
		}
		if s.Addr >= s.End {
			continue
		}
		size := min(s.End, addrs[i+1]) - s.Addr

		if s.Name == GoStringSymbol {
			goSCb(s.Addr, size)
			if marker == nil {
				return nil
			}
			continue
		}
		if marker != nil {
			// COFF data symbols have no extent. Hidden objects may follow.
			if s.Typ == entity.AddrTypeData {
				size = 0
			}
			marker(s.Name, s.Addr, size, s.Typ)
		}
	}

	return nil
}

func peVirtualSize(s *pe.Section) uint64 {
	if s.VirtualSize == 0 {
		return uint64(s.Size)
	}
	return uint64(s.VirtualSize)
}

func peBacking(s *pe.Section) uint64 {
	if s.Offset == 0 || (s.Characteristics&pe.IMAGE_SCN_CNT_UNINITIALIZED_DATA != 0 &&
		s.Characteristics&(pe.IMAGE_SCN_CNT_INITIALIZED_DATA|pe.IMAGE_SCN_CNT_CODE) == 0) {
		return 0
	}
	return min(uint64(s.Size), peVirtualSize(s))
}

func peSectionAddrType(s *pe.Section) (entity.AddrType, bool) {
	switch {
	case s.Characteristics&pe.IMAGE_SCN_CNT_CODE != 0:
		return entity.AddrTypeText, true
	case s.Characteristics&pe.IMAGE_SCN_CNT_INITIALIZED_DATA != 0:
		return entity.AddrTypeData, true
	default:
		return entity.AddrTypeUnknown, false
	}
}

func peSectionType(s *pe.Section) entity.SectionContentType {
	switch s.Name {
	case ".text":
		return entity.SectionContentText
	case ".rdata", ".data", ".bss":
		return entity.SectionContentData
	default:
		return entity.SectionContentOther
	}
}

func (p *PeWrapper) LoadSections() *entity.Store {
	ret := entity.NewStore()
	var names sectionNames
	for _, s := range p.file.Sections {
		d := isDotDebugSection(s.Name)

		name := names.unique(s.Name)
		size := peVirtualSize(s)
		base := p.imageBase + uint64(s.VirtualAddress)
		if base < p.imageBase || size > ^uint64(0)-base {
			continue
		}
		raw := uint64(s.Size)
		if peBacking(s) == 0 {
			raw = 0
		}

		ret.Sections[name] = &entity.Section{
			Name:         name,
			Size:         size,
			FileSize:     raw,
			Offset:       uint64(s.Offset),
			End:          uint64(s.Offset) + raw,
			Addr:         base,
			AddrEnd:      base + size,
			OnlyInMemory: raw == 0,
			Debug:        d,
			ContentType:  peSectionType(s),
		}
	}
	return ret
}

func (p *PeWrapper) ReadAddr(addr, size uint64) ([]byte, error) {
	if addr < p.imageBase || size > ^uint64(0)-addr {
		return nil, ErrAddrNotFound
	}
	if size == 0 {
		return nil, nil
	}
	addr -= p.imageBase
	for _, sect := range p.file.Sections {
		start := uint64(sect.VirtualAddress)
		if addr >= start && addr-start < peVirtualSize(sect) {
			delta, backed := addr-start, peBacking(sect)
			if delta >= backed || size > backed-delta {
				return nil, ErrAddrNotFound
			}
			return readBacked(sect.ReaderAt, uint64(sect.Offset), delta, size)
		}
	}
	return nil, ErrAddrNotFound
}

func (p *PeWrapper) Text(_ uint64) (textStart uint64, text []byte, err error) {
	sect := p.file.Section(".text")
	if sect == nil {
		return 0, nil, errors.New("text section not found")
	}
	textStart = p.imageBase + uint64(sect.VirtualAddress)
	text, err = sect.Data()
	return textStart, text, err
}

func (p *PeWrapper) GoArch() string {
	switch p.file.Machine {
	case pe.IMAGE_FILE_MACHINE_I386:
		return "386"
	case pe.IMAGE_FILE_MACHINE_AMD64:
		return "amd64"
	case pe.IMAGE_FILE_MACHINE_ARMNT:
		return "arm"
	case pe.IMAGE_FILE_MACHINE_ARM64:
		return "arm64"
	default:
		return ""
	}
}
