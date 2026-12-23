package knowninfo

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

func TestDictionaryReaderFollowsPassedDictionary(t *testing.T) {
	r, _, user, generic := dictionaryFixture(t)
	r.facts.add(r.facts.uses[0]) // a second call site
	assert.Equal(t, []runtimeRecord{
		{addr: dictOuter, size: 16, pkg: user},
		// main never names the inner dictionary. Code of lib passes it on.
		{addr: dictInner, size: 24, pkg: generic},
	}, r.collect())
}

func TestDictionaryReaderRejects(t *testing.T) {
	for name, change := range map[string]func(*dictionaryReader, map[uint64]uint64){
		"scalar word":          func(_ *dictionaryReader, m map[uint64]uint64) { m[dictOuter+8] = 42 },
		"function after type":  func(_ *dictionaryReader, m map[uint64]uint64) { m[dictOuter+8] = dictFunc },
		"function after nil":   func(_ *dictionaryReader, m map[uint64]uint64) { m[dictOuter], m[dictOuter+8] = 0, dictFunc },
		"inside of a function": func(_ *dictionaryReader, m map[uint64]uint64) { m[dictOuter+8] = dictFunc + 1 },
		"unreadable":           func(_ *dictionaryReader, m map[uint64]uint64) { delete(m, dictOuter+8) },
		"contradicting symbol": func(r *dictionaryReader, _ map[uint64]uint64) { r.extent = func(uint64, uint64) uint64 { return 0 } },
		"outside of sections":  func(r *dictionaryReader, _ map[uint64]uint64) { r.isData = func(uint64, uint64) bool { return false } },
		"no loads":             func(r *dictionaryReader, _ map[uint64]uint64) { r.isText = func(uint64, uint64) bool { return false } },
		"misaligned":           func(r *dictionaryReader, _ map[uint64]uint64) { r.facts.uses[0].addr += 4 },
		"nil dictionary":       func(r *dictionaryReader, _ map[uint64]uint64) { r.facts.uses[0].addr = 0 },
		"unknown callee":       func(r *dictionaryReader, _ map[uint64]uint64) { r.facts.uses[0].callee = 0x1010 },
		"other argument": func(r *dictionaryReader, _ map[uint64]uint64) {
			callee := r.facts.callees[0x1000]
			callee.arg = 1
			r.facts.callees[0x1000] = callee
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, memory, _, _ := dictionaryFixture(t)
			change(r, memory)
			assert.Empty(t, r.collect())
		})
	}
}

func TestDictionaryReaderBoundsCycles(t *testing.T) {
	r, memory, user, generic := dictionaryFixture(t)
	memory[dictOuter] = dictOuter // 0x1000 passes its own dictionary to 0x1100
	memory[dictOuter+16] = 0
	assert.Equal(t, []runtimeRecord{
		{addr: dictOuter, size: 24, pkg: generic},
		{addr: dictOuter, size: 24, pkg: user},
	}, r.collect())

	facts := &dictionaryFacts{seen: map[dictionaryUse]struct{}{}}
	for i := range uint64(maxDictionaryUses + 10) {
		facts.add(dictionaryUse{addr: i})
	}
	assert.Len(t, facts.uses, maxDictionaryUses)
}

func TestDictionaryExtentAndClaim(t *testing.T) {
	newInfo := func() (*KnownInfo, *entity.Package, *entity.Package) {
		store := entity.NewStore()
		store.Sections[".rodata"] = &entity.Section{Name: ".rodata", Addr: 0x8000, AddrEnd: 0xa000, Size: 0x2000, FileSize: 0x2000, ContentType: entity.SectionContentData}
		store.BuildCache()
		owner, user := entity.NewPackage(), entity.NewPackage()
		owner.Name, user.Name = "lib", "main"
		return &KnownInfo{Sects: store, KnownAddr: entity.NewKnownAddr(store)}, owner, user
	}
	define := func(k *KnownInfo, owner *entity.Package, name string, addr, size uint64) {
		symbol := entity.NewSymbol(name, addr, size, entity.AddrTypeData)
		ap := k.KnownAddr.InsertSymbol(symbol, owner)
		require.NotNil(t, ap)
		owner.AddSymbol(symbol, ap)
		k.KnownAddr.BuildSymbolCoverage()
	}

	k, _, _ := newInfo()
	assert.EqualValues(t, 16, k.dictionaryExtent(dictOuter, 16), "only the proven prefix without symbols")

	for _, tt := range []struct {
		name       string
		addr, size uint64
		want       uint64
	}{
		{"lib..dict.Box[int]", dictOuter, 32, 32},
		{"lib..dict.Box[int]", dictOuter, 8, 0},
		{"lib.table", dictOuter, 32, 0},
		{"lib.table[..dict.x", dictOuter, 32, 0},
		{"lib.table", dictOuter + 8, 32, 0},
		{"lib.table", dictOuter, 16, 0},
		{"lib.table", dictOuter + 16, 16, 16},
	} {
		k, owner, _ := newInfo()
		define(k, owner, tt.name, tt.addr, tt.size)
		assert.Equal(t, tt.want, k.dictionaryExtent(dictOuter, 16), "%s %#x+%d", tt.name, tt.addr, tt.size)
	}

	k, owner, user := newInfo()
	define(k, owner, "lib..dict.Box[int]", dictOuter, 16)
	k.claimDictionary(runtimeRecord{addr: dictOuter, size: 16, pkg: user})
	k.claimDictionary(runtimeRecord{addr: dictOuter, size: 16, pkg: owner})
	var roles []string
	for _, pkg := range []*entity.Package{owner, user} {
		for claim := range pkg.SymbolAddresses {
			roles = append(roles, pkg.Name+" "+claim.Role)
		}
	}
	assert.Equal(t, []string{"lib definition", "main reference"}, roles)
	assert.Empty(t, user.Symbols)
}

func TestDictionaryFactsLifecycle(t *testing.T) {
	k := &KnownInfo{}
	fn := &entity.Function{}
	assert.Empty(t, k.DictionaryCallees())
	k.RecordDictionaryArg(nil, 0x1000, dictOuter)
	k.RecordDictionaryArg(fn, 0x1000, dictOuter)
	assert.NotPanics(t, k.CollectDictionaries)
}
