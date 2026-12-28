package internal

import (
	"bytes"
	"debug/dwarf"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/knowninfo"
	"github.com/Zxilly/go-size-analyzer/internal/test/testutils"
	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
)

type disasmScanWrapper struct {
	textStart uint64
	text      []byte
	dataStart uint64
	data      []byte
}

func (w disasmScanWrapper) Text(_ uint64) (uint64, []byte, error) { return w.textStart, w.text, nil }
func (disasmScanWrapper) GoArch() string                          { return "amd64" }
func (w disasmScanWrapper) ReadAddr(addr, size uint64) ([]byte, error) {
	if addr < w.dataStart || size > uint64(len(w.data)) || addr-w.dataStart > uint64(len(w.data))-size {
		return nil, io.EOF
	}
	off := addr - w.dataStart
	return w.data[off : off+size], nil
}

func (disasmScanWrapper) LoadSymbols(func(string, uint64, uint64, entity.AddrType), func(uint64, uint64)) error {
	return nil
}
func (disasmScanWrapper) LoadSections() *entity.Store { return nil }
func (disasmScanWrapper) DWARF() (*dwarf.Data, error) { return nil, io.EOF }

var _ wrapper.RawFileWrapper = disasmScanWrapper{}

func TestDisasmReferenceScanStatusEndToEnd(t *testing.T) {
	// 0x1000: lea rax, [rip+0xff9] (-> 0x2000); mov ebx, 5; ret
	refCode, err := hex.DecodeString("488d05f90f0000bb05000000c3")
	require.NoError(t, err)
	text := make([]byte, 0x40)
	copy(text, refCode)
	text[0x20] = 0xc3 // ret
	dataBytes := []byte("hello world!1234")

	for _, workerLimit := range []int{1, 2} {
		t.Run(fmt.Sprintf("workers=%d", workerLimit), func(t *testing.T) {
			store := entity.NewStore()
			textSect := &entity.Section{Name: ".text", Addr: 0x1000, Offset: 0x100, Size: uint64(len(text)), FileSize: uint64(len(text)), ContentType: entity.SectionContentText}
			dataSect := &entity.Section{Name: ".data", Addr: 0x2000, Offset: 0x200, Size: uint64(len(dataBytes)), FileSize: uint64(len(dataBytes)), ContentType: entity.SectionContentData}
			store.Sections[".text"] = textSect
			store.Sections[".data"] = dataSect
			store.BuildCache()

			k := &knowninfo.KnownInfo{
				Size:        0x4000,
				WorkerLimit: workerLimit,
				Wrapper: disasmScanWrapper{
					textStart: 0x1000,
					text:      text,
					dataStart: 0x2000,
					data:      dataBytes,
				},
				Sects:     store,
				KnownAddr: entity.NewKnownAddr(store),
			}
			k.Deps = knowninfo.NewDependencies(k)
			pkg := entity.NewPackage()
			pkg.Name = "main"
			k.Deps.Trie.Put("main", pkg)

			addFn := func(fn *entity.Function) *entity.Function {
				fn.Init()
				require.True(t, pkg.AddFuncIfNotExists("main.go", fn))
				return fn
			}
			measured := addFn(&entity.Function{Name: "measured", Addr: 0x1000, CodeSize: uint64(len(refCode))})
			zero := addFn(&entity.Function{Name: "zero", Addr: 0x1020, CodeSize: 1})
			skipped := addFn(&entity.Function{Name: "skipped", Addr: 0x3000, CodeSize: 8})
			partial := addFn(&entity.Function{
				Name:     "partial",
				Addr:     0x1001,
				CodeSize: uint64(len(refCode)) + 8,
				Ranges: []entity.AddrPos{
					{Addr: 0x1000, Size: uint64(len(refCode)), Type: entity.AddrTypeText},
					{Addr: 0x3000, Size: 8, Type: entity.AddrTypeText},
				},
			})
			unsized := addFn(&entity.Function{Name: "unsized", Addr: 0x1021, CodeSize: 0})

			require.NoError(t, k.Disasm())
			p := pipeline{info: k, analyzers: []entity.Analyzer{entity.AnalyzerDisasm}, options: Options{CoverageDetails: true}}
			p.setReferenceSummaries([]*entity.Section{textSect, dataSect})

			require.True(t, measured.ReferencesScanned())
			require.NotNil(t, measured.ReferencedBytes)
			require.Equal(t, uint64(5), *measured.ReferencedBytes)

			require.True(t, zero.ReferencesScanned())
			require.NotNil(t, zero.ReferencedBytes)
			require.Equal(t, uint64(0), *zero.ReferencedBytes)

			for _, fn := range []*entity.Function{skipped, partial, unsized} {
				require.True(t, fn.HasReferenceScanStatus(), fn.Name)
				require.False(t, fn.ReferencesScanned(), fn.Name)
				require.Nil(t, fn.ReferencedBytes, fn.Name)
				require.Empty(t, fn.ReferenceEvidence, fn.Name)
				require.Zero(t, fn.ReferenceEvidenceCount, fn.Name)
			}
		})
	}
}

func TestReferenceSummariesRespectPerFunctionScans(t *testing.T) {
	k := &knowninfo.KnownInfo{Sects: entity.NewStore()}
	k.Deps = knowninfo.NewDependencies(k)
	data := &entity.Section{Addr: 100, Size: 16, FileSize: 16, ContentType: entity.SectionContentData}
	k.Sects.Sections["data"] = data
	k.Sects.BuildCache()
	known := entity.NewKnownAddr(k.Sects)
	add := func(name string) *entity.Function {
		pkg := entity.NewPackage()
		pkg.Name = name
		fn := &entity.Function{Name: name}
		fn.Init()
		pkg.AddFuncIfNotExists("file.go", fn)
		k.Deps.Trie.Put(name, pkg)
		return fn
	}
	skipped, partial, zero, measured := add("skipped"), add("partial"), add("zero"), add("measured")
	known.InsertDisasm(100, 8, measured)
	known.InsertDisasm(100, 8, partial)
	p := pipeline{info: k, analyzers: []entity.Analyzer{entity.AnalyzerDisasm}, options: Options{CoverageDetails: true}}
	sections := []*entity.Section{data}
	p.setReferenceSummaries(sections)
	require.Equal(t, uint64(0), *skipped.ReferencedBytes)
	require.Equal(t, uint64(8), *partial.ReferencedBytes)
	partial.MarkReferencesScanned(false)
	p.setReferenceSummaries(sections)
	require.Nil(t, skipped.ReferencedBytes)
	require.Nil(t, partial.ReferencedBytes)
	require.Empty(t, partial.ReferenceEvidence)
	require.Zero(t, partial.ReferenceEvidenceCount)
	zero.MarkReferencesScanned(true)
	measured.MarkReferencesScanned(true)
	p.setReferenceSummaries(sections)
	require.Equal(t, uint64(0), *zero.ReferencedBytes)
	require.Equal(t, uint64(8), *measured.ReferencedBytes)
	require.Nil(t, skipped.ReferencedBytes)
	require.Nil(t, partial.ReferencedBytes)
	p.analyzers = nil
	p.setReferenceSummaries(sections)
	require.Nil(t, measured.ReferencedBytes)
}

func TestWasmAccountingPreservesPclnFileSizeAndCoverage(t *testing.T) {
	loc := filepath.Join(testutils.GetProjectRoot(t), "testdata", "wasm", "test.wasm")
	data, err := os.ReadFile(loc)
	require.NoError(t, err)

	r, err := Analyze("test.wasm", bytes.NewReader(data), uint64(len(data)), Options{CoverageDetails: true})
	require.NoError(t, err)
	assertFileCoverage(t, r)

	var codeKnown, dataKnown uint64
	for _, s := range r.Sections {
		switch s.Name {
		case "code":
			codeKnown = s.KnownSize
		case "data":
			dataKnown = s.KnownSize
		default:
			// This assertion only checks code and data sections.
		}
	}
	require.Positive(t, codeKnown)
	require.Positive(t, dataKnown)

	var totalFuncs, positivePcln int
	var check func(entity.PackageMap)
	check = func(pkgs entity.PackageMap) {
		for _, pkg := range pkgs {
			for fn := range pkg.Functions {
				totalFuncs++
				require.NotNil(t, fn.PclnFileSize, "wasm function %s must preserve PclnFileSize", fn.FullName)
				require.Equal(t, *fn.PclnFileSize, fn.PclnBytes())
				if *fn.PclnFileSize > 0 {
					positivePcln++
				}
			}
			check(pkg.SubPackages)
		}
	}
	check(r.Packages)
	require.Positive(t, totalFuncs)
	require.Positive(t, positivePcln)
	require.Positive(t, r.Packages["main"].Size)
}
