package disasm

// interior adds a constant to a checked element address. The compiler may
// materialize a field address instead of folding it into the load:
//
//	LEAQ table(SB), R13; LEAQ (R13)(R12*4), R12; LEAQ 2(R12), R12; MOVWLZX (R12), R12
//
// The result stays exact only inside the element. A constant added to a bare
// index, or one reaching another element, may belong to a different table or
// to an index such as i+1, so that value is mixed.
func (v boundsValue) interior(n uint64) boundsValue {
	n += uint64(v.offset) // may wrap: a negative constant undoes an earlier one
	if v.mixed || v.addr == 0 || v.stride == 0 || n >= v.stride {
		v.mixed, v.offset = true, 0
		return v
	}
	v.offset = uint8(n) // step limits strides to 64
	return v
}

// direct rewrites an access through an interior pointer as the equivalent
// displacement from its element, which then has to pass the ordinary checks.
// An access that leaves the element is no evidence for the table.
func (v boundsValue) direct(in boundsInst) (boundsValue, boundsInst) {
	if v.offset == 0 || v.mixed {
		return v, in
	}
	disp := in.disp + int64(v.offset)
	if in.width == 0 || disp < 0 || uint64(disp)+uint64(in.width) > v.stride {
		v.mixed = true
	} else {
		in.disp = disp
	}
	v.offset = 0
	return v, in
}
