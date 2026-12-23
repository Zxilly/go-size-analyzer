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

const domainProgram = `package main

import "os"

type node struct{ b byte; ok bool }

var full = [256][]*int{3: {new(int)}, 250: {new(int), new(int)}}
var second = [256][]*int{7: {new(int)}}
var large = [300][]*int{9: {new(int)}}
var mid = [200][]*int{5: {new(int)}}
var small = [16][]*int{5: {new(int)}}
var two = [2][]*int{1: {new(int)}}
var pairs = [256][2]string{4: {"a", "b"}}
var tiny = [16]int{3: 4}

//go:noinline
func wantFull(p []byte, i int) []*int { return full[p[i]] }

//go:noinline
func wantSwitch(p []byte, i int, mode uint8) (r []*int) {
	b := p[i]
	switch mode {
	case 1:
		r = full[b]
	case 2:
		r = second[b]
	}
	return r
}

//go:noinline
func wantLarge(n *node) []*int { return large[n.b] }

//go:noinline
func rejectGuard(p []byte, i int) []*int {
	if p[i] < 16 {
		return small[p[i]]
	}
	return nil
}

//go:noinline
func rejectGuardWide(p []byte, i int) []*int {
	b := int(p[i])
	if b >= 16 {
		return nil
	}
	return small[b]
}

//go:noinline
func rejectMask(p []byte, i int) []*int { return small[p[i]&15] }

//go:noinline
func rejectShift(p []byte, i int) []*int { return small[p[i]>>4] }

//go:noinline
func rejectChecked(p []byte, i int) ([]*int, int) {
	n := tiny[p[i]]
	return small[p[i]], n
}

//go:noinline
func clobber() { println() }

//go:noinline
func useBuffer(b []byte) {
 if len(b) > 9000 {
  println(b[0])
 }
}

// A large frame puts the saved argument outside the range of a single
// LDRB on arm64. The assembler uses its scratch register to reload it.
//
//go:noinline
func rejectSpillLargeFrame(b byte) []*int {
 var buf [8192]byte
 if b < 200 {
  useBuffer(buf[:])
  return mid[b]
 }
 return nil
}

//go:noinline
func rejectSpill(p []byte, i int) []*int {
	b := p[i]
	if b < 16 {
		clobber()
		return small[b]
	}
	return nil
}

//go:noinline
func rejectSwitch(p []byte, i int) []*int {
	switch b := p[i]; b {
	case 1, 2, 5, 9:
		return small[b]
	}
	return nil
}

//go:noinline
func rejectParameter(b byte) []*int { return full[b] }

//go:noinline
func rejectStride(p []byte, i int) [2]string { return pairs[p[i]] }

// The machine code can have the form of wantLarge.
//
//go:noinline
func ambiguousBool(n *node) []*int {
	i := 0
	if n.ok {
		i = 1
	}
	return two[i]
}

func main() {
	p := []byte(os.Args[0])
	n := &node{p[0], p[1] == 0}
	c, d := rejectChecked(p, 0)
	println(wantFull(p, 1), wantSwitch(p, 1, p[2]), wantLarge(n), rejectGuard(p, 1), rejectGuardWide(p, 1), rejectMask(p, 1), rejectShift(p, 1), c, d,
		rejectSpillLargeFrame(p[0]), rejectSpill(p, 1), rejectSwitch(p, 1), rejectParameter(p[2]), rejectStride(p, 1)[0], ambiguousBool(n))
}
`

func TestCompiledDomainReferences(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte(domainProgram), 0o600))
	for _, arch := range []string{"amd64", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			path := filepath.Join(dir, arch)
			cmd := exec.CommandContext(t.Context(), "go", "build", "-o", path, "main.go") // #nosec G204 -- fixed Go build flags and test-owned paths.
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0", "GOWORK=off", "GO111MODULE=off")
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)
			f, err := elf.Open(path)
			require.NoError(t, err)
			defer func() { require.NoError(t, f.Close()) }()
			syms, err := f.Symbols()
			require.NoError(t, err)
			text := f.Section(".text")
			body, err := text.Data()
			require.NoError(t, err)

			tables := make(map[uint64]string)
			for _, s := range syms {
				if s.Size != 0 && strings.HasPrefix(s.Name, "main.") {
					tables[s.Value] = strings.TrimPrefix(s.Name, "main.")
				}
			}
			found := make(map[string][]string)
			for _, s := range syms {
				name := strings.TrimPrefix(s.Name, "main.")
				if name == s.Name || elf.ST_TYPE(s.Info) != elf.STT_FUNC {
					continue
				}
				code := body[s.Value-text.Addr:][:s.Size]
				for _, ref := range disasm.DomainReferences(code, s.Value, arch) {
					require.True(t, ref.Array)
					require.Equal(t, uint64(256*24), ref.Size)
					require.GreaterOrEqual(t, ref.PC, s.Value)
					require.Less(t, ref.PC, s.Value+s.Size)
					found[name] = append(found[name], tables[ref.Addr])
				}
			}
			// Only some compiler versions index with the bool itself.
			delete(found, "ambiguousBool")
			require.Equal(t, map[string][]string{
				"wantFull": {"full"}, "wantSwitch": {"full", "second"}, "wantLarge": {"large"},
			}, found)
		})
	}
}
