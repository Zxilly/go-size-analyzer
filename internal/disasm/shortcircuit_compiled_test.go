//go:build !js && !wasm

package disasm_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
)

const shortCircuitProgram = `package main

import "os"

type inst struct { pad [3]uint32; op uint32; small uint16 }

var (
	jumps = [1534]bool{3: true}
	loops = [1534]bool{5: true}
	calls = [1534]bool{7: true}
	kinds = [700]uint8{1: 4}
	modes = [700]uint8{2: 5}
	long  = [10]bool{1: true}
	brief = [5]bool{2: true}
	sink  int
)

//go:noinline
func either(in *inst) {
	if jumps[in.op] || loops[in.op] || in.op == 235 { sink++ }
}

//go:noinline
func chain(in *inst) {
	if jumps[in.op] || loops[in.op] || calls[in.op] { sink++ }
}

//go:noinline
func values(in *inst) {
	if kinds[in.small] == 4 || modes[in.small] == 5 { sink++ }
}

//go:noinline
func argument(op uint32) {
	if jumps[op] || loops[op] { sink++ }
}

//go:noinline
func boolean(i int) bool { return jumps[i] || loops[i] }

// The first check only adds the sign to i%5 < 5.
//
//go:noinline
func modulo(i int) {
	if long[i%5] || brief[i%5] { sink++ }
}

//go:noinline
func limited(i int) {
	if i > 4 { return }
	if long[i] || brief[i] { sink++ }
}

//go:noinline
func compared(in *inst) {
	if long[in.op] || in.op < 5 && brief[in.op] { sink++ }
}

func main() {
	n := len(os.Args)
	in := &inst{op: uint32(n), small: uint16(n)}
	either(in)
	chain(in)
	values(in)
	argument(uint32(n))
	modulo(n)
	limited(n)
	compared(in)
	println(sink, boolean(n))
}
`

func TestCompilerShortCircuit(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "main.go")
	require.NoError(t, os.WriteFile(source, []byte(shortCircuitProgram), 0o600))
	want := map[string][]string{
		"main.either":   {"main.jumps", "main.loops"},
		"main.chain":    {"main.jumps", "main.loops", "main.calls"},
		"main.values":   {"main.kinds", "main.modes"},
		"main.argument": {"main.jumps", "main.loops"},
		"main.boolean":  {"main.jumps", "main.loops"},
		"main.modulo":   nil,
		"main.limited":  nil,
		"main.compared": nil,
	}
	sizes := map[string]uint64{
		"main.jumps": 1534, "main.loops": 1534, "main.calls": 1534,
		"main.kinds": 700, "main.modes": 700, "main.long": 10, "main.brief": 5,
	}
	for _, goos := range []string{"linux", "windows", "darwin"} {
		for _, arch := range []string{"amd64", "arm64"} {
			t.Run(goos+"-"+arch, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "binary")
				build := exec.CommandContext(t.Context(), "go", "build", "-o", path, source)
				build.Dir = dir
				build.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+arch, "CGO_ENABLED=0")
				out, err := build.CombinedOutput()
				require.NoError(t, err, "%s", out)
				syms, text, base := boundsImage(t, goos, path)
				calls, names := make(map[uint64]string), make(map[uint64]string)
				for _, s := range syms {
					if name, ok := strings.CutPrefix(s.name, "runtime."); ok {
						calls[s.addr] = name
					}
					if _, ok := sizes[s.name]; ok {
						names[s.addr] = s.name
					}
				}
				seen := 0
				for i, s := range syms {
					expected, ok := want[s.name]
					if !ok {
						continue
					}
					seen++
					next := i + 1
					for next < len(syms) && syms[next].addr == s.addr {
						next++
					}
					require.Less(t, next, len(syms))
					found := map[string]bool{}
					for _, ref := range disasm.ArrayReferences(text[s.addr-base:syms[next].addr-base], s.addr, arch, calls) {
						name := names[ref.Addr]
						require.NotEmpty(t, name, "%s: %#v", s.name, ref)
						require.Equal(t, sizes[name], ref.Size, "%s: %s", s.name, name)
						found[name] = true
					}
					for _, name := range expected {
						require.True(t, found[name], "%s: %s", s.name, name)
					}
				}
				require.Equal(t, len(want), seen)
			})
		}
	}
}
