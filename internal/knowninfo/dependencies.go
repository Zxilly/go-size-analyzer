package knowninfo

import (
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"

	"github.com/ZxillyFork/gore"
	"github.com/ZxillyFork/gosym"
	"github.com/ZxillyFork/trie"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/utils"
	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
)

// Dependencies a pseudo package for the whole binary
type Dependencies struct {
	k *KnownInfo
	// A view of GoRE's existing bytes. PCLNTab rebuilds the full function
	// table on every call, even when only one inline frame is needed.
	pclnData []byte
	// Keep GoRE's translated entry PCs in table order, including aliases.
	pclnEntries []uint64

	TopPkgs entity.PackageMap
	Trie    *trie.PathTrie[*entity.Package]
}

func NewDependencies(k *KnownInfo) *Dependencies {
	return &Dependencies{
		TopPkgs: make(entity.PackageMap),
		k:       k,
		Trie:    trie.NewPathTrie[*entity.Package](),
	}
}

func (m *Dependencies) GetPackage(name string) (*entity.Package, bool) {
	p := m.Trie.Get(name)
	if p == nil {
		return nil, false
	}
	return p, true
}

// GetPackageByPrefixMatch returns the package with the longest matching prefix.
// This is used as a fallback when exact match fails, e.g. when a symbol's
// package name contains receiver/method info that extends beyond the actual package path.
func (m *Dependencies) GetPackageByPrefixMatch(name string) (*entity.Package, bool) {
	var best *entity.Package
	_ = m.Trie.WalkPath(name, func(_ string, p *entity.Package) error {
		if p.Name != "" {
			best = p
		}
		return nil
	})
	if best == nil {
		return nil, false
	}
	return best, true
}

func (m *Dependencies) Functions(yield func(*entity.Function) bool) {
	_ = m.Trie.Walk(func(_ string, p *entity.Package) error {
		for f := range p.Functions {
			if !yield(f) {
				return errors.New("stop walk")
			}
		}
		return nil
	})
}

func (m *Dependencies) AddModules(mods []*debug.Module, typ entity.PackageType) {
	for _, mod := range mods {
		if mod.Path == "" {
			continue
		}
		old := m.Trie.Get(mod.Path)
		if old != nil {
			continue
		}
		p := entity.NewPackage()
		p.Name = utils.Deduplicate(mod.Path)
		p.Type = typ
		m.Trie.Put(mod.Path, p)
	}
}

func (m *Dependencies) FinishLoad(imports bool) {
	type pair struct {
		m  entity.PackageMap
		tc *trie.PathTrie[*entity.Package]
	}

	// load generated packages, they don't have a path
	if m.Trie.Value != nil {
		m.TopPkgs[""] = *m.Trie.Value
	}

	pending := []pair{{m.TopPkgs, m.Trie}}

	load := func(packageMap entity.PackageMap, p *trie.PathTrie[*entity.Package]) {
		for part, nxt := range p.RecursiveDirectChildren() {
			packageMap[part] = *nxt.Value
			cc := nxt.RecursiveDirectChildren()
			if len(cc) > 0 {
				pending = append(pending, pair{packageMap[part].SubPackages, nxt})
			}
		}
	}

	for len(pending) > 0 {
		p := pending[0]
		pending = pending[1:]
		load(p.m, p.tc)
	}

	if imports {
		m.UpdateImportBy()
	}
}

// ClearCaches releases per-package file and function caches.
// Call after all analyzers that need FuncCount() have completed.
func (m *Dependencies) ClearCaches() {
	m.pclnData = nil
	m.pclnEntries = nil
	_ = m.Trie.Walk(func(_ string, value *entity.Package) error {
		value.ClearCache()
		return nil
	})
}

func fallbackPackageName(typ entity.PackageType) string {
	return fmt.Sprintf("<unnamed:%s>", typ)
}

func (m *Dependencies) AddFromPclntab(gp *gore.Package, typ entity.PackageType, pclntab *gosym.Table, isWasm bool) {
	name := utils.UglyGuess(gp.Name)
	if name == "" {
		// gore occasionally emits unnamed packages — typically assembly
		// fragments or other compiler-generated code with no Go-level owner.
		// Without a placeholder these all collide on the empty trie key and
		// produce confusing UI (no name) and broken symbol labels like
		// "pclntab:ftab[]".
		name = fallbackPackageName(typ)
	}

	var w *wrapper.WasmWrapper
	if isWasm {
		var ok bool
		w, ok = m.k.Wrapper.(*wrapper.WasmWrapper)
		if !ok {
			panic("wasm wrapper not found")
		}
	}

	getCodeSize := func(f *gore.Function) uint64 {
		if !isWasm {
			return f.End - f.Offset
		}

		return w.GetFunctionSize(f.Offset, m.k.VersionFlag.Meq125)
	}

	p := entity.NewPackageWithGorePackage(gp, name, typ, pclntab, getCodeSize, isWasm)

	if !isWasm {
		// update addrs
		for f := range p.Functions {
			m.k.KnownAddr.InsertTextFromPclnTab(f.Addr, f.CodeSize, f)
		}
	}

	// we need merge since the gore relies on the broken std PackageName() function
	old := m.Trie.Get(name)
	if old != nil {
		// merge the old one
		p.Merge(old)
	}
	m.Trie.Put(name, p)
}

func (k *KnownInfo) LoadPackages(f *gore.GoFile, isWasm bool) error {
	slog.Info("Loading packages...")
	k.preparedTypes = nil

	pkgs := NewDependencies(k)
	k.Deps = pkgs

	pclntab, err := f.PCLNTab()
	if err != nil {
		return err
	}
	if len(pclntab.Funcs) > 0 && pclntab.Funcs[0].LineTable != nil {
		pkgs.pclnEntries = make([]uint64, len(pclntab.Funcs))
		for i := range pclntab.Funcs {
			pkgs.pclnEntries[i] = pclntab.Funcs[i].Entry
		}
		pkgs.pclnData = pclntab.Funcs[0].LineTable.Data
	}
	if w, ok := k.Wrapper.(*wrapper.WasmWrapper); ok {
		if err := w.IndexFunctions(f.FileInfo.Arch, pclntab.Funcs); err != nil {
			return err
		}
	}

	// GoRE initializes its packages once from the in-memory PCLN table.
	// Only GetTypes reads sections here. Join before DWARF, symbols or
	// other file reads and keep all attribution on the calling goroutine.
	if !isWasm && len(pclntab.Funcs) >= 1024 && k.workers(2) > 1 {
		var wg sync.WaitGroup
		input := &typeInput{}
		wg.Go(func() { input.types, input.err = f.GetTypes() })
		defer func() {
			wg.Wait()
			k.preparedTypes = input
		}()
	}

	self, err := f.GetPackages()
	if err != nil {
		return err
	}
	for _, p := range self {
		pkgs.AddFromPclntab(p, entity.PackageTypeMain, pclntab, isWasm)
	}

	grStd, _ := f.GetSTDLib()
	for _, p := range grStd {
		pkgs.AddFromPclntab(p, entity.PackageTypeStd, pclntab, isWasm)
	}

	grVendor, _ := f.GetVendors()
	for _, p := range grVendor {
		pkgs.AddFromPclntab(p, entity.PackageTypeVendor, pclntab, isWasm)
	}

	grGenerated, _ := f.GetGeneratedPackages()
	for _, p := range grGenerated {
		pkgs.AddFromPclntab(p, entity.PackageTypeGenerated, pclntab, isWasm)
	}

	grUnknown, _ := f.GetUnknown()
	for _, p := range grUnknown {
		pkgs.AddFromPclntab(p, entity.PackageTypeUnknown, pclntab, isWasm)
	}

	if k.BuildInfo != nil && k.BuildInfo.ModInfo != nil {
		pkgs.AddModules(k.BuildInfo.ModInfo.Deps, entity.PackageTypeVendor)
		pkgs.AddModules([]*debug.Module{&k.BuildInfo.ModInfo.Main}, entity.PackageTypeMain)
	}

	slog.Info("Loaded packages done")

	return nil
}
