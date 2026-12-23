package knowninfo

import (
	"log/slog"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

// embedSource labels tables that no package can be proven to use.
const embedSource = "embed_fs"

// embedOwner is a package's strongest relation to one table.
type embedOwner struct {
	pkg  *entity.Package
	name string // variable name, when a symbol or DWARF supplies it
	role string
}

// AnalyzeEmbed attributes the file tables behind embed.FS variables, their path
// strings and their file contents. It requires neither DWARF nor symbols: the
// tables are self-describing, and their content hashes are verified. It must
// run after all other analyzers and before Dependencies.FinishLoad.
func (k *KnownInfo) AnalyzeEmbed() {
	tables := k.findEmbedTables()
	if len(tables) == 0 {
		return
	}
	owners := k.embedOwners(tables)
	files, owned := 0, 0
	for _, table := range tables {
		files += len(table.files)
		if len(owners[table.addr]) == 0 {
			k.recognizeEmbed(table)
			continue
		}
		owned++
		for _, owner := range owners[table.addr] {
			k.claimEmbed(table, owner)
		}
	}
	slog.Info("Embedded file systems analyzed", "tables", len(tables), "owned", owned, "files", files)
}

func (k *KnownInfo) newEmbedReader() *embedReader {
	word, order := ptrSizeAndOrder(k.Wrapper.GoArch())
	return &embedReader{
		word:    uint64(word),
		order:   order,
		read:    k.Wrapper.ReadAddr,
		resolve: k.ResolveDataPointer,
		isData:  k.Sects.IsData,
		// Content is hashed at most twice, once per hash family. The third
		// share covers tables and paths.
		budget:  3 * k.Size,
		digests: make(map[embedDigestKey][embedHashSize]byte),
	}
}

func (k *KnownInfo) findEmbedTables() []embedTable {
	r := k.newEmbedReader()
	var tables []embedTable
	seen := make(map[uint64]bool)
	for _, section := range k.Sects.DataSectionsCache {
		// cmd/link places file tables in SRODATA or RELRO. Skip
		// dedicated metadata sections, but keep unknown external-linker
		// names and the virtual Wasm linear memory.
		if s := k.Sects.FindSection(section.Addr, section.Size); s != nil {
			switch s.Name {
			case ".gopclntab", ".go.type", ".go.func", ".data.rel.ro.go.type", ".data.rel.ro.go.func",
				".data.rel.ro.gopclntab", "__gopclntab __TEXT", "__go_type __DATA_CONST", "__go_func __DATA_CONST",
				".noptrdata", "__noptrdata __DATA":
				continue
			default:
			}
		}
		r.scan(section.Addr, section.Size, func(table embedTable) {
			if !seen[table.addr] {
				seen[table.addr] = true
				tables = append(tables, table)
			}
		})
	}
	return tables
}
