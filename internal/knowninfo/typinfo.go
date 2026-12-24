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
	types     []*gore.GoType
	auxRanges []gore.TypeAuxRange
	auxReady  bool
	auxErr    error
	err       error
}

// prepareTypeInput decodes Go types and collects their aux ranges in one pass
// so LoadPackages can overlap both with PCLN package construction.
func (k *KnownInfo) prepareTypeInput(f *gore.GoFile) typeInput {
	types, err := f.GetTypes()
	if err != nil {
		return typeInput{err: err}
	}
	if len(types) == 0 {
		return typeInput{types: types, auxReady: true}
	}
	md, err := f.Moduledata()
	if err != nil {
		return typeInput{types: types}
	}
	var goVersion string
	if compiler, err := f.GetCompilerVersion(); err == nil && compiler != nil {
		goVersion = compiler.Name
	}
	ranges, auxErr := k.collectTypeAuxRanges(md, types, md.Types(), goVersion)
	return typeInput{
		types:     types,
		auxRanges: ranges,
		auxReady:  true,
		auxErr:    auxErr,
	}
}

// Consume at the same point as serial decoding, including any parse error.
func (k *KnownInfo) takeTypes() (typeInput, error) {
	if input := k.preparedTypes; input != nil {
		k.preparedTypes = nil
		return *input, input.err
	}
	types, err := k.Gore.GetTypes()
	return typeInput{types: types}, err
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

	input, err := k.takeTypes()
	if err != nil {
		return fmt.Errorf("type analysis get types: %w", err)
	}
	types := input.types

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

	// Keep the full decoded slice intact for aux-range collection while
	// keeping the first descriptor per address inside the types region.
	filtered := make([]*gore.GoType, 0, len(types))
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

	var goVersion string
	compiler, compilerErr := k.Gore.GetCompilerVersion()
	if compilerErr == nil && compiler != nil {
		goVersion = compiler.Name
	}

	var auxRanges []gore.TypeAuxRange
	if input.auxReady {
		if input.auxErr != nil {
			return fmt.Errorf("type analysis aux ranges: %w", input.auxErr)
		}
		auxRanges = input.auxRanges
	} else {
		auxRanges, err = k.collectTypeAuxRanges(md, types, typesSection, goVersion)
		if err != nil {
			return fmt.Errorf("type analysis aux ranges: %w", err)
		}
	}

	auxAttributed := k.attributeTypeAuxRanges(auxRanges, typesEnd)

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
	if goVersion != "" {
		minor := goMinorVersion(goVersion)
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
func (k *KnownInfo) attributeTypeAuxRanges(ranges []gore.TypeAuxRange, typesEnd uint64) int {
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

	return attributed
}

// collectTypeAuxRanges builds the same sorted aux-range list as
// gore.GoFile.GetTypeAuxRanges without triggering gore's uncached second
// GetTypes() parse. Per-type spans are already attached to each GoType;
// only shared AuxPkgPath spans (gore's unexported GoFile.typeSharedAux)
// are recovered from the decoded type descriptors.
func (k *KnownInfo) collectTypeAuxRanges(md gore.Moduledata, types []*gore.GoType, typesSection gore.ModuleDataSection, goVersion string) ([]gore.TypeAuxRange, error) {
	var totalAux, nameCount int
	var hasSharedCandidates bool
	for _, t := range types {
		totalAux += len(t.AuxRanges)
		for _, r := range t.AuxRanges {
			if r.Kind == gore.AuxName {
				nameCount++
			}
		}
		if !hasSharedCandidates && t.FlatSize != 0 && t.PackagePath != "" {
			hasSharedCandidates = true
		}
	}

	out := make([]gore.TypeAuxRange, 0, totalAux)
	var seenNameAddr map[uint64]struct{}
	if hasSharedCandidates {
		seenNameAddr = make(map[uint64]struct{}, nameCount)
	}
	for _, t := range types {
		for _, r := range t.AuxRanges {
			out = append(out, r)
			if seenNameAddr != nil && r.Kind == gore.AuxName {
				seenNameAddr[r.Addr] = struct{}{}
			}
		}
	}

	if hasSharedCandidates && typesSection.Length > 0 && (goVersion == "" || gore.GoVersionCompare(goVersion, "go1.7beta1") >= 0) {
		var typesData []byte
		var err error
		if k.Wrapper != nil {
			typesData, err = k.Wrapper.ReadAddr(typesSection.Address, typesSection.Length)
		}
		if k.Wrapper == nil || err != nil {
			typesData, err = typesSection.Data()
		}
		if err != nil {
			return nil, err
		}

		var ptrSize int
		var order binary.ByteOrder
		switch {
		case k.Gore != nil && k.Gore.FileInfo != nil && k.Gore.FileInfo.WordSize != 0 && k.Gore.FileInfo.ByteOrder != nil:
			ptrSize = k.Gore.FileInfo.WordSize
			order = k.Gore.FileInfo.ByteOrder
		case k.Wrapper != nil:
			ptrSize, order = ptrSizeAndOrder(k.Wrapper.GoArch())
		default:
			ptrSize, order = 8, binary.LittleEndian
		}

		const tflagUncommon uint8 = 1 << 0
		rtypeSize := uint64(32)
		if ptrSize == 8 {
			rtypeSize = 48
		}
		tflagOff := uint64(2*ptrSize + 4)
		uncommonSize := uint64(16)
		if goVersion == "go1.7beta1" {
			uncommonSize = 8
		}
		varintNameLen := goVersion == "" || gore.GoVersionCompare(goVersion, "go1.17beta1") >= 0

		typesStart := typesSection.Address
		typesLen := uint64(len(typesData))

		recordPkgPath := func(ptr uint64) {
			if ptr+1 >= typesLen {
				return
			}
			var nameLen uint64
			var lenBytes int
			if varintNameLen {
				nameLen, lenBytes = binary.Uvarint(typesData[ptr+1:])
			} else if ptr+2 < typesLen {
				nameLen = uint64(uint16(typesData[ptr+1])<<8 | uint16(typesData[ptr+2]))
				lenBytes = 2
			}
			if lenBytes <= 0 || nameLen == 0 {
				return
			}
			start := ptr + 1 + uint64(lenBytes)
			if nameLen > typesLen-start {
				return
			}
			addr := typesStart + ptr
			if _, seen := seenNameAddr[addr]; seen {
				return
			}
			seenNameAddr[addr] = struct{}{}
			out = append(out, gore.TypeAuxRange{
				Addr: addr,
				Size: 1 + uint64(lenBytes) + nameLen,
				Kind: gore.AuxPkgPath,
			})
		}

		for _, t := range types {
			if t.FlatSize == 0 || t.PackagePath == "" {
				continue
			}
			if t.Addr < typesStart || t.Addr-typesStart > typesLen || t.FlatSize > typesLen-(t.Addr-typesStart) {
				continue
			}
			off := t.Addr - typesStart
			if t.FlatSize < rtypeSize {
				continue
			}
			tflag := typesData[off+tflagOff]
			if t.Kind == reflect.Interface && t.FlatSize >= rtypeSize+uint64(ptrSize) {
				raw := readPtr(typesData, off+rtypeSize, ptrSize, order)
				if ptrSize == 8 {
					raw = md.ResolvePointer(raw, t.Addr+rtypeSize)
				}
				if raw != 0 && raw >= typesStart {
					recordPkgPath(raw - typesStart)
				}
			} else if t.Kind == reflect.Struct && t.FlatSize >= rtypeSize+uint64(ptrSize) {
				raw := readPtr(typesData, off+rtypeSize, ptrSize, order)
				if ptrSize == 8 {
					raw = md.ResolvePointer(raw, t.Addr+rtypeSize)
				}
				if raw > typesStart {
					recordPkgPath(raw - typesStart)
				}
			}
			if tflag&tflagUncommon != 0 {
				var argBytes uint64
				if t.Kind == reflect.Func {
					argBytes = uint64(len(t.FuncArgs)+len(t.FuncReturnVals)) * uint64(ptrSize)
				}
				if t.FlatSize >= argBytes+uncommonSize {
					ucOff := off + t.FlatSize - argBytes - uncommonSize
					if ucOff+4 <= typesLen {
						pkgPath := int32(order.Uint32(typesData[ucOff : ucOff+4]))
						if pkgPath != 0 {
							recordPkgPath(uint64(pkgPath))
						}
					}
				}
			}
		}
	}

	slices.SortFunc(out, func(a, b gore.TypeAuxRange) int {
		return cmp.Compare(a.Addr, b.Addr)
	})
	return out, nil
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
