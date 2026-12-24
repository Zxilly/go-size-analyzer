package disasm

import (
	"cmp"
	"slices"
)

type wordKind uint8

const (
	wordUnknown wordKind = iota
	wordConstant
	wordAddress
	wordLoad
	wordHeaderLoad // Both words of a wasm32 string header loaded by i64.load.
)

type trackedWord struct {
	kind  wordKind
	value uint64
	age   uint64
}

type memoryWord struct {
	base   int
	offset int64
	word   trackedWord
}

// Track only a short straight-line span. Calls, branches and unknown writes
// invalidate evidence; unrelated instructions cannot extend its lifetime.
type wordTracker struct {
	regs             [32]trackedWord
	stores           [16]memoryWord
	clock            uint64
	result           map[PossibleStr]struct{}
	constantPointers bool
	wordSize         int64
}

func newWordTracker() wordTracker {
	return wordTracker{result: make(map[PossibleStr]struct{}), wordSize: 8}
}

func (s *wordTracker) reset() { s.regs = [32]trackedWord{}; s.stores = [16]memoryWord{} }

func (s *wordTracker) valid(w trackedWord) bool { return w.kind != wordUnknown && s.clock-w.age <= 12 }

func (s *wordTracker) get(r int) trackedWord {
	if r < 0 || r >= len(s.regs) || !s.valid(s.regs[r]) {
		return trackedWord{}
	}
	return s.regs[r]
}

func (s *wordTracker) set(r int, w trackedWord) {
	if r < 0 || r >= len(s.regs) {
		return
	}
	for i := range s.stores {
		if s.stores[i].base == r {
			s.stores[i].word = trackedWord{}
		}
	}
	w.age = s.clock
	s.regs[r] = w
}

func (s *wordTracker) pair(ptr, length trackedWord) {
	if !s.valid(ptr) || !s.valid(length) {
		return
	}
	switch {
	case s.constantPointers && ptr.kind == wordConstant && length.kind == wordConstant:
		if length.value > 0 {
			s.result[PossibleStr{Addr: ptr.value, Size: length.value}] = struct{}{}
		}
		s.result[PossibleStr{Addr: length.value, Header: true, TypeAddr: ptr.value}] = struct{}{}
	case ptr.kind == wordAddress && length.kind == wordConstant && length.value > 0:
		s.result[PossibleStr{Addr: ptr.value, Size: length.value}] = struct{}{}
	case ptr.kind == wordLoad && length.kind == wordLoad && length.value > ptr.value && length.value-ptr.value == uint64(s.wordSize):
		s.result[PossibleStr{Addr: ptr.value, Header: true}] = struct{}{}
	case ptr.kind == wordAddress && length.kind == wordAddress:
		s.result[PossibleStr{Addr: length.value, Header: true, TypeAddr: ptr.value}] = struct{}{}
	default:
	}
}

// Only the two ABI pairs touching a newly written register can be new.
func (s *wordTracker) registerPairs(abi []int, i int) {
	if i < 0 || i >= len(abi) {
		return
	}
	word := s.regs[abi[i]]
	if word.kind == wordUnknown || word.age != s.clock {
		return
	}
	if i > 0 {
		s.pair(s.get(abi[i-1]), word)
	}
	if i+1 < len(abi) {
		s.pair(word, s.get(abi[i+1]))
	}
}

// Unknown bases may alias. For the same base, discard only overlapping
// bytes, including partial overwrites starting inside a tracked word.
func (s *wordTracker) clobber(base int, offset, size int64) {
	for i := range s.stores {
		item := &s.stores[i]
		if item.base != base || item.offset < offset+size && offset < item.offset+s.wordSize {
			item.word = trackedWord{}
		}
	}
}

func (s *wordTracker) store(base int, offset int64, w trackedWord) {
	if base < 0 {
		return
	}
	s.clobber(base, offset, s.wordSize)
	w.age = s.clock
	index := 0
	for i := range s.stores {
		item := &s.stores[i]
		if item.base == base && item.offset == offset {
			index = i
			break
		}
		if item.word.age < s.stores[index].word.age {
			index = i
		}
	}
	s.stores[index] = memoryWord{base: base, offset: offset, word: w}
	// An unknown write still kills the previous value at this address.
	// Neither half of a valid pair can use it.
	if w.kind == wordUnknown {
		return
	}
	for i := range s.stores {
		item := &s.stores[i]
		if item.base != base || !s.valid(item.word) {
			continue
		}
		if item.offset == offset-s.wordSize {
			s.pair(item.word, w)
		}
		if item.offset == offset+s.wordSize {
			s.pair(w, item.word)
		}
	}
}

func (s *wordTracker) candidates() []PossibleStr {
	out := make([]PossibleStr, 0, len(s.result))
	for p := range s.result {
		out = append(out, p)
	}
	// A single address may be a header, load and copy source.
	slices.SortFunc(out, func(a, b PossibleStr) int {
		if a.Addr != b.Addr {
			return cmp.Compare(a.Addr, b.Addr)
		}
		if c := cmp.Or(cmp.Compare(a.Size, b.Size), cmp.Compare(a.TypeAddr, b.TypeAddr), cmp.Compare(a.DictCallee, b.DictCallee)); c != 0 {
			return c
		}
		for _, pair := range [][2]bool{{a.Header, b.Header}, {a.Read, b.Read}, {a.Copy, b.Copy}} {
			if pair[0] != pair[1] {
				if pair[0] {
					return 1
				}
				return -1
			}
		}
		return 0
	})
	return out
}

type nativeCalls struct {
	equal, move uint64
	dict        map[uint64]uint8
}

// The compiler supplies an extra ABIInternal argument to shaped functions.
// The callee's loads still have to prove that this is a nonempty dictionary.
func (s *wordTracker) dictionaryOperand(abi []int, target uint64, calls nativeCalls) {
	if index, ok := calls.dict[target]; ok && int(index) < len(abi) {
		if a := s.get(abi[index]); a.kind == wordAddress && a.value != 0 && a.value%8 == 0 {
			s.result[PossibleStr{Addr: a.value, DictCallee: target}] = struct{}{}
		}
	}
}

// runtime.memequal and runtime.memmove both take two pointers and a
// byte count. Only the second argument of memmove is a source. Do not
// follow dynamic pointers or assume a length from the surrounding data.
func (s *wordTracker) memoryOperands(abi []int, move bool) {
	n := s.get(abi[2])
	if n.kind != wordConstant || n.value == 0 {
		return
	}
	for i, r := range abi[:2] {
		if move && i == 0 {
			continue
		}
		a := s.get(r)
		if a.kind == wordAddress && a.value != 0 && a.value+n.value >= a.value {
			s.result[PossibleStr{Addr: a.value, Size: n.value, Read: !move, Copy: move}] = struct{}{}
		}
	}
}
