package entity

import (
	"cmp"
	"slices"
)

type FuncType = string

const (
	FuncTypeFunction FuncType = "function"
	FuncTypeMethod   FuncType = "method"
)

type Function struct {
	Name     string    `json:"name"`
	FullName string    `json:"full_name,omitempty"` // unnormalized linker/DWARF name, stable across address changes
	Addr     uint64    `json:"addr"`
	CodeSize uint64    `json:"code_size"`
	Type     FuncType  `json:"type"`
	Receiver string    `json:"receiver"`         // only for methods
	Ranges   []AddrPos `json:"ranges,omitempty"` // non-contiguous DWARF code ranges

	PclnSize     PclnSymbolSize `json:"pcln_size"`
	PclnRanges   []AddrPos      `json:"-"`
	PclnFileSize *uint64        `json:"pcln_bytes,omitempty"`
	Wasm         bool           `json:"-"`
	Source       AddrSourceType `json:"-"`
	pclnBytes    uint64

	// References are a separate file-range union, not part of Size or deletion savings.
	// Nil means instruction reference analysis was unavailable or disabled.
	ReferencedBytes        *uint64            `json:"referenced_bytes,omitempty"`
	ReferenceEvidence      []FunctionEvidence `json:"reference_evidence,omitempty"`
	ReferenceEvidenceCount int                `json:"reference_evidence_count,omitzero"`

	disasm              AddrSpace
	codeEvidence        AddrSpace
	textEvidenceChecked bool
	omitBaseRange       bool // after rejection only validated ranges can supply code
	referenceScanKnown  bool
	referencesScanned   bool
	pkg                 *Package
}

// Package returns the package whose code contains the function.
func (f *Function) Package() *Package { return f.pkg }

func (f *Function) CodeRegions(yield func(AddrPos) bool) {
	if len(f.Ranges) == 0 {
		if !f.omitBaseRange {
			yield(AddrPos{Addr: f.Addr, Size: f.CodeSize, Type: AddrTypeText})
		}
		return
	}
	for _, r := range f.Ranges {
		if !yield(r) {
			return
		}
	}
}

// MergeCodeRanges extends the regions available to instruction analysis without
// changing the original entry point or reported code size.
func (f *Function) MergeCodeRanges(ranges []AddrPos) {
	if len(ranges) == 0 {
		return
	}
	base := AddrPos{Addr: f.Addr, Size: f.CodeSize, Type: AddrTypeText}
	combined := make([]AddrPos, 0, len(f.Ranges)+len(ranges)+1)
	combined = append(combined, f.Ranges...)
	if len(combined) == 0 && !f.omitBaseRange && base.Size > 0 {
		combined = append(combined, base)
	}
	combined = append(combined, ranges...)
	slices.SortFunc(combined, func(a, b AddrPos) int {
		if n := cmp.Compare(a.Addr, b.Addr); n != 0 {
			return n
		}
		return cmp.Compare(a.Size, b.Size)
	})
	merged := combined[:0]
	for _, r := range combined {
		if r.Size == 0 || r.Size > ^uint64(0)-r.Addr {
			continue
		}
		r.Type = AddrTypeText
		if len(merged) > 0 {
			last := &merged[len(merged)-1]
			if r.Addr <= last.Addr+last.Size {
				last.Size = max(last.Addr+last.Size, r.Addr+r.Size) - last.Addr
				continue
			}
		}
		merged = append(merged, r)
	}
	if len(merged) == 1 && merged[0] == base {
		f.Ranges = nil
		f.omitBaseRange = false
	} else if len(merged) > 0 {
		f.Ranges = merged
	}
}

func (f *Function) Init() {
	f.disasm = make(AddrSpace)
	f.codeEvidence = make(AddrSpace)
}

func (f *Function) Size() uint64 {
	return f.CodeSize + f.PclnBytes()
}

func (f *Function) PclnBytes() uint64 {
	if f.PclnFileSize != nil {
		return *f.PclnFileSize
	}
	if f.PclnRanges != nil {
		return f.pclnBytes
	}
	return f.PclnSize.Size()
}

func (f *Function) SetPclnRanges(ranges []AddrPos) {
	sorted := slices.Clone(ranges)
	slices.SortFunc(sorted, func(a, b AddrPos) int { return cmp.Compare(a.Addr, b.Addr) })
	merged := sorted[:0]
	for _, r := range sorted {
		if len(merged) > 0 && r.Addr < merged[len(merged)-1].Addr+merged[len(merged)-1].Size {
			last := &merged[len(merged)-1]
			last.Size = max(last.Addr+last.Size, r.Addr+r.Size) - last.Addr
		} else {
			merged = append(merged, r)
		}
	}
	f.PclnRanges = merged
	f.pclnBytes = 0
	var end uint64
	for _, r := range merged {
		if next := r.Addr + r.Size; next > end {
			f.pclnBytes += next - max(end, r.Addr)
			end = next
		}
	}
	n := f.pclnBytes
	f.PclnFileSize = &n
}
