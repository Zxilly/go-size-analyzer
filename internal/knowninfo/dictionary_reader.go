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
	words    []uint64 // resolved contents of the proven prefix
	rejected bool
	pkgs     []*entity.Package
}

func (r *dictionaryReader) collect() []runtimeRecord {
	bodies := make(map[uint64]dictionaryBody)
	states := make(map[uint64]*dictionaryState)
	// A dictionary lists the dictionaries that its function passes on. The
	// worklist grows by those. add bounds it and drops duplicates.
	for i := 0; i < len(r.facts.uses); i++ {
		use := r.facts.uses[i]
		body, ok := bodies[use.callee]
		if !ok {
			body = r.body(use.callee)
			bodies[use.callee] = body
		}
		state := states[use.addr]
		if state == nil {
			state = &dictionaryState{}
			states[use.addr] = state
		}
		if !state.rejected && body.size > uint64(len(state.words))*dictionaryWord {
			state.words, ok = r.contents(use.addr, body.size)
			state.rejected = !ok
		}
		if state.rejected {
			continue
		}
		if !slices.Contains(state.pkgs, use.pkg) {
			state.pkgs = append(state.pkgs, use.pkg)
		}
		pkg := r.facts.callees[use.callee].pkg
		for _, pass := range body.passes {
			next := use.addr
			if !pass.self {
				next = state.words[pass.off/dictionaryWord]
			}
			r.facts.add(dictionaryUse{addr: next, callee: pass.callee, pkg: pkg})
		}
	}

	var records []runtimeRecord
	for _, addr := range slices.Sorted(maps.Keys(states)) {
		state := states[addr]
		// Nothing is known about a dictionary that is never loaded from. It can
		// be empty and share the address of the next object.
		if state.rejected || len(state.words) == 0 {
			continue
		}
		size := r.extent(addr, uint64(len(state.words))*dictionaryWord)
		if size == 0 || !r.isData(addr, size) {
			continue
		}
		slices.SortFunc(state.pkgs, func(a, b *entity.Package) int { return cmp.Compare(a.Name, b.Name) })
		for _, pkg := range state.pkgs {
			records = append(records, runtimeRecord{addr: addr, size: size, pkg: pkg})
		}
	}
	return records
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
