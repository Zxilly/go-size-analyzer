package knowninfo

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

// linkerMarkers are section boundaries that cmd/link defines in initialized
// data. PE and Mach-O record no symbol sizes, so a marker can appear to be a
// variable when it shares the address of the first or next one.
var linkerMarkers = map[string]bool{
	"runtime.data": true, "runtime.edata": true,
	"runtime.noptrdata": true, "runtime.enoptrdata": true,
	"runtime.bss": true, "runtime.noptrbss": true,
	"runtime.covctrs": true, "runtime.ecovctrs": true,
	"runtime.end": true,
}

// embedOwners maps table addresses to the packages proven to use them. An
// embed.FS variable is a single pointer to its table, so evidence is a known
// variable at such a pointer, or an instruction loading one.
func (k *KnownInfo) embedOwners(tables []embedTable) map[uint64][]embedOwner {
	word, _ := ptrSizeAndOrder(k.Wrapper.GoArch())
	size := uint64(word)
	sizes := make(map[uint64]uint64, len(tables))
	for _, table := range tables {
		sizes[table.addr] = table.size
	}

	result := make(map[uint64][]embedOwner, len(tables))
	slots := make(map[uint64][]embedOwner)
	_ = k.Deps.Trie.Walk(func(_ string, p *entity.Package) error {
		for addr := range p.OwnAddressValues {
			switch addr.SourceType {
			case entity.AddrSourceStaticRead:
				if addr.Size == size {
					slots[addr.Addr] = append(slots[addr.Addr], embedOwner{pkg: p, role: entity.AddrRoleReference})
				}
			case entity.AddrSourceSymbol, entity.AddrSourceDwarf:
				if addr.Symbol == nil || addr.Role == entity.AddrRoleReference || !embedVariablePackage(p) || linkerMarkers[addr.Symbol.Name] {
					continue
				}
				name, isTable := strings.CutSuffix(addr.Symbol.Name, ".files")
				// PE and Mach-O keep the exact name and address but lack
				// sizes. The validated table supplies its own extent.
				if length := sizes[addr.Addr]; isTable && length != 0 && (length == addr.Size || addr.Boundary == "address") {
					result[addr.Addr] = append(result[addr.Addr], embedOwner{p, name, entity.AddrRoleDefinition})
					continue
				}
				if addr.Size < size {
					continue
				}
				// Only a variable of exactly one pointer can be the embed.FS
				// itself. A larger one merely starts with a copy of it.
				role := entity.AddrRoleReference
				if addr.Size == size {
					role = entity.AddrRoleDefinition
				}
				slots[addr.Addr] = append(slots[addr.Addr], embedOwner{p, addr.Symbol.Name, role})
			default:
			}
		}
		return nil
	})

	k.visitPointers(slices.Sorted(maps.Keys(slots)), func(slot, target uint64) {
		if _, ok := sizes[target]; ok {
			result[target] = append(result[target], slots[slot]...)
		}
	})
	for addr, owners := range result {
		result[addr] = mergeEmbedOwners(owners)
	}
	return result
}

func embedVariablePackage(p *entity.Package) bool {
	return p.Type != entity.PackageTypeGenerated && p.Type != entity.PackageTypeCGO
}

// mergeEmbedOwners keeps the strongest claim of each package. Competing
// definitions are contradictory, so none of them is trusted as one.
func mergeEmbedOwners(owners []embedOwner) []embedOwner {
	slices.SortFunc(owners, func(a, b embedOwner) int {
		return cmp.Or(
			cmp.Compare(a.pkg.Name, b.pkg.Name),
			cmp.Compare(a.role, b.role), // "definition" sorts before "reference"
			-cmp.Compare(min(len(a.name), 1), min(len(b.name), 1)),
			cmp.Compare(a.name, b.name),
		)
	})
	owners = slices.CompactFunc(owners, func(a, b embedOwner) bool { return a.pkg == b.pkg })
	definitions := 0
	for _, owner := range owners {
		if owner.role == entity.AddrRoleDefinition {
			definitions++
		}
	}
	if definitions > 1 {
		for i := range owners {
			owners[i].role = entity.AddrRoleReference
		}
	}
	return owners
}

// visitPointers resolves the pointers stored at sorted slots, sharing reads
// between neighbours.
func (k *KnownInfo) visitPointers(slots []uint64, visit func(slot, target uint64)) {
	r := k.newEmbedReader()
	const window = 64 << 10
	for len(slots) > 0 {
		first, n := slots[0], 1
		for n < len(slots) && slots[n]-first <= window-r.word && k.Sects.IsData(first, slots[n]-first+r.word) {
			n++
		}
		size := slots[n-1] - first + r.word
		if k.Sects.IsData(first, size) {
			if data, err := k.Wrapper.ReadAddr(first, size); err == nil && uint64(len(data)) == size {
				for _, slot := range slots[:n] {
					if raw := r.uintptr(data[slot-first:]); raw != 0 {
						visit(slot, k.ResolveDataPointer(raw, slot))
					}
				}
			}
		}
		slots = slots[n:]
	}
}

// claimEmbed records the table with the owner's role. Paths and contents are
// deduplicated string symbols that other code may share, so like other data
// reached through pointers they are always references.
func (k *KnownInfo) claimEmbed(table embedTable, owner embedOwner) {
	name := owner.name
	if name == "" {
		name = fmt.Sprintf("embed.FS@%#x", table.addr)
	}
	k.claimEmbedRange(owner.pkg, name+".files", table.embedRange, owner.role, true)
	seen := make(map[embedRange]bool, 2*len(table.files))
	for _, file := range table.files {
		if file.data.size > 0 && !seen[file.data] {
			seen[file.data] = true
			k.claimEmbedRange(owner.pkg, name+":"+file.name, file.data, entity.AddrRoleReference, true)
		}
		if !seen[file.path] {
			seen[file.path] = true
			k.claimEmbedRange(owner.pkg, name+".paths", file.path, entity.AddrRoleReference, false)
		}
	}
}

func (k *KnownInfo) claimEmbedRange(p *entity.Package, name string, at embedRange, role string, visible bool) {
	if head, ok := k.KnownAddr.SymbolAddrSpace.Get(at.addr); ok {
		for old := range (entity.AddrSpace{at.addr: head}).All {
			if old.Pkg != p {
				continue
			}
			if old.Size == at.size {
				return
			}
			// Keep the exact extent without listing the object twice.
			visible = false
		}
	}
	symbol := entity.NewSymbol(name, at.addr, at.size, entity.AddrTypeData)
	symbol.Role, symbol.Boundary = role, "encoded"
	ap := k.KnownAddr.InsertSymbol(symbol, p, entity.AddrSourceStaticHeader)
	switch {
	case ap == nil:
	case visible:
		p.AddSymbol(symbol, ap)
	default:
		p.AddSymbolCoverage(ap)
	}
}

func (k *KnownInfo) recognizeEmbed(table embedTable) {
	k.RecognizeData(table.addr, table.size, embedSource)
	seen := make(map[embedRange]bool, 2*len(table.files))
	for _, file := range table.files {
		for _, at := range []embedRange{file.path, file.data} {
			if at.size > 0 && !seen[at] {
				seen[at] = true
				k.RecognizeData(at.addr, at.size, embedSource)
			}
		}
	}
}
