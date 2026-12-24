package knowninfo

import (
	"cmp"
	"encoding/binary"
	"go/version"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
)

// Runtime record sources. An init task is emitted once by the package it
// initializes, so it is a definition. Function descriptors and pointer masks
// are deduplicated by the linker: they only prove that a package uses them.
const (
	addrSourceInitTask entity.AddrSourceType = "inittask"
	addrSourceFuncDesc entity.AddrSourceType = "funcdesc"
	addrSourceGCMask   entity.AddrSourceType = "gcmask"
)

// The record layouts below were checked against the Go 1.21 to 1.28 sources.
// Other versions are left alone instead of being read with a guessed layout.
const (
	runtimeRecordsMinGo = 21
	runtimeRecordsMaxGo = 28

	// The linker gives function descriptors their own section since Go 1.27.
	funcDescSectionMinGo = 27
	// GC programs in types were replaced by on-demand masks in Go 1.24.
	gcMaskOnDemandMinGo = 24
	// moduledata.typelinks was removed in Go 1.27.
	typelinksMaxGo = 26

	kindGCProg          = 1 << 6 // abi.KindGCProg, up to Go 1.23
	tflagGCMaskOnDemand = 1 << 4 // abi.TFlagGCMaskOnDemand, since Go 1.24
	maxPtrmaskBytes     = 2048   // largest abi.MaxPtrmaskBytes in this range

	typeKindMask   = 1<<5 - 1
	typeKindArray  = 17
	typeKindMap    = 21
	typeKindStruct = 25
	// Buckets hold tophash, keys, elems and overflow. Groups and slots have
	// fewer fields.
	maxMapStorageFields = 4
)

type runtimeRecord struct {
	addr, size uint64
	pkg        *entity.Package
}

type runtimeType struct {
	addr uint64
	pkg  *entity.Package
}

// runtimeRecordReader decodes records reachable from explicit runtime
// references. It never scans a section for words that resemble pointers.
type runtimeRecordReader struct {
	read    func(addr, size uint64) ([]byte, error)
	resolve func(raw, slot uint64) uint64
	valid   func(addr, size uint64) bool
	// funcPC converts a resolved code pointer to a pclntab entry.
	funcPC func(uint64) (uint64, bool)
	// funcs maps each function entry to its package. A nil package marks an
	// entry claimed by several packages.
	funcs map[uint64]*entity.Package

	order binary.ByteOrder
	ptr   uint64
	limit uint64
	minor int
}

func (r *runtimeRecordReader) data(addr, size uint64) []byte {
	if addr == 0 || size == 0 || size > r.limit || size > ^uint64(0)-addr || !r.valid(addr, size) {
		return nil
	}
	b, err := r.read(addr, size)
	if err != nil || uint64(len(b)) != size {
		return nil
	}
	return b
}

func (r *runtimeRecordReader) word(b []byte, off uint64) uint64 {
	return readPtr(b, off, int(r.ptr), r.order)
}

func (r *runtimeRecordReader) function(raw, slot uint64) (*entity.Package, bool) {
	if raw == 0 {
		return nil, false
	}
	pc, ok := r.funcPC(r.resolve(raw, slot))
	if !ok {
		return nil, false
	}
	pkg, ok := r.funcs[pc]
	return pkg, ok
}

// initTasks follows moduledata.inittasks. complete reports whether every list
// element is a well-formed runtime.initTask, which also proves the list itself.
func (r *runtimeRecordReader) initTasks(list, count uint64) (records []runtimeRecord, complete bool) {
	if count == 0 || count > r.limit/r.ptr {
		return nil, false
	}
	data := r.data(list, count*r.ptr)
	if data == nil {
		return nil, false
	}
	complete = true
	seen := make(map[uint64]struct{}, count)
	for off := uint64(0); off < uint64(len(data)); off += r.ptr {
		addr := r.resolve(r.word(data, off), list+off)
		if _, ok := seen[addr]; ok {
			complete = false
			continue
		}
		seen[addr] = struct{}{}
		size, pkg := r.initTask(addr)
		if size == 0 {
			complete = false
		} else if pkg != nil {
			records = append(records, runtimeRecord{addr: addr, size: size, pkg: pkg})
		}
	}
	return records, complete
}

// initTask decodes {state, nfns uint32; pcs [nfns]uintptr}. A valid task whose
// functions do not share one known package has a size but no package.
func (r *runtimeRecordReader) initTask(addr uint64) (size uint64, pkg *entity.Package) {
	header := r.data(addr, 8)
	if header == nil || addr%4 != 0 {
		return 0, nil
	}
	state, count := r.order.Uint32(header), uint64(r.order.Uint32(header[4:]))
	// The linker drops tasks without functions, and none has run on disk.
	if state != 0 || count == 0 || count > r.limit/r.ptr {
		return 0, nil
	}
	size = 8 + count*r.ptr
	data := r.data(addr, size)
	if data == nil {
		return 0, nil
	}
	single := true
	for off := uint64(8); off < size; off += r.ptr {
		owner, ok := r.function(r.word(data, off), addr+off)
		if !ok {
			return 0, nil
		}
		if off == 8 {
			pkg = owner
		}
		single = single && owner == pkg
	}
	if !single {
		return size, nil
	}
	return size, pkg
}

// funcDescriptors reads a section that holds only function values, each one a
// single code pointer. Neighbors of the same package form one record.
func (r *runtimeRecordReader) funcDescriptors(addr, size uint64) []runtimeRecord {
	size -= size % r.ptr
	data := r.data(addr, size)
	var records []runtimeRecord
	for off := uint64(0); off < uint64(len(data)); off += r.ptr {
		pkg, ok := r.function(r.word(data, off), addr+off)
		if !ok || pkg == nil {
			continue
		}
		if n := len(records); n > 0 && records[n-1].pkg == pkg && records[n-1].addr+records[n-1].size == addr+off {
			records[n-1].size += r.ptr
			continue
		}
		records = append(records, runtimeRecord{addr: addr + off, size: r.ptr, pkg: pkg})
	}
	return records
}

// typeRecords follows abi.Type.GCData and abi.Type.Equal. types must be sorted
// by address. Results are unique by address and package.
func (r *runtimeRecordReader) typeRecords(types []runtimeType) (masks, descriptors []runtimeRecord) {
	if len(types) == 0 {
		return nil, nil
	}
	headerSize := 4*r.ptr + 16
	base := types[0].addr
	var region []byte
	if last := types[len(types)-1].addr; last <= ^uint64(0)-headerSize {
		region = r.data(base, last+headerSize-base)
	}
	readHeader := func(addr uint64) []byte {
		if addr >= base && addr-base < uint64(len(region)) && uint64(len(region))-(addr-base) >= headerSize {
			return region[addr-base:][:headerSize]
		}
		return r.data(addr, headerSize)
	}
	types = slices.Concat(types, r.mapStorageTypes(types, readHeader))

	type maskKey struct{ addr, ptrBytes uint64 }
	type claimKey struct {
		addr uint64
		pkg  *entity.Package
	}
	sizes := make(map[maskKey]uint64)
	claims := make(map[claimKey]int)
	seenEqual := make(map[uint64]struct{})
	for _, t := range types {
		header := readHeader(t.addr)
		if header == nil {
			continue
		}

		slot := 2*r.ptr + 8
		if raw := r.word(header, slot); raw != 0 {
			equal := r.resolve(raw, t.addr+slot)
			if _, ok := seenEqual[equal]; !ok {
				seenEqual[equal] = struct{}{}
				if b := r.data(equal, r.ptr); b != nil && equal%r.ptr == 0 {
					if pkg, ok := r.function(r.word(b, 0), equal); ok && pkg != nil {
						descriptors = append(descriptors, runtimeRecord{addr: equal, size: r.ptr, pkg: pkg})
					}
				}
			}
		}

		flag, kind := header[2*r.ptr+4], header[2*r.ptr+7]
		if t.pkg == nil || (r.minor < gcMaskOnDemandMinGo && kind&kindGCProg != 0) ||
			(r.minor >= gcMaskOnDemandMinGo && flag&tflagGCMaskOnDemand != 0) {
			continue
		}
		typeSize, ptrBytes := r.word(header, 0), r.word(header, r.ptr)
		slot += r.ptr
		raw := r.word(header, slot)
		if raw == 0 || ptrBytes == 0 || ptrBytes%r.ptr != 0 || ptrBytes > typeSize {
			continue
		}
		key := maskKey{addr: r.resolve(raw, t.addr+slot), ptrBytes: ptrBytes}
		size, ok := sizes[key]
		if !ok {
			size = r.gcMaskSize(key.addr, ptrBytes/r.ptr)
			sizes[key] = size
		}
		if size == 0 {
			continue
		}
		claim := claimKey{addr: key.addr, pkg: t.pkg}
		if i, ok := claims[claim]; ok {
			masks[i].size = max(masks[i].size, size)
			continue
		}
		claims[claim] = len(masks)
		masks = append(masks, runtimeRecord{addr: key.addr, size: size, pkg: t.pkg})
	}
	return masks, descriptors
}

// mapStorageTypes returns the group types of maps (buckets before Go 1.24) and
// the slot types nested in them. The compiler keeps them out of typelinks, so
// GoRE does not list them. They belong to every package whose map uses them.
func (r *runtimeRecordReader) mapStorageTypes(types []runtimeType, header func(uint64) []byte) []runtimeType {
	listed := make(map[uint64]struct{}, len(types))
	for _, t := range types {
		listed[t.addr] = struct{}{}
	}
	var storage []runtimeType
	seen := make(map[runtimeType]struct{})
	follow := func(slot uint64, pkg *entity.Package) {
		b := r.data(slot, r.ptr)
		if b == nil {
			return
		}
		t := runtimeType{addr: r.resolve(r.word(b, 0), slot), pkg: pkg}
		// Map storage has a fixed depth (group, slots, slot fields).
		// Bound traversal even if a malformed field list links unrelated types.
		if t.addr == 0 || t.addr%r.ptr != 0 || len(storage) >= 10*len(types) {
			return
		}
		if _, ok := listed[t.addr]; ok {
			return
		}
		if _, ok := seen[t]; !ok {
			seen[t] = struct{}{}
			storage = append(storage, t)
		}
	}

	body, kindOffset := 4*r.ptr+16, 2*r.ptr+7
	for _, t := range types {
		if h := header(t.addr); h != nil && t.pkg != nil && h[kindOffset]&typeKindMask == typeKindMap {
			// MapType{Type; Key, Elem, Group *Type}
			follow(t.addr+body+2*r.ptr, t.pkg)
		}
	}
	for i := 0; i < len(storage); i++ {
		t := storage[i]
		h := header(t.addr)
		if h == nil {
			continue
		}
		switch h[kindOffset] & typeKindMask {
		case typeKindArray:
			// ArrayType{Type; Elem *Type}
			follow(t.addr+body, t.pkg)
		case typeKindStruct:
			// StructType{Type; PkgPath Name; Fields []StructField}
			slot := t.addr + body + r.ptr
			b := r.data(slot, 2*r.ptr)
			if b == nil {
				continue
			}
			fields, count := r.resolve(r.word(b, 0), slot), r.word(b, r.ptr)
			for n := uint64(0); n < count && count <= maxMapStorageFields; n++ {
				// StructField{Name Name; Typ *Type; Offset uintptr}
				follow(fields+(3*n+1)*r.ptr, t.pkg)
			}
		default:
		}
	}
	return storage
}

// gcMaskSize returns the padded size emitted by reflectdata.dgcptrmask, or zero
// if the bytes cannot be a mask for exactly words pointer-sized slots. PtrBytes
// ends at the last pointer, so that bit is set and all later ones are clear.
func (r *runtimeRecordReader) gcMaskSize(addr, words uint64) uint64 {
	if words > maxPtrmaskBytes*8 || addr%r.ptr != 0 {
		return 0
	}
	size := ((words+7)/8 + r.ptr - 1) &^ (r.ptr - 1)
	mask := r.data(addr, size)
	if mask == nil {
		return 0
	}
	last := words - 1
	if mask[last/8]>>(last%8) != 1 {
		return 0
	}
	for _, b := range mask[last/8+1:] {
		if b != 0 {
			return 0
		}
	}
	return size
}

// goMinorVersion returns N for go1.N releases, or zero for anything else.
func goMinorVersion(name string) int {
	if i := strings.IndexAny(name, " -+"); i >= 0 {
		name = name[:i]
	}
	minor, ok := strings.CutPrefix(version.Lang(name), "go1.")
	if !ok {
		return 0
	}
	n, err := strconv.Atoi(minor)
	if err != nil {
		return 0
	}
	return n
}

// wasmFuncPC returns the conversion from a code pointer stored in linear memory
// to a pclntab entry. Pointers hold PC_F<<16, and Go 1.28 also sets the top bit.
// The pclntab holds the same value up to Go 1.24, and PC_F alone since Go 1.25.
func wasmFuncPC(minor int) func(uint64) (uint64, bool) {
	var base uint64
	switch {
	case minor < 25:
		return directFuncPC
	case minor >= 28:
		base = 1 << 63
	default:
	}
	return func(pc uint64) (uint64, bool) {
		return (pc - base) >> 16, pc >= base && pc&0xffff == 0
	}
}

func directFuncPC(pc uint64) (uint64, bool) { return pc, true }

// AnalyzeRuntimeRecords attributes init tasks, function descriptors and type
// pointer masks to packages, and recognizes the linker tables that list them.
// It uses the descriptors found by AnalyzeTypes, so it must run after that and
// before FinishLoad.
func (k *KnownInfo) AnalyzeRuntimeRecords() {
	compiler, err := k.Gore.GetCompilerVersion()
	if err != nil || compiler == nil {
		slog.Info("Runtime records skipped: Go version not available")
		return
	}
	minor := goMinorVersion(compiler.Name)
	if minor < runtimeRecordsMinGo || minor > runtimeRecordsMaxGo {
		slog.Info("Runtime records skipped: unsupported Go version", "version", compiler.Name)
		return
	}

	ptr, order := ptrSizeAndOrder(k.Wrapper.GoArch())
	r := &runtimeRecordReader{
		read: k.Wrapper.ReadAddr, resolve: k.ResolveDataPointer, valid: k.Sects.IsData,
		funcPC: directFuncPC, funcs: k.functionPackages(),
		order: order, ptr: uint64(ptr), limit: k.Size, minor: minor,
	}
	_, isWasm := k.Wrapper.(*wrapper.WasmWrapper)
	if isWasm && ptr == 8 {
		// wasm32 stores logical PCs directly.
		r.funcPC = wasmFuncPC(minor)
	}

	var tasks []runtimeRecord
	if rd, ok := k.RuntimeData(); ok {
		var complete bool
		tasks, complete = r.initTasks(rd.InitTasks, rd.InitTasksLen)
		if complete {
			k.RecognizeData(rd.InitTasks, rd.InitTasksLen*r.ptr, "runtime:inittasks")
		}
	}
	k.recognizeRuntimeLinks(r)

	masks, descriptors := r.typeRecords(k.runtimeTypes())
	if minor >= funcDescSectionMinGo && !isWasm {
		descriptors = r.sectionDescriptors(k.Sects.Sections, descriptors)
	}

	for _, task := range tasks {
		_, named := k.KnownAddr.SymbolAddrSpace.Get(task.addr)
		sym := entity.NewSymbol(task.pkg.Name+"..inittask", task.addr, task.size, entity.AddrTypeData)
		sym.Boundary = "encoded"
		ap := k.KnownAddr.InsertSymbol(sym, task.pkg, addrSourceInitTask)
		switch {
		case ap == nil:
		case named:
			// The symbol table already lists this task.
			task.pkg.AddSymbolCoverage(ap)
		default:
			task.pkg.AddSymbol(sym, ap)
		}
	}
	k.addRuntimeReferences(descriptors, addrSourceFuncDesc)
	k.addRuntimeReferences(masks, addrSourceGCMask)

	slog.Info("Runtime records analyzed", "initTasks", len(tasks), "funcDescriptors", len(descriptors), "gcMasks", len(masks))
}

// Prefer the first section in address order with verified descriptors.
// A section can also contain equality closures already found through types.
func (r *runtimeRecordReader) sectionDescriptors(sections map[string]*entity.Section, descriptors []runtimeRecord) []runtimeRecord {
	var ranges []entity.AddrPos
	for _, s := range sections {
		if s.Debug || s.OnlyInMemory || (s.Name != ".go.func" && s.Name != ".data.rel.ro.go.func" && !strings.HasPrefix(s.Name, "__go_func")) {
			continue
		}
		size := min(s.Size, s.FileSize)
		if size != 0 && size <= ^uint64(0)-s.Addr {
			ranges = append(ranges, entity.AddrPos{Addr: s.Addr, Size: size})
		}
	}
	slices.SortFunc(ranges, func(a, b entity.AddrPos) int {
		return cmp.Or(cmp.Compare(a.Addr, b.Addr), cmp.Compare(b.Size, a.Size))
	})
	for _, s := range ranges {
		if found := r.funcDescriptors(s.Addr, s.Size); len(found) > 0 {
			descriptors = slices.DeleteFunc(descriptors, func(d runtimeRecord) bool {
				return d.addr >= s.Addr && d.addr-s.Addr < s.Size
			})
			return append(descriptors, found...)
		}
	}
	return descriptors
}

func (k *KnownInfo) addRuntimeReferences(records []runtimeRecord, source entity.AddrSourceType) {
	for _, record := range records {
		sym := entity.NewSymbol(source, record.addr, record.size, entity.AddrTypeData)
		sym.Role, sym.Boundary = entity.AddrRoleReference, "encoded"
		if ap := k.KnownAddr.InsertSymbol(sym, record.pkg, source); ap != nil {
			record.pkg.AddSymbolCoverage(ap)
		}
	}
}

// recognizeRuntimeLinks covers the tables that ELF and Mach-O keep in named
// sections, but PE and WebAssembly merge into their read-only data.
func (k *KnownInfo) recognizeRuntimeLinks(r *runtimeRecordReader) {
	if r.minor > typelinksMaxGo {
		return
	}
	md, err := k.Gore.Moduledata()
	if err != nil {
		return
	}
	typelinks, itablinks := md.TypeLink(), md.ITabLinks()
	for _, table := range []struct {
		addr, count, width uint64
		source             string
	}{
		{typelinks.Address, typelinks.Length, 4, "runtime:typelinks"},
		{itablinks.Address, itablinks.Length, r.ptr, "runtime:itablinks"},
	} {
		if table.addr != 0 && table.count != 0 && table.count <= r.limit/table.width && k.Sects.IsData(table.addr, table.count*table.width) {
			k.RecognizeData(table.addr, table.count*table.width, table.source)
		}
	}
}

func (k *KnownInfo) functionPackages() map[uint64]*entity.Package {
	funcs := make(map[uint64]*entity.Package)
	_ = k.Deps.Trie.Walk(func(_ string, p *entity.Package) error {
		for fn := range p.Functions {
			if old, ok := funcs[fn.Addr]; ok && old != p {
				funcs[fn.Addr] = nil
			} else {
				funcs[fn.Addr] = p
			}
		}
		return nil
	})
	return funcs
}

// runtimeTypes reuses the descriptors recorded by AnalyzeTypes. Asking GoRE for
// them again would parse the whole type graph another time.
func (k *KnownInfo) runtimeTypes() []runtimeType {
	var types []runtimeType
	for addr := range k.KnownAddr.SymbolAddrSpace.All {
		if addr.SourceType == entity.AddrSourceTyp && addr.Symbol != nil && strings.HasPrefix(addr.Symbol.Name, "type:") {
			types = append(types, runtimeType{addr: addr.Addr, pkg: addr.Pkg})
		}
	}
	// All orders claims by address, then extent. Distinct extents may
	// describe the same package's type.
	slices.SortFunc(types, func(a, b runtimeType) int {
		if a.addr != b.addr {
			return cmp.Compare(a.addr, b.addr)
		}
		return cmp.Compare(packageNameOf(a.pkg), packageNameOf(b.pkg))
	})
	return slices.Compact(types)
}
