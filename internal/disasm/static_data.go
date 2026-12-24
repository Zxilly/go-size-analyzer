package disasm

import "encoding/binary"

// SetSliceChecks enables loop-based slice recovery. The cheap header test
// also filters instruction candidates before control-flow analysis.
func (e *Extractor) SetSliceChecks(header func(uint64) bool, backing func(uint64, uint64) bool) {
	e.sliceHeader, e.sliceBacking = header, backing
}

// A valid backing array must fit at least one byte per element. Reject empty
// or uninitialized headers here, then check the true stride after tracing.
func (e *Extractor) possibleSlice(addr uint64) bool {
	if !e.sliceHeader(addr) {
		return false
	}
	_, ok := e.resolveSlice(PossibleStr{Addr: addr, Size: 1, Array: true})
	return ok
}

// SetRuntimeCalls supplies the known entry points used to verify compiler
// lowering patterns. The maps and resolver are immutable during extraction.
func (e *Extractor) SetRuntimeCalls(calls map[uint64]string, resolve func(uint64, uint64) uint64) {
	e.runtimeCalls = calls
	e.resolvePointer = resolve
}

// resolveSlice verifies that the length loaded for the bounds check agrees
// with an initialized slice header. Element stride comes from indexed loads.
// Only amd64 and arm64 feed this path.
func (e *Extractor) resolveSlice(a PossibleStr) (PossibleStr, bool) {
	if e.raw == nil || e.resolvePointer == nil || e.dataCheck == nil || a.Size == 0 || a.Addr%8 != 0 || a.Addr+24 < a.Addr || !e.dataCheck(a.Addr, 24) {
		return PossibleStr{}, false
	}
	buf, err := e.raw.ReadAddr(a.Addr, 24)
	if err != nil || len(buf) != 24 {
		return PossibleStr{}, false
	}
	u := binary.LittleEndian.Uint64
	count := u(buf[8:])
	if count == 0 || count != u(buf[16:]) || count > e.size/a.Size {
		return PossibleStr{}, false
	}
	a.Addr = e.resolvePointer(u(buf), a.Addr)
	a.Size *= count
	a.Header = false
	return a, a.Addr != 0 && e.ValidateReference(a)
}

// VisitArrayStrings follows the compiler's string-key table, including
// binary strings. Check the entire array before publishing any references.
func (e *Extractor) VisitArrayStrings(a PossibleStr, visit func(uint64, uint64)) {
	if e.raw == nil || e.resolvePointer == nil || !a.Array || !a.StringElements || a.Size%16 != 0 || a.Size > 1<<20 || !e.ValidateReference(a) {
		return
	}
	buf, err := e.raw.ReadAddr(a.Addr, a.Size)
	if err != nil || uint64(len(buf)) != a.Size {
		return
	}
	u := binary.LittleEndian.Uint64
	strings := make([][2]uint64, 0, len(buf)/16)
	for i := 0; i < len(buf); i += 16 {
		length := u(buf[i+8:])
		if length == 0 {
			continue
		}
		ptr := e.resolvePointer(u(buf[i:]), a.Addr+uint64(i))
		if ptr == 0 || ptr+length < ptr || length > e.size || !e.dataCheck(ptr, length) {
			return
		}
		strings = append(strings, [2]uint64{ptr, length})
	}
	for _, s := range strings {
		visit(s[0], s[1])
	}
}
