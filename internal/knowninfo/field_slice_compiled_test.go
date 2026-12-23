//go:build !js && !wasm

package knowninfo

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

// Every table is reached only through a struct field and a range loop. The
// pair tables have the same headers, pointer masks and contents as the string
// tables, but elements of 32 bytes.
const fieldSliceProgram = `package main

import "os"

type pair struct{ a, b string }
type mapping []struct {
	from, to int
	words    []string
}
type pairMapping []struct {
	from, to int
	words    []pair
}
type holder struct {
	id    int
	words []string
}
type pairHolder struct {
	id    int
	words []pair
}

var first = []string{"first-a-\xff-61d0", "first-b-61d0", "", "first-d-61d0"}
var second = []string{"second-a-61d0", "second-b-61d0"}
var single = []string{"single-a-61d0", "single-b-61d0", "single-c-61d0"}
var pairs = []pair{{"pairs-a-61d0", "pairs-b-61d0"}, {"pairs-c-61d0", "pairs-d-61d0"}}
var pairSingle = []pair{{"psingle-a-61d0", "psingle-b-61d0"}, {"psingle-c-61d0", "psingle-d-61d0"}}
var counted = []string{"counted-a-61d0", "counted-b-61d0"}

var sink = map[string]int{}

//go:noinline
func consume(lead int, m mapping) {
	for _, e := range m {
		for _, w := range e.words {
			sink[w] = e.to + lead
		}
	}
}

//go:noinline
func consumePairs(lead int, m pairMapping) {
	for _, e := range m {
		for _, w := range e.words {
			sink[w.a] = e.to + lead
		}
	}
}

//go:noinline
func (h *holder) use() {
	for _, w := range h.words {
		sink[w] = h.id
	}
}

//go:noinline
func (h *pairHolder) use() {
	for _, w := range h.words {
		sink[w.a] = h.id
	}
}

//go:noinline
func (h *holder) count() { sink["count"] = len(h.words) }

//go:noinline
func useFields(n int) { consume(n, mapping{{1, 2, first}, {3, 4, second}}) }

//go:noinline
func usePairs(n int) { consumePairs(n, pairMapping{{1, 2, pairs}, {3, 4, pairs}}) }

//go:noinline
func useSingle(n int) { h := holder{n, single}; h.use() }

//go:noinline
func usePairSingle(n int) { h := pairHolder{n, pairSingle}; h.use() }

//go:noinline
func useCount(n int) { h := holder{n, counted}; h.count() }

func main() {
	n := len(os.Args)
	if n > 9 {
		first = nil
		second = nil
		single = nil
		pairs = nil
		pairSingle = nil
		counted = nil
	}
	useFields(n)
	usePairs(n)
	useSingle(n)
	usePairSingle(n)
	useCount(n)
	println(len(sink))
}
`

func TestCompiledFieldSlices(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/tables\n\ngo 1.21\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte(fieldSliceProgram), 0o600))
	for _, target := range []struct{ name, os, arch, mode, ldflags string }{
		{"elf-amd64", "linux", "amd64", "exe", "-s -w"},
		{"elf-arm64", "linux", "arm64", "exe", "-s -w"},
		{"elf-symbols", "linux", "amd64", "exe", ""},
		{"pie-amd64", "linux", "amd64", "pie", "-s -w"},
		{"pie-arm64", "linux", "arm64", "pie", "-s -w"},
		{"pe-amd64", "windows", "amd64", "exe", "-s -w"},
		{"macho-amd64", "darwin", "amd64", "exe", "-s -w"},
		{"macho-arm64", "darwin", "arm64", "exe", "-s -w"},
	} {
		t.Run(target.name, func(t *testing.T) {
			path := filepath.Join(dir, target.name)
			cmd := exec.CommandContext(t.Context(), "go", "build", "-buildmode="+target.mode, "-ldflags="+target.ldflags, "-o", path, ".") // #nosec G204 -- fixed Go build flags and test-owned paths.
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GOOS="+target.os, "GOARCH="+target.arch, "CGO_ENABLED=0", "GOWORK=off")
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)

			k := loadNativeInfo(t, path, target.ldflags == "")
			require.NoError(t, k.AnalyzeTypes())
			require.NoError(t, k.Disasm())
			if end := k.runtime.typePrefixEnd; end != 0 {
				fields, ok := k.RuntimeData()
				require.True(t, ok)
				require.False(t, k.stringTableReadOnly(fields, true)(end-1, 2))
				require.False(t, k.stringTableReadOnly(fields, false)(end, 1))
			}
			before := stringTableContents(t, k)
			k.CollectStringTables()
			after := stringTableContents(t, k)
			for fn, texts := range map[string][]string{
				"main.useFields": {"first-a-\xff-61d0", "first-b-61d0", "first-d-61d0", "second-a-61d0", "second-b-61d0"},
				"main.useSingle": {"single-a-61d0", "single-b-61d0", "single-c-61d0"},
			} {
				for _, text := range texts {
					require.Equal(t, entity.AddrSourceStaticArray, after[fn][text], "%s: %q", fn, text)
				}
			}
			for _, fn := range []string{"main.usePairs", "main.usePairSingle", "main.useCount"} {
				require.Equal(t, before[fn], after[fn], fn)
			}
		})
	}
}
