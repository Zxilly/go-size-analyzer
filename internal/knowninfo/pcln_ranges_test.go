package knowninfo

import (
	"encoding/binary"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
)

type pclnTestMemory struct {
	wrapper.RawFileWrapper
	data [16]byte
}

func (m *pclnTestMemory) ReadAddr(addr, size uint64) ([]byte, error) {
	return m.data[addr-4096 : addr-4096+size], nil
}

func TestDecodePclnEntries(t *testing.T) {
	// Shared PC program, stack map and stack object list. A partial final
	// batch repeats the first PC after each worker has reused its scratch.
	const count = 16*pclnBatchSize + 3
	const funcs = 128
	const header = funcs + count*8 + 4
	image := make([]byte, header+44+12)
	put := binary.LittleEndian.PutUint32
	put(image, 0xfffffff1)
	image[6], image[7] = 1, 8
	put(image[8:], count)
	put(image[32:], 72)
	put(image[56:], 112)
	put(image[64:], funcs)
	copy(image[113:], []byte{2, 1, 0})
	put(image[header+16:], 1)
	image[header+43] = 3
	put(image[header+48:], 0xffffffff)
	put(image[header+52:], 8)
	entries := make([]uint64, count)
	for i := range entries {
		entries[i] = uint64(i + 1)
		put(image[funcs+i*8+4:], header-funcs)
	}
	entries[count-1] = entries[0]
	// Missing owners must be skipped even if their metadata is malformed.
	put(image[funcs+8+4:], 0xffffffff)
	table, err := newPclnSpans(image, 0x10000)
	require.NoError(t, err)
	k := &KnownInfo{
		Wrapper: &pclnTestMemory{}, Size: uint64(len(image)),
		Sects: &entity.Store{DataSectionsCache: []entity.AddrPos{{Addr: 4096, Size: 16}}},
	}
	const bad = 5*pclnBatchSize + 12
	for _, broken := range []bool{false, true} {
		if broken {
			// A later batch starts on another error. Always return the
			// earlier one and publish only the valid prefix of the table.
			put(image[funcs+bad*8+4:], 0xffffffff)
			put(image[funcs+6*pclnBatchSize*8+4:], 0xffffffff)
		}
		var want []entity.Function
		for _, workers := range []int{1, 2, 4} {
			fns := make([]entity.Function, count)
			owners := make(map[uint64]*entity.Function, count)
			for i, entry := range entries[:count-1] {
				if i != 1 {
					fns[i].Addr = entry
					owners[entry] = &fns[i]
				}
			}
			fns[bad].FullName = "first"
			alias := &fns[count-1]
			alias.Addr = entries[0]
			aliases := map[uint64][]*entity.Function{alias.Addr: {alias}}
			readers := 0
			err := decodePclnEntries(entries, owners, aliases, workers, func() *pclnSpans {
				readers++
				return k.pclnReader(*table, 4096, nil)
			})
			require.Equal(t, workers, readers)
			if broken {
				require.ErrorContains(t, err, "function first metadata")
				require.NotEmpty(t, fns[bad-1].PclnRanges)
				require.Empty(t, fns[bad].PclnRanges)
				require.Empty(t, fns[bad+1].PclnRanges)
			} else {
				require.NoError(t, err)
				require.Contains(t, fns[0].PclnRanges, entity.AddrPos{Addr: table.base + funcs + (count-1)*8, Size: 8, Type: entity.AddrTypeData})
			}
			require.Equal(t, fns[0], *alias)
			require.Equal(t, uint64(3), fns[0].PclnSize.PCSP)
			require.Equal(t, uint64(8), fns[0].PclnSize.GCMaps)
			require.Equal(t, uint64(8), fns[0].PclnSize.AuxData["stack_objects"])
			if workers == 1 {
				want = fns
			} else {
				require.Equal(t, want, fns)
			}
		}
	}
}

func TestPclnSentinelOverflow(t *testing.T) {
	data := make([]byte, 40)
	binary.LittleEndian.PutUint32(data, 0xfffffffb)
	data[7] = 8
	binary.LittleEndian.PutUint64(data[8:], 1)
	_, err := newPclnSpans(data, ^uint64(0)-40)
	require.NoError(t, err)
	_, err = newPclnSpans(data, ^uint64(0)-39)
	require.Error(t, err)
	binary.LittleEndian.PutUint64(data[8:], 1<<63)
	_, err = newPclnSpans(data, 0)
	require.Error(t, err)
}

func TestPclnAliasOrder(t *testing.T) {
	a := &entity.Function{Addr: 1, FullName: "a", Name: "a"}
	b := &entity.Function{Addr: 1, FullName: "a", Name: "b"}
	c := &entity.Function{Addr: 1, FullName: "b", Name: "a"}
	fns := []*entity.Function{c, b, a}
	slices.SortFunc(fns, compareFunctionAddress)
	require.Equal(t, []*entity.Function{a, b, c}, fns)
}
