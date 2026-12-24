package knowninfo

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

func TestEmbedRangeShadowedClaim(t *testing.T) {
	k := newMetadataAliasInfo()
	addMetadataAliasDefinitions(t, k, "a", "a.files")
	p, _ := k.Deps.GetPackage("a")
	q := entity.NewPackage()
	q.Name = "b"
	require.NotNil(t, k.KnownAddr.InsertSymbolFromDWARF(entity.NewSymbol("other", 0x1000, 16, entity.AddrTypeData), q))
	require.Same(t, q, k.KnownAddr.SymbolAddrSpace[0x1000].Pkg)
	for _, size := range []uint64{16, 8, 8} {
		k.claimEmbedRange(p, "files", embedRange{addr: 0x1000, size: size}, entity.AddrRoleDefinition, true)
		require.Len(t, p.Symbols, 1)
	}
	var sizes []uint64
	for a := range k.KnownAddr.SymbolAddrSpace.All {
		if a.Pkg == p {
			sizes = append(sizes, a.Size)
		}
	}
	require.Equal(t, []uint64{8, 16}, sizes)
}
