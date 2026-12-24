package wrapper

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/blacktop/go-macho"
	fc "github.com/blacktop/go-macho/pkg/fixupchains"
	"github.com/blacktop/go-macho/types"
	"github.com/stretchr/testify/require"
)

func chainedImage(t *testing.T, format fc.DCPtrKind, base uint64) *MachoWrapper {
	t.Helper()
	var b bytes.Buffer
	write := func(v any) { require.NoError(t, binary.Write(&b, binary.LittleEndian, v)) }
	write([8]uint32{0xfeedfacf, uint32(types.CPUAmd64), 3, 2, 2, 88})
	seg := types.Segment64{LoadCmd: types.LC_SEGMENT_64, Len: 72, Addr: base, Memsz: 4096, Filesz: 180}
	copy(seg.Name[:], "__TEXT")
	write(seg)
	write([4]uint32{uint32(types.LC_DYLD_CHAINED_FIXUPS), 16, 120, 60})
	write([7]uint32{0, 28, 60, 60})
	write([2]uint32{1, 8}) // one segment
	write(fc.DyldChainedStartsInSegment{Size: 24, PageSize: 4096, PointerFormat: format, PageCount: 1})
	write(uint16(0))
	f, err := macho.NewFile(bytes.NewReader(b.Bytes()))
	require.NoError(t, err)
	w := NewMachoWrapper(f)
	require.True(t, w.HasChainedFixups())
	require.Equal(t, format, w.fixups.PointerFormat)
	return w
}

func TestChainedSlidePointer(t *testing.T) {
	const base = 1 << 32
	for _, tc := range []struct {
		format    fc.DCPtrKind
		base, raw uint64
	}{
		{fc.DYLD_CHAINED_PTR_64, base, 1<<51 | base | 32},
		{fc.DYLD_CHAINED_PTR_64_OFFSET, base, 1<<51 | 32},
		{fc.DYLD_CHAINED_PTR_ARM64E, base, 1<<51 | base | 32},
		{fc.DYLD_CHAINED_PTR_ARM64E, base, 1<<63 | 32},
		{fc.DYLD_CHAINED_PTR_ARM64E_USERLAND, base, 1<<51 | 32},
		{fc.DYLD_CHAINED_PTR_ARM64E_USERLAND24, base, 1<<63 | 32},
		{fc.DYLD_CHAINED_PTR_ARM64E_KERNEL, base, 1<<51 | 32},
		{fc.DYLD_CHAINED_PTR_ARM64E_FIRMWARE, base, 1<<51 | base | 32},
		{fc.DYLD_CHAINED_PTR_32, 4096, 1<<26 | 4096 | 32},
	} {
		w := chainedImage(t, tc.format, tc.base)
		require.Equal(t, tc.base+32, w.SlidePointer(tc.raw), "format %d", tc.format)
		require.Equal(t, w.file.SlidePointer(tc.raw), w.SlidePointer(tc.raw))
		require.Zero(t, w.SlidePointer(0))
	}
}

func TestChainedSelfBindAddends(t *testing.T) {
	const base, symbol = 1 << 32, 0x100010000
	for _, tc := range []struct {
		name         string
		format       fc.ImportFormat
		addend       int64
		inline, want uint64
	}{
		{"positive", fc.DC_IMPORT_ADDEND, 16, 0, symbol + 16},
		{"negative", fc.DC_IMPORT_ADDEND, -16, 0, symbol - 16},
		{"combined", fc.DC_IMPORT_ADDEND, -16, 4, symbol - 12},
		{"wide positive", fc.DC_IMPORT_ADDEND64, 1 << 32, 0, symbol + 1<<32},
		{"wide negative", fc.DC_IMPORT_ADDEND64, -1 << 32, 0, symbol - 1<<32},
		{"wide combined", fc.DC_IMPORT_ADDEND64, 16, 4, symbol + 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Import ordinal zero binds to the image's own symbol at name offset zero.
			var record fc.Import = fc.DyldChainedImportAddend{AddendVal: int32(tc.addend)}
			if tc.format == fc.DC_IMPORT_ADDEND64 {
				record = fc.DyldChainedImportAddend64{AddendVal: uint64(tc.addend)}
			}
			const slot = 32 + 72 + 16 + 24 // header and three load commands
			const fixups = slot + 8
			names := uint32(60 + binary.Size(record))
			symtab := fixups + names + 4
			raw := uint64(1)<<63 | tc.inline<<24
			var b bytes.Buffer
			write := func(v any) { require.NoError(t, binary.Write(&b, binary.LittleEndian, v)) }
			write([8]uint32{0xfeedfacf, uint32(types.CPUAmd64), 3, 2, 3, slot - 32})
			seg := types.Segment64{LoadCmd: types.LC_SEGMENT_64, Len: 72, Addr: base, Memsz: 4096, Filesz: uint64(symtab) + 21}
			copy(seg.Name[:], "__TEXT")
			write(seg)
			write([4]uint32{uint32(types.LC_DYLD_CHAINED_FIXUPS), 16, fixups, names + 4})
			write([6]uint32{uint32(types.LC_SYMTAB), 24, symtab, 1, symtab + 16, 5})
			write(raw)
			write([7]uint32{0, 28, 60, names, 1, uint32(tc.format), 0})
			write([2]uint32{1, 8})
			write(fc.DyldChainedStartsInSegment{Size: 24, PageSize: 4096, PointerFormat: fc.DYLD_CHAINED_PTR_64, PageCount: 1})
			write(uint16(slot))
			write(record)
			b.WriteString("sym\x00")
			write([2]uint32{1, 0x03}) // string index, N_ABS | N_EXT
			write(uint64(symbol))
			b.WriteString("\x00sym\x00")

			f, err := macho.NewFile(bytes.NewReader(b.Bytes()))
			require.NoError(t, err)
			w := NewMachoWrapper(f)
			require.Equal(t, uint64(symbol), w.selfBinds["sym"])
			require.Equal(t, tc.want, w.SlidePointerAt(raw, base+slot))
		})
	}
}

func TestConcurrentChainedSlidePointer(t *testing.T) {
	w := chainedImage(t, fc.DYLD_CHAINED_PTR_64_OFFSET, 1<<32)
	dcf, err := w.file.DyldChainedFixups()
	require.NoError(t, err)
	var wg sync.WaitGroup
	// Simulate a separate slot-based decoder switching formats.
	wg.Go(func() {
		for range 1000 {
			dcf.PointerFormat = fc.DYLD_CHAINED_PTR_64
			dcf.PointerFormat = fc.DYLD_CHAINED_PTR_64_OFFSET
		}
	})
	for range 12 {
		wg.Go(func() {
			for range 1000 {
				if w.SlidePointer(1<<51|32) != 1<<32|32 || w.SlidePointer(1<<63) != 1<<63 {
					t.Error("unexpected rebase or unresolved bind")
					return
				}
			}
		})
	}
	wg.Wait()
}

func TestDarwinChainedCorpus(t *testing.T) {
	root := os.Getenv("TESTDATA_PATH")
	if root == "" {
		root = filepath.Join("..", "..", "scripts", "bins")
	}
	paths, err := filepath.Glob(filepath.Join(root, "bin-darwin-*"))
	require.NoError(t, err)
	if len(paths) == 0 {
		t.Skip("Darwin corpus unavailable")
	}
	checked := 0
	for _, path := range paths {
		f, err := macho.Open(path)
		require.NoError(t, err, path)
		w := NewMachoWrapper(f)
		if w.HasChainedFixups() {
			dcf, err := f.DyldChainedFixups()
			require.NoError(t, err)
			for _, start := range dcf.Starts {
				if start.PointerFormat != fc.DYLD_CHAINED_PTR_64_OFFSET && start.PointerFormat != fc.DYLD_CHAINED_PTR_64 {
					continue
				}
				for page, offset := range start.PageStarts {
					if offset&fc.DYLD_CHAINED_PTR_START_MULTI != 0 {
						continue
					}
					off := start.SegmentOffset + uint64(page)*uint64(start.PageSize) + uint64(offset)
					var b [8]byte
					require.NoError(t, readFullAt(f, b[:], int64(off)))
					raw := f.ByteOrder.Uint64(b[:])
					if raw == 0 || fc.Generic64IsBind(raw) {
						continue
					}
					slot, err := f.GetVMAddress(off)
					require.NoError(t, err)
					want, err := f.GetSlidPointerAtAddress(slot)
					require.NoError(t, err)
					require.Equal(t, want, w.SlidePointerAt(raw, slot), path)
					checked++
				}
			}
		}
		require.NoError(t, f.Close())
	}
	t.Logf("checked %d chain starts in %d binaries", checked, len(paths))
}
