package knowninfo

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"log/slog"
	"reflect"
	"slices"

	"github.com/ZxillyFork/gore"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

type typeInput struct {
	types []*gore.GoType
	err   error
}

// Consume at the same point as serial decoding, including any parse error.
func (k *KnownInfo) takeTypes() ([]*gore.GoType, error) {
	if input := k.preparedTypes; input != nil {
		k.preparedTypes = nil
		return input.types, input.err
	}
	return k.Gore.GetTypes()
}

// AnalyzeTypes extracts type descriptors from the binary's moduledata and
// attributes them as data symbols to the appropriate packages.
// It also resolves itab (interface table) entries.
func (k *KnownInfo) AnalyzeTypes() error {
	slog.Info("Analyzing type descriptors...")

	md, err := k.Gore.Moduledata()
	if err != nil {
		return fmt.Errorf("type analysis moduledata: %w", err)
	}

	typesSection := md.Types()
	typesStart := typesSection.Address
	typesEnd := typesStart + typesSection.Length

	types, err := k.takeTypes()
	if err != nil {
		return fmt.Errorf("type analysis get types: %w", err)
	}

	if len(types) == 0 {
		slog.Info("No types found")
		return nil
	}

	// Build type address cache for itab resolution (local, not kept on struct).
	typeAddrCache := make(map[uint64]*gore.GoType, len(types))
	for _, t := range types {
		typeAddrCache[t.Addr] = t
	}

	// Sort types by address for size estimation.
	slices.SortFunc(types, func(a, b *gore.GoType) int {
		return cmp.Compare(a.Addr, b.Addr)
	})

	// The slice belongs to this pass. Keep the first descriptor per address.
	filtered := types[:0]
	for _, t := range types {
		if t.Addr >= typesStart && t.Addr < typesEnd &&
			(len(filtered) == 0 || filtered[len(filtered)-1].Addr != t.Addr) {
			filtered = append(filtered, t)
		}
	}

	if len(filtered) == 0 {
		slog.Info("No types within types region")
		return nil
	}

	var typesAttributed int

	for i, t := range filtered {
		// Legacy Go <1.7 parser path does not populate FlatSize; fall back to
		// the old gap-to-next estimate so those binaries still get sized.
		size := t.FlatSize
		if size == 0 {
			if i+1 < len(filtered) {
				size = filtered[i+1].Addr - t.Addr
			} else {
				size = typesEnd - t.Addr
			}
		}

		pkg := k.resolveTypePackage(t.PackagePath)
		symName := "type:" + t.Name
		sym := entity.NewSymbol(symName, t.Addr, size, entity.AddrTypeData)
		if t.FlatSize == 0 {
			sym.Boundary = "estimated"
		}

		ap := k.KnownAddr.InsertSymbol(sym, pkg, entity.AddrSourceTyp)
		if ap == nil {
			continue
		}
		pkg.AddSymbol(sym, ap)
		typesAttributed++
	}

	auxAttributed, err := k.attributeTypeAuxRanges(typesEnd)
	if err != nil {
		return err
	}

	slog.Info("Type descriptors analyzed",
		"total", len(types),
		"inRegion", len(filtered),
		"attributed", typesAttributed,
		"auxAttributed", auxAttributed,
	)

	itabs := make(map[uint64]*gore.GoType)
	if err := k.analyzeItabs(md, typeAddrCache, itabs); err != nil {
		return fmt.Errorf("type analysis itabs: %w", err)
	}
	k.findStaticInterfaces(md, typeAddrCache, itabs)
	k.mapTables = k.mapTableLayouts(filtered, typesSection)

	// Go 1.27 moved typelinks into a dedicated STYPE range, even when
	// PE merges it into .rdata. Older runtime.types ranges can include
	// unrelated read-only data. Keep existing package claims authoritative.
	if compiler, err := k.Gore.GetCompilerVersion(); err == nil && compiler != nil {
		minor := goMinorVersion(compiler.Name)
		// STYPE precedes SGOSTRING in the old shared section. Keep the
		// entire prefix through the final parsed type off limits to strings.
		if k.runtime.sharedROData && (minor == 25 || minor == 26) && md.TypeLink().Length != 0 {
			last := filtered[len(filtered)-1]
			if last.FlatSize != 0 && last.FlatSize <= typesEnd-last.Addr {
				k.runtime.typePrefixEnd = last.Addr + last.FlatSize
			}
		}
		if minor > typelinksMaxGo && minor <= runtimeRecordsMaxGo && md.TypeLink().Length == 0 {
			k.RecognizeData(typesStart, typesSection.Length, "runtime:types")
		}
	}

	return nil
}

// resolveTypePackage returns the package a type-related symbol should be
// attributed to. Empty PackagePath means the type has no owning Go package
// (compiler-synthesized or shared), so it goes to the virtual runtime/types.
func (k *KnownInfo) resolveTypePackage(pkgPath string) *entity.Package {
	if pkgPath != "" {
		return k.resolvePackage(pkgPath, entity.PackageTypeUnknown)
	}

	return k.getOrCreateVirtualPackage("runtime/types", entity.PackageTypeGenerated)
}

// attributeTypeAuxRanges records every type-referenced byte span (names,
// method/field/imethod arrays, funcType arg arrays, shared package paths)
// reported by the gore parser.
//
// Each range is registered for package-size coverage individually (keeps
// attribution precise down to the byte), but the visible Symbols list gets
// a single aggregated entry per owner type — big binaries otherwise emit
// 100k+ tiny records that balloon JSON output and analysis time.
// Spans outside the moduledata types region are dropped because k.KnownAddr
// only tracks that region for type data.
func (k *KnownInfo) attributeTypeAuxRanges(typesEnd uint64) (int, error) {
	ranges, err := k.Gore.GetTypeAuxRanges()
	if err != nil {
		return 0, fmt.Errorf("type analysis aux ranges: %w", err)
	}

	type ownerKey struct {
		owner *gore.GoType
		pkg   *entity.Package
	}
	summaries := make(map[ownerKey]*entity.Symbol)

	var attributed int
	for _, r := range ranges {
		if r.Size == 0 || r.Addr+r.Size > typesEnd {
			continue
		}

		var ownerPath string
		if r.Owner != nil {
			ownerPath = r.Owner.PackagePath
		}
		pkg := k.resolveTypePackage(ownerPath)

		sym := entity.NewSymbol(auxSymbolName(r), r.Addr, r.Size, entity.AddrTypeData)
		ap := k.KnownAddr.InsertSymbol(sym, pkg, entity.AddrSourceTyp)
		if ap == nil {
			continue
		}
		pkg.AddSymbolCoverage(ap)
		attributed++

		key := ownerKey{owner: r.Owner, pkg: pkg}
		if existing, ok := summaries[key]; ok {
			existing.Size += r.Size
		} else {
			summaries[key] = entity.NewSymbol(auxSummaryName(r), r.Addr, r.Size, entity.AddrTypeData)
			pkg.Symbols = append(pkg.Symbols, summaries[key])
		}
	}

	return attributed, nil
}

// auxSummaryName labels the aggregated per-owner display symbol. Individual
// ranges still carry their specific kind in auxSymbolName, but the visible
// summary collapses them under one owner-keyed name.
func auxSummaryName(r gore.TypeAuxRange) string {
	if r.Owner != nil && r.Owner.Name != "" {
		return "type.aux:" + r.Owner.Name
	}
	return "type.aux:shared"
}

func auxSymbolName(r gore.TypeAuxRange) string {
	kind := auxKindTag(r.Kind)
	if r.Owner != nil && r.Owner.Name != "" {
		return "type." + kind + ":" + r.Owner.Name
	}
	return fmt.Sprintf("type.%s:0x%x", kind, r.Addr)
}

func auxKindTag(k gore.TypeAuxKind) string {
	switch k {
	case gore.AuxName:
		return "name"
	case gore.AuxTag:
		return "tag"
	case gore.AuxPkgPath:
		return "pkgpath"
	case gore.AuxMethods:
		return "methods"
	case gore.AuxFields:
		return "fields"
	case gore.AuxIMethods:
		return "imethods"
	case gore.AuxFuncArgs:
		return "funcargs"
	default:
		return "aux"
	}
}

// itabStructSize returns the on-disk size of an itab given its interface type.
// The function slots follow two pointers and a uint32 hash, aligned to the
// pointer size. Every table has at least one slot. An unknown interface
// returns zero so the caller can use the minimum record size.
func itabStructSize(interType *gore.GoType, ptrSz uint64) uint64 {
	if interType == nil || interType.Kind != reflect.Interface {
		return 0
	}
	n := uint64(len(interType.Methods))
	if n == 0 {
		n = 1
	}
	return itabHeaderSize(ptrSz) + n*ptrSz
}

func itabHeaderSize(ptrSz uint64) uint64 { return (2*ptrSz + 4 + ptrSz - 1) &^ (ptrSz - 1) }

// readPtr reads a pointer-sized value from data at the given byte offset.
func readPtr(data []byte, off uint64, ptrSize int, order binary.ByteOrder) uint64 {
	if ptrSize == 4 {
		return uint64(order.Uint32(data[off : off+4]))
	}
	return order.Uint64(data[off : off+8])
}

// analyzeItabs attributes interface tables from either Go layout to their
// concrete type's package. The dependency resolves the table addresses.
func (k *KnownInfo) analyzeItabs(md gore.Moduledata, typeAddrCache, itabs map[uint64]*gore.GoType) error {
	itabAddrs, err := md.ITabLinksData()
	if err != nil {
		return fmt.Errorf("reading interface table addresses: %w", err)
	}
	ptrSize, order := ptrSizeAndOrder(k.Wrapper.GoArch())
	ptrSz := uint64(ptrSize)
	numItabs := len(itabAddrs)
	itabAddrs = slices.DeleteFunc(itabAddrs, func(addr uint64) bool { return addr == 0 })

	if len(itabAddrs) == 0 {
		return nil
	}

	slices.Sort(itabAddrs)
	itabAddrs = slices.Compact(itabAddrs)

	// Bulk-read only the inter + _type header pair; the per-itab fun[] tail
	// has variable length so we size each one later via itabStructSize.
	headerSize := 2 * ptrSz
	regionStart := itabAddrs[0]
	regionEnd := itabAddrs[len(itabAddrs)-1] + headerSize
	var regionData []byte
	if regionEnd >= regionStart && regionEnd-regionStart <= k.Size {
		regionData, err = k.Wrapper.ReadAddr(regionStart, regionEnd-regionStart)
	}
	if err != nil {
		slog.Warn("Failed to bulk-read itab region, falling back to per-itab reads", "err", err)
		regionData = nil
	}

	minItabSize := itabHeaderSize(ptrSz) + ptrSz

	readItabPtr := func(itabAddr, fieldOff uint64) (uint64, bool) {
		fieldFileAddr := itabAddr + fieldOff
		localOff := itabAddr - regionStart + fieldOff
		var raw uint64
		if regionData != nil && localOff+ptrSz <= uint64(len(regionData)) {
			raw = readPtr(regionData, localOff, ptrSize, order)
		} else {
			buf, err := k.Wrapper.ReadAddr(fieldFileAddr, ptrSz)
			if err != nil || uint64(len(buf)) != ptrSz {
				return 0, false
			}
			raw = readPtr(buf, 0, ptrSize, order)
		}
		return md.ResolvePointer(raw, fieldFileAddr), true
	}

	var itabsAttributed int

	for _, itabAddr := range itabAddrs {
		interAddr, okInter := readItabPtr(itabAddr, 0)
		typeAddr, okType := readItabPtr(itabAddr, ptrSz)
		if !okType {
			slog.Debug("Failed to read itab _type field", "itabAddr", itabAddr)
			continue
		}

		goType := typeAddrCache[typeAddr]
		var interType *gore.GoType
		if okInter {
			interType = typeAddrCache[interAddr]
		}

		itabSize := itabStructSize(interType, ptrSz)
		firstFunc, ok := readItabPtr(itabAddr, itabHeaderSize(ptrSz))
		if !ok {
			continue
		}
		if itabSize == 0 || firstFunc == 0 {
			// Only the fixed header and first function slot are certain.
			itabSize = minItabSize
		} else if goType != nil {
			itabs[itabAddr] = goType
		}

		var ownerPath string
		if goType != nil {
			ownerPath = goType.PackagePath
		}
		pkg := k.resolveTypePackage(ownerPath)

		symName := fmt.Sprintf("itab:0x%x", itabAddr)
		switch {
		case goType != nil && interType != nil && interType.Name != "":
			symName = fmt.Sprintf("itab:%s,%s", interType.Name, goType.Name)
		case goType != nil:
			symName = fmt.Sprintf("itab:%s", goType.Name)
		default:
		}

		sym := entity.NewSymbol(symName, itabAddr, itabSize, entity.AddrTypeData)
		ap := k.KnownAddr.InsertSymbol(sym, pkg, entity.AddrSourceTyp)
		if ap == nil {
			continue
		}
		pkg.AddSymbol(sym, ap)
		itabsAttributed++
	}

	slog.Info("Itabs analyzed",
		"total", numItabs,
		"attributed", itabsAttributed,
	)

	return nil
}
