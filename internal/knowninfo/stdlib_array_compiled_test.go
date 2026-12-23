//go:build !js && !wasm

package knowninfo

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/disasm"
	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
)

// Substitute test data at the reader boundary, leaving the file untouched.
type differentArray struct {
	wrapper.RawFileWrapper
	addr uint64
}

func (r differentArray) ReadAddr(addr, size uint64) ([]byte, error) {
	b, err := r.RawFileWrapper.ReadAddr(addr, size)
	if err == nil && addr == r.addr && len(b) == precomputedSize {
		b = bytes.Clone(b)
		b[len(b)-1] ^= 1
	}
	return b, err
}

func TestCompiledStdlibArray(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "main.go")
	// Retain the initializer even if all indexed reads are dead.
	require.NoError(t, os.WriteFile(source, []byte(`package main
import "crypto/elliptic"
func main(){ println(elliptic.P256().Params().Name) }
`), 0o600))
	for _, arch := range []string{"amd64", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			path := filepath.Join(dir, arch)
			cmd := exec.CommandContext(t.Context(), "go", "build", "-ldflags=-s -w", "-o", path, source)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0", "GOWORK=off")
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)
			k := loadNativeInfo(t, path, false)
			var got []disasm.PossibleStr
			collect := func(fn *entity.Function, refs []disasm.PossibleStr) {
				require.True(t, isPackageInit(fn))
				require.Equal(t, nistecPackage, fn.Package().Name)
				got = append(got, refs...)
			}
			k.collectStdlibArray(collect)
			require.Len(t, got, 1)
			require.True(t, got[0].Array)
			require.NotZero(t, got[0].PC)
			require.Equal(t, uint64(precomputedSize), got[0].Size)
			k.Wrapper = differentArray{k.Wrapper, got[0].Addr}
			got = nil
			k.collectStdlibArray(collect)
			require.Empty(t, got)
		})
	}
}
