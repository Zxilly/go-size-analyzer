package knowninfo

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"testing"

	"github.com/ZxillyFork/gore"
	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

type arrayModule struct{ gore.Moduledata }

func (arrayModule) NoPtrData() gore.ModuleDataSection {
	return gore.ModuleDataSection{Address: 0x4000, Length: 2 * precomputedSize}
}

type arrayMemory struct {
	referenceWrapper
	code map[uint64][]byte
	data []byte
}

func (m arrayMemory) ReadAddr(addr, size uint64) ([]byte, error) {
	if size == precomputedSize {
		if addr == 0x4000 {
			return m.data, nil
		}
		return make([]byte, precomputedSize), nil
	}
	return m.code[addr], nil
}

func TestStdlibArrayLastCheck(t *testing.T) {
	mem := arrayMemory{code: make(map[uint64][]byte), data: make([]byte, precomputedSize)}
	mem.data[0] = 1
	sum := sha256.Sum256(mem.data)
	k := newMetadataAliasInfo()
	k.Wrapper = mem
	k.runtime.md = arrayModule{}
	k.Sects.DataSectionsCache = []entity.AddrPos{{Addr: 0x4000, Size: 2 * precomputedSize}}
	for _, conflict := range []bool{false, true} {
		p := entity.NewPackage()
		addInit := func(pc uint64, misses int, match bool) *entity.Function {
			var code []byte
			lea := func(addr uint64) {
				code = append(code, 0x48, 0x8d, 0x05)
				code = binary.LittleEndian.AppendUint32(code, uint32(addr-pc-uint64(len(code))-4))
			}
			for range misses {
				lea(0x4000 + precomputedSize)
			}
			if match {
				lea(0x4000)
			}
			mem.code[pc] = code
			fn := &entity.Function{Addr: pc, Name: "init", CodeSize: uint64(len(code))}
			p.AddFuncIfNotExists("x.go", fn)
			return fn
		}
		// Reverse insertion order. A later initializer would consume the
		// last check before the real owner if iterated in file order.
		addInit(0x3000, 1, false)
		want := addInit(0x2000, 0, true)
		if conflict {
			addInit(0x1000, 14, true)
		} else {
			addInit(0x1000, 15, false)
		}
		fn, ref := k.findStdlibArray(p, hex.EncodeToString(sum[:]))
		if conflict {
			require.Nil(t, fn)
		} else {
			require.Same(t, want, fn)
			require.EqualValues(t, 0x4000, ref.Addr)
		}
	}
}
