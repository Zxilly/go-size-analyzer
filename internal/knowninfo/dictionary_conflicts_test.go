package knowninfo

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDictionaryReaderConflictingCalls(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		r, _, user, _ := dictionaryFixture(t)
		// The first body can read 16 bytes and forward dictInner,
		// but a second direct use of the same address requires 24.
		r.facts.add(dictionaryUse{addr: dictOuter, callee: 0x1100, pkg: user})
		if reverse {
			slices.Reverse(r.facts.uses)
		}
		assert.Empty(t, r.collect(), "reverse=%t", reverse)
	}
}

func TestDictionaryReaderRejectedSource(t *testing.T) {
	r, _, _, _ := dictionaryFixture(t)
	r.extent = func(addr, proven uint64) uint64 {
		if addr == dictOuter {
			return 0
		}
		return proven
	}
	assert.Empty(t, r.collect(), "a contradictory symbol cannot prove a forwarded dictionary")
}

func TestDictionaryReaderLateConflict(t *testing.T) {
	const root, leaf = 0x8080, 0x80c0
	for _, independent := range []bool{false, true} {
		for _, reverse := range []bool{false, true} {
			r, memory, user, generic := dictionaryFixture(t)
			// Both root and dictOuter are direct arguments to 0x1000.
			// The call from root forwards dictOuter to 0x1100, whose
			// 24-byte load contradicts the earlier 16-byte prefix.
			memory[root], memory[root+8] = dictOuter, dictTypeA
			r.facts.add(dictionaryUse{addr: root, callee: 0x1000, pkg: user})

			// Before the conflict, dictOuter can forward dictInner to
			// 0x1100, which in turn forwards leaf to 0x1010.
			memory[dictInner+8], memory[leaf] = leaf, dictTypeA
			r.facts.callees[0x1010] = dictionaryCallee{pkg: generic, size: 8}
			walk := r.walk
			r.walk = func(code []byte, pc uint64, arg uint8, callees map[uint64]dictionaryCallee) dictionaryBody {
				switch pc {
				case 0x1010:
					return dictionaryBody{size: 8}
				case 0x1100:
					return dictionaryBody{size: 24, passes: []dictionaryPass{{callee: 0x1010, off: 8}}}
				default:
					return walk(code, pc, arg, callees)
				}
			}
			var want []runtimeRecord
			if independent {
				// An independent caller of dictInner still proves eight
				// bytes. Neither the stale length nor its owner survives.
				r.facts.add(dictionaryUse{addr: dictInner, callee: 0x1010, pkg: user})
				want = append(want, runtimeRecord{addr: dictInner, size: 8, pkg: user})
			}
			want = append(want, runtimeRecord{addr: root, size: 16, pkg: user})
			if reverse {
				slices.Reverse(r.facts.uses)
			}
			assert.Equal(t, want, r.collect(), "independent=%t reverse=%t", independent, reverse)
		}
	}
}

func TestDictionaryReaderConflictingCycle(t *testing.T) {
	r, _, _, _ := dictionaryFixture(t)
	walk := r.walk
	r.walk = func(code []byte, pc uint64, arg uint8, callees map[uint64]dictionaryCallee) dictionaryBody {
		body := walk(code, pc, arg, callees)
		if pc == 0x1000 {
			body.passes = append(body.passes, dictionaryPass{callee: 0x1100, self: true})
		}
		return body
	}
	assert.Empty(t, r.collect(), "a rejected self-pass cannot independently justify dictInner")
}

// An odd number of candidates makes all three strides coprime to n.
func TestDictionaryLimitIgnoresArrivalOrder(t *testing.T) {
	const n = maxDictionaryUses + 257
	for _, step := range []uint64{1, n - 1, n / 2} {
		facts := dictionaryFacts{seen: make(map[dictionaryUse]struct{})}
		for i := range uint64(n) {
			addr := (i*step%n + 1) * 8
			facts.add(dictionaryUse{addr: addr})
		}
		assert.Len(t, facts.uses, maxDictionaryUses)
		assert.Len(t, facts.seen, maxDictionaryUses)
		assert.Equal(t, uint64((maxDictionaryUses+1)*8), facts.cutoff)
		for i := range uint64(maxDictionaryUses) {
			if _, ok := facts.seen[dictionaryUse{addr: (i + 1) * 8}]; !ok {
				t.Fatalf("step %d omitted address %#x", step, (i+1)*8)
			}
		}
	}
}

func TestDictionaryReaderSaturated(t *testing.T) {
	const other, third, leaf = 0x8080, 0x80c0, 0x8100
	for _, tc := range []struct {
		name   string
		slots  int // worklist capacity after the inert calls
		target uint64
		extra  dictionaryUse
		want   []uint64
	}{
		// A partial group at the cutoff would conceal the longer load.
		{"split address", 2, leaf, dictionaryUse{addr: other, callee: 0x1100}, []uint64{dictOuter}},
		// A dropped back edge still contradicts the shorter direct use.
		{"omitted back edge", 2, dictOuter, dictionaryUse{}, []uint64{other}},
		// The last two slots go to other -> dictOuter and
		// dictOuter -> dictInner. Replay must not admit third -> leaf
		// when the conflict drops the path to dictInner.
		{"replay", 5, dictOuter, dictionaryUse{addr: third, callee: 0x1000}, []uint64{other, third}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, reverse := range []bool{false, true} {
				r, mem, user, _ := dictionaryFixture(t)
				mem[other], mem[other+8] = tc.target, dictTypeA
				mem[third], mem[third+8] = leaf, dictTypeA
				mem[leaf], mem[leaf+8], mem[leaf+16] = dictTypeA, dictTypeA, 0
				roots := []dictionaryUse{r.facts.uses[0], {addr: other, callee: 0x1000}}
				if tc.extra.addr != 0 {
					roots = append(roots, tc.extra)
				}
				r.facts.uses = nil
				clear(r.facts.seen)
				for i := range uint64(maxDictionaryUses - tc.slots) {
					r.facts.add(dictionaryUse{addr: 0x7800, callee: 0x2000 + i, pkg: user})
				}
				if reverse {
					slices.Reverse(roots)
				}
				for _, use := range roots {
					use.pkg = user
					r.facts.add(use)
				}
				var want []runtimeRecord
				for _, addr := range tc.want {
					want = append(want, runtimeRecord{addr: addr, size: 16, pkg: user})
				}
				assert.Equal(t, want, r.collect(), "reverse=%t", reverse)
			}
		})
	}
}
