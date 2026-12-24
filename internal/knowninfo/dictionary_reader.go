package knowninfo

import (
	"cmp"
	"encoding/binary"
	"maps"
	"slices"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

// dictionaryReader sizes dictionaries by what shaped code loads from them. It
// starts from recorded calls and never searches sections.
type dictionaryReader struct {
	facts *dictionaryFacts

	read           func(addr, size uint64) ([]byte, error)
	resolve        func(raw, slot uint64) uint64
	isData, isText func(addr, size uint64) bool
	isFunc         func(addr uint64) bool
	extent         func(addr, proven uint64) uint64
	walk           func(code []byte, pc uint64, arg uint8, callees map[uint64]dictionaryCallee) dictionaryBody
}

type dictionaryState struct {
	words    []uint64 // resolved contents of the longest validated prefix
	proven   uint64   // longest load from a reachable call
	size     uint64   // proven prefix or exact symbol size
	rejected bool
	missing  bool // a call at this address was omitted by the work limit
	pkgs     []*entity.Package
}

func (r *dictionaryReader) collect() []runtimeRecord {
	bodies := make(map[uint64]dictionaryBody)
	states := make(map[uint64]*dictionaryState)
	f := r.facts
	roots := len(f.uses)
	if r.expand(states, bodies, nil) {
		// A later call contradicted an address that had already forwarded
		// dictionaries. Rebuild reachability from the direct calls, keeping
		// conflicting addresses rejected even in cycles. Removing edges
		// can only shorten validated prefixes. Keep the cached words but
		// recompute owners and lengths even for independently reached data.
		// If the worklist filled up, pruning a rejected path could free
		// space for an unvalidated call. Replay only admitted calls.
		var admitted map[dictionaryUse]struct{}
		if len(f.uses) == maxDictionaryUses {
			admitted = f.seen
			f.seen = make(map[dictionaryUse]struct{}, roots)
		} else {
			clear(f.seen)
		}
		f.uses = f.uses[:roots]
		f.capped = false
		for _, use := range f.uses {
			f.seen[use] = struct{}{}
		}
		for _, state := range states {
			state.pkgs = state.pkgs[:0]
			state.proven = 0
		}
		r.expand(states, bodies, admitted)
	}

	var records []runtimeRecord
	for _, addr := range slices.Sorted(maps.Keys(states)) {
		state := states[addr]
		// An unloaded dictionary can be empty and share the address
		// of the next object.
		if state.rejected || state.proven == 0 {
			continue
		}
		size := state.size
		if state.proven < uint64(len(state.words))*dictionaryWord {
			size = r.extent(addr, state.proven)
			if size < state.proven || !r.isData(addr, size) {
				continue
			}
		}
		slices.SortFunc(state.pkgs, func(a, b *entity.Package) int { return cmp.Compare(a.Name, b.Name) })
		for _, pkg := range state.pkgs {
			records = append(records, runtimeRecord{addr: addr, size: size, pkg: pkg})
		}
	}
	return records
}

// expand processes calls one depth at a time. Calls at the same depth
// agree on the required prefix before any of them can forward a pointer.
// It reports whether a previously accepted address became invalid.
func (r *dictionaryReader) expand(states map[uint64]*dictionaryState, bodies map[uint64]dictionaryBody, admitted map[dictionaryUse]struct{}) bool {
	f := r.facts
	replay := false
	for start := 0; start < len(f.uses); {
		calls := f.uses[start:]
		for _, use := range calls {
			state := states[use.addr]
			if state == nil {
				state = &dictionaryState{}
				states[use.addr] = state
			}
			// Never interpret a partial group of uses as the full set of
			// requirements for a dictionary at the cutoff address.
			if f.capped && use.addr >= f.cutoff {
				state.rejected = true
				continue
			}
			body, ok := bodies[use.callee]
			if !ok {
				body = r.body(use.callee)
				bodies[use.callee] = body
			}
			state.proven = max(state.proven, body.size)
		}
		start, f.capped = len(f.uses), false
		for _, use := range calls {
			state := states[use.addr]
			if state.rejected {
				continue
			}
			if state.proven > uint64(len(state.words))*dictionaryWord {
				words, ok := r.contents(use.addr, state.proven)
				if ok {
					state.size = r.extent(use.addr, state.proven)
					ok = state.size >= state.proven && r.isData(use.addr, state.size)
				}
				if !ok {
					replay = replay || len(state.pkgs) != 0
					state.rejected = true
					continue
				}
				state.words = words
			}
			if !slices.Contains(state.pkgs, use.pkg) {
				state.pkgs = append(state.pkgs, use.pkg)
			}
			pkg := f.callees[use.callee].pkg
			for _, pass := range bodies[use.callee].passes {
				next := use.addr
				if !pass.self {
					next = state.words[pass.off/dictionaryWord]
				}
				call := dictionaryUse{addr: next, callee: pass.callee, pkg: pkg}
				if admitted != nil {
					if _, ok := admitted[call]; !ok {
						continue
					}
				}
				if addr, dropped := f.addAt(start, call); dropped && states[addr] != nil {
					states[addr].missing = true
				}
			}
		}
		// A dropped call can refer back to an earlier depth. Wait until
		// all current calls have forwarded their candidates before
		// rejecting it, so arrival order cannot affect this depth.
		if f.capped {
			for _, state := range states {
				if state.missing && !state.rejected {
					replay = replay || len(state.pkgs) != 0
					state.rejected = true
				}
			}
		}
	}
	return replay
}

func (r *dictionaryReader) body(entry uint64) dictionaryBody {
	callee, ok := r.facts.callees[entry]
	size := min(callee.size, maxDictionaryCode)
	if !ok || size == 0 || !r.isText(entry, size) {
		return dictionaryBody{}
	}
	code, err := r.read(entry, size)
	if err != nil || uint64(len(code)) != size {
		return dictionaryBody{}
	}
	return r.walk(code, entry, callee.arg, r.facts.callees)
}

// contents resolves and validates the words that dictNameOf emits: functions,
// then dictionaries and types, then itabs. Only itabs can be nil.
func (r *dictionaryReader) contents(addr, size uint64) ([]uint64, bool) {
	if addr == 0 || addr%dictionaryWord != 0 || size > ^uint64(0)-addr || !r.isData(addr, size) {
		return nil, false
	}
	data, err := r.read(addr, size)
	if err != nil || uint64(len(data)) != size {
		return nil, false
	}
	words := make([]uint64, 0, size/dictionaryWord)
	functions := true
	for off := uint64(0); off < size; off += dictionaryWord {
		word := binary.LittleEndian.Uint64(data[off:]) // amd64 and arm64
		if word != 0 {
			word = r.resolve(word, addr+off)
			if functions && r.isFunc(word) {
				words = append(words, word)
				continue
			}
			if word == 0 || !r.isData(word, 1) {
				return nil, false
			}
		}
		functions = false
		words = append(words, word)
	}
	return words, true
}
