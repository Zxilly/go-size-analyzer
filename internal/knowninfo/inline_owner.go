package knowninfo

import (
	"bytes"
	"encoding/binary"
	"sort"
	"unicode/utf8"

	"github.com/ZxillyFork/gosym"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
	"github.com/Zxilly/go-size-analyzer/internal/utils"
)

// The consumer of disassembly batches is serial. Decode a function's
// PCDATA_InlTreeIndex once on demand and reuse its buffer for the next batch.
type inlineReader struct {
	k                   *KnownInfo
	p                   *pclnSpans
	text, base, nameEnd uint64

	fn   *entity.Function
	tree uint64
	runs []inlineRun
}

type inlineRun struct {
	end   uint64
	index int64
}

func (k *KnownInfo) inlineReferences() *inlineReader {
	if !k.VersionFlag.Meq120 || k.runtime.md == nil || k.Deps == nil {
		return nil
	}
	var quantum byte
	switch k.Wrapper.GoArch() {
	case "amd64":
		quantum = 1
	case "arm64":
		quantum = 4
	default:
		return nil
	}
	base := k.runtime.md.GoFuncValue()
	text := k.runtime.md.Text().Address
	p, err := newPclnSpans(k.Deps.pclnData, k.PClnTabAddr)
	if err != nil || base == 0 || text == 0 || p.version != 120 || p.ptr != 8 || p.data[6] != quantum {
		return nil
	}
	nameEnd := p.order.Uint64(p.data[8+4*p.ptr:])
	if p.names < p.header || nameEnd <= p.names || nameEnd > p.pcs || p.pcs >= p.funcs {
		return nil
	}
	return &inlineReader{k: k, p: p, text: text, base: base, nameEnd: nameEnd}
}

func (r *inlineReader) record(fn *entity.Function, pc, addr, size uint64) {
	if r == nil || pc == 0 || pc < fn.Addr || pc-fn.Addr >= fn.CodeSize || (pc-fn.Addr)%uint64(r.p.data[6]) != 0 {
		return
	}
	if r.fn != fn {
		r.fn = fn
		r.runs = r.runs[:0]
		r.load()
	}
	i := sort.Search(len(r.runs), func(i int) bool { return r.runs[i].end > pc-fn.Addr })
	if i == len(r.runs) || r.runs[i].index < 0 {
		return
	}
	if pkg := r.callee(uint64(r.runs[i].index)); pkg != nil {
		fn.RecordInlineReference(pkg, addr, size)
	}
}

func (r *inlineReader) load() {
	p := r.p
	u32 := func(data []byte) uint64 { return uint64(p.order.Uint32(data)) }
	// Offsets are relative to the relocated runtime.text, not the start
	// of the physical section. The final ftab entry is an end sentinel.
	if r.fn.Addr < r.text {
		return
	}
	entry := r.fn.Addr - r.text
	ftab := p.data[p.funcs:]
	i := sort.Search(int(p.count), func(i int) bool { return u32(ftab[i*8:]) >= entry })
	ft := ftab[i*8:]
	if i == int(p.count) || u32(ft) != entry || u32(ft[8:]) <= entry {
		return
	}
	// newPclnSpans checked the entire ftab. Go 1.20+ uses a 44-byte
	// runtime._func followed by pcdata and then funcdata offsets.
	off := p.funcs + u32(ft[4:])
	h, err := p.slice(off, 44)
	if err != nil || u32(h) != u32(ft) || u32(h[28:]) <= 2 || h[43] <= 3 {
		return
	}
	fields, err := p.slice(off+44, 4*(u32(h[28:])+4))
	if err != nil {
		return
	}
	program := u32(fields[2*4:])
	tree := u32(fields[len(fields)-4:])
	if program == 0 || program >= p.funcs-p.pcs || tree == 0xffffffff || tree > ^uint64(0)-r.base {
		return
	}
	r.tree = r.base + tree
	r.runs = inlineRuns(r.runs, p.data[p.pcs+program:p.funcs], u32(ft[8:])-entry, uint64(p.data[6]))
}

// runtime.step uses zig-zag value deltas, starting at -1 (physical frame).
// A zero value delta terminates the program except in the first record.
func inlineRuns(buf []inlineRun, data []byte, size, quantum uint64) []inlineRun {
	var end uint64
	index := int64(-1)
	for len(data) > 0 {
		if end != 0 && data[0] == 0 {
			return buf
		}
		change, n := binary.Varint(data)
		if n <= 0 || change < -1<<31 || change >= 1<<31 || len(buf) >= 8192 {
			break
		}
		index += change
		delta, m := binary.Uvarint(data[n:])
		if m <= 0 || delta == 0 || delta > (size-end)/quantum || index < -1 || index >= 1<<20 {
			break
		}
		data = data[n+m:]
		end += delta * quantum
		buf = append(buf, inlineRun{end, index})
	}
	return buf[:0]
}

// Read just the innermost runtime.inlinedCall, as in runtime/symtabinl.go.
// An inline-only package absent from Dependencies cannot receive a claim.
func (r *inlineReader) callee(index uint64) *entity.Package {
	if index >= (^uint64(0)-r.tree)/16 {
		return nil
	}
	addr := r.tree + index*16
	if !r.k.Sects.IsData(addr, 16) {
		return nil
	}
	b, err := r.k.Wrapper.ReadAddr(addr, 16)
	if err != nil || len(b) != 16 || b[1]|b[2]|b[3] != 0 {
		return nil
	}
	p := r.p
	if uint64(p.order.Uint32(b[8:])) >= r.fn.CodeSize {
		return nil
	}
	off := p.names + uint64(p.order.Uint32(b[4:]))
	if off >= r.nameEnd || off != p.names && p.data[off-1] != 0 {
		return nil
	}
	name := p.data[off:min(r.nameEnd, off+4096)]
	n := bytes.IndexByte(name, 0)
	if n <= 0 || !utf8.Valid(name[:n]) {
		return nil
	}
	sym := gosym.Sym{Name: string(name[:n]), GoVersion: gosym.Ver120}
	path, err := utils.PrefixToPath(sym.PackageName())
	if owner := r.fn.Package(); err != nil || path == "" || owner != nil && path == owner.Name {
		return nil
	}
	pkg, _ := r.k.Deps.GetPackage(path)
	return pkg
}
