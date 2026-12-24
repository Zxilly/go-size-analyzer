package disasm

// nativeScan holds one region's input and ordered output. All mutable state
// belongs to the scan so the same Extractor can serve concurrent functions.
type nativeScan struct {
	e    *Extractor
	code []byte
	pc   uint64
	refs []PossibleStr
}

// Both native architectures run the same passes. Keep intermediate evidence
// separate from the output: later passes need the original candidate addresses.
func (s *nativeScan) run(whole bool) []PossibleStr {
	e := s.e
	s.directReferences()
	var substrings []PossibleStr
	if len(e.runtimeCalls) != 0 {
		substrings = s.runtimeReferences()
	}
	// Byte-indexed tables and masked arguments need no runtime helper calls.
	s.refs = append(s.refs, scanDomainTables(s.code, s.pc, e.goarch, e.pointerTable)...)
	arrays := s.arrayReferences(substrings, whole)
	if e.sliceHeader != nil && e.sliceBacking != nil {
		s.sliceReads(arrays)
	}
	return s.refs
}

func (s *nativeScan) directReferences() {
	e := s.e
	s.refs = e.Resolve(e.extractor(s.code, s.pc))
	if e.raw != nil {
		s.refs = append(s.refs, JumpReferences(s.code, s.pc, e.goarch, e.raw.ReadAddr, e.resolvePointer)...)
	}
	if lookup, ok := ScalarLookup(s.code, s.pc, e.goarch); ok {
		s.refs = append(s.refs, lookup)
	}
	s.refs = append(s.refs, CopyReferences(s.code, s.pc, e.goarch)...)
}

func (s *nativeScan) runtimeReferences() []PossibleStr {
	e := s.e
	s.refs = append(s.refs, DescriptorReferences(s.code, s.pc, e.goarch, e.runtimeCalls)...)
	substrings := SubstringReferences(s.code, s.pc, e.goarch, e.runtimeCalls)
	for _, ref := range substrings {
		if !ref.Array {
			ref.Check = CheckStringData
		}
		s.refs = append(s.refs, ref)
	}
	return substrings // compressed keys use the unmodified payload candidates
}

func (s *nativeScan) arrayReferences(substrings []PossibleStr, whole bool) []PossibleStr {
	e := s.e
	arrays := scanArrayReferences(s.code, s.pc, e.goarch, e.runtimeCalls, e, substrings, whole)
	for _, a := range arrays {
		if a.Header {
			var ok bool
			a, ok = e.resolveSlice(a)
			if !ok {
				continue
			}
		}
		if e.ValidateReference(a) {
			s.refs = append(s.refs, a)
		}
	}
	return arrays
}

func (s *nativeScan) sliceReads(arrays []PossibleStr) {
	e := s.e
nextHeader:
	for _, candidate := range traceSliceReads(s.code, s.pc, e.goarch, e.runtimeCalls, e.possibleSlice) {
		// Match the original header even if its backing array failed validation.
		for _, a := range arrays {
			if a.Header && a.Addr == candidate.Addr {
				continue nextHeader
			}
		}
		if !e.sliceHeader(candidate.Addr) {
			continue
		}
		if a, ok := e.resolveSlice(candidate); ok && e.sliceBacking(a.Addr, a.Size) {
			s.refs = append(s.refs, a)
		}
	}
}
