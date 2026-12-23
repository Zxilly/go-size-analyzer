//go:build !js && !wasm

package disasm_test

import (
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
)

const descriptorProgram = `package main

import "fmt"

type A interface{ A() }
type B interface{ B() }
type C interface{ C() int }
type big struct{ p [40]*int }
type T struct{}

func (T) A() {}
func (T) C() int { return 1 }

var value any = T{}
var moved big
var copied [40]*int

//go:noinline
func assertOK(v any) bool { _, ok := v.(A); return ok }

//go:noinline
func assertPanic(v any) A { return v.(A) }

//go:noinline
func switchOn(v any) int {
	switch x := v.(type) {
	case B:
		x.B()
		return 1
	case C:
		return x.C()
	}
	return 0
}

//go:noinline
func moveGlobal(p *big) { moved = *p }

//go:noinline
func movePointer(d, p *big) { *d = *p }

//go:noinline
func copyGlobal(p *[40]*int) { q := &copied; *q = *p }

func main() {
	b := new(big)
	moveGlobal(b)
	movePointer(b, &moved)
	copyGlobal(&b.p)
	fmt.Println(assertOK(value), assertPanic(value), switchOn(value))
}
`

type descriptorSymbol struct {
	name string
	addr uint64
}

func descriptorImage(t *testing.T, path, goos string) (text []byte, base uint64, syms []descriptorSymbol) {
	t.Helper()
	var err error
	switch goos {
	case "windows":
		f, err := pe.Open(path)
		require.NoError(t, err)
		defer f.Close()
		image := f.OptionalHeader.(*pe.OptionalHeader64).ImageBase
		s := f.Section(".text")
		text, err = s.Data()
		require.NoError(t, err)
		base = image + uint64(s.VirtualAddress)
		for _, sym := range f.Symbols {
			if sym.SectionNumber > 0 {
				syms = append(syms, descriptorSymbol{sym.Name, image + uint64(f.Sections[sym.SectionNumber-1].VirtualAddress) + uint64(sym.Value)})
			}
		}
	case "darwin":
		f, err := macho.Open(path)
		require.NoError(t, err)
		defer f.Close()
		s := f.Section("__text")
		text, err = s.Data()
		require.NoError(t, err)
		base = s.Addr
		for _, sym := range f.Symtab.Syms {
			syms = append(syms, descriptorSymbol{strings.TrimPrefix(sym.Name, "_"), sym.Value})
		}
	default:
		f, err := elf.Open(path)
		require.NoError(t, err)
		defer f.Close()
		s := f.Section(".text")
		text, err = s.Data()
		require.NoError(t, err)
		base = s.Addr
		all, err := f.Symbols()
		require.NoError(t, err)
		for _, sym := range all {
			syms = append(syms, descriptorSymbol{sym.Name, sym.Value})
		}
	}
	require.NoError(t, err)
	slices.SortStableFunc(syms, func(a, b descriptorSymbol) int {
		if a.addr < b.addr {
			return -1
		} else if a.addr > b.addr {
			return 1
		}
		return 0
	})
	return text, base, syms
}

func TestCompilerDescriptors(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "main.go")
	require.NoError(t, os.WriteFile(source, []byte(descriptorProgram), 0o600))
	for _, target := range []struct{ goos, arch, mode string }{
		{"linux", "amd64", "exe"},
		{"linux", "arm64", "exe"},
		{"linux", "amd64", "pie"},
		{"linux", "arm64", "pie"},
		{"windows", "amd64", "exe"},
		{"windows", "arm64", "exe"},
		{"darwin", "amd64", "exe"},
		{"darwin", "arm64", "exe"},
	} {
		t.Run(target.goos+"-"+target.arch+"-"+target.mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "binary")
			cmd := exec.CommandContext(t.Context(), "go", "build", "-buildmode=exe", "-o", path, source)
			if target.mode == "pie" {
				cmd = exec.CommandContext(t.Context(), "go", "build", "-buildmode=pie", "-o", path, source)
			}
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GOOS="+target.goos, "GOARCH="+target.arch, "CGO_ENABLED=0")
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)

			text, base, syms := descriptorImage(t, path, target.goos)
			calls, names := map[uint64]string{}, map[uint64][]string{}
			for _, sym := range syms {
				names[sym.addr] = append(names[sym.addr], sym.name)
				if name, ok := strings.CutPrefix(sym.name, "runtime."); ok && !strings.Contains(name, ".") {
					calls[sym.addr] = name
				}
			}
			named := func(addr uint64, part string) bool {
				return slices.ContainsFunc(names[addr], func(s string) bool { return strings.Contains(s, part) })
			}

			byFunc := map[string][]disasm.PossibleStr{}
			seen, sites := map[string]int{}, map[string]int{}
			for i, sym := range syms {
				next := i + 1
				for next < len(syms) && syms[next].addr == sym.addr {
					next++
				}
				if sym.addr < base || next == len(syms) || next != i+1 || syms[next].addr > base+uint64(len(text)) {
					continue
				}
				code := text[sym.addr-base : syms[next].addr-base]
				for name, n := range descriptorCallSites(code, sym.addr, target.arch, calls) {
					sites[name] += n
				}
				refs := disasm.DescriptorReferences(code, sym.addr, target.arch, calls)
				byFunc[sym.name] = refs
				for _, r := range refs {
					seen[r.Helper.String()]++
					switch r.Helper.String() {
					case "typeAssert", "interfaceSwitch":
						require.Zero(t, r.TypeAddr)
						require.True(t, named(r.Addr, "."+r.Helper.String()+"."), "%s: %#x is %v", sym.name, r.Addr, names[r.Addr])
					default:
						require.NotZero(t, r.TypeAddr)
						require.NotEqual(t, r.Addr, r.TypeAddr)
					}
				}
			}
			t.Logf("call sites %v, resolved %v", sites, seen)
			// Every descriptor is a link-time constant.
			for _, name := range []string{"typeAssert", "interfaceSwitch"} {
				require.NotZero(t, sites[name])
				require.Equal(t, sites[name], seen[name], name)
			}
			require.Len(t, byFunc["main.assertOK"], 1)
			require.Len(t, byFunc["main.assertPanic"], 1)
			require.Len(t, byFunc["main.switchOn"], 1)
			require.Empty(t, byFunc["main.movePointer"])
			for fn, dest := range map[string]string{"main.moveGlobal": "main.moved", "main.copyGlobal": "main.copied"} {
				require.Len(t, byFunc[fn], 1, fn)
				require.Contains(t, names[byFunc[fn][0].Addr], dest)
			}
		})
	}
}

// descriptorCallSites counts calls without using the code under test. An amd64
// match may in principle start inside another instruction.
func descriptorCallSites(code []byte, pc uint64, arch string, calls map[uint64]string) map[string]int {
	found := map[string]int{}
	for i := 0; i+5 <= len(code); i++ {
		word := uint32(code[i]) | uint32(code[i+1])<<8 | uint32(code[i+2])<<16 | uint32(code[i+3])<<24
		var name string
		if arch == "arm64" && i%4 == 0 && word>>26 == 0x25 {
			name = calls[pc+uint64(i)+uint64(int64(int32(word<<6)>>4))]
		} else if arch == "amd64" && code[i] == 0xe8 {
			name = calls[pc+uint64(i+5)+uint64(int64(int32(word>>8|uint32(code[i+4])<<24)))]
		}
		switch name {
		case "typeAssert", "interfaceSwitch", "wbMove", "typedmemmove":
			found[name]++
		default:
			continue
		}
	}
	return found
}
