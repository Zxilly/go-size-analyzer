package disasm

import "slices"

const (
	boundsWindow = 48      // instructions followed after one bounds check
	boundsCount  = 1 << 24 // elements in a fixed-size array
	boundsSize   = 1 << 30 // bytes in a fixed-size array
)

// boundsInst is the effect of one instruction on the registers followed after
// a bounds check. Registers use one-based indices; zero means absent.
type boundsInst struct {
	imm                       uint64 // address or addend
	disp                      int64  // memory displacement
	kind, dst, pair           uint8
	src, other, third, scale  uint8
	base, index, times, width uint8
	mem, load                 bool
	opaque                    bool // memory address has a part that is not modeled
	writeback                 bool // memory base register also changes
}

const (
	boundsReject  uint8 = iota // not modeled: give up
	boundsEnd                  // control flow: the block is complete
	boundsOther                // dst depends on src, other and third in some way
	boundsMove                 // dst = src
	boundsAddress              // dst = imm
	boundsOffset               // dst = src + imm
	boundsAdd                  // dst = src + other*scale + imm
	boundsShift                // dst = src * scale
	boundsSub                  // dst = src - other*scale
)

// boundsValue is a static address, a multiple of the checked index, or their
// sum. A mixed value involves one of them in a way that is no longer exact.
type boundsValue struct {
	addr, stride uint64
	mixed        bool
	negative     uint8 // magnitude of a negated index, usable only by SUB
	offset       uint8 // constant position inside the indexed element
}

func (v boundsValue) tracked() bool { return v != boundsValue{} }

type boundsTrace struct {
	word         bool   // unsigned guard on a zero-extended uint16 load
	align        uint64 // largest aligned field load
	pc           uint64 // first indexed load, for the inlining table
	regs         [32]boundsValue
	base, stride uint64 // the table indexed by the checked register
	mask         uint64 // element bytes loaded so far
	foreign      uint64 // a static table indexed by some other register
}

// boundsArray finds the fixed-size array guarded by the comparison at ops[i].
// The check itself only gives the number of elements, so the block following
// it must read a whole element of a static table at the checked index. The
// compiler can drop the check of a second, shorter array once the index passed
// the first check (a[i%5]+b[i%5]), therefore no other table may be indexed in
// the block. The caller has verified the panic call and marked the joins.
func boundsArray(ops []arrayOp, i int, code []byte, pc uint64, arch string) (PossibleStr, bool) {
	count, ok := boundsLimit(ops, i)
	if !ok || ops[i+1].kind != arrayHS || count < 2 || count > boundsCount || ops[i].base == 0 || ops[i].base >= 32 || ops[i+1].join {
		return PossibleStr{}, false
	}
	var t boundsTrace
	if ops[i].kind == arrayCmpWord {
		if i == 0 || ops[i].join || count > 65535 || ops[i+1].addr <= ops[i+2].pc || ops[i+1].addr-pc >= uint64(len(code)) {
			return PossibleStr{}, false
		}
		source := wordIndex(ops, i, code, pc, arch)
		if source == 0 {
			return PossibleStr{}, false
		}
		t.word = true
		t.regs[source].stride = 1
	}
	t.regs[ops[i].base].stride = 1
	if arch == "arm64" && i > 0 && !ops[i].join && ops[i].kind == arrayCmpN {
		// Go 1.25 can check a copy, then use the original register to
		// read another field. Track both until their respective writes.
		prev := boundsDecodeARM(arrayLE.Uint32(code[ops[i].pc-pc-4:]), ops[i].pc-4)
		if prev.kind == boundsMove && prev.dst == ops[i].base && prev.src != 0 {
			t.regs[prev.src].stride = 1
		}
	}
	at := ops[i+2].pc
	for next, n := i+2, 0; n < boundsWindow; n++ {
		for next < len(ops) && ops[next].pc < at {
			next++
		}
		if at-pc >= uint64(len(code)) {
			return PossibleStr{}, false
		}
		if next < len(ops) && ops[next].pc == at && ops[next].join {
			return t.result(count)
		}
		inst, size := boundsDecode(code[at-pc:], at, arch)
		if arch == "arm64" && inst.kind == boundsOther && (t.regs[inst.other].negative != 0 ||
			inst.src == inst.other && t.regs[inst.src].stride == 1) {
			word := arrayLE.Uint32(code[at-pc:])
			if word&0xffe00000 == 0xcb000000 && word>>10&63 <= 6 {
				inst.kind, inst.scale = boundsSub, 1<<(word>>10&63)
			}
		}
		if arch == "arm64" && n == 0 && i > 0 && !ops[i].join && ops[i].kind == arrayCmpN {
			inst = boundsScaledIndexARM(code, pc, ops[i], at, inst)
		}
		if arch == "arm64" && inst.kind == boundsOther && t.regs[inst.src] == (boundsValue{stride: 1}) {
			inst = boundedShiftARM(arrayLE.Uint32(code[at-pc:]), inst, count)
		}
		if inst.kind == boundsReject || !t.step(inst) {
			return PossibleStr{}, false
		}
		if t.mask != 0 && t.pc == 0 {
			t.pc = at
		}
		if inst.kind == boundsEnd {
			// In a binary search the second endpoint may only be read
			// when the key is >= the first. Follow just the taken edge to
			// its first load, with the register state at the branch.
			if arch == "arm64" && t.mask != 0 && t.mask != uint64(1)<<t.stride-1 &&
				next < len(ops) && ops[next].pc == at && ops[next].kind == arrayHS {
				target := ops[next].addr
				if target > at && target-at <= 4*boundsWindow && target-pc < uint64(len(code)) {
					load, _ := boundsDecode(code[target-pc:], target, arch)
					if load.mem && load.load && !t.access(load) {
						return PossibleStr{}, false
					}
				}
			}
			return t.result(count)
		}
		at += uint64(size)
	}
	return PossibleStr{}, false
}

func boundsDecode(code []byte, pc uint64, arch string) (boundsInst, int) {
	if arch == "amd64" {
		return boundsDecodeX86(code, pc)
	}
	if len(code) < 4 {
		return boundsInst{}, 0
	}
	return boundsDecodeARM(arrayLE.Uint32(code), pc), 4
}

// boundsLimit returns the constant compared with the index. On arm64 a large
// constant is in a register set earlier in the same straight-line code.
func boundsLimit(ops []arrayOp, i int) (uint64, bool) {
	cmp := ops[i]
	if cmp.kind == arrayCmpN || cmp.kind == arrayCmpWord {
		return cmp.addr, true
	}
	if cmp.kind != arrayCmp || cmp.index == 0 {
		return 0, false
	}
	for k := i; k > 0 && k > i-8 && !ops[k].join; k-- {
		op := ops[k-1]
		switch op.kind {
		case arrayStop, arrayJump, arrayCall:
			return 0, false
		case arrayConst:
			if op.dst == cmp.index {
				return op.addr, true
			}
		default:
			if op.dst == cmp.index || op.pair == cmp.index {
				return 0, false
			}
		}
	}
	return 0, false
}

func (t *boundsTrace) result(count uint64) (PossibleStr, bool) {
	if t.word && t.align > 1 && t.stride%t.align == 0 && t.base%t.align == 0 {
		// A final incomplete alignment unit after contiguous fields is
		// tail padding in the Go record.
		for n := uint64(1); n < t.align; n++ {
			if t.mask == uint64(1)<<(t.stride-n)-1 {
				t.mask = uint64(1)<<t.stride - 1
				break
			}
		}
	}
	size := count * t.stride
	ok := t.base != 0 && t.mask == uint64(1)<<t.stride-1 && (t.foreign == 0 || t.foreign == t.base) &&
		size <= boundsSize && t.base+size > t.base
	if !ok {
		return PossibleStr{}, false
	}
	return PossibleStr{Addr: t.base, Size: size, Array: true, PC: t.pc}, true
}

func (t *boundsTrace) step(in boundsInst) bool {
	if in.mem && !t.access(in) {
		return false
	}
	a, b := t.regs[in.src], t.regs[in.other]
	if in.kind != boundsSub && (a.negative != 0 || b.negative != 0) {
		return false
	}
	var v boundsValue
	switch in.kind {
	case boundsMove:
		v = a
	case boundsAddress:
		v.addr = in.imm
	case boundsOffset:
		v = a
		if a.stride != 0 && in.imm != 0 {
			v = a.interior(in.imm)
		} else if a.addr != 0 && !a.mixed {
			v.addr += in.imm
		}
	case boundsAdd:
		v = boundsSum(a, b, in.scale)
		if v.tracked() && in.imm != 0 {
			v = v.interior(in.imm)
		}
	case boundsShift:
		v = a
		if a.addr != 0 || a.mixed {
			v.mixed = true
		} else {
			v.stride *= uint64(in.scale)
		}
	case boundsSub:
		// Go 1.25 forms 6*i as -(i - 4*i)*2 on arm64.
		switch {
		case a == (boundsValue{stride: 1}) && a == b && in.scale > 1:
			v = boundsValue{negative: in.scale - 1}
		case a.addr != 0 && a == (boundsValue{addr: a.addr}) && b.negative != 0:
			v = boundsValue{addr: a.addr, stride: uint64(b.negative) * uint64(in.scale)}
		default:
			return false
		}
	case boundsOther:
		if c := t.regs[in.third]; a.tracked() || b.tracked() || c.tracked() {
			v = boundsValue{addr: max(a.addr, b.addr, c.addr), mixed: true}
		}
	default:
		return in.kind == boundsEnd
	}
	if v.stride > 64 {
		v = boundsValue{addr: v.addr, mixed: true}
	}
	if in.writeback && t.regs[in.base].tracked() {
		t.regs[in.base].mixed = true
	}
	t.regs[in.dst] = v
	if in.pair != 0 {
		t.regs[in.pair] = boundsValue{}
	}
	t.regs[0] = boundsValue{} // absent registers are always unknown
	return true
}

func boundsSum(a, b boundsValue, scale uint8) boundsValue {
	if a.addr == 0 && scale == 1 {
		a, b = b, a
	}
	if !a.tracked() && !b.tracked() {
		return boundsValue{}
	}
	if a.mixed || b.mixed || a.offset != 0 || b.addr != 0 || !a.tracked() || !b.tracked() {
		return boundsValue{addr: max(a.addr, b.addr), mixed: true}
	}
	return boundsValue{addr: a.addr, stride: a.stride + b.stride*uint64(scale)}
}

// access reports whether a memory operand is compatible with a single table.
func (t *boundsTrace) access(in boundsInst) bool {
	v := t.regs[in.base]
	if v.negative != 0 || t.regs[in.index].negative != 0 {
		return false
	}
	if in.index != 0 {
		v = boundsSum(v, t.regs[in.index], in.times)
	}
	if in.opaque && v.tracked() {
		v.mixed = true
	}
	v, in = v.direct(in)
	switch {
	case !v.tracked(), !v.mixed && v.addr != 0 && v.stride == 0:
		return true // unrelated memory or a static scalar
	case v.addr == 0:
		return false // the index selects an element elsewhere
	case v.mixed:
		if t.foreign != 0 && t.foreign != v.addr {
			return false
		}
		t.foreign = v.addr
		return true
	}
	if t.base == 0 {
		t.base, t.stride = v.addr, v.stride
	}
	switch v.stride {
	case 1, 2, 3, 4, 6, 8, 12, 16, 24:
	default:
		return false
	}
	if t.base != v.addr || t.stride != v.stride || in.width == 0 || in.disp < 0 || uint64(in.disp)+uint64(in.width) > v.stride {
		return false
	}
	if in.load {
		if in.disp%int64(in.width) == 0 {
			t.align = max(t.align, uint64(in.width))
		}
		t.mask |= (uint64(1)<<in.width - 1) << uint64(in.disp)
	}
	return true
}

// arrayOpAt finds the instruction starting at pc.
func arrayOpAt(ops []arrayOp, pc uint64) (int, bool) {
	return slices.BinarySearchFunc(ops, pc, func(op arrayOp, pc uint64) int {
		switch {
		case op.pc < pc:
			return -1
		case op.pc > pc:
			return 1
		}
		return 0
	})
}

// markJoins marks the instructions reached by a direct branch. Code after one
// is not necessarily dominated by the bounds check before it.
func markJoins(ops []arrayOp) {
	for _, op := range ops {
		if !op.branch {
			continue
		}
		if i, ok := arrayOpAt(ops, op.addr); ok {
			ops[i].join = true
		}
	}
}

// appendBounds skips the repeats of a table indexed several times in a row.
func appendBounds(refs []PossibleStr, ref PossibleStr) []PossibleStr {
	if slices.Contains(refs[max(len(refs)-16, 0):], ref) {
		return refs
	}
	return append(refs, ref)
}
