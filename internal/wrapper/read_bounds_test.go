package wrapper

import (
	"bytes"
	"debug/elf"
	"debug/pe"
	"io"
	"math"
	"testing"

	"github.com/blacktop/go-macho"

	"github.com/stretchr/testify/require"
)

func TestNativeAddressReadsRejectWrappingRanges(t *testing.T) {
	data := []byte{1, 2, 3, 4}
	elfFile := &ElfWrapper{file: &elf.File{Progs: []*elf.Prog{{ProgHeader: elf.ProgHeader{Type: elf.PT_LOAD, Vaddr: 100, Filesz: 4}, ReaderAt: bytes.NewReader(data)}}}}
	peFile := &PeWrapper{imageBase: 0, file: &pe.File{Sections: []*pe.Section{{SectionHeader: pe.SectionHeader{VirtualAddress: 100, Size: 4, Offset: 1}, ReaderAt: bytes.NewReader(data)}}}}
	for name, read := range map[string]func(uint64, uint64) ([]byte, error){"ELF": elfFile.ReadAddr, "PE": peFile.ReadAddr} {
		t.Run(name, func(t *testing.T) {
			got, err := read(101, 2)
			require.NoError(t, err)
			require.Equal(t, []byte{2, 3}, got)
			require.NotPanics(t, func() {
				_, err = read(101, math.MaxUint64)
				require.ErrorIs(t, err, ErrAddrNotFound)
			})
			_, err = read(104, 1)
			require.ErrorIs(t, err, ErrAddrNotFound)
		})
	}
}

type eofReader []byte

func (r eofReader) ReadAt(buf []byte, off int64) (int, error) {
	n, err := bytes.NewReader(r).ReadAt(buf, off)
	if off+int64(n) == int64(len(r)) {
		return n, io.EOF
	}
	return n, err
}

func TestNativeReaderAtFullEOF(t *testing.T) {
	r := eofReader{1, 2, 3, 4}
	md := metadataReader{reader: r, size: 4}
	got, err := md.read(0, 4)
	require.NoError(t, err)
	require.Equal(t, []byte(r), got)
	f, err := macho.NewFile(eofReader(machoBytes("__data", r, 4)))
	require.NoError(t, err)
	got, err = NewMachoWrapper(f).ReadAddr(4096, 4)
	require.NoError(t, err)
	require.Equal(t, []byte(r), got)

	const size = 10 << 20
	sect := &elf.Section{SectionHeader: elf.SectionHeader{Name: ".text", Type: elf.SHT_PROGBITS, Size: size, FileSize: size}, ReaderAt: make(eofReader, size)}
	w := &ElfWrapper{file: &elf.File{Sections: []*elf.Section{sect}}}
	_, got, err = w.Text(size)
	require.NoError(t, err)
	require.Len(t, got, size)
	sect.ReaderAt = r
	_, got, err = w.Text(size)
	require.Error(t, err)
	require.Nil(t, got)
}

func TestNativeAddressReadPhysicalLimits(t *testing.T) {
	r := eofReader{1, 2, 3, 4}
	prog := &elf.Prog{ProgHeader: elf.ProgHeader{Type: elf.PT_LOAD, Filesz: math.MaxUint64}, ReaderAt: r}
	ew := &ElfWrapper{file: &elf.File{Progs: []*elf.Prog{prog}}}
	sect := &pe.Section{SectionHeader: pe.SectionHeader{Size: math.MaxUint32, Offset: 1}, ReaderAt: r}
	pw := &PeWrapper{file: &pe.File{Sections: []*pe.Section{sect}}}
	for _, w := range []RawFileWrapper{ew, pw} {
		for _, n := range []uint64{math.MaxUint64, math.MaxUint32, 5} {
			got, err := w.ReadAddr(0, n)
			require.ErrorIs(t, err, ErrAddrNotFound)
			require.Nil(t, got)
		}
		got, err := w.ReadAddr(0, 4)
		require.NoError(t, err)
		require.Equal(t, []byte(r), got)
	}
	prog.Off = math.MaxInt64 - 1
	_, err := ew.ReadAddr(0, 4)
	require.ErrorIs(t, err, ErrAddrNotFound)
	sect.Offset = 0
	_, err = pw.ReadAddr(0, 4)
	require.ErrorIs(t, err, ErrAddrNotFound)
}
