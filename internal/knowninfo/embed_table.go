package knowninfo

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"io/fs"
	"strings"
)

const (
	embedHashSize = 16
	// The compiler hashes files up to this size in one call and larger files
	// as a stream. Since Go 1.24 the two paths produce different hashes.
	embedSmallFile = 1024
	embedMaxFile   = 2_000_000_000
	embedMaxName   = 64 << 10
	embedReadChunk = 1 << 20
)

// embedScheme is a set of compiler content-hash schemes.
type embedScheme uint8

const (
	embedSHA256    embedScheme = 1 << iota // Go 1.16 to 1.18: SHA-256
	embedNotSHA256                         // Go 1.19 to 1.23: bitwise NOT of SHA-256
	embedMark01                            // Go 1.24: SHA-256 with the first byte ^ 0x01
	embedMarkFF                            // Go 1.25 and later: SHA-256 with the first byte ^ 0xff

	embedPlain    = embedSHA256 | embedNotSHA256
	embedMarked   = embedMark01 | embedMarkFF
	embedAnyKnown = embedPlain | embedMarked
)

type embedRange struct{ addr, size uint64 }

type embedFile struct {
	name string
	path embedRange
	data embedRange // empty for directories and empty files
}

// embedTable is a fully validated "<variable>.files" compiler symbol.
type embedTable struct {
	embedRange
	files []embedFile
}

type embedDigestKey struct {
	embedRange
	prefixed bool
}

// embedReader decodes file tables from an address space. Budget bounds the
// bytes read for candidates, so overlapping hostile tables cannot multiply work.
type embedReader struct {
	word    uint64
	order   binary.ByteOrder
	read    func(addr, size uint64) ([]byte, error)
	resolve func(raw, slot uint64) uint64
	isData  func(addr, size uint64) bool
	budget  uint64
	digests map[embedDigestKey][embedHashSize]byte
}

func (r *embedReader) uintptr(b []byte) uint64 {
	if r.word == 4 {
		return uint64(r.order.Uint32(b))
	}
	return r.order.Uint64(b)
}

func (r *embedReader) entrySize() uint64 { return 4*r.word + embedHashSize }

func (r *embedReader) spend(n uint64) bool {
	if n > r.budget {
		return false
	}
	r.budget -= n
	return true
}

func (r *embedReader) load(at embedRange) ([]byte, bool) {
	if !r.isData(at.addr, at.size) || !r.spend(at.size) {
		return nil, false
	}
	data, err := r.read(at.addr, at.size)
	return data, err == nil && uint64(len(data)) == at.size
}

// scan finds tables in one data section. A table starts with a slice header
// whose pointer addresses the word following that same header.
func (r *embedReader) scan(base, size uint64, found func(embedTable)) {
	if size > ^uint64(0)-base {
		return
	}
	end := base + size
	start := base + (r.word-base%r.word)%r.word
	header := 3 * r.word
	for start < end && end-start >= header+r.entrySize() {
		// Overlap adjacent reads by a header so none can straddle a boundary.
		n := min(end-start, embedReadChunk+header)
		data, err := r.read(start, n)
		if err == nil && uint64(len(data)) == n {
			for off := uint64(0); off < embedReadChunk && off+header <= n; off += r.word {
				count := r.uintptr(data[off+r.word:])
				if count == 0 || count != r.uintptr(data[off+2*r.word:]) {
					continue
				}
				addr := start + off
				if count > (end-addr-header)/r.entrySize() || r.resolve(r.uintptr(data[off:]), addr) != addr+header {
					continue
				}
				if table, ok := r.table(addr, count); ok {
					found(table)
				}
			}
		}
		if end-start <= embedReadChunk {
			return
		}
		start += embedReadChunk
	}
}

// table validates every entry before hashing any content.
func (r *embedReader) table(addr, count uint64) (embedTable, bool) {
	header, stride := 3*r.word, r.entrySize()
	table := embedTable{embedRange: embedRange{addr, header + count*stride}}
	raw, ok := r.load(table.embedRange)
	if !ok {
		return embedTable{}, false
	}
	table.files = make([]embedFile, 0, min(count, 4096))
	directories := map[string]bool{".": true}
	hasFile := false
	previousDir, previousElem := "", ""
	for i := range count {
		off := header + i*stride
		entry, slot := raw[off:off+stride], addr+off
		file := embedFile{path: embedRange{r.resolve(r.uintptr(entry), slot), r.uintptr(entry[r.word:])}}
		if file.path.size == 0 || file.path.size > embedMaxName {
			return embedTable{}, false
		}
		name, ok := r.load(file.path)
		if !ok {
			return embedTable{}, false
		}
		file.name = string(name)
		dir, elem, isDir, ok := splitEmbedName(file.name)
		// The compiler sorts by directory and then by element.
		if !ok || (i > 0 && (dir < previousDir || (dir == previousDir && elem <= previousElem))) {
			return embedTable{}, false
		}
		previousDir, previousElem = dir, elem

		size := r.uintptr(entry[3*r.word:])
		if isDir {
			if !allZero(entry[2*r.word:]) {
				return embedTable{}, false
			}
			directories[strings.TrimSuffix(file.name, "/")] = true
		} else {
			hasFile = true
			if size > embedMaxFile {
				return embedTable{}, false
			}
			// An empty file points at a shared zero-sized symbol: nothing to claim.
			if size > 0 {
				file.data = embedRange{r.resolve(r.uintptr(entry[2*r.word:]), slot+2*r.word), size}
				if !r.isData(file.data.addr, size) {
					return embedTable{}, false
				}
			}
		}
		table.files = append(table.files, file)
	}
	// Directories exist only as parents of files, and carry no hash. Requiring
	// a file means that every accepted table has cryptographic evidence.
	if !hasFile {
		return embedTable{}, false
	}
	for _, file := range table.files {
		if dir, _, _, _ := splitEmbedName(file.name); !directories[dir] {
			return embedTable{}, false
		}
	}

	schemes := embedAnyKnown
	for i, file := range table.files {
		if strings.HasSuffix(file.name, "/") {
			continue
		}
		off := header + uint64(i+1)*stride - embedHashSize
		if schemes &= r.hashSchemes(file.data, raw[off:off+embedHashSize], schemes); schemes == 0 {
			return embedTable{}, false
		}
	}
	return table, true
}

// hashSchemes returns the candidate schemes that explain a stored hash. All
// files in a table come from one compiler, so callers intersect the results.
// This also works when the Go version is missing or has been rewritten.
func (r *embedReader) hashSchemes(data embedRange, want []byte, candidates embedScheme) embedScheme {
	var matched embedScheme
	large := data.size > embedSmallFile
	if large && candidates&embedMarked != 0 {
		if sum, ok := r.digest(data, true); ok && bytes.Equal(sum[:], want) {
			return candidates & embedMarked
		}
	}
	if large && candidates&embedPlain == 0 {
		return 0
	}
	sum, ok := r.digest(data, false)
	if !ok {
		return 0
	}
	if bytes.Equal(sum[:], want) {
		matched |= embedSHA256
	}
	if !large && bytes.Equal(sum[1:], want[1:]) {
		switch sum[0] ^ want[0] {
		case 0x01:
			matched |= embedMark01
		case 0xff:
			matched |= embedMarkFF
		default:
		}
	}
	for i := range sum {
		sum[i] = ^sum[i]
	}
	if bytes.Equal(sum[:], want) {
		matched |= embedNotSHA256
	}
	return matched & candidates
}

// digest hashes in bounded pieces. Identical files share one string symbol, so
// the cache also keeps repeated content from consuming the budget again.
func (r *embedReader) digest(data embedRange, prefixed bool) ([embedHashSize]byte, bool) {
	key := embedDigestKey{data, prefixed}
	if sum, ok := r.digests[key]; ok {
		return sum, true
	}
	var short [embedHashSize]byte
	if !r.spend(data.size) {
		return short, false
	}
	h := sha256.New()
	if prefixed {
		_, _ = h.Write([]byte{1})
	}
	for off := uint64(0); off < data.size; off += embedReadChunk {
		n := min(data.size-off, embedReadChunk)
		piece, err := r.read(data.addr+off, n)
		if err != nil || uint64(len(piece)) != n {
			return short, false
		}
		_, _ = h.Write(piece)
	}
	copy(short[:], h.Sum(nil))
	r.digests[key] = short
	return short, true
}

func splitEmbedName(name string) (dir, elem string, isDir, ok bool) {
	name, isDir = strings.CutSuffix(name, "/")
	if name == "." || !fs.ValidPath(name) {
		return "", "", false, false
	}
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		return name[:i], name[i+1:], isDir, true
	}
	return ".", name, isDir, true
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}
