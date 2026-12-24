package knowninfo

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

func TestInlineRuns(t *testing.T) {
	program := []byte{0, 2, 2, 1, 1, 3, 0}
	require.Equal(t, []inlineRun{{8, -1}, {12, 0}, {24, -1}}, inlineRuns(nil, program, 24, 4))
	for i := range program {
		require.Empty(t, inlineRuns(nil, program[:i], 24, 4))
	}
	for _, bad := range [][]byte{
		{2, 0, 0}, // PC does not advance
		{1, 1, 0}, // inline index below -1
		{2, 7, 0}, // past end of code
		{2, 1, 0x80},
		{2, 1, 2, 0x80},
	} {
		require.Empty(t, inlineRuns(nil, bad, 24, 4))
	}
}

func TestInlineFunctionOffsets(t *testing.T) {
	// A PIE image with a 64-bit base, one function and a 16-byte
	// PC span. Both the _func entry and the ftab entry are relative.
	const text = uint64(0x140001000)
	const funcs = 128
	const header = funcs + 16
	const fields = header + 44
	image := make([]byte, 256)
	u32 := binary.LittleEndian.PutUint32
	u32(image, 0xfffffff1)
	image[6], image[7] = 4, 8
	u32(image[8:], 1)
	u32(image[32:], 72)
	u32(image[40:], 96)
	u32(image[56:], 112)
	u32(image[64:], funcs)
	copy(image[113:], []byte{2, 4, 0})
	u32(image[funcs:], 0x200)
	u32(image[funcs+4:], header-funcs)
	u32(image[funcs+8:], 0x210)
	u32(image[header:], 0x200)
	u32(image[header+28:], 3)
	image[header+43] = 4
	u32(image[fields+8:], 1)
	u32(image[fields+24:], 0x300)
	read := func(data []byte) []inlineRun {
		p, err := newPclnSpans(data, 0)
		require.NoError(t, err)
		r := inlineReader{p: p, text: text, base: text + 0x1000, fn: &entity.Function{Addr: text + 0x200}}
		r.load()
		if len(r.runs) > 0 {
			require.Equal(t, text+0x1300, r.tree)
		}
		return r.runs
	}
	require.Equal(t, []inlineRun{{16, 0}}, read(image))
	for _, bad := range []struct {
		off   int
		value uint32
	}{
		{funcs, 0},                // search lands on the sentinel
		{funcs + 4, 0xffffffff},   // _func outside pclntab
		{funcs + 8, 0x200},        // invalid end PC
		{header, 0x204},           // mismatched entry
		{header + 28, 0xffffffff}, // truncated offset array
		{fields + 8, 16},          // PC program points into ftab
		{fields + 24, 0xffffffff}, // missing inline tree
	} {
		data := append([]byte(nil), image...)
		u32(data[bad.off:], bad.value)
		require.Empty(t, read(data))
	}
}

func TestInlineCalleeWithoutCallerPackage(t *testing.T) {
	k := newMetadataAliasInfo()
	k.Wrapper = &pclnTestMemory{}
	pkg := entity.NewPackage()
	pkg.Name = "pkg"
	k.Deps.Trie.Put(pkg.Name, pkg)
	p := &pclnSpans{order: binary.LittleEndian, data: []byte("pkg.Read\x00")}
	r := inlineReader{k: k, p: p, fn: &entity.Function{CodeSize: 4}, nameEnd: uint64(len(p.data)), tree: 0x1000}
	require.Same(t, pkg, r.callee(0))
}
