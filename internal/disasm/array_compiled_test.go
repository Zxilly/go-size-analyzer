//go:build !js && !wasm

package disasm_test

import (
	"bytes"
	"debug/elf"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
	"github.com/stretchr/testify/require"
)

func TestCompilerGeneratedArrays(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "main.go")
	var program bytes.Buffer
	program.WriteString("package main\nvar keys = map[string]int{\n")
	const count = 101
	for i := range count {
		fmt.Fprintf(&program, "\"array-test-key-%04d\":%d,\n", i, i+12345)
	}
	program.WriteString("}\nvar values = map[int]string{\n")
	for i := range count {
		fmt.Fprintf(&program, "%d:\"array-test-val-%04d\",\n", i+54321, i)
	}
	program.WriteString("}\nvar set = map[string]struct{}{\n")
	for i := range count {
		fmt.Fprintf(&program, "\"array-test-set-%04d\":{},\n", i)
	}
	program.WriteString(`}
var table = [][4]int{{1,2,3,4},{5,6,7,8}}
//go:noinline
func entry(i int) [4]int { return table[i] }
func main(){println(entry(0)[0],keys["x"],values[54321],len(set))}
`)
	require.NoError(t, os.WriteFile(source, program.Bytes(), 0o600))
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
			calls := make(map[uint64]string)
			var header uint64
			for _, sym := range syms {
				if strings.HasPrefix(sym.Name, "runtime.") {
					calls[sym.Value] = strings.TrimPrefix(sym.Name, "runtime.")
				}
				if sym.Name == "main.table" {
					header = sym.Value
				}
			}
			require.NotZero(t, header)
			text := f.Section(".text")
			body, err := text.Data()
			require.NoError(t, err)
			ro := f.Section(".rodata")
			data, err := ro.Data()
			require.NoError(t, err)
			var keys, values, lookup, set bool
			for _, sym := range syms {
				if sym.Name != "main.entry" && !strings.HasPrefix(sym.Name, "main.map.init.") && sym.Name != "main.init" {
					continue
				}
				offset := sym.Value - text.Addr
				code := body[offset : offset+sym.Size]
				refs := disasm.ArrayReferences(code, sym.Value, arch, calls)
				require.Empty(t, disasm.ArrayReferences(code, sym.Value, arch, map[uint64]string{0: "panicBounds"}))
				for _, r := range refs {
					require.True(t, r.Array)
					if r.Header {
						lookup = true
						require.Equal(t, "main.entry", sym.Name)
						require.Equal(t, header, r.Addr)
						require.Equal(t, uint64(32), r.Size)
						continue
					}
					start := r.Addr - ro.Addr
					require.Less(t, start, uint64(len(data)))
					require.LessOrEqual(t, start+r.Size, uint64(len(data)))
					if r.StringElements {
						require.Equal(t, uint64(16*count), r.Size)
						p := f.ByteOrder.Uint64(data[start:]) - ro.Addr
						switch first := string(data[p : p+19]); first {
						case "array-test-key-0000":
							keys = true
						case "array-test-set-0000":
							set = true
						default:
							t.Fatalf("unexpected key %q", first)
						}
					} else if r.Size == 8*count {
						first := f.ByteOrder.Uint64(data[start:])
						require.Contains(t, []uint64{12345, 54321}, first)
						values = values || first == 54321
					}
				}
			}
			require.True(t, set, "missing key table for zero-sized values")
			require.True(t, keys, "missing string key table")
			require.True(t, values, "missing key table of map with pointer-bearing values")
			require.True(t, lookup, "missing indexed slice")
		})
	}
}
