package wrapper

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLargeELFText(t *testing.T) {
	const size = 10<<20 + 17
	data := make([]byte, size)
	data[0], data[size-1] = 1, 2
	section := &elf.Section{
		SectionHeader: elf.SectionHeader{
			Name: ".text", Addr: 0x400000, Offset: 0x1000, Size: size, FileSize: size, Type: elf.SHT_PROGBITS,
		},
		ReaderAt: bytes.NewReader(data),
	}
	w := ElfWrapper{file: &elf.File{Sections: []*elf.Section{section}}}
	address, got, err := w.Text(section.Offset + size)
	require.NoError(t, err)
	assert.Equal(t, section.Addr, address)
	assert.Equal(t, data, got)

	section.ReaderAt = bytes.NewReader(data[:size-1])
	_, _, err = w.Text(section.Offset + size)
	require.ErrorIs(t, err, io.EOF)
}

func TestGoArchReturnsExpectedArchitectures(t *testing.T) {
	tests := []struct {
		machine      elf.Machine
		expectedArch string
		byteOrder    binary.ByteOrder
	}{
		{elf.EM_386, "386", binary.LittleEndian},
		{elf.EM_X86_64, "amd64", binary.LittleEndian},
		{elf.EM_ARM, "arm", binary.LittleEndian},
		{elf.EM_AARCH64, "arm64", binary.LittleEndian},
		{elf.EM_PPC64, "ppc64", binary.BigEndian},      // Adjusted for big endian
		{elf.EM_PPC64, "ppc64le", binary.LittleEndian}, // Explicitly little endian
		{elf.EM_S390, "s390x", binary.BigEndian},
		{0, "", binary.LittleEndian}, // Test for an unsupported machine type
	}

	for _, test := range tests {
		mockFile := new(elf.File)
		mockFile.FileHeader = elf.FileHeader{
			Machine:   test.machine,
			ByteOrder: test.byteOrder,
		}
		wrapper := ElfWrapper{file: mockFile}

		arch := wrapper.GoArch()
		assert.Equal(t, test.expectedArch, arch)
	}
}
