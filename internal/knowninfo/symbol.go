package knowninfo

import (
	"log/slog"
	"strings"

	"github.com/ZxillyFork/gosym"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/utils"
)

// ExtractPackageFromSymbol copied from debug/gosym/symtab.go
func (k *KnownInfo) ExtractPackageFromSymbol(s string) string {
	var ver gosym.Version
	if k.VersionFlag.Meq120 {
		ver = gosym.Ver120 // ver120
	} else if k.VersionFlag.Leq118 {
		ver = gosym.Ver118 // ver118
	}

	sym := &gosym.Sym{
		Name:      s,
		GoVersion: ver,
	}

	packageName := sym.PackageName()

	return utils.UglyGuess(packageName)
}

func (k *KnownInfo) getOrCreateVirtualPackage(name string, typ entity.PackageType) *entity.Package {
	pkg, ok := k.Deps.GetPackage(name)
	if ok {
		return pkg
	}
	pkg = entity.NewPackage()
	pkg.Name = name
	pkg.Type = typ
	k.Deps.Trie.Put(name, pkg)
	return pkg
}

// resolvePackage looks up a package by exact match, then prefix match,
// then creates a virtual package as fallback.
func (k *KnownInfo) resolvePackage(pkgPath string, fallbackType entity.PackageType) *entity.Package {
	if pkg, ok := k.Deps.GetPackage(pkgPath); ok {
		return pkg
	}
	if pkg, ok := k.Deps.GetPackageByPrefixMatch(pkgPath); ok {
		return pkg
	}
	return k.getOrCreateVirtualPackage(pkgPath, fallbackType)
}

func (k *KnownInfo) MarkSymbol(name string, addr, size uint64, typ entity.AddrType) {
	if typ != entity.AddrTypeData && typ != entity.AddrTypeText {
		return
	}
	if typ == entity.AddrTypeText {
		if !k.Sects.IsText(addr, size) || size == 0 {
			return
		}
		if existing, exists := k.KnownAddr.TextAddrSpace.Get(addr); exists {
			if existing.Function != nil {
				k.KnownAddr.InsertTextFromSymbol(addr, size, existing.Function)
			}
			return
		}
	}

	var pkg *entity.Package
	pkgName := k.ExtractPackageFromSymbol(name)

	// gosym returns empty packageName for any "go:" / "type:" prefixed
	// compiler-generated symbol (per cmd/compile/internal/base/link.go's
	// ReservedImports). Route them to dedicated virtual packages so they
	// don't get lumped into CGO.
	switch {
	case strings.HasPrefix(name, "type:.namedata.") || strings.HasPrefix(name, "type:.importpath."):
		pkg = k.getOrCreateVirtualPackage("runtime/types", entity.PackageTypeGenerated)
	case strings.HasPrefix(name, "go:itab."):
		pkg = k.getOrCreateVirtualPackage("runtime/itabs", entity.PackageTypeGenerated)
	case strings.HasPrefix(name, "go:") || strings.HasPrefix(name, "type:"):
		pkg = k.getOrCreateVirtualPackage("runtime/generated", entity.PackageTypeGenerated)
	case pkgName == "" || strings.HasPrefix(name, "x_cgo"):
		pkg = k.getOrCreateVirtualPackage("CGO", entity.PackageTypeCGO)
	case pkgName == "$f64" || pkgName == "$f32":
		pkg = k.getOrCreateVirtualPackage("runtime/consts", entity.PackageTypeGenerated)
	default:
		var ok bool
		pkg, ok = k.Deps.GetPackage(pkgName)
		if !ok {
			// try longest prefix match as fallback
			pkg, ok = k.Deps.GetPackageByPrefixMatch(pkgName)
			if !ok {
				pkg = k.getOrCreateVirtualPackage(pkgName, entity.PackageTypeUnknown)
			}
		}
	}
	if typ == entity.AddrTypeText {
		fn := &entity.Function{Name: name, FullName: name, Addr: addr, CodeSize: size, Type: entity.FuncTypeFunction, PclnSize: entity.NewEmptyPclnSymbolSize()}
		fn.Source = entity.AddrSourceSymbol
		fn.Init()
		if pkg.AddFuncIfNotExists("<symbols>", fn) {
			k.KnownAddr.InsertTextFromSymbol(addr, size, fn)
		}
		return
	}

	symbol := entity.NewSymbol(name, addr, size, typ)

	// Preserve a size-less symbol for its own name and table entry,
	// without letting it mask disassembly or typed variable evidence.
	if size == 0 {
		if k.Sects.IsData(addr, 1) {
			symbol.Boundary = "address"
			pkg.AddSymbol(symbol, &entity.Addr{
				AddrPos: &entity.AddrPos{Addr: addr, Type: typ}, Pkg: pkg, Symbol: symbol,
				SourceType: entity.AddrSourceSymbol, Role: entity.AddrRoleDefinition, Boundary: symbol.Boundary,
			})
		}
		return
	}
	ap := k.KnownAddr.InsertSymbol(symbol, pkg)
	if ap == nil {
		return
	}
	pkg.AddSymbol(symbol, ap)
}

func (k *KnownInfo) AnalyzeSymbol(store bool) error {
	slog.Info("Analyzing symbols...")

	marker := k.MarkSymbol
	if !store {
		marker = nil
	}

	err := k.Wrapper.LoadSymbols(marker, func(addr, size uint64) {
		k.GoStringSymbol = &entity.AddrPos{
			Addr: addr,
			Size: size,
			Type: entity.AddrTypeData,
		}
	})
	if err != nil {
		return err
	}

	slog.Info("Analyzing symbols done")

	return nil
}
