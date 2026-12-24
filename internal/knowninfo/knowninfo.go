package knowninfo

import (
	"encoding/binary"
	"log/slog"
	"runtime"
	"strings"

	"github.com/ZxillyFork/gore"

	dwarfutil "github.com/Zxilly/go-size-analyzer/internal/dwarf"
	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
)

// ptrSizeAndOrder returns the pointer size in bytes and byte order for the
// given Go architecture string.
func ptrSizeAndOrder(goarch string) (int, binary.ByteOrder) {
	ptrSize := 8
	switch goarch {
	case "386", "arm", "armbe", "mips", "mipsle", "mips64p32", "mips64p32le", gore.ArchWASM32:
		ptrSize = 4
	default:
	}

	var order binary.ByteOrder = binary.LittleEndian
	switch goarch {
	case "s390x", "ppc64", "armbe", "mips", "mips64", "mips64p32":
		order = binary.BigEndian
	default:
	}

	return ptrSize, order
}

type VersionFlag struct {
	Leq118 bool
	Meq118 bool // Go 1.18+ uses uint32 functab fields on all architectures
	Meq120 bool
	Meq125 bool // Go 1.25+ changed wasm pclntab to store PC_F instead of full PC
}

type KnownInfo struct {
	// WorkerLimit caps parallel work for one input in a batch. Zero uses
	// the runtime's limit. Never change a process-wide setting per file.
	WorkerLimit   int
	preparedTypes *typeInput
	mapTables     map[uint64]mapTableLayout
	dictionaries  *dictionaryFacts
	runtime       runtimeInfo
	Size          uint64
	BuildInfo     *gore.BuildInfo
	Sects         *entity.Store
	Deps          *Dependencies
	KnownAddr     *entity.KnownAddr

	GoStringSymbol *entity.AddrPos

	Coverage entity.AddrCoverage

	Gore        *gore.GoFile
	PClnTabAddr uint64
	Wrapper     wrapper.RawFileWrapper

	VersionFlag VersionFlag

	HasDWARF           bool
	dwarfKinds         *dwarfutil.AnalysisEntries
	interfaceSlots     map[uint64][]*entity.Package
	interfaceSlotHeap  []uint64
	interfaceTargets   []interfaceTarget
	DwarfFailure       error
	SkipSymbolMetadata bool
}

func (k *KnownInfo) workers(limit int) int {
	if k.WorkerLimit > 0 {
		limit = min(limit, k.WorkerLimit)
	}
	return min(runtime.GOMAXPROCS(0), limit)
}

// ReleaseAnalysisCaches ends the discovery phase. The file ledger uses
// package claims, section mappings and recognized ranges, not the parsers
// and indexes that produced them. Keep the caller's reader and wrapper live.
func (k *KnownInfo) ReleaseAnalysisCaches() {
	if k == nil {
		return
	}
	if k.Deps != nil && k.Deps.Trie != nil {
		k.Deps.ClearCaches()
	}
	k.interfaceSlots = nil
	k.interfaceSlotHeap = nil
	k.interfaceTargets = nil
	k.Gore = nil
	k.KnownAddr = nil
	k.preparedTypes = nil
	k.mapTables = nil
	k.dictionaries = nil
	k.dwarfKinds = nil
	k.runtime.md = nil
	k.runtime.mask = nil
}

func (k *KnownInfo) LoadGoreInfo(f *gore.GoFile, isWasm bool) error {
	slog.Info("Loading version flag")
	k.VersionFlag = UpdateVersionFlag(f)
	slog.Info("Loaded version flag")

	err := k.LoadPackages(f, isWasm)
	if err != nil {
		return err
	}

	slog.Info("Loading meta info...")
	k.PClnTabAddr = f.GetPCLNTableAddr()
	k.loadRuntimeData()
	slog.Info("Loaded meta info")

	return nil
}

func UpdateVersionFlag(f *gore.GoFile) VersionFlag {
	ver, err := f.GetCompilerVersion()
	if err != nil {
		// if we can't get build info, we assume it's go1.20 plus
		return VersionFlag{
			Leq118: false,
			Meq118: true,
			Meq120: true,
		}
	}

	return VersionFlag{
		Leq118: gore.GoVersionCompare(ver.Name, "go1.18.10") <= 0,
		Meq118: gore.GoVersionCompare(ver.Name, "go1.18rc1") >= 0,
		Meq120: gore.GoVersionCompare(ver.Name, "go1.20rc1") >= 0,
		Meq125: gore.GoVersionCompare(ver.Name, "go1.25rc1") >= 0,
	}
}

// isMainModulePackage checks if a package path belongs to the main module
// by comparing against BuildInfo.ModInfo.Main.Path.
func (k *KnownInfo) isMainModulePackage(pkgName string) bool {
	if k.BuildInfo == nil || k.BuildInfo.ModInfo == nil {
		return false
	}
	mainPath := k.BuildInfo.ModInfo.Main.Path
	if mainPath == "" {
		return false
	}
	return pkgName == mainPath || strings.HasPrefix(pkgName, mainPath+"/")
}

func (k *KnownInfo) convertAddr(addr, slot uint64) uint64 {
	if w, ok := k.Wrapper.(*wrapper.MachoWrapper); ok {
		return w.SlidePointerAt(addr, slot)
	}
	return addr
}
