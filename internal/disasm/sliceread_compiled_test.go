//go:build !js && !wasm

package disasm_test

import (
	"debug/elf"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
)

const sliceReadSource = `package main

import "os"

type span struct{ lo, hi int32 }
type entry struct{ lo, hi, kind int }

var search = []uint32{1, 3, 5, 7, 9, 11}
var spans = []span{{1, 2}, {4, 5}, {8, 9}, {12, 15}}
var ranged = []entry{{1, 2, 3}, {4, 5, 6}, {7, 8, 9}}
var folded = []int32{1, 2, 3, 4, 5, 6, 7, 8}
var other = []uint16{1, 2, 3, 4, 5}
var spilled = []span{{1, 2}, {4, 5}, {8, 9}}
var probed = []uint16{1, 3, 5, 7, 9}
var changed = []span{{1, 2}, {4, 5}}
var escaped = []span{{1, 2}, {4, 5}}
var short = []uint16{1, 2, 3}

//go:noinline
func readSearch(x uint32) int {
	lo, hi := 0, len(search)
	for lo < hi {
		m := int(uint(lo+hi) >> 1)
		if search[m] < x {
			lo = m + 1
		} else {
			hi = m
		}
	}
	return lo
}

//go:noinline
func readSpans(x int32) bool {
	lo, hi := 0, len(spans)-1
	for lo <= hi {
		m := (lo + hi) / 2
		if spans[m].hi < x {
			lo = m + 1
		} else if spans[m].lo > x {
			hi = m - 1
		} else {
			return true
		}
	}
	return false
}

//go:noinline
func readRanged(x int) int {
	for _, e := range ranged {
		if e.lo <= x && x <= e.hi {
			return e.kind
		}
	}
	return -1
}

// The scale of the load is not the element width.
//go:noinline
func readFolded(n int) (sum int32) {
	for i := 0; i < len(folded); i++ {
		if 2*i >= len(folded) {
			break
		}
		sum += folded[2*i]
	}
	return sum
}

// The loop is bounded by the length of a different slice.
//go:noinline
func readOther(p *uint16) (sum uint16) {
	for i := 0; i < len(short); i++ {
		sum += *p + uint16(i)
	}
	return sum + uint16(len(other))
}

//go:noinline
func use(n int) int { return n + len(os.Args) }

//go:noinline
func swap(p *[]span) { *p = nil }

// The header words are saved across the call and reloaded.
//go:noinline
func readSpilled(x int32) (sum int) {
	for _, s := range spilled {
		if s.lo > x {
			break
		}
		sum += use(int(s.hi))
	}
	return sum
}

// The search probes the table, then calls. Both bounds survive the call too.
//go:noinline
func readProbed(x int) int {
	lo, hi := 0, len(probed)
	for lo < hi {
		m := int(uint(lo+hi) >> 1)
		if use(int(probed[m])) < x {
			lo = m + 1
		} else {
			hi = m
		}
	}
	return lo
}

// The saved table is a different one after the first iteration.
//go:noinline
func readChanged(n int) (sum int) {
	t := changed
	for i := 0; i < n; i++ {
		if i < len(t) {
			sum += use(int(t[i].hi))
		}
		t = make([]span, use(i))
	}
	return sum
}

// The callee changes the header words through a pointer.
//go:noinline
func readEscaped(n int) (sum int) {
	t := escaped
	for i := 0; i < n; i++ {
		swap(&t)
		if i < len(t) {
			sum += use(int(t[i].hi))
		}
	}
	return sum
}

func main() {
	n := len(os.Args)
	println(readSpilled(int32(n)), readProbed(n), readChanged(n), readEscaped(n))
	println(readSearch(uint32(n)), readSpans(int32(n)), readRanged(n), readFolded(n), readOther(&other[n]))
}
`

func TestSliceReadCompiled(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "main.go")
	require.NoError(t, os.WriteFile(source, []byte(sliceReadSource), 0o600))
	want := map[string]struct {
		header string
		stride uint64
	}{
		"main.readSearch": {"main.search", 4},
		"main.readSpans":  {"main.spans", 8},
		"main.readRanged": {"main.ranged", 24},
		"main.readFolded": {},
		"main.readOther":  {},

		"main.readSpilled": {"main.spilled", 8},
		"main.readProbed":  {"main.probed", 2},
		"main.readEscaped": {},
		"main.readChanged": {},
	}
	for _, arch := range []string{"amd64", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			path := filepath.Join(dir, arch)
			cmd := exec.CommandContext(t.Context(), "go", "build", "-o", path, source)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)
			f, err := elf.Open(path)
			require.NoError(t, err)
			defer f.Close()
			syms, err := f.Symbols()
			require.NoError(t, err)
			calls, addrs := make(map[uint64]string), make(map[string]uint64)
			for _, s := range syms {
				addrs[s.Name] = s.Value
				if name, ok := strings.CutPrefix(s.Name, "runtime."); ok {
					calls[s.Value] = name
				}
			}
			text := f.Section(".text")
			body, err := text.Data()
			require.NoError(t, err)
			found := 0
			for _, s := range syms {
				w, ok := want[s.Name]
				if !ok {
					continue
				}
				found++
				code := body[s.Value-text.Addr:][:s.Size]
				refs := disasm.SliceReadReferences(code, s.Value, arch, calls)
				if w.header == "" {
					require.Empty(t, refs, s.Name)
					continue
				}
				require.Equal(t, []disasm.PossibleStr{{Addr: addrs[w.header], Size: w.stride, Header: true, Array: true}}, refs, s.Name)
			}
			require.Len(t, want, found)
		})
	}
}
