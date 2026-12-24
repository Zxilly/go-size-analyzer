//go:build !js && !wasm

package knowninfo_test

import (
	"os"
	"testing"

	"github.com/ZxillyFork/gore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal"
	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/knowninfo"
	"github.com/Zxilly/go-size-analyzer/internal/test"
	"github.com/Zxilly/go-size-analyzer/internal/utils"
	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
)

func TestAnalyzeTypesProducesResults(t *testing.T) {
	path := test.GetTestBinPath(t)

	f, err := utils.OpenBinary(path)
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()

	r, err := internal.Analyze(path, f, uint64(f.Len()), internal.Options{
		SkipDwarf:  false,
		SkipDisasm: true,
		SkipSymbol: false,
	})
	require.NoError(t, err)
	require.NotNil(t, r)

	// Type analyzer should have run
	assert.Contains(t, r.Analyzers, entity.AnalyzerTyp)

	runtimeTypes := findPackageByName(r.Packages, "runtime/types")
	assert.NotNil(t, runtimeTypes)
	if runtimeTypes != nil {
		assert.NotEmpty(t, runtimeTypes.Symbols)
	}

	// Total known size across all sections should be > 0
	totalKnown := uint64(0)
	for _, s := range r.Sections {
		totalKnown += s.KnownSize
	}
	assert.Positive(t, totalKnown)
}

func TestAnalyzeTypesPropagatesModuledataErrors(t *testing.T) {
	k := buildKnownInfoWithVersion(t, "go1.2")
	err := k.AnalyzeTypes()
	require.Error(t, err)
	require.ErrorContains(t, err, "moduledata")
}

func findPackageByName(pkgs entity.PackageMap, want string) *entity.Package {
	for _, pkg := range pkgs {
		if pkg.Name == want {
			return pkg
		}
		if found := findPackageByName(pkg.SubPackages, want); found != nil {
			return found
		}
	}
	return nil
}

func BenchmarkAnalyzeTypes(b *testing.B) {
	path := os.Getenv("GSA_BENCH_BINARY")
	if path == "" {
		path = test.GetTestBinPath(&testing.T{})
	}
	f, err := utils.OpenBinary(path)
	require.NoError(b, err)
	defer func() { require.NoError(b, f.Close()) }()

	gf, err := gore.OpenReader(f)
	require.NoError(b, err)
	w := wrapper.NewWrapper(gf.GetParsedFile())

	// Warm moduledata & packages once so the benchmark isolates AnalyzeTypes
	// (with LoadPackages preloading types, matching the production pipeline).
	b.ReportAllocs()
	for b.Loop() {
		k := &knowninfo.KnownInfo{
			Size:      uint64(f.Len()),
			BuildInfo: gf.BuildInfo,
			Gore:      gf,
			Wrapper:   w,
		}
		require.NoError(b, k.LoadSectionMap())
		k.KnownAddr = entity.NewKnownAddr(k.Sects)
		require.NoError(b, k.LoadGoreInfo(gf, false))
		require.NoError(b, k.AnalyzeTypes())
	}
}
