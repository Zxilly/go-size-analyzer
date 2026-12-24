package wrapper

import (
	"bufio"
	"bytes"
	"debug/dwarf"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"runtime/debug"
	"strings"

	"github.com/ZxillyFork/gore"
	"github.com/ZxillyFork/gosym"
	"github.com/eliben/watgo"
	"github.com/eliben/watgo/wasmir"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

type WasmWrapper struct {
	module         *wasmir.Module
	memory         []byte
	sections       map[string]wasmSection
	functionSizes  []uint64
	functionRanges []entity.FileRange
	wasm32Indices  map[uint64]uint64
	zeroBased      bool
	fileMappings   []entity.FileMapping
	mappingsDirty  bool
	fileMetadata   []entity.FileRange
}

type wasmSection struct {
	offset       uint64
	size         uint64
	kind         byte
	parsed       bool
	originalName string
}

var _ RawFileWrapper = (*WasmWrapper)(nil)

const funcValueOffset = 0x1000

// IndexFunctions maps Go PCs to code bodies before package filtering.
func (w *WasmWrapper) IndexFunctions(arch string, funcs []gosym.Func) error {
	w.wasm32Indices = nil
	w.zeroBased = false
	if arch != gore.ArchWASM32 {
		// Go 1.28 removed the 0x1000 bias from GOARCH=wasm indices.
		w.zeroBased = len(funcs) > 0 && funcs[0].Entry == 0
		return nil
	}
	// wasm32 uses nonuniform logical PCs. The Go linker emits both tables
	// in text order, including go:buildid but excluding imports.
	if len(funcs) != len(w.functionRanges) {
		return fmt.Errorf("wasm32: %d pclntab entries for %d code bodies", len(funcs), len(w.functionRanges))
	}
	indices := make(map[uint64]uint64, len(funcs))
	var previous uint64
	for i := range funcs {
		pc := funcs[i].Entry
		if i > 0 && pc <= previous {
			return fmt.Errorf("wasm32: unordered pclntab entry at index %d", i)
		}
		indices[pc] = uint64(i)
		previous = pc
	}
	w.wasm32Indices = indices
	return nil
}

func (w *WasmWrapper) functionIndex(pc uint64, modern bool) (uint64, bool) {
	if w.wasm32Indices != nil {
		index, ok := w.wasm32Indices[pc]
		return index, ok
	}
	if w.zeroBased {
		return pc, true
	}
	// GOARCH=wasm stores PC_F directly since Go 1.25 and PC_F << 16 before it.
	if !modern {
		pc >>= 16
	}
	return pc - funcValueOffset, pc >= funcValueOffset
}

func (w *WasmWrapper) GetFunctionSize(pc uint64, modern bool) uint64 {
	idx, ok := w.functionIndex(pc, modern)
	if !ok || idx >= uint64(len(w.functionSizes)) {
		return 0
	}
	return w.functionSizes[idx]
}

func readWasmUint32(r io.ByteReader) (uint32, uint64, error) {
	var value uint32
	for i := 0; ; i++ {
		b, err := r.ReadByte()
		if err != nil {
			return 0, uint64(i), err
		}
		if i == 4 && b&0xf0 != 0 {
			return 0, uint64(i + 1), errors.New("WebAssembly uint32 LEB128 overflow")
		}
		value |= uint32(b&0x7f) << (7 * i)
		if b&0x80 == 0 {
			return value, uint64(i + 1), nil
		}
	}
}

func wasmSectionName(id byte) string {
	switch id {
	case 1:
		return "type"
	case 2:
		return "import"
	case 3:
		return "function"
	case 4:
		return "table"
	case 5:
		return "memory"
	case 6:
		return "global"
	case 7:
		return "export"
	case 8:
		return "start"
	case 9:
		return "element"
	case 10:
		return "code"
	case 11:
		return "data"
	case 12:
		return "data_count"
	case 13:
		return "tag"
	default:
		return fmt.Sprintf("section_%d", id)
	}
}

func readCustomSectionName(r *bufio.Reader, payloadSize uint64) (string, error) {
	nameSize, sizeBytes, err := readWasmUint32(r)
	if err != nil {
		return "", err
	}
	if sizeBytes > payloadSize || uint64(nameSize) > payloadSize-sizeBytes {
		return "", io.ErrUnexpectedEOF
	}
	name := make([]byte, nameSize)
	if _, err = io.ReadFull(r, name); err != nil {
		return "", err
	}
	return string(name), nil
}

// LoadRaw records file-backed section boundaries and encoded function sizes.
// watgo exposes a semantic IR, so these byte-level details must be read from
// the original module rather than inferred from decoded instructions.
func (w *WasmWrapper) LoadRaw(reader io.ReaderAt, size uint64) error {
	if size > math.MaxInt64 {
		return errors.New("WebAssembly file is too large")
	}

	r := bufio.NewReader(io.NewSectionReader(reader, 0, int64(size)))
	header := make([]byte, 8)
	if _, err := io.ReadFull(r, header); err != nil {
		return fmt.Errorf("read WebAssembly header: %w", err)
	}
	if !bytes.Equal(header[:4], []byte{'\x00', 'a', 's', 'm'}) ||
		!bytes.Equal(header[4:], []byte{'\x01', '\x00', '\x00', '\x00'}) {
		return errors.New("invalid WebAssembly header")
	}

	w.sections = make(map[string]wasmSection)
	w.functionSizes = nil
	w.functionRanges = nil
	w.wasm32Indices = nil
	w.zeroBased = false
	w.fileMappings = nil
	w.mappingsDirty = false
	w.fileMetadata = nil
	var names sectionNames
	var seen [12]bool
	// GoRE normally supplies the decoded globals, including imported
	// slots. Standalone layout reads decode only import/global sections.
	var globals []wasmir.Global
	if w.module != nil {
		globals = w.module.Globals
	}
	globalSections := header
	offset := uint64(len(header))
	for offset < size {
		sectionOffset := offset
		sectionID, err := r.ReadByte()
		if err != nil {
			return fmt.Errorf("read WebAssembly section id: %w", err)
		}
		offset++

		payloadSize, sizeBytes, err := readWasmUint32(r)
		if err != nil {
			return fmt.Errorf("read WebAssembly section size: %w", err)
		}
		offset += sizeBytes
		if offset > size || uint64(payloadSize) > size-offset {
			return errors.New("WebAssembly section exceeds file size")
		}

		name := wasmSectionName(sectionID)
		if sectionID == 6 || sectionID == 10 || sectionID == 11 {
			if seen[sectionID] {
				return fmt.Errorf("duplicate WebAssembly %s section", name)
			}
			seen[sectionID] = true
		}
		w.fileMetadata = append(w.fileMetadata, entity.FileRange{Offset: sectionOffset, Size: offset - sectionOffset})
		limited := &io.LimitedReader{R: r, N: int64(payloadSize)}
		sectionReader := bufio.NewReader(limited)
		switch sectionID {
		case 0:
			name, err = readCustomSectionName(sectionReader, uint64(payloadSize))
			if err == nil {
				consumed := uint64(payloadSize) - uint64(limited.N) - uint64(sectionReader.Buffered())
				w.fileMetadata = append(w.fileMetadata, entity.FileRange{Offset: offset, Size: consumed})
			}
		case 2, 6:
			if w.module == nil {
				payload, readErr := io.ReadAll(sectionReader)
				if readErr != nil {
					return readErr
				}
				globalSections = append(globalSections, sectionID)
				globalSections = binary.AppendUvarint(globalSections, uint64(payloadSize))
				globalSections = append(globalSections, payload...)
				if sectionID == 6 {
					module, decodeErr := watgo.DecodeWASM(globalSections)
					if decodeErr != nil {
						return decodeErr
					}
					globals = module.Globals
				}
			}
		case 10:
			w.functionSizes, w.functionRanges, err = w.readCodeLayout(sectionReader, offset)
		case 11:
			err = w.readDataLayout(sectionReader, offset, globals)
		default:
		}
		if err != nil {
			return fmt.Errorf("read WebAssembly section %q: %w", name, err)
		}
		if _, err = io.Copy(io.Discard, sectionReader); err != nil {
			return fmt.Errorf("read WebAssembly section %q: %w", name, err)
		}
		if limited.N != 0 {
			return fmt.Errorf("WebAssembly section %q is truncated", name)
		}

		offset += uint64(payloadSize)
		originalName := name
		name = names.unique(originalName)
		w.sections[name] = wasmSection{
			kind: sectionID, parsed: true, originalName: originalName,
			offset: sectionOffset,
			size:   offset - sectionOffset,
		}
	}
	w.normalizeFileMappings()
	return nil
}

func (*WasmWrapper) Text(_ uint64) (textStart uint64, text []byte, err error) {
	return textStart, nil, errors.New("text section not supported")
}

func (w *WasmWrapper) GoArch() string {
	if w.wasm32Indices != nil {
		return gore.ArchWASM32
	}
	return gore.ArchWASM
}

func (w *WasmWrapper) ReadAddr(addr, size uint64) ([]byte, error) {
	end := addr + size
	if end > uint64(len(w.memory)) || end < addr {
		return nil, fmt.Errorf("read addr 0x%x size 0x%x out of range (memory size 0x%x)", addr, size, len(w.memory))
	}
	return w.memory[addr:end], nil
}

func (*WasmWrapper) LoadSymbols(func(name string, addr uint64, size uint64, typ entity.AddrType), func(addr uint64, size uint64)) error {
	return errors.New("load symbols not supported")
}

func (w *WasmWrapper) LoadSections() *entity.Store {
	store := entity.NewStore()

	// Linear memory is modeled as a virtual address space so that type descriptors
	// and pclntab metadata (which use linear-memory offsets as addresses) can be
	// looked up via IsData(), without contributing to file-size accounting.
	memSize := uint64(len(w.memory))
	if memSize > 0 {
		store.Sections["memory.data"] = &entity.Section{
			Name:           "memory.data",
			Size:           memSize,
			Addr:           0,
			AddrEnd:        memSize,
			VirtualSection: true,
			ContentType:    entity.SectionContentData,
		}
	}

	return store
}

func (*WasmWrapper) DWARF() (*dwarf.Data, error) {
	return nil, errors.New("dwarf section not supported")
}

// wasmDataSegmentRanges returns the sorted, merged virtual-address intervals
// [start, end) covered by active (non-passive) DataSegments. These are the
// ranges in linear memory that have actual file-backed bytes.
func (w *WasmWrapper) wasmDataSegmentRanges() []addrInterval {
	if len(w.fileMappings) != 0 {
		raw := make([]addrInterval, 0, len(w.fileMappings))
		for _, m := range w.FileAddressMappings() {
			raw = append(raw, addrInterval{start: m.Addr, end: m.Addr + m.Size})
		}
		return mergeAddrIntervals(raw)
	}
	if w.module == nil {
		return nil
	}
	raw := make([]addrInterval, 0, len(w.module.Data))
	for i := range w.module.Data {
		d := &w.module.Data[i]
		if d.Mode != wasmir.DataSegmentModeActive || d.MemoryIndex != 0 {
			continue
		}
		off := d.OffsetI64
		if len(d.OffsetExpr) > 0 {
			var err error
			off, err = wasmOffset(d.OffsetExpr, w.module.Globals)
			if err != nil {
				continue
			}
		}
		if off < 0 {
			continue
		}
		start := uint64(off)
		end := start + uint64(len(d.Init))
		if end > start {
			raw = append(raw, addrInterval{start: start, end: end})
		}
	}
	return mergeAddrIntervals(raw)
}

func wasmMergedSymbolRanges(symbols entity.AddrSpace, typ entity.AddrType) []addrInterval {
	raw := make([]addrInterval, 0, len(symbols))
	for _, addr := range symbols {
		if addr.Type != typ || addr.Size == 0 {
			continue
		}

		start := addr.Addr
		end := start + addr.Size
		if end < start {
			end = ^uint64(0)
		}

		raw = append(raw, addrInterval{start: start, end: end})
	}
	return mergeAddrIntervals(raw)
}

// ComputeDataSectUsed returns the number of file-backed bytes in the Wasm
// data section covered by attributed data symbols. It intersects each symbol's
// virtual-address range with the actual DataSegment intervals so that
// zero-initialized linear-memory pages do not inflate the count.
func (w *WasmWrapper) ComputeDataSectUsed(symbols entity.AddrSpace) uint64 {
	segmentRanges := w.wasmDataSegmentRanges()
	if len(segmentRanges) == 0 {
		return 0
	}

	symbolRanges := wasmMergedSymbolRanges(symbols, entity.AddrTypeData)
	if len(symbolRanges) == 0 {
		return 0
	}

	return intersectAddrIntervalsSize(symbolRanges, segmentRanges)
}

func (w *WasmWrapper) GetSections(codeSectUsed, dataSectUsed uint64) []*entity.Section {
	ret := make([]*entity.Section, 0, len(w.sections))
	for name, sect := range w.sections {
		knownSize := uint64(0)
		isDebug := strings.HasPrefix(name, ".debug") || strings.HasPrefix(name, "custom_.debug")
		fileSize := sect.size
		if sect.kind == 10 || (!sect.parsed && name == "code") {
			if codeSectUsed <= fileSize {
				knownSize = codeSectUsed
			} else {
				knownSize = fileSize
				slog.Warn("known code size is greater than code section size")
			}
		} else if sect.kind == 11 || (!sect.parsed && name == "data") {
			if dataSectUsed <= fileSize {
				knownSize = dataSectUsed
			} else {
				knownSize = fileSize
				slog.Warn("known data size is greater than data section size")
			}
		}

		ret = append(ret, &entity.Section{
			Name:      name,
			Size:      fileSize,
			FileSize:  fileSize,
			KnownSize: knownSize,
			Offset:    sect.offset,
			End:       sect.offset + fileSize,
			Debug:     isDebug,
		})
	}
	return ret
}

var (
	infoStart, _ = hex.DecodeString("3077af0c9274080241e1c107e6d618e6")
	infoEnd, _   = hex.DecodeString("f932433186182072008242104116d8f2")
)

func (w *WasmWrapper) GetModInfo() *debug.BuildInfo {
	data := w.memory

	startMarkerLocation := bytes.Index(data, infoStart)
	if startMarkerLocation == -1 {
		return nil
	}

	searchForEndMarkerFrom := startMarkerLocation + len(infoStart)
	if searchForEndMarkerFrom > len(data) {
		return nil
	}

	remainingData := data[searchForEndMarkerFrom:]
	endMarkerRelativeLocation := bytes.Index(remainingData, infoEnd)

	if endMarkerRelativeLocation == -1 {
		return nil
	}

	sliceEndIndex := searchForEndMarkerFrom + endMarkerRelativeLocation + len(infoEnd)

	modinfo := string(data[startMarkerLocation:sliceEndIndex])

	bi, err := debug.ParseBuildInfo(modinfo)
	if err != nil {
		return nil
	}
	return bi
}

var _ RawFileWrapper = (*WasmWrapper)(nil)
