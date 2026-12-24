package knowninfo

import (
	"testing"

	"github.com/ZxillyFork/gore"
	"github.com/eliben/watgo/wasmir"
	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
)

func TestAnalyzeWasmStringsMarksScanStatus(t *testing.T) {
	w := wrapper.NewWrapper(gore.WasmInfo{
		Module: &wasmir.Module{
			Funcs: []wasmir.Function{
				{Body: []wasmir.Instruction{{Kind: wasmir.InstrNop}}},
			},
		},
		Memory: make([]byte, 64),
	})
	store := entity.NewStore()
	k := &KnownInfo{
		Size:        64,
		Wrapper:     w,
		Sects:       store,
		KnownAddr:   entity.NewKnownAddr(store),
		VersionFlag: VersionFlag{Meq125: true},
	}
	k.Deps = NewDependencies(k)
	pkg := entity.NewPackage()
	pkg.Name = "main"
	k.Deps.Trie.Put("main", pkg)

	scanned := &entity.Function{Name: "scanned", Addr: 0x1000, Wasm: true}
	scanned.Init()
	skipped := &entity.Function{Name: "skipped", Addr: 0x1005, Wasm: true}
	skipped.Init()
	require.True(t, pkg.AddFuncIfNotExists("main.go", scanned))
	require.True(t, pkg.AddFuncIfNotExists("main.go", skipped))

	k.AnalyzeWasmStrings()
	require.True(t, scanned.HasReferenceScanStatus())
	require.True(t, scanned.ReferencesScanned())
	require.True(t, skipped.HasReferenceScanStatus())
	require.False(t, skipped.ReferencesScanned())
}

func TestWasmInterfaceLoadNeedsBacking(t *testing.T) {
	k := newMetadataAliasInfo()
	w := &wrapper.WasmWrapper{}
	k.Wrapper = w
	k.interfaceTargets = []interfaceTarget{{slot: 0x1000}}
	fn := &entity.Function{Addr: 0x2000}
	fn.Init()
	p := entity.NewPackage()
	p.AddFuncIfNotExists("x.go", fn)
	backed := false
	e := disasm.NewDataExtractor(w, 0x2000, func(uint64, uint64) bool { return backed }, nil)
	for _, copying := range []bool{false, true} {
		ref := disasm.PossibleStr{Addr: 0x1008, Size: 8, Copy: copying, Read: !copying}
		require.False(t, k.recordWasmReference(w, e, fn, ref))
		require.Empty(t, k.interfaceSlots)
	}
	backed = true
	require.True(t, k.recordWasmReference(w, e, fn, disasm.PossibleStr{Addr: 0x1008, Size: 8, Copy: true}))
	require.Equal(t, []*entity.Package{p}, k.interfaceSlots[0x1000])
}
