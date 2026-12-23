//go:build !js && !wasm

package knowninfo

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
)

// BenchmarkNativeExtraction includes the passes that require runtime call
// targets. Set GSA_BENCH_BINARY to an absolute path to compare revisions on
// the same input. Keep setup, parallel scheduling and ledger updates out.
func BenchmarkNativeExtraction(b *testing.B) {
	path := os.Getenv("GSA_BENCH_BINARY")
	if path == "" {
		path = filepath.Join("..", "..", "scripts", "bins", "bin-linux-1.21-amd64")
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			b.Skip("set GSA_BENCH_BINARY or install the linux/amd64 fixture")
		}
	}
	k := loadNativeInfo(b, path, false)
	e, err := disasm.NewExtractor(k.Wrapper, k.Size, k.Sects.IsData, k.GoStringSymbol)
	require.NoError(b, err)
	k.configureNativeCalls(e, k.helperData() != nil)

	type span struct{ start, end uint64 }
	var regions []span
	var size int64
	for fn := range k.Deps.Functions {
		for r := range fn.CodeRegions {
			regions = append(regions, span{r.Addr, r.Addr + r.Size})
			size += int64(r.Size)
		}
	}
	b.SetBytes(size)
	b.ReportAllocs()
	var candidates int64
	for b.Loop() {
		for _, r := range regions {
			candidates += int64(len(e.Extract(r.start, r.end)))
		}
	}
	b.ReportMetric(float64(candidates)/float64(b.N), "candidates/op")
}
