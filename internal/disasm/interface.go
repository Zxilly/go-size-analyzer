package disasm

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"unicode/utf8"

	"github.com/ZxillyFork/gore"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
)

// RangeCheck identifies the extra data-layout evidence an instruction
// candidate still needs. It fits in the last byte of PossibleStr.
type RangeCheck uint8

const (
	NoRangeCheck RangeCheck = iota
	CheckStringData
	CheckSliceTable
)

type PossibleStr struct {
	Addr, Size     uint64
	TypeAddr       uint64
	DictCallee     uint64        // shaped function receiving Addr, pending a verified use
	PC             uint64        // instruction accessing a static object, if known
	Helper         RuntimeHelper // runtime call pending descriptor or type validation
	Header         bool
	Copy           bool
	Read           bool
	Jump           bool
	Array          bool
	StringElements bool
	Check          RangeCheck
}

type extractorFunc func(code []byte, pc uint64) []PossibleStr

type validator func(addr, size uint64) bool

type Extractor struct {
	raw            wrapper.RawFileWrapper
	size           uint64
	text           []byte        // bytes of text segment (actual instructions)
	textStart      uint64        // start PC of text
	textEnd        uint64        // end PC of text
	goarch         string        // GOARCH string
	validators     []validator   // validators for possible strings
	extractor      extractorFunc // disassembler function for goarch
	dataCheck      func(addr, size uint64) bool
	pointerTable   pointerTableFunc
	sliceHeader    func(header uint64) bool
	sliceBacking   func(addr, size uint64) bool
	stringData     func(addr, size uint64) bool
	runtimeCalls   map[uint64]string
	resolvePointer func(raw, slot uint64) uint64
}

var ErrArchNotSupported = errors.New("unsupported GOARCH")

func NewExtractor(rawFile wrapper.RawFileWrapper,
	size uint64,
	sectCheck func(addr, size uint64) bool,
	goStringSym *entity.AddrPos,
) (*Extractor, error) {
	textStart, text, err := rawFile.Text(size)
	if err != nil {
		return nil, err
	}

	goarch := rawFile.GoArch()
	if goarch == "" {
		return nil, ErrArchNotSupported
	}
	extractFunc := extractFuncs[goarch]
	if extractFunc == nil {
		return nil, fmt.Errorf("%w %s", ErrArchNotSupported, goarch)
	}

	extractor := NewDataExtractor(rawFile, size, sectCheck, goStringSym)
	extractor.text = text
	extractor.textStart = textStart
	extractor.textEnd = textStart + uint64(len(text))
	extractor.extractor = extractFunc
	return extractor, nil
}

func NewDataExtractor(raw wrapper.RawFileWrapper, size uint64, sectCheck func(uint64, uint64) bool, goStringSym *entity.AddrPos) *Extractor {
	extractor := &Extractor{raw: raw, size: size, dataCheck: sectCheck, goarch: raw.GoArch()}
	var validators []validator
	if goStringSym != nil {
		validators = append(validators, func(addr, size uint64) bool {
			return goStringSym.Addr <= addr && addr+size <= goStringSym.Addr+goStringSym.Size
		})
	} else {
		if sectCheck != nil {
			validators = append(validators, sectCheck)
		}
		validators = append(validators, extractor.checkAddrString)
	}

	extractor.validators = validators
	return extractor
}

func (e *Extractor) Validate(addr, size uint64) bool {
	if size == 0 || size > e.size || addr+size < addr {
		return false
	}
	for _, v := range e.validators {
		if !v(addr, size) {
			return false
		}
	}
	return true
}

func (e *Extractor) ValidateReference(p PossibleStr) bool {
	if !p.Copy && !p.Read && !p.Array && !p.Jump {
		return e.Validate(p.Addr, p.Size)
	}
	return p.Size > 0 && p.Size <= e.size && p.Addr+p.Size >= p.Addr && e.dataCheck != nil && e.dataCheck(p.Addr, p.Size)
}

// SetPointerTable enables validation of indirect references from slice tables.
func (e *Extractor) SetPointerTable(expand func(PossibleStr, uint64) []PossibleStr) {
	e.pointerTable = expand
}

func (e *Extractor) Extract(start, end uint64) []PossibleStr {
	return e.ExtractRegion(start, end, true)
}

// ExtractRegion scans one code range. Set whole only when the range contains
// the entire function, including its entry and all incoming branch sites.
func (e *Extractor) ExtractRegion(start, end uint64, whole bool) []PossibleStr {
	if start < e.textStart || end > e.textEnd || start > end {
		slog.Debug("skipping function outside text section", "start", fmt.Sprintf("%#x", start), "end", fmt.Sprintf("%#x", end), "textStart", fmt.Sprintf("%#x", e.textStart), "textEnd", fmt.Sprintf("%#x", e.textEnd))
		return nil
	}

	code := e.text[start-e.textStart : end-e.textStart]

	refs := e.Resolve(e.extractor(code, start))
	if e.raw != nil {
		refs = append(refs, JumpReferences(code, start, e.goarch, e.raw.ReadAddr, e.resolvePointer)...)
	}
	if lookup, ok := ScalarLookup(code, start, e.goarch); ok {
		refs = append(refs, lookup)
	}
	refs = append(refs, CopyReferences(code, start, e.goarch)...)
	refs = append(refs, DescriptorReferences(code, start, e.goarch, e.runtimeCalls)...)
	sliced := SubstringReferences(code, start, e.goarch, e.runtimeCalls)
	for _, ref := range sliced {
		if !ref.Array {
			ref.Check = CheckStringData
		}
		refs = append(refs, ref)
	}
	refs = append(refs, scanDomainTables(code, start, e.goarch, e.pointerTable)...)
	arrays := scanArrayReferences(code, start, e.goarch, e.runtimeCalls, e, sliced, whole)
	for _, a := range arrays {
		if a.Header {
			var ok bool
			a, ok = e.resolveSlice(a)
			if !ok {
				continue
			}
		}
		if e.ValidateReference(a) {
			refs = append(refs, a)
		}
	}
	if e.sliceHeader != nil && e.sliceBacking != nil {
	nextHeader:
		for _, candidate := range traceSliceReads(code, start, e.goarch, e.runtimeCalls, e.possibleSlice) {
			for _, a := range arrays {
				if a.Header && a.Addr == candidate.Addr {
					continue nextHeader
				}
			}
			if !e.sliceHeader(candidate.Addr) {
				continue
			}
			if a, ok := e.resolveSlice(candidate); ok && e.sliceBacking(a.Addr, a.Size) {
				refs = append(refs, a)
			}
		}
	}
	return refs
}

// The native disassemblers and GOARCH=wasm use 8-byte Go words.
func (e *Extractor) wordSize() uint64 {
	if e.goarch == gore.ArchWASM32 {
		return 4
	}
	return 8
}

func (e *Extractor) Resolve(candidates []PossibleStr) []PossibleStr {
	word := e.wordSize()
	readWord := func(b []byte) uint64 {
		if word == 4 {
			return uint64(binary.LittleEndian.Uint32(b))
		}
		return binary.LittleEndian.Uint64(b)
	}
	out := candidates[:0]
	for _, candidate := range candidates {
		if candidate.Header {
			if e.dataCheck != nil && !e.dataCheck(candidate.Addr, 2*word) {
				continue
			}
			if candidate.TypeAddr != 0 {
				// internal/abi.Type: Size_, PtrBytes and Kind_ for a string.
				typePrefix := 2*word + 8
				if e.dataCheck != nil && !e.dataCheck(candidate.TypeAddr, typePrefix) {
					continue
				}
				typ, err := e.raw.ReadAddr(candidate.TypeAddr, typePrefix)
				if err != nil || uint64(len(typ)) != typePrefix || readWord(typ) != 2*word || readWord(typ[word:]) != word || typ[typePrefix-1]&31 != 24 {
					continue
				}
			}
			header, err := e.raw.ReadAddr(candidate.Addr, 2*word)
			if err != nil || uint64(len(header)) != 2*word {
				continue
			}
			addr := readWord(header)
			if macho, ok := e.raw.(*wrapper.MachoWrapper); ok {
				addr = macho.SlidePointer(addr)
			}
			candidate = PossibleStr{Addr: addr, Size: readWord(header[word:])}
		}
		out = append(out, candidate)
	}
	return out
}

func (e *Extractor) checkAddrString(addr, size uint64) bool {
	if size <= 0 {
		// wtf?
		return false
	}

	if size > e.size {
		// it's obviously a string cannot larger than file size
		return false
	}

	data, err := e.raw.ReadAddr(addr, size)
	if err != nil {
		return false
	}
	return utf8.Valid(data)
}
