package knowninfo

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

func TestInitSliceNonDataConflict(t *testing.T) {
	k := newMetadataAliasInfo()
	for _, order := range [][2]uint64{{0x1000, 0x3000}, {0x3000, 0x1000}} {
		headers := make(map[uint64]*initSlice)
		for i, a := range order {
			require.True(t, k.addInitSlice(headers, &entity.Function{}, disasm.InitSlice{Header: 0x2000, Addr: a, Len: 8}))
			require.Equal(t, i == 1 || a == 0x3000, headers[0x2000].conflict)
		}
	}
}
