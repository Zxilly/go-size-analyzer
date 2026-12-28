//go:build !js && !wasm

package knowninfo

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ZxillyFork/gore"
	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/utils"
	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
)

func fixtureBinPath(tb testing.TB) string {
	tb.Helper()
	base := os.Getenv("TESTDATA_PATH")
	if base == "" {
		base = filepath.Join("..", "..", "scripts", "bins")
	}
	const name = "bin-linux-1.21-amd64"
	root, err := os.OpenRoot(base)
	if err != nil {
		tb.Skipf("fixture directory unavailable: %v", err)
	}
	defer func() { _ = root.Close() }()
	if _, err := root.Stat(name); err != nil {
		tb.Skipf("fixture binary unavailable: %v", err)
	}
	return filepath.Join(base, name)
}

type auxRangeKey struct {
	addr      uint64
	size      uint64
	kind      gore.TypeAuxKind
	ownerAddr uint64
}

func normalizeAuxRanges(ranges []gore.TypeAuxRange) []auxRangeKey {
	out := make([]auxRangeKey, len(ranges))
	for i, r := range ranges {
		var ownerAddr uint64
		if r.Owner != nil {
			ownerAddr = r.Owner.Addr
		}
		out[i] = auxRangeKey{addr: r.Addr, size: r.Size, kind: r.Kind, ownerAddr: ownerAddr}
	}
	slices.SortFunc(out, func(a, b auxRangeKey) int {
		if a.addr != b.addr {
			if a.addr < b.addr {
				return -1
			}
			return 1
		}
		if a.size != b.size {
			if a.size < b.size {
				return -1
			}
			return 1
		}
		if a.kind != b.kind {
			if a.kind < b.kind {
				return -1
			}
			return 1
		}
		if a.ownerAddr != b.ownerAddr {
			if a.ownerAddr < b.ownerAddr {
				return -1
			}
			return 1
		}
		return 0
	})
	return out
}

func verifyCollectTypeAuxRangesOnBinary(t *testing.T, path string) (total, shared int, ok bool) {
	t.Helper()
	f, err := utils.OpenBinary(path)
	if err != nil {
		return 0, 0, false
	}
	defer func() { _ = f.Close() }()

	gf, err := gore.OpenReader(f)
	if err != nil {
		return 0, 0, false
	}
	w := wrapper.NewWrapper(gf.GetParsedFile())
	if ww, ok := w.(*wrapper.WasmWrapper); ok {
		if err := ww.LoadRaw(f, uint64(f.Len())); err != nil {
			return 0, 0, false
		}
	}

	md, err := gf.Moduledata()
	if err != nil {
		return 0, 0, false
	}
	types, err := gf.GetTypes()
	if err != nil {
		return 0, 0, false
	}
	want, err := gf.GetTypeAuxRanges()
	if err != nil {
		return 0, 0, false
	}

	var goVersion string
	if c, err := gf.GetCompilerVersion(); err == nil && c != nil {
		goVersion = c.Name
	}

	k := &KnownInfo{
		Size:    uint64(f.Len()),
		Gore:    gf,
		Wrapper: w,
	}
	got, err := k.collectTypeAuxRanges(md, types, md.Types(), goVersion)
	require.NoError(t, err, "binary=%s", filepath.Base(path))

	gotNorm := normalizeAuxRanges(got)
	wantNorm := normalizeAuxRanges(want)
	require.Equal(t, wantNorm, gotNorm, "aux ranges mismatch on %s (got %d, want %d)", filepath.Base(path), len(gotNorm), len(wantNorm))

	for _, r := range got {
		if r.Owner == nil {
			shared++
		}
	}
	return len(got), shared, true
}

func TestCollectTypeAuxRangesMatchesGore(t *testing.T) {
	path := fixtureBinPath(t)
	total, shared, ok := verifyCollectTypeAuxRangesOnBinary(t, path)
	require.True(t, ok)
	require.Positive(t, total)
	require.Positive(t, shared, "fixture should exercise shared AuxPkgPath ranges")

	if corpusDir := os.Getenv("GSA_CORPUS_DIR"); corpusDir != "" {
		entries, err := os.ReadDir(corpusDir)
		require.NoError(t, err)
		checked := 0
		totalRanges := 0
		totalShared := 0
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			n, s, ok := verifyCollectTypeAuxRangesOnBinary(t, filepath.Join(corpusDir, entry.Name()))
			if ok {
				checked++
				totalRanges += n
				totalShared += s
			}
		}
		t.Logf("verified %d binaries: %d total aux ranges (%d shared AuxPkgPath)", checked, totalRanges, totalShared)
		require.Positive(t, checked)
	}
}

func BenchmarkTypeAuxRanges(b *testing.B) {
	path := os.Getenv("GSA_BENCH_BINARY")
	if path == "" {
		path = fixtureBinPath(b)
	}
	f, err := utils.OpenBinary(path)
	require.NoError(b, err)
	defer func() { require.NoError(b, f.Close()) }()

	gf, err := gore.OpenReader(f)
	require.NoError(b, err)
	w := wrapper.NewWrapper(gf.GetParsedFile())
	md, err := gf.Moduledata()
	require.NoError(b, err)
	types, err := gf.GetTypes()
	require.NoError(b, err)
	var goVersion string
	if c, err := gf.GetCompilerVersion(); err == nil && c != nil {
		goVersion = c.Name
	}
	k := &KnownInfo{
		Size:    uint64(f.Len()),
		Gore:    gf,
		Wrapper: w,
	}

	b.Run("gore_GetTypeAuxRanges", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			ranges, err := gf.GetTypeAuxRanges()
			require.NoError(b, err)
			if len(ranges) == 0 {
				b.Fatal("empty")
			}
		}
	})
	b.Run("collectTypeAuxRanges", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			ranges, err := k.collectTypeAuxRanges(md, types, md.Types(), goVersion)
			require.NoError(b, err)
			if len(ranges) == 0 {
				b.Fatal("empty")
			}
		}
	})
}

func TestAnalyzeTypesConsumesPreparedTypesOnce(t *testing.T) {
	path := fixtureBinPath(t)
	f, err := utils.OpenBinary(path)
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()

	gf, err := gore.OpenReader(f)
	require.NoError(t, err)

	for _, preloadAux := range []bool{false, true} {
		name := "types_only"
		if preloadAux {
			name = "types_and_aux"
		}
		t.Run(name, func(t *testing.T) {
			k := &KnownInfo{
				Size:      uint64(f.Len()),
				BuildInfo: gf.BuildInfo,
				Gore:      gf,
				Wrapper:   wrapper.NewWrapper(gf.GetParsedFile()),
			}
			require.NoError(t, k.LoadSectionMap())
			k.KnownAddr = entity.NewKnownAddr(k.Sects)
			require.NoError(t, k.LoadGoreInfo(gf, false))

			if preloadAux {
				in := k.prepareTypeInput(gf)
				require.NoError(t, in.err)
				require.NoError(t, in.auxErr)
				require.True(t, in.auxReady)
				require.NotEmpty(t, in.auxRanges)
				k.preparedTypes = &in
			} else {
				types, err := gf.GetTypes()
				require.NoError(t, err)
				k.preparedTypes = &typeInput{types: types}
			}

			require.NoError(t, k.AnalyzeTypes())
			require.Nil(t, k.preparedTypes)
		})
	}
}
