package knowninfo

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const embedTestBase = 0x400000

type embedImage struct {
	t      *testing.T
	word   uint64
	order  binary.ByteOrder
	data   []byte
	table  uint64
	slots  []uint64 // entry addresses
	reader *embedReader
}

func (m *embedImage) put(addr, value uint64) {
	if m.word == 4 {
		m.order.PutUint32(m.data[addr-embedTestBase:], uint32(value))
	} else {
		m.order.PutUint64(m.data[addr-embedTestBase:], value)
	}
}

func embedTestHash(scheme embedScheme, data string) [32]byte {
	sum := sha256.Sum256([]byte(data))
	switch {
	case scheme&embedMarked != 0 && len(data) > embedSmallFile:
		return sha256.Sum256([]byte("\x01" + data))
	case scheme == embedMark01:
		sum[0] ^= 0x01
	case scheme == embedMarkFF:
		sum[0] ^= 0xff
	case scheme == embedNotSHA256:
		for i := range sum {
			sum[i] = ^sum[i]
		}
	default:
	}
	return sum
}

// newEmbedImage lays out a table as cmd/compile does, starting at an offset
// chosen by the caller. files holds alternating names and contents.
func newEmbedImage(t *testing.T, word uint64, order binary.ByteOrder, scheme embedScheme, offset uint64, files ...string) *embedImage {
	t.Helper()
	m := &embedImage{t: t, word: word, order: order, table: embedTestBase + offset}
	stride := 4*word + embedHashSize
	m.data = make([]byte, offset+3*word+uint64(len(files)/2)*stride)
	str := func(s string) uint64 {
		addr := embedTestBase + uint64(len(m.data))
		m.data = append(m.data, s...)
		return addr
	}
	m.put(m.table, m.table+3*word)
	m.put(m.table+word, uint64(len(files)/2))
	m.put(m.table+2*word, uint64(len(files)/2))
	require.Zero(t, len(files)%2)
	for i := 0; i+1 < len(files); i += 2 {
		slot := m.table + 3*word + uint64(i/2)*stride
		m.slots = append(m.slots, slot)
		name, content := files[i], files[i+1]
		addr := str(name)
		m.put(slot, addr)
		m.put(slot+word, uint64(len(name)))
		if strings.HasSuffix(name, "/") {
			continue
		}
		addr = str(content)
		m.put(slot+2*word, addr)
		m.put(slot+3*word, uint64(len(content)))
		sum := embedTestHash(scheme, content)
		copy(m.data[slot+4*word-embedTestBase:], sum[:embedHashSize])
	}
	m.data = append(m.data, make([]byte, 64)...)
	inside := func(addr, size uint64) bool {
		return addr >= embedTestBase && size <= uint64(len(m.data)) && addr-embedTestBase <= uint64(len(m.data))-size
	}
	m.reader = &embedReader{
		word: word, order: order, isData: inside,
		resolve: func(raw, _ uint64) uint64 { return raw },
		read: func(addr, size uint64) ([]byte, error) {
			if !inside(addr, size) {
				return nil, errors.New("out of range")
			}
			return m.data[addr-embedTestBase:][:size], nil
		},
		budget:  1 << 30,
		digests: make(map[embedDigestKey][embedHashSize]byte),
	}
	return m
}

func (m *embedImage) scan() []embedTable {
	var out []embedTable
	m.reader.scan(embedTestBase, uint64(len(m.data)), func(table embedTable) { out = append(out, table) })
	return out
}

func embedTestFiles() []string {
	return []string{
		"a.txt", "alpha", "empty", "", "static/", "",
		"static/limit", strings.Repeat("x", 1024), "static/over", strings.Repeat("y", 1025), "static/sub/", "",
		"static/sub/z", "deep",
	}
}

func TestEmbedTableSchemesAndLayouts(t *testing.T) {
	for _, scheme := range []embedScheme{embedSHA256, embedNotSHA256, embedMark01, embedMarkFF} {
		for _, word := range []uint64{4, 8} {
			for _, order := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
				// The second offset makes the header straddle a read boundary.
				for _, offset := range []uint64{16, embedReadChunk - word} {
					m := newEmbedImage(t, word, order, scheme, offset, embedTestFiles()...)
					tables := m.scan()
					require.Len(t, tables, 1, "scheme %d word %d %v offset %#x", scheme, word, order, offset)
					require.Equal(t, embedRange{m.table, 3*word + 7*(4*word+16)}, tables[0].embedRange)
					require.Len(t, tables[0].files, 7)
					require.Equal(t, "static/over", tables[0].files[4].name)
					require.Equal(t, uint64(1025), tables[0].files[4].data.size)
					require.Zero(t, tables[0].files[1].data, "empty files own no bytes")
				}
			}
		}
	}
}

func TestEmbedTableRejectsInvalidData(t *testing.T) {
	const w = 8
	for name, corrupt := range map[string]func(*embedImage){
		"self pointer": func(m *embedImage) { m.put(m.table, m.table+2*w) },
		"capacity":     func(m *embedImage) { m.put(m.table+2*w, 8) },
		"huge count":   func(m *embedImage) { m.put(m.table+w, 1<<60); m.put(m.table+2*w, 1<<60) },
		"extra entry":  func(m *embedImage) { m.put(m.table+w, 8); m.put(m.table+2*w, 8) },
		"file hash":    func(m *embedImage) { m.data[m.slots[0]+4*w+15-embedTestBase] ^= 1 },
		"directory hash": func(m *embedImage) {
			m.data[m.slots[2]+4*w-embedTestBase] = 1
		},
		"directory data":    func(m *embedImage) { m.put(m.slots[2]+2*w, m.table) },
		"name length":       func(m *embedImage) { m.put(m.slots[0]+w, 0) },
		"name out of range": func(m *embedImage) { m.put(m.slots[0], 8) },
		"data out of range": func(m *embedImage) { m.put(m.slots[0]+3*w, 1<<20) },
		"data overflow":     func(m *embedImage) { m.put(m.slots[0]+2*w, ^uint64(0)-1) },
		"budget":            func(m *embedImage) { m.reader.budget = 512 },
	} {
		t.Run(name, func(t *testing.T) {
			m := newEmbedImage(t, w, binary.LittleEndian, embedMarkFF, 16, embedTestFiles()...)
			corrupt(m)
			require.Empty(t, m.scan())
		})
	}
	for name, files := range map[string][]string{
		"unsorted":         {"b", "1", "a", "2"},
		"duplicate":        {"a", "1", "a", "1"},
		"plain sort order": {"a/", "", "a/b/", "", "a/b/x", "1", "a/c", "2"},
		"missing parent":   {"a/b", "1"},
		"no files":         {"a/", ""},
		"absolute":         {"/a", "1"},
		"dot":              {".", "1"},
		"parent path":      {"../a", "1"},
		"double slash":     {"a//", ""},
		"invalid UTF-8":    {"a\xff", "1"},
	} {
		t.Run(name, func(t *testing.T) {
			require.Empty(t, newEmbedImage(t, w, binary.LittleEndian, embedMarkFF, 16, files...).scan())
		})
	}
}

func TestEmbedTableRequiresOneHashScheme(t *testing.T) {
	m := newEmbedImage(t, 8, binary.LittleEndian, embedMarkFF, 16, "a", "1", "b", "2")
	require.Len(t, m.scan(), 1)
	sum := embedTestHash(embedMark01, "2")
	copy(m.data[m.slots[1]+32-embedTestBase:], sum[:embedHashSize])
	require.Empty(t, m.scan())
}

func TestEmbedTableSharesContentWork(t *testing.T) {
	content := strings.Repeat("s", 1<<16)
	m := newEmbedImage(t, 8, binary.LittleEndian, embedMarkFF, 16, "a", content, "b", content, "c", content)
	for _, slot := range m.slots[1:] {
		m.put(slot+16, m.reader.uintptr(m.data[m.slots[0]+16-embedTestBase:]))
	}
	m.reader.budget = 1<<16 + 1024
	require.Len(t, m.scan(), 1, "one string symbol is hashed once")
}
