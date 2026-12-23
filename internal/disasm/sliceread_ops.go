package disasm

import (
	"cmp"
	"slices"

	"golang.org/x/arch/x86/x86asm"
)

// below records that index is less than length, if length is the second word
// of a static header. Signed comparisons qualify too: the element width does
// not depend on the sign of the index.
func (s *sliceState) below(t *sliceTracker, index, length sliceValue) {
	n, scale, ok := length.single()
	if !s.compared || len(s.guards) >= maxSliceGuards || !ok || scale != 1 || length.c != 0 || t.origins[n].kind != sliceStatic {
		return
	}
	if i, scale, ok := index.single(); ok {
		// Clip the slice so that states sharing a prefix stay independent.
		s.guards = append(slices.Clip(s.guards), sliceGuard{t.origins[n], i, scale, index.c})
	}
}

func (r *sliceReader) references() []PossibleStr {
	strides := make(map[uint64]uint64)
	add := func(a SliceAccess, index uint32) {
		if a.Param || a.Offset < minStaticAddr || a.Offset%8 != 0 || r.t.scaled[index] {
			return
		}
		if old, ok := strides[a.Offset]; ok && old != a.Stride {
			a.Stride = 0
		}
		strides[a.Offset] = a.Stride
	}
	for a, index := range r.t.accesses {
		add(a, index)
	}
	for _, a := range r.t.repeated {
		add(a.access, a.index)
	}
	r.ranges(add)
	var refs []PossibleStr
	for header, stride := range strides {
		if stride != 0 {
			refs = append(refs, PossibleStr{Addr: header, Size: stride, Header: true, Array: true})
		}
	}
	slices.SortFunc(refs, func(a, b PossibleStr) int { return cmp.Compare(a.Addr, b.Addr) })
	return refs
}

type sliceReadCond uint8

const (
	sliceReadOther sliceReadCond = iota
	sliceReadLess
	sliceReadGreaterEqual
	sliceReadGreater
	sliceReadLessEqual
)

func sliceReadConditionX86(code []byte) sliceReadCond {
	var inst x86asm.Inst
	if !decodeX86(&inst, code) {
		return sliceReadOther
	}
	switch inst.Op {
	case x86asm.JL, x86asm.JB:
		return sliceReadLess
	case x86asm.JGE, x86asm.JAE:
		return sliceReadGreaterEqual
	case x86asm.JG, x86asm.JA:
		return sliceReadGreater
	case x86asm.JLE, x86asm.JBE:
		return sliceReadLessEqual
	default:
		return sliceReadOther
	}
}

func sliceReadConditionA64(code []byte) sliceReadCond {
	ins := arrayLE.Uint32(code)
	if ins&0xff000010 != 0x54000000 { // B.cond
		return sliceReadOther
	}
	switch ins & 15 {
	case 3, 11: // LO, LT
		return sliceReadLess
	case 2, 10: // HS, GE
		return sliceReadGreaterEqual
	case 8, 12: // HI, GT
		return sliceReadGreater
	case 9, 13: // LS, LE
		return sliceReadLessEqual
	default:
		return sliceReadOther
	}
}
