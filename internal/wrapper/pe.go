package wrapper

import (
	"debug/dwarf"
	"debug/pe"
	"errors"
	"slices"
	"strings"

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
		const (
			text = 0x20
			data = 0x40
		)

		sect := p.file.Sections[s.SectionNumber-1]
		ch := sect.Characteristics

		a := uint64(s.Value) + p.imageBase + uint64(sect.VirtualAddress)

		var typ entity.AddrType
		switch {
		case ch&text != 0:
			typ = entity.AddrTypeText
		case ch&data != 0:
			typ = entity.AddrTypeData
		default:
			continue // not text/data, skip
		}

		syms = append(syms, sym{
			Name: s.Name,
			Addr: a,
			Typ:  typ,
			End:  p.imageBase + uint64(sect.VirtualAddress) + uint64(min(sect.Size, sect.VirtualSize)),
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

func peSectionType(s *pe.Section) entity.SectionContentType {
	switch s.Name {
	case ".text":
		return entity.SectionContentText
	case ".rdata", ".data":
		return entity.SectionContentData
	default:
		return entity.SectionContentOther
	}
}

func (p *PeWrapper) LoadSections() *entity.Store {
	ret := entity.NewStore()
	var names sectionNames
	for _, s := range p.file.Sections {
		d := strings.HasPrefix(s.Name, ".debug_") || strings.HasPrefix(s.Name, ".zdebug_")

		name := names.unique(s.Name)

		ret.Sections[name] = &entity.Section{
			Name:         name,
			Size:         uint64(s.VirtualSize),
			FileSize:     uint64(s.Size),
			Offset:       uint64(s.Offset),
			End:          uint64(s.Offset + s.Size),
			Addr:         p.imageBase + uint64(s.VirtualAddress),
			AddrEnd:      p.imageBase + uint64(s.VirtualAddress+s.VirtualSize),
			OnlyInMemory: false, // pe file didn't have an only-in-memory section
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
	addr -= p.imageBase
	for _, sect := range p.file.Sections {
		start := uint64(sect.VirtualAddress)
		if start <= addr && addr-start <= uint64(sect.Size) && size <= uint64(sect.Size)-(addr-start) {
			data := make([]byte, size)
			if _, err := sect.ReadAt(data, int64(addr-uint64(sect.VirtualAddress))); err != nil {
				return nil, err
			}
			return data, nil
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
