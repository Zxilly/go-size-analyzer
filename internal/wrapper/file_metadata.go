package wrapper

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

// MetadataRange describes encoded bytes in the input file, not virtual memory.
type MetadataRange struct {
	entity.FileRange
	Source string
}

// SymbolMetadata connects a native symbol's records to its defined address.
// It does not infer the size or ownership of the symbol's code or data.
type SymbolMetadata struct {
	Name   string
	Addr   uint64
	Type   entity.AddrType
	Ranges []MetadataRange
}

// FileMetadata contains recognized structures and symbol-associated records.
// Overlapping ranges are intentional; the file ledger resolves their union.
type FileMetadata struct {
	Ranges  []MetadataRange
	Symbols []SymbolMetadata
}

// LoadFileMetadata reads native metadata with physical file bounds. A malformed
// table returns no claims; callers may retain their existing section analysis.
func LoadFileMetadata(w RawFileWrapper, reader io.ReaderAt, size uint64) (FileMetadata, error) {
	result, err := LoadPartialFileMetadata(w, reader, size)
	if err != nil {
		return FileMetadata{}, err
	}
	return result, nil
}

// LoadPartialFileMetadata retains individually validated ranges and records
// when a later table or record fails. The caller must report the error.
func LoadPartialFileMetadata(w RawFileWrapper, reader io.ReaderAt, size uint64) (FileMetadata, error) {
	r := metadataReader{reader, size}
	switch f := w.(type) {
	case *ElfWrapper:
		return f.loadFileMetadata(r)
	case *PeWrapper:
		return f.loadFileMetadata(r)
	case *MachoWrapper:
		return f.loadFileMetadata(r)
	default:
		return FileMetadata{}, nil
	}
}

func readFullAt(r io.ReaderAt, buf []byte, off int64) error {
	n, err := r.ReadAt(buf, off)
	if n == len(buf) && err == io.EOF {
		return nil
	}
	if err != nil {
		return err
	}
	if n != len(buf) {
		return io.ErrUnexpectedEOF
	}
	return nil
}

// ReaderAt offsets are relative to the segment for ELF/PE. Check the
// absolute file range too, before probing its last byte and allocating.
func readBacked(r io.ReaderAt, base, off, size uint64) ([]byte, error) {
	if r == nil || size == 0 || size > uint64(^uint(0)>>1) || base > math.MaxInt64 ||
		off > math.MaxInt64-base || size > math.MaxInt64-base-off {
		return nil, ErrAddrNotFound
	}
	var last [1]byte
	if readFullAt(r, last[:], int64(off+size-1)) != nil {
		return nil, ErrAddrNotFound
	}
	b := make([]byte, size)
	if err := readFullAt(r, b, int64(off)); err != nil {
		return nil, err
	}
	return b, nil
}

type metadataReader struct {
	reader io.ReaderAt
	size   uint64
}

func (r metadataReader) check(off, size uint64) error {
	if off > r.size || size > r.size-off || off > math.MaxInt64 || size > math.MaxInt64-off {
		return fmt.Errorf("metadata range [%#x, +%#x) outside file of size %#x", off, size, r.size)
	}
	return nil
}

func (r metadataReader) read(off, size uint64) ([]byte, error) {
	if err := r.check(off, size); err != nil {
		return nil, err
	}
	if size > uint64(int(^uint(0)>>1)) {
		return nil, fmt.Errorf("metadata range too large to read: %#x", size)
	}
	data := make([]byte, int(size))
	if size == 0 {
		return data, nil
	}
	if r.reader == nil {
		return nil, errors.New("missing metadata reader")
	}
	if err := readFullAt(r.reader, data, int64(off)); err != nil {
		return nil, err
	}
	return data, nil
}

func (r metadataReader) add(result *FileMetadata, off, size uint64, source string) error {
	if err := r.check(off, size); err != nil {
		return err
	}
	if size != 0 {
		result.Ranges = append(result.Ranges, metadataRange(off, size, source))
	}
	return nil
}

func metadataRange(off, size uint64, source string) MetadataRange {
	return MetadataRange{FileRange: entity.FileRange{Offset: off, Size: size}, Source: source}
}

func metadataProduct(count, stride uint64) (uint64, error) {
	if stride != 0 && count > math.MaxUint64/stride {
		return 0, fmt.Errorf("metadata table size overflows: %d records of %d bytes", count, stride)
	}
	return count * stride, nil
}

// metadataName retains the encoded terminator and any leading name decoration
// in its file range. Shared names are deliberately returned for every reference.
func metadataName(table []byte, off uint64) (string, uint64, error) {
	if off >= uint64(len(table)) {
		return "", 0, fmt.Errorf("symbol name offset %#x outside string table", off)
	}
	n := bytes.IndexByte(table[off:], 0)
	if n < 0 {
		return "", 0, fmt.Errorf("unterminated symbol name at %#x", off)
	}
	return string(table[off : off+uint64(n)]), uint64(n) + 1, nil
}

func metadataSymbolName(name string) bool {
	return name != "" && name != GoStringSymbol && !ignoreSymbols.Contains(name)
}

func isDotDebugSection(name string) bool {
	return strings.HasPrefix(name, ".debug_") || strings.HasPrefix(name, ".zdebug_")
}

func isMachoDebugSection(name string) bool {
	return strings.HasPrefix(name, "__debug_") || strings.HasPrefix(name, "__zdebug_")
}

func metadataDebugSection(name string) bool {
	return isDotDebugSection(name) || isMachoDebugSection(name)
}
