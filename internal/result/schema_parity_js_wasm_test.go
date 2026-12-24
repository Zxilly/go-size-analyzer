//go:build js && wasm

package result_test

import (
	"encoding/json/v2"
	"runtime/debug"
	"syscall/js"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/entity/marshaler"
	"github.com/Zxilly/go-size-analyzer/internal/result"
)

func TestResultSchemaParityAllFieldsJSWasm(t *testing.T) {
	zero := uint64(0)
	refs := uint64(48)
	pcln := uint64(24)

	cases := []struct {
		name string
		res  *result.Result
	}{
		{
			name: "fully populated schema",
			res:  fullSchemaFixture(),
		},
		{
			name: "zero and omitted optional fields",
			res: &result.Result{
				Name:      "minimal.bin",
				Size:      128,
				Analyzers: []entity.Analyzer{entity.AnalyzerPclntab},
				Sections:  []*entity.Section{{Name: ".bss", Size: 64, OnlyInMemory: true}},
				Packages: entity.PackageMap{
					"pkg": {
						Name: "pkg", Type: entity.PackageTypeStd, Size: 64,
						Symbols: []*entity.Symbol{
							{Name: "pkg.sym", Addr: 0x100, Size: 16, Type: entity.AddrTypeData},
						},
						Files: []*entity.File{{
							FilePath: "pkg.go",
							Functions: []*entity.Function{
								{Name: "unscanned", Type: entity.FuncTypeFunction, Addr: 0x200, CodeSize: 10},
								{Name: "zeroRefs", Type: entity.FuncTypeMethod, Receiver: "*T", Addr: 0x220, CodeSize: 12, PclnFileSize: &pcln, ReferencedBytes: &zero},
								{Name: "withRefs", FullName: "pkg.withRefs", Type: entity.FuncTypeFunction, Addr: 0x240, CodeSize: 20, ReferencedBytes: &refs},
							},
						}},
						SubPackages: entity.PackageMap{},
					},
				},
				BuildInfo: &debug.BuildInfo{},
				Coverage:  &entity.FileCoverage{BySource: map[string]uint64{}},
			},
		},
	}

	stringify := js.Global().Get("JSON").Get("stringify")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			native, err := json.Marshal(tc.res, json.WithMarshalers(marshaler.GetFileDetailMarshaler()))
			require.NoError(t, err)

			jsVal := tc.res.MarshalJavaScript()
			jsEncoded, err := json.Marshal(jsVal)
			require.NoError(t, err)
			require.JSONEq(t, string(native), string(jsEncoded))

			browser := stringify.Invoke(jsVal).String()
			require.JSONEq(t, string(native), browser)
		})
	}

	t.Run("full FileCoverage with Regions", func(t *testing.T) {
		cov := fullSchemaFixture().Coverage
		native, err := json.Marshal(cov)
		require.NoError(t, err)
		browser := stringify.Invoke(cov.MarshalJavaScript()).String()
		require.JSONEq(t, string(native), browser)
	})
}
