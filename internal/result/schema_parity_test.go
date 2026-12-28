package result_test

import (
	"encoding/json/v2"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/entity/marshaler"
	"github.com/Zxilly/go-size-analyzer/internal/result"
	"github.com/Zxilly/go-size-analyzer/internal/test/testutils"
)

func fullSchemaFixture() *result.Result {
	refs := uint64(48)
	pcln := uint64(24)
	return &result.Result{
		Name: "example.bin",
		Size: 4096,
		BuildInfo: &debug.BuildInfo{
			GoVersion: "go1.27.0",
			Path:      "example.com/app",
			Main:      debug.Module{Path: "example.com/app", Version: "v1.0.0", Sum: "h1:main", Replace: &debug.Module{Path: "./local", Version: "v0.0.0", Sum: "h1:rep"}},
			Deps:      []*debug.Module{{Path: "example.com/dep", Version: "v1.2.3", Sum: "h1:dep"}},
			Settings:  []debug.BuildSetting{{Key: "GOARCH", Value: "amd64"}},
		},
		Analyzers: []entity.Analyzer{entity.AnalyzerPclntab, entity.AnalyzerSymbol, entity.AnalyzerDisasm},
		Sections: []*entity.Section{{
			Name: ".text", Size: 1024, FileSize: 1024, KnownSize: 512,
			Offset: 64, End: 1088, Addr: 0x1000, AddrEnd: 0x2000,
			OnlyInMemory: false, Debug: false,
		}},
		Packages: entity.PackageMap{
			"main": {
				Name: "main", Type: entity.PackageTypeMain, Size: 512, MetadataSize: 32,
				ImportedBy: []string{"main"},
				Symbols: []*entity.Symbol{
					{Name: "main.global", Addr: 0x2000, Size: 16, Type: entity.AddrTypeData, Boundary: "declared"},
					{Name: "main.addrOnly", Addr: 0x2010, Size: 0, Type: entity.AddrTypeData, Boundary: "address"},
				},
				Files: []*entity.File{{
					FilePath: "main.go",
					Functions: []*entity.Function{{
						Name: "main", FullName: "main.main", Type: entity.FuncTypeFunction, Receiver: "",
						Addr: 0x1000, CodeSize: 128, PclnFileSize: &pcln,
						ReferencedBytes:        &refs,
						ReferenceEvidenceCount: 1,
						ReferenceEvidence: []entity.FunctionEvidence{{
							FileRange: entity.FileRange{Offset: 2048, Size: 48},
							Section:   ".rodata", Source: "static_read", Role: "reference", Boundary: "instruction",
						}},
					}},
				}},
				SubPackages: entity.PackageMap{},
			},
		},
		Coverage: &entity.FileCoverage{
			Version: 2, Notes: []string{"note"},
			Attributed: 1000, Recognized: 2000, Unclassified: 1096, Shared: 64,
			BySource: map[string]uint64{"symbol": 1000},
			Regions: []entity.FileRegion{{
				FileRange:        entity.FileRange{Offset: 0, Size: 1000},
				Class:            "attributed",
				Owners:           []string{"main"},
				DefinitionOwners: []string{"main"},
				Referrers:        []string{"other"},
				Sources:          []string{"symbol"},
				Evidence: []entity.FileEvidence{{
					Owner: "main", Source: "symbol", Role: "definition", Boundary: "declared",
				}},
			}},
		},
	}
}

func jsonObjectKeys(t *testing.T, v any, opts ...json.Options) []string {
	t.Helper()
	raw, err := json.Marshal(v, opts...)
	require.NoError(t, err)
	var obj map[string]any
	require.NoError(t, json.Unmarshal(raw, &obj))
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// extractMarshalerKeys parses a js&&wasm *_marshaler.go file and collects all
// string literal keys inserted into maps (via map literals, index assignments,
// or putString calls) inside the named function (and optional receiver type).
func extractMarshalerKeys(t *testing.T, path, recvType, funcName string) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	require.NoError(t, err)

	receiverName := func(d *ast.FuncDecl) string {
		if d.Recv == nil || len(d.Recv.List) == 0 {
			return ""
		}
		expr := d.Recv.List[0].Type
		if star, ok := expr.(*ast.StarExpr); ok {
			expr = star.X
		}
		if ident, ok := expr.(*ast.Ident); ok {
			return ident.Name
		}
		return ""
	}

	var fn *ast.FuncDecl
	for _, decl := range file.Decls {
		if d, ok := decl.(*ast.FuncDecl); ok && d.Name.Name == funcName && receiverName(d) == recvType {
			fn = d
			break
		}
	}
	require.NotNil(t, fn, "function (%s).%s not found in %s", recvType, funcName, path)

	keys := map[string]struct{}{}
	addLit := func(expr ast.Expr) {
		if lit, ok := expr.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			if s, err := strconv.Unquote(lit.Value); err == nil {
				keys[s] = struct{}{}
			}
		}
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.KeyValueExpr:
			addLit(node.Key)
		case *ast.AssignStmt:
			for _, lhs := range node.Lhs {
				if idx, ok := lhs.(*ast.IndexExpr); ok {
					addLit(idx.Index)
				}
			}
		case *ast.CallExpr:
			if ident, ok := node.Fun.(*ast.Ident); ok && ident.Name == "putString" && len(node.Args) >= 2 {
				addLit(node.Args[1])
			}
		default:
			// Other nodes do not introduce a schema key.
		}
		return true
	})

	out := make([]string, 0, len(keys))
	for k := range keys {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// TestJSONAndJSWasmSchemaFieldParity verifies on every host platform that the
// Go json/v2 marshalers and the js/wasm MarshalJavaScript encoders emit the
// exact same field sets across Result, BuildInfo, Module, BuildSetting,
// Package, Symbol, File, Function, FunctionEvidence, Section, and FileCoverage.
func TestJSONAndJSWasmSchemaFieldParity(t *testing.T) {
	root := testutils.GetProjectRoot(t)
	r := fullSchemaFixture()
	webOpt := json.WithMarshalers(marshaler.GetFileDetailMarshaler())

	t.Run("Result", func(t *testing.T) {
		goKeys := jsonObjectKeys(t, r, webOpt)
		jsKeys := extractMarshalerKeys(t, filepath.Join(root, "internal", "result", "result_marshaler.go"), "Result", "MarshalJavaScript")
		require.Equal(t, goKeys, jsKeys)
	})

	t.Run("BuildInfo and Module", func(t *testing.T) {
		goBuildInfo := jsonObjectKeys(t, r.BuildInfo)
		goSetting := jsonObjectKeys(t, r.BuildInfo.Settings[0])
		wantBuildInfoAndSetting := slices.Clone(goBuildInfo)
		wantBuildInfoAndSetting = append(wantBuildInfoAndSetting, goSetting...)
		slices.Sort(wantBuildInfoAndSetting)
		wantBuildInfoAndSetting = slices.Compact(wantBuildInfoAndSetting)

		jsBuildInfo := extractMarshalerKeys(t, filepath.Join(root, "internal", "result", "build_info_marshaler.go"), "", "buildInfoJavaScript")
		require.Equal(t, wantBuildInfoAndSetting, jsBuildInfo)

		goModule := jsonObjectKeys(t, &r.BuildInfo.Main)
		jsModule := extractMarshalerKeys(t, filepath.Join(root, "internal", "result", "build_info_marshaler.go"), "", "moduleJavaScript")
		require.Equal(t, goModule, jsModule)
	})

	t.Run("Section", func(t *testing.T) {
		goKeys := jsonObjectKeys(t, r.Sections[0], webOpt)
		jsKeys := extractMarshalerKeys(t, filepath.Join(root, "internal", "entity", "section_marshaler.go"), "Section", "MarshalJavaScript")
		require.Equal(t, goKeys, jsKeys)
	})

	t.Run("Package", func(t *testing.T) {
		goKeys := jsonObjectKeys(t, r.Packages["main"], webOpt)
		jsKeys := extractMarshalerKeys(t, filepath.Join(root, "internal", "entity", "package_marshaler.go"), "Package", "MarshalJavaScript")
		require.Equal(t, goKeys, jsKeys)
	})

	t.Run("Symbol including Boundary", func(t *testing.T) {
		goWithBoundary := jsonObjectKeys(t, r.Packages["main"].Symbols[0], webOpt)
		require.Contains(t, goWithBoundary, "boundary")
		jsKeys := extractMarshalerKeys(t, filepath.Join(root, "internal", "entity", "symbol_marshaler.go"), "Symbol", "MarshalJavaScript")
		require.Equal(t, goWithBoundary, jsKeys)

		goWithoutBoundary := jsonObjectKeys(t, &entity.Symbol{Name: "s", Addr: 1, Size: 8, Type: entity.AddrTypeData}, webOpt)
		require.NotContains(t, goWithoutBoundary, "boundary")
	})

	t.Run("File", func(t *testing.T) {
		goKeys := jsonObjectKeys(t, r.Packages["main"].Files[0], webOpt)
		jsKeys := extractMarshalerKeys(t, filepath.Join(root, "internal", "entity", "file_marshaler.go"), "File", "MarshalJavaScript")
		require.Equal(t, goKeys, jsKeys)
	})

	t.Run("Function including ReferencedBytes and ReferenceEvidence", func(t *testing.T) {
		fn := r.Packages["main"].Files[0].Functions[0]
		goFn := jsonObjectKeys(t, fn, webOpt)
		require.Contains(t, goFn, "referenced_bytes")
		require.Contains(t, goFn, "reference_evidence")
		require.Contains(t, goFn, "reference_evidence_count")
		require.Contains(t, goFn, "pcln_bytes")
		require.Contains(t, goFn, "full_name")

		goEv := jsonObjectKeys(t, fn.ReferenceEvidence[0], webOpt)
		wantCombined := slices.Clone(goFn)
		wantCombined = append(wantCombined, goEv...)
		slices.Sort(wantCombined)
		wantCombined = slices.Compact(wantCombined)

		jsKeys := extractMarshalerKeys(t, filepath.Join(root, "internal", "entity", "function_marshaler.go"), "Function", "MarshalJavaScript")
		require.Equal(t, wantCombined, jsKeys)
	})

	t.Run("Coverage including Regions and Evidence", func(t *testing.T) {
		goWebCov := jsonObjectKeys(t, r.Coverage, webOpt)
		require.NotContains(t, goWebCov, "regions")

		goFullCov := jsonObjectKeys(t, r.Coverage)
		goRegion := jsonObjectKeys(t, r.Coverage.Regions[0])
		goEv := jsonObjectKeys(t, r.Coverage.Regions[0].Evidence[0])
		wantCombined := slices.Concat(goFullCov, goRegion, goEv)
		slices.Sort(wantCombined)
		wantCombined = slices.Compact(wantCombined)

		jsKeys := extractMarshalerKeys(t, filepath.Join(root, "internal", "entity", "ledger_marshaler.go"), "FileCoverage", "MarshalJavaScript")
		require.Equal(t, wantCombined, jsKeys)
	})
}
