package knowninfo

import (
	"log/slog"
	"strings"
	"unicode"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

// addrSourceDictionary marks runtime dictionaries of generic functions. The
// linker deduplicates them by name, so a claim only proves use by a package.
const addrSourceDictionary entity.AddrSourceType = "dictionary"

// The compiler passes a dictionary to every shaped function, as the first
// parameter or right after the receiver (shapeSig and callShaped in
// cmd/compile/internal/noder/reader.go). That order, the wrapper marking and
// runtime._func were checked in the Go 1.26 through 1.28 sources.
const (
	dictionaryMinGo = 26
	dictionaryMaxGo = 28

	dictionaryWord     = 8
	maxDictionaryBytes = 1 << 16
	maxDictionaryUses  = 1 << 16
	maxDictionaryCode  = 16 << 10
)

// dictionaryCallee is a function proven to take a dictionary.
type dictionaryCallee struct {
	pkg  *entity.Package
	size uint64
	arg  uint8 // integer argument register holding the dictionary
}

// dictionaryUse is a dictionary address passed to a shaped function by code of
// a package.
type dictionaryUse struct {
	addr, callee uint64
	pkg          *entity.Package
}

type dictionaryFacts struct {
	callees map[uint64]dictionaryCallee
	uses    []dictionaryUse
	seen    map[dictionaryUse]struct{}

	capped bool
	cutoff uint64 // lowest address omitted at this depth
}

func (f *dictionaryFacts) add(use dictionaryUse) {
	f.addAt(0, use)
}

// addAt reports the address of a distinct use omitted by the work limit.
// Only the unprocessed suffix is eligible for replacement. Direct calls
// take priority over derived calls, then shallower calls over deeper ones.
func (f *dictionaryFacts) addAt(start int, use dictionaryUse) (uint64, bool) {
	if _, ok := f.seen[use]; ok {
		return 0, false
	}
	if len(f.uses) == maxDictionaryUses {
		dropped := keepLowest(f.uses[start:], use, compareDictionaryUse, !f.capped)
		if !f.capped || dropped.addr < f.cutoff {
			f.cutoff = dropped.addr
		}
		f.capped = true
		if dropped != use {
			delete(f.seen, dropped)
			f.seen[use] = struct{}{}
		}
		return dropped.addr, true
	}
	f.seen[use] = struct{}{}
	f.uses = append(f.uses, use)
	return 0, false
}

// DictionaryCallees returns the entry of each function proven to take a
// dictionary, with the index of the integer argument register that holds it.
// Call it once before instruction analysis. The result is read-only and safe
// for concurrent use. It is empty if the Go version or target is unsupported.
func (k *KnownInfo) DictionaryCallees() map[uint64]uint8 {
	callees := k.findDictionaryCallees()
	if len(callees) == 0 {
		return nil
	}
	k.dictionaries = &dictionaryFacts{callees: callees, seen: make(map[dictionaryUse]struct{})}
	args := make(map[uint64]uint8, len(callees))
	for addr, callee := range callees {
		args[addr] = callee.arg
	}
	return args
}

// RecordDictionaryArg records a direct call or tail jump from caller to a
// member of DictionaryCallees. addr must be the constant address that the
// member's argument register is proven to hold at that instruction. Calls must
// be serialized, like other updates to KnownInfo.
func (k *KnownInfo) RecordDictionaryArg(caller *entity.Function, callee, addr uint64) {
	if caller == nil || caller.Package() == nil {
		return
	}
	facts := k.dictionaries
	if facts == nil {
		return
	}
	if _, ok := facts.callees[callee]; ok {
		facts.add(dictionaryUse{addr: addr, callee: callee, pkg: caller.Package()})
	}
}

// CollectDictionaries records references from packages to the dictionaries
// their code passes to shaped functions. Run it after Disasm. Only words that
// shaped code is proven to load are claimed, unless a symbol gives the exact
// size. Types, itabs and functions listed in a dictionary are left alone.
func (k *KnownInfo) CollectDictionaries() {
	facts := k.dictionaries
	k.dictionaries = nil
	if facts == nil {
		return
	}
	if len(facts.uses) == 0 {
		return
	}
	walk := walkDictionaryAMD64
	if k.Wrapper.GoArch() == "arm64" {
		walk = walkDictionaryARM64
	}
	r := &dictionaryReader{
		facts: facts,
		read:  k.Wrapper.ReadAddr, resolve: k.ResolveDataPointer, isData: k.Sects.IsData, isText: k.Sects.IsText,
		isFunc: func(addr uint64) bool {
			known, ok := k.KnownAddr.TextAddrSpace.Get(addr)
			return ok && known.Function != nil
		},
		extent: k.dictionaryExtent,
		walk:   walk,
	}
	records := r.collect()
	for _, record := range records {
		k.claimDictionary(record)
	}
	slog.Info("Generic dictionaries analyzed", "uses", len(facts.uses), "references", len(records))
}

// findDictionaryCallees reads function names and IDs from pclntab, so it works
// for stripped binaries. The ID check rejects wrappers and other generated code.
func (k *KnownInfo) findDictionaryCallees() map[uint64]dictionaryCallee {
	if k.Gore == nil || k.Wrapper == nil || k.KnownAddr == nil {
		return nil
	}
	if arch := k.Wrapper.GoArch(); arch != "amd64" && arch != "arm64" {
		return nil
	}
	compiler, err := k.Gore.GetCompilerVersion()
	if err != nil || compiler == nil {
		return nil
	}
	if minor := goMinorVersion(compiler.Name); minor < dictionaryMinGo || minor > dictionaryMaxGo {
		return nil
	}
	if k.Deps == nil || k.runtime.md == nil {
		return nil
	}
	p, err := newPclnSpans(k.Deps.pclnData, k.PClnTabAddr)
	if err != nil || p.version != 120 || p.ptr != 8 {
		return nil
	}
	text := k.runtime.md.Text().Address
	ft := p.data[p.funcs:]
	callees := make(map[uint64]dictionaryCallee)
	for i := uint64(0); i < p.count; i++ {
		off := uint64(p.order.Uint32(ft[8*i:]))
		end := uint64(p.order.Uint32(ft[8*i+8:]))
		if off >= end || text+end < text {
			continue
		}
		fn, ok := k.KnownAddr.TextAddrSpace.Get(text + off)
		if !ok || fn.Function == nil || fn.Function.Package() == nil {
			continue
		}
		arg, ok := dictionaryArgument(fn.Function.FullName)
		if !ok || !p.normalFunction(ft[8*i:]) {
			continue
		}
		callees[text+off] = dictionaryCallee{pkg: fn.Function.Package(), size: end - off, arg: arg}
	}
	return callees
}

// normalFunction checks that the _func matches its entry and has abi.FuncIDNormal.
func (p *pclnSpans) normalFunction(entry []byte) bool {
	const funcIDOffset = 40
	fn, err := p.slice(p.funcs+uint64(p.order.Uint32(entry[4:])), funcIDOffset+4)
	return err == nil && p.order.Uint32(fn) == p.order.Uint32(entry) && fn[funcIDOffset] == 0
}

// dictionaryArgument returns the integer argument index of the dictionary for
// a pclntab name of a shaped function or pointer-receiver method. The table
// keeps full type arguments, also in stripped binaries, and only shaped code
// has arguments in the go.shape package. Closures get their dictionary from a
// context, and value receivers take an unknown number of registers, so both
// are rejected.
func dictionaryArgument(name string) (uint8, bool) {
	bracket := strings.IndexByte(name, '[')
	if bracket < 0 || !strings.HasPrefix(name[bracket:], shapedArgs) || strings.HasPrefix(name, "type:") {
		return 0, false
	}
	name = name[strings.LastIndexByte(name[:bracket], '/')+1:]
	pkg, name, ok := strings.Cut(name, ".")
	if !ok || pkg == "" {
		return 0, false
	}
	var arg uint8
	if method, ok := strings.CutPrefix(name, "(*"); ok {
		rest, ok := cutShapedName(method)
		if !ok {
			return 0, false
		}
		if name, ok = strings.CutPrefix(rest, ")."); !ok {
			return 0, false
		}
		arg = 1
	}
	rest, ok := cutShapedName(name)
	return arg, ok && rest == ""
}

const shapedArgs = "[go.shape."

// cutShapedName cuts an identifier and its optional shaped type arguments from
// the start of name. Arguments may hold any type, including quoted struct tags.
func cutShapedName(name string) (string, bool) {
	end := strings.IndexAny(name, "[).")
	if end < 0 {
		end = len(name)
	}
	if !goIdentifier(name[:end]) {
		return "", false
	}
	name = name[end:]
	if !strings.HasPrefix(name, "[") {
		return name, true
	}
	if !strings.HasPrefix(name, shapedArgs) {
		return "", false
	}
	depth, quoted := 0, false
	for i := 0; i < len(name); i++ {
		switch c := name[i]; {
		case quoted && c == '\\':
			i++
		case c == '"':
			quoted = !quoted
		case quoted:
		case c == '[':
			depth++
		case c == ']':
			if depth--; depth == 0 {
				return name[i+1:], true
			}
		default:
		}
	}
	return "", false
}

func goIdentifier(name string) bool {
	for i, r := range name {
		if r != '_' && !unicode.IsLetter(r) && (i == 0 || !unicode.IsDigit(r)) {
			return false
		}
	}
	return name != ""
}

// dictionaryExtent reconciles the proven prefix with known symbols. Zero means
// that they contradict each other.
func (k *KnownInfo) dictionaryExtent(addr, proven uint64) uint64 {
	known, ok := k.KnownAddr.SymbolAddrSpace.Get(addr)
	if !ok {
		if _, overlap := k.KnownAddr.SymbolCovHas(addr, proven); overlap {
			return 0
		}
		return proven
	}
	size := uint64(0)
	for claim := range (entity.AddrSpace{addr: known}).All {
		if claim.Symbol == nil || claim.SourceType != entity.AddrSourceSymbol || !dictionarySymbol(claim.Symbol.Name) ||
			claim.Size < proven || claim.Size%dictionaryWord != 0 || (size != 0 && claim.Size != size) {
			return 0
		}
		size = claim.Size
	}
	return size
}

func dictionarySymbol(name string) bool {
	name, _, generic := strings.Cut(name, "[")
	return generic && strings.Contains(name, "..dict.")
}

func (k *KnownInfo) claimDictionary(record runtimeRecord) {
	if known, ok := k.KnownAddr.SymbolAddrSpace.Get(record.addr); ok {
		for claim := range (entity.AddrSpace{record.addr: known}).All {
			if claim.Pkg == record.pkg && claim.Size == record.size {
				return // the package already defines or references it
			}
		}
	}
	symbol := entity.NewSymbol("generic.dictionary", record.addr, record.size, entity.AddrTypeData)
	symbol.Role, symbol.Boundary = entity.AddrRoleReference, "instruction"
	if ap := k.KnownAddr.InsertSymbol(symbol, record.pkg, addrSourceDictionary); ap != nil {
		record.pkg.AddSymbolCoverage(ap)
	}
}
