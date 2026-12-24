package knowninfo

import (
	"context"
	"debug/dwarf"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"

	"github.com/ZxillyFork/gore"
	"github.com/ZxillyFork/gosym"
	"github.com/go-delve/delve/pkg/dwarf/op"

	dwarfutil "github.com/Zxilly/go-size-analyzer/internal/dwarf"
	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/utils"
)

func safeGetEntryVal[T any](entry *dwarf.Entry, attr dwarf.Attr, name string, quiet bool) (T, bool) {
	v, ok := entry.Val(attr).(T)
	if !ok {
		if !quiet {
			slog.Debug(fmt.Sprintf("Failed to load DWARF %s: %s", name, dwarfutil.EntryPrettyPrint(entry)))
		}
		return *new(T), false
	}
	return v, true
}

// Go emits a single DW_OP_addr for global variables. Delve's general
// expression interpreter decodes that operand as little-endian, regardless
// of DwarfRegisters.ByteOrder, so read this common case directly.
func staticVariableAddress(insts []byte, ptrSize int, order binary.ByteOrder) (address uint64, err error) {
	if len(insts) == 1+ptrSize && insts[0] == byte(op.DW_OP_addr) {
		switch ptrSize {
		case 4:
			return uint64(order.Uint32(insts[1:])), nil
		case 8:
			return order.Uint64(insts[1:]), nil
		}
	}
	if order != binary.LittleEndian {
		return 0, errors.New("unsupported big-endian DWARF location expression")
	}
	// Delve can panic on malformed expressions such as division by zero.
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("invalid DWARF location expression: %v", r)
		}
	}()
	addr, _, err := op.ExecuteStackProgram(op.DwarfRegisters{ByteOrder: order}, insts, ptrSize, nil)
	return uint64(addr), err
}

func (k *KnownInfo) AddDwarfVariable(entry *dwarf.Entry, d *dwarf.Data, pkg *entity.Package, ptrSize int, isGo bool) {
	insts, ok := safeGetEntryVal[[]byte](entry, dwarf.AttrLocation, "location attribute", !isGo)
	if !ok {
		return
	}

	_, order := ptrSizeAndOrder(k.Wrapper.GoArch())
	addr, err := staticVariableAddress(insts, ptrSize, order)
	if err != nil {
		if !isGo {
			return
		}
		level := slog.LevelDebug
		if !errors.Is(err, op.ErrMemoryReadUnavailable) {
			level = slog.LevelWarn
		}
		slog.Log(context.Background(),
			level,
			fmt.Sprintf(
				"Failed to execute location attribute for %s: %v",
				dwarfutil.EntryPrettyPrint(entry), err,
			),
		)
		return
	}

	memory := dwarfutil.MemoryReader{
		Read: k.Wrapper.ReadAddr, ByteOrder: order, Limit: k.Size, ResolveAt: k.ResolveDataPointer, Analysis: k.dwarfKinds, Valid: k.Sects.IsData,
	}
	if k.dwarfKinds != nil {
		memory.Kinds = k.dwarfKinds.Kinds
	}
	if isGo {
		memory.InterfaceWord = ptrSize
	}
	contents, typSize, err := dwarfutil.SizeForDWARFVar(d, entry, addr, memory)
	if err != nil {
		if isGo {
			slog.Warn(fmt.Sprintf("Failed to load DWARF var %s: %v", dwarfutil.EntryPrettyPrint(entry), err))
		}
		if typSize == 0 {
			return
		}
	}

	entryName, ok := safeGetEntryVal[string](entry, dwarf.AttrName, "variable name", !isGo)
	if !ok {
		if isGo {
			slog.Debug(fmt.Sprintf("Failed to load DWARF var name: %s", dwarfutil.EntryPrettyPrint(entry)))
		}
		return
	}

	symbol := entity.NewSymbol(entryName, addr, typSize, entity.AddrTypeData)

	ap := k.KnownAddr.InsertSymbolFromDWARF(symbol, pkg)
	if ap == nil {
		return
	}
	pkg.AddSymbol(symbol, ap)

	if len(contents) > 0 {
		for _, content := range contents {
			if content.InterfaceSlot {
				if k.Sects.IsData(content.Addr, content.Size) {
					k.recordInterfaceSlot(content.Addr, pkg)
				}
				continue
			}
			if content.Size == 0 {
				slog.Debug(fmt.Sprintf("zero size for %s", entryName))
				continue
			}

			if content.Addr == 0 {
				slog.Debug(fmt.Sprintf("zero addr for %s", entryName))
				continue
			}

			valueName := utils.Deduplicate(fmt.Sprintf("%s.%s", entryName, content.Name))

			symbol = entity.NewSymbol(valueName, content.Addr, content.Size, entity.AddrTypeData)
			symbol.Role = "reference"

			ap = k.KnownAddr.InsertSymbolFromDWARF(symbol, pkg)
			if ap == nil {
				continue
			}
			pkg.AddSymbol(symbol, ap)
		}
	}
}

func (k *KnownInfo) AddDwarfSubProgram(
	isGo bool,
	d *dwarf.Data,
	subEntry *dwarf.Entry,
	pkg *entity.Package,
	readFileName func(entry *dwarf.Entry) string,
) error {
	subEntryName, ok := safeGetEntryVal[string](subEntry, dwarf.AttrName, "function name", !isGo)
	if !ok {
		return nil
	}

	ranges, err := d.Ranges(subEntry)
	if err != nil {
		if isGo {
			slog.Debug(fmt.Sprintf("Failed to load DWARF function size: %v", err))
		}
		return nil
	}

	if len(ranges) == 0 {
		// fixme: maybe compiler optimize it?
		// example: sqlite3 simpleDestroy
		if isGo {
			slog.Debug(fmt.Sprintf("Failed to load DWARF function size, no range: %s", subEntryName))
		}
		return nil
	}

	// Functions may be split across non-contiguous ranges (PGO, inlining).
	// Check all entries for reversed/overflowing ranges first, skipping empty entries.
	valid := make([][2]uint64, 0, len(ranges))
	var size uint64
	for _, r := range ranges {
		if r[1] < r[0] {
			return fmt.Errorf("DWARF function %q has reversed range [%#x, %#x)", subEntryName, r[0], r[1])
		}
		if r[0] == r[1] {
			continue
		}
		length := r[1] - r[0]
		if length > ^uint64(0)-size {
			return fmt.Errorf("DWARF function %q range size overflow", subEntryName)
		}
		size += length
		valid = append(valid, r)
	}
	if len(valid) == 0 {
		return nil
	}

	// Validate every non-empty fragment against text sections before publishing evidence.
	for _, r := range valid {
		if k.Sects == nil || !k.Sects.IsText(r[0], r[1]-r[0]) {
			return nil
		}
	}
	addr := valid[0][0]

	typ := entity.FuncTypeFunction
	receiverName := ""
	if isGo {
		receiverName = (&gosym.Sym{Name: subEntryName}).ReceiverName()
		if receiverName != "" {
			typ = entity.FuncTypeMethod
		}
	}

	filename := readFileName(subEntry)

	fn := &entity.Function{
		Source:   entity.AddrSourceDwarf,
		Name:     subEntryName,
		FullName: subEntryName,
		Addr:     addr,
		CodeSize: size,
		Type:     typ,
		Receiver: receiverName,
		PclnSize: entity.NewEmptyPclnSymbolSize(),
	}
	if len(valid) > 1 {
		for _, r := range valid {
			fn.Ranges = append(fn.Ranges, entity.AddrPos{Addr: r[0], Size: r[1] - r[0], Type: entity.AddrTypeText})
		}
	}
	fn.Init()

	added := pkg.AddFuncIfNotExists(filename, fn)
	if !added {
		var ok bool
		fn, ok = pkg.GetFunction(addr)
		if !ok {
			return nil
		}
	}
	for _, r := range valid {
		k.KnownAddr.InsertTextFromDWARF(r[0], r[1]-r[0], fn)
	}
	return nil
}

func (k *KnownInfo) GetPackageFromDwarfCompileUnit(cuEntry *dwarf.Entry) *entity.Package {
	cuLang, ok := safeGetEntryVal[int64](cuEntry, dwarf.AttrLanguage, "compile unit language", false)
	if !ok {
		return nil
	}

	cuName, ok := safeGetEntryVal[string](cuEntry, dwarf.AttrName, "compile unit name", false)
	if !ok {
		return nil
	}

	var pkg *entity.Package

	if cuLang == dwarfutil.DwLangGo {
		// if we have load it with pclntab?
		pkg = k.Deps.Trie.Get(cuName)
		if pkg == nil {
			pkg = entity.NewPackage()
			pkg.Name = cuName
			k.Deps.Trie.Put(cuName, pkg)
		}
		typ := entity.PackageTypeVendor
		if gore.IsStandardLibrary(cuName) && cuName != "main" {
			typ = entity.PackageTypeStd
		} else if cuName == "main" || k.isMainModulePackage(cuName) {
			typ = entity.PackageTypeMain
		}
		pkg.Type = typ
	} else {
		pkgName := fmt.Sprintf("CGO %s", dwarfutil.LanguageString(cuLang))
		pkg = k.Deps.Trie.Get(pkgName)
		if pkg == nil {
			pkg = entity.NewPackage()
			pkg.Name = pkgName
			pkg.Type = entity.PackageTypeCGO
			k.Deps.Trie.Put(pkgName, pkg)
		}
	}

	return pkg
}

type EntryFeeder func(e *dwarf.Entry) error

func (k *KnownInfo) GetDwarfCompileUnitFeeder(d *dwarf.Data, cuEntry *dwarf.Entry, ptrSize int) (EntryFeeder, bool) {
	cuLang, ok := safeGetEntryVal[int64](cuEntry, dwarf.AttrLanguage, "compile unit language", false)
	if !ok {
		return nil, false
	}

	pkg := k.GetPackageFromDwarfCompileUnit(cuEntry)
	if pkg == nil {
		return nil, false
	}

	readFileName := dwarfutil.EntryFileReader(cuEntry, d)

	isGo := cuLang == dwarfutil.DwLangGo

	return func(e *dwarf.Entry) error {
		switch e.Tag {
		case dwarf.TagSubprogram:
			return k.AddDwarfSubProgram(isGo, d, e, pkg, readFileName)
		case dwarf.TagVariable:
			k.AddDwarfVariable(e, d, pkg, ptrSize, isGo)
		default:
		}
		return nil
	}, true
}

func (k *KnownInfo) TryLoadDwarf() (bool, error) {
	k.DwarfFailure = nil
	d, err := k.Wrapper.DWARF()
	if err != nil {
		k.DwarfFailure = fmt.Errorf("load sections: %w", err)
		slog.Debug(fmt.Sprintf("Failed to load DWARF: %v", err))
		return false, nil
	}
	entries, err := dwarfutil.ReadAnalysisEntries(d)
	if err != nil {
		k.DwarfFailure = fmt.Errorf("read type kinds: %w", err)
		slog.Debug("Failed to load DWARF type kinds", "error", err)
		return false, nil
	}
	k.dwarfKinds = entries
	defer func() { k.dwarfKinds = nil }()

	ptrSize, _ := ptrSizeAndOrder(k.Wrapper.GoArch())
	if entries.CanReplay {
		for i := range entries.Units {
			unit := &entries.Units[i]
			feeder, ok := k.GetDwarfCompileUnitFeeder(d, unit.Unit, ptrSize)
			if ok {
				for _, entry := range unit.Entries {
					if !dwarfutil.EntryShouldIgnore(entry) {
						if err := feeder(entry); err != nil {
							return false, err
						}
					}
				}
			}
			// Parsed entries are no longer needed after this unit is applied.
			unit.Unit, unit.Entries = nil, nil
		}
		k.HasDWARF = true
		return true, nil
	}

	// debug/dwarf.Data lazily caches unit and type information. Resolving
	// types concurrently with the main reader races on those shared caches.
	r := d.Reader()
	var feeder EntryFeeder
	for {
		entry, err := r.Next()
		if err != nil {
			k.DwarfFailure = fmt.Errorf("read entries: %w", err)
			slog.Warn("Failed to load DWARF", "error", err)
			return false, nil
		}
		if entry == nil {
			break
		}
		switch entry.Tag {
		case dwarf.TagCompileUnit:
			var ok bool
			feeder, ok = k.GetDwarfCompileUnitFeeder(d, entry, ptrSize)
			if !ok {
				r.SkipChildren()
			}
		case dwarf.TagSubprogram, dwarf.TagVariable:
			if feeder != nil && !dwarfutil.EntryShouldIgnore(entry) {
				if err := feeder(entry); err != nil {
					return false, err
				}
			}
			if entry.Tag == dwarf.TagSubprogram {
				r.SkipChildren()
			}
		default:
		}
	}
	k.HasDWARF = true
	return true, nil
}
