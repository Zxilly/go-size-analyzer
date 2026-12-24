package knowninfo

import (
	"encoding/binary"
	"sync"

	"github.com/ZxillyFork/gore"

	"github.com/Zxilly/go-size-analyzer/internal/wrapper"
)

// RuntimeData holds additional moduledata fields not exposed by GoRE.
type RuntimeData struct {
	Data, Edata, BSS, Ebss  uint64
	GCData, GCBSS           uint64
	InitTasks, InitTasksLen uint64
}

type recognizedRange struct {
	addr, size uint64
	source     string
}

type runtimeInfo struct {
	legacyMachOMu sync.Mutex
	sharedROData  bool
	typePrefixEnd uint64
	md            gore.Moduledata
	fields        RuntimeData
	mask          []byte
	recognized    []recognizedRange
}

func (k *KnownInfo) RuntimeData() (RuntimeData, bool) {
	return k.runtime.fields, k.runtime.fields.GCData != 0
}

func (k *KnownInfo) ResolveDataPointer(raw, slot uint64) uint64 {
	// The raw word is already available. Avoid a second read through the
	// Mach-O decoder's shared seek position in disassembly workers.
	if m, ok := k.Wrapper.(*wrapper.MachoWrapper); ok {
		if m.HasChainedFixups() {
			return m.SlidePointerAt(raw, slot)
		}
		// Legacy dyld info uses GoRE's slot reader and lazy bind cache.
		k.runtime.legacyMachOMu.Lock()
		defer k.runtime.legacyMachOMu.Unlock()
	}
	if k.runtime.md == nil {
		return raw
	}
	return k.runtime.md.ResolvePointer(raw, slot)
}

func (k *KnownInfo) DataMask() []byte { return k.runtime.mask }

// RecognizeData records a structure in virtual memory. BuildFileCoverage
// maps only the file-backed portions, including sparse Wasm segments.
func (k *KnownInfo) RecognizeData(addr, size uint64, source string) {
	if size == 0 || addr+size < addr || !k.Sects.IsData(addr, size) {
		return
	}
	k.runtime.recognized = append(k.runtime.recognized, recognizedRange{addr, size, source})
}

// loadRuntimeData runs once before any parallel instruction analysis.
func (k *KnownInfo) loadRuntimeData() {
	md, err := k.Gore.Moduledata()
	if err != nil {
		return
	}
	k.runtime.md = md
	version, err := k.Gore.GetCompilerVersion()
	if err != nil || !k.VersionFlag.Meq118 {
		return
	}
	width, order := ptrSizeAndOrder(k.Wrapper.GoArch())
	// Indices in runtime.moduledata, in pointer-sized words. Go 1.20
	// added covctrs, 1.26 epclntab, and 1.27 moved itabs into types.
	gc, initIndex := 35, 0
	switch {
	case gore.GoVersionCompare(version.Name, "go1.27") >= 0:
		initIndex = 56
	case gore.GoVersionCompare(version.Name, "go1.26") >= 0:
		initIndex = 59
	case gore.GoVersionCompare(version.Name, "go1.21") >= 0:
		initIndex = 58
	default:
		// Earlier moduledata layouts have no initialization task list.
	}
	if !k.VersionFlag.Meq120 {
		gc = 33
	}
	k.scanModuleData(width, order, gc, initIndex)
}

func (k *KnownInfo) scanModuleData(width int, order binary.ByteOrder, gc, initIndex int) {
	md := k.runtime.md
	word := uint64(width)
	data, bss := md.Data(), md.Bss()
	if data.Address+data.Length < data.Address || bss.Address+bss.Length < bss.Address {
		return
	}
	parse := func(buf []byte, base uint64) bool {
		if len(buf) < (gc+3)*width {
			return false
		}
		read := func(i int) uint64 { return readPtr(buf, uint64(i)*word, width, order) }
		ptr := func(i int) uint64 { return k.ResolveDataPointer(read(i), base+uint64(i)*word) }
		if ptr(26) != data.Address || ptr(27) != data.Address+data.Length || ptr(gc+2) != md.Types().Address || ptr(28) != bss.Address {
			return false
		}
		r := RuntimeData{Data: data.Address, Edata: data.Address + data.Length, BSS: bss.Address, Ebss: bss.Address + bss.Length, GCData: ptr(gc), GCBSS: ptr(gc + 1)}
		if initIndex != 0 && len(buf) >= (initIndex+3)*width && read(initIndex+1) == read(initIndex+2) {
			r.InitTasks, r.InitTasksLen = ptr(initIndex), read(initIndex+1)
		}
		// Go 1.25 and 1.26 can place types and strings in the same
		// section. The two words after types are etypes and rodata.
		if len(buf) >= (gc+5)*width && ptr(gc+4) == md.Types().Address && ptr(gc+3) == md.Types().Address+md.Types().Length {
			k.runtime.sharedROData = true
		}
		k.runtime.fields = r
		return true
	}
	// Locate firstmoduledata by the pcHeader pointer, validating against
	// independently parsed GoRE fields. Chained fixups can encode pcHeader.
	// Prefer the dedicated section introduced in Go 1.26. Avoid reading
	// multi-megabyte variable sections when moduledata has its own section.
	for _, name := range []string{".go.module", "__go_module __DATA", ".noptrdata", "__noptrdata __DATA", ".data", "memory.data"} {
		s := k.Sects.Sections[name]
		if s == nil {
			continue
		}
		length := min(s.FileSize, s.Size)
		if s.VirtualSection {
			length = s.Size
		}
		if length == 0 || s.Addr+length < s.Addr {
			continue
		}
		const block = 1 << 20
		for start := uint64(0); start < length; start += block {
			buf, e := k.Wrapper.ReadAddr(s.Addr+start, min(length-start, block+64*word))
			if e != nil {
				break
			}
			for off := uint64(0); off < block && off+word <= uint64(len(buf)); off += word {
				base := s.Addr + start + off
				if (off == 0 && start == 0) || k.ResolveDataPointer(readPtr(buf, off, width, order), base) == k.PClnTabAddr {
					if parse(buf[off:], base) {
						r := k.runtime.fields
						k.runtime.mask = k.readGCProgram(r.GCData, data.Length/word, true)
						k.readGCProgram(r.GCBSS, bss.Length/word, false)
						return
					}
				}
			}
		}
	}
}

func (k *KnownInfo) readGCProgram(addr, words uint64, expand bool) []byte {
	if addr == 0 || words == 0 || (expand && words > 32<<20) {
		return nil
	}
	for _, s := range k.Sects.DataSectionsCache {
		if addr < s.Addr || addr-s.Addr >= s.Size {
			continue
		}
		n := min(s.Size-(addr-s.Addr), uint64(8<<20), k.Size)
		if words < n/2 {
			n = min(n, words*2+1)
		}
		// Usually a few KiB. Retry with larger windows only on incomplete input.
		for length := min(n, uint64(4096)); length > 0; length = min(n, length*2) {
			buf, err := k.Wrapper.ReadAddr(addr, length)
			if err != nil {
				return nil
			}
			mask, used := decodeGCProgram(buf, words, expand)
			if used != 0 {
				k.RecognizeData(addr, uint64(used), "gc_program")
				return mask
			}
			if length == n {
				break
			}
		}
		break
	}
	return nil
}

// decodeGCProgram follows cmd/internal/gcprog. Validate the entire output
// size before allocating a mask. For BSS we only need the encoded extent.
func decodeGCProgram(buf []byte, words uint64, expand bool) ([]byte, int) {
	var mask []byte
	for {
		var count uint64
		offset := 0
		for {
			if offset >= len(buf) {
				return nil, 0
			}
			op := buf[offset]
			offset++
			if op == 0 {
				break
			}
			n := uint64(op & 127)
			if op < 128 {
				size := int((n + 7) / 8)
				if n > words-count || size > len(buf)-offset {
					return nil, 0
				}
				if mask != nil {
					for i := range n {
						mask[count+i] = buf[offset+int(i/8)] >> (i % 8) & 1
					}
				}
				count += n
				offset += size
				continue
			}
			if n == 0 {
				width, used := binary.Uvarint(buf[offset:])
				if used <= 0 {
					return nil, 0
				}
				n = width
				offset += used
			}
			times, used := binary.Uvarint(buf[offset:])
			if used <= 0 || n == 0 || n > count || times == 0 || times > (words-count)/n {
				return nil, 0
			}
			offset += used
			end := count + times*n
			if mask != nil {
				for at := count; at < end; {
					at += uint64(copy(mask[at:end], mask[count-n:at]))
				}
			}
			count = end
		}
		if count != words {
			return nil, 0
		}
		if !expand || mask != nil {
			return mask, offset
		}
		if words > 32<<20 {
			return nil, 0
		}
		mask = make([]byte, words)
	}
}
