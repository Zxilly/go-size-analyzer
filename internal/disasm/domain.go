package disasm

import (
	"slices"

	"golang.org/x/arch/x86/x86asm"
)

const (
	domainStride     = 24  // size of a slice header
	domainCount      = 256 // values of a byte
	domainWindow     = 96  // instructions followed on each side of the scaling
	domainCandidates = 256 // scalings examined in one function
)

const (
	domainNext   uint8 = iota // falls through
	domainBranch              // conditional direct branch
	domainJump                // unconditional direct jump
	domainCall
	domainEnd // return, trap or indirect jump
)

// domainOp is one instruction found by the linear pass over a candidate
// function. Operands are decoded again, only for the instructions followed.
type domainOp struct {
	off, target int
	from        int32 // the only direct branch leading here, one-based
	many        bool  // more than one direct branch leads here
	flow        uint8
}

// domainUses has room for every operand of an instruction.
type domainUses [len(x86asm.Args{})]uint8

// domainInst adds to boundsInst what the bounds matcher does not need.
type domainInst struct {
	boundsInst
	uses     domainUses // registers read other than for addressing
	bits     uint8      // width of the result of a move or shift; zero means 64
	subtract bool
	byteLoad bool // zero-extended byte loaded from outside the stack frame
}

// domainValue is an unknown value (zero), a static address, a multiple of the
// loaded byte, or the address of a table element selected by that byte.
type domainValue struct {
	addr, stride uint64
	negative     bool
}

var domainBuffers opBuffer[domainOp]

type domainFunc struct {
	code []byte
	pc   uint64
	arch string
	ops  []domainOp
}

// DomainReferences finds static tables of slices indexed by a byte without a
// bounds check. The compiler removes the check only if every possible index is
// in range. If nothing on some control flow path from the load of the byte to
// the table examines the byte, all 256 values are possible on that path, so
// the table has at least 256 elements. The result covers exactly those.
//
// A comparison may have proven a smaller range, so any use of the byte other
// than scaling it is rejected. So is a byte restored from the stack, because it
// may have been compared before it was saved. The instructions cannot
// distinguish a byte from a bool converted to an integer. The caller must
// therefore validate the contents of the table.
func DomainReferences(code []byte, pc uint64, arch string) []PossibleStr {
	return scanDomainTables(code, pc, arch, nil)
}

type pointerTableFunc func(PossibleStr, uint64) []PossibleStr

func scanDomainTables(code []byte, pc uint64, arch string, expand pointerTableFunc) []PossibleStr {
	if len(code) < 20 || len(code) > 128<<10 || pc+uint64(len(code)) < pc {
		return nil
	}
	f := domainFunc{code: code, pc: pc, arch: arch}
	var decode func([]domainOp, []byte) []domainOp
	switch arch {
	case "amd64":
		if !domainCandidateX86(code) {
			return nil
		}
		decode = domainFlowX86
	case "arm64":
		if !domainCandidateARM(code) {
			return nil
		}
		decode = domainFlowARM
	default:
		return nil
	}
	buf := domainBuffers.get()
	f.ops = decode(reserveOps(*buf, code), code)
	f.link()
	var refs []PossibleStr
	var loads []uint64
	tried := 0
	for i, op := range f.ops {
		if !f.triples(op.off) {
			continue
		}
		if tried++; tried > domainCandidates {
			break
		}
		if ref, paired := f.table(i); ref.Size != 0 {
			ref.Check = CheckSliceTable
			if expand != nil {
				if paired {
					loads = append(loads, ref.PC)
				} else {
					loads = append(loads, 0)
				}
			}
			refs = append(refs, ref)
		}
	}
	domainBuffers.put(buf, f.ops)
	if len(loads) != 0 {
		for i, size := range tracePointerReads(code, pc, arch, loads) {
			if size != 0 && loads[i] != 0 {
				refs = append(refs, expand(refs[i], size)...)
			}
		}
	}
	return refs
}

// link records the direct branches leading to each instruction.
func (f *domainFunc) link() {
	for i, op := range f.ops {
		if op.flow != domainBranch && op.flow != domainJump {
			continue
		}
		k, ok := slices.BinarySearchFunc(f.ops, op.target, func(o domainOp, off int) int { return o.off - off })
		if !ok {
			continue
		}
		if f.ops[k].from != 0 {
			f.ops[k].many = true
		}
		f.ops[k].from = int32(i + 1)
	}
}

// previous returns the only known predecessor of an instruction.
func (f *domainFunc) previous(i int) (int, bool) {
	op := f.ops[i]
	falls := i > 0 && f.ops[i-1].flow != domainJump && f.ops[i-1].flow != domainEnd
	switch {
	case op.many || falls && op.from != 0:
		return 0, false
	case falls:
		return i - 1, true
	}
	return int(op.from) - 1, op.from != 0
}

func (f *domainFunc) triples(off int) bool {
	if f.arch == "amd64" {
		return domainTripleX86(f.code[off:])
	}
	return domainTripleARM(arrayLE.Uint32(f.code[off:]))
}

func (f *domainFunc) decode(i int) domainInst {
	off := f.ops[i].off
	if f.arch == "amd64" {
		return domainDecodeX86(f.code[off:], f.pc+uint64(off))
	}
	return domainDecodeARM(arrayLE.Uint32(f.code[off:]), f.pc+uint64(off))
}

// table follows the index multiplied by three at ops[i] back to the load of a
// byte, then evaluates that path and the rest of the block.
// The second result identifies adjacent pointer and length loads (or one LDP)
// proven to access the same element. Other layouts still yield the root.
func (f *domainFunc) table(i int) (PossibleStr, bool) {
	in := f.decode(i)
	reg := in.src
	if in.kind != boundsAdd || reg == 0 || reg != in.other {
		return PossibleStr{}, false
	}
	path := []int{i}
	for at := i; ; {
		prev, ok := f.previous(at)
		if !ok || len(path) > domainWindow {
			return PossibleStr{}, false
		}
		at = prev
		if in = f.decode(at); in.kind == boundsReject || f.ops[at].flow == domainCall {
			return PossibleStr{}, false
		}
		if in.byteLoad && in.dst == reg {
			break
		}
		path = append(path, at)
		if in.pair == reg || in.writeback && in.base == reg {
			return PossibleStr{}, false
		}
		if in.dst != reg {
			continue
		}
		if in.kind != boundsMove && in.kind != boundsShift || in.src == 0 {
			return PossibleStr{}, false
		}
		reg = in.src
	}
	first := -1
	var t domainTrace
	t.regs[reg].stride = 1
	for _, at := range slices.Backward(path) {
		if !t.step(f.decode(at)) {
			return PossibleStr{}, false
		}
	}
	// The element must be read in the block that computes its address.
	for at := i + 1; at < len(f.ops) && at-i <= domainWindow; at++ {
		if op := f.ops[at]; op.flow != domainNext || op.from != 0 || !t.step(f.decode(at)) {
			break
		}
		if t.base != 0 && t.pc == 0 {
			first = at
			t.pc = f.pc + uint64(f.ops[at].off)
		}
		if t.mask&3 == 3 { // pointer and length
			size := uint64(domainStride * domainCount)
			if t.base%8 != 0 || t.base+size <= t.base {
				break
			}
			return PossibleStr{Addr: t.base, Size: size, Array: true, PC: t.pc}, first >= 0 && at-first <= 1
		}
	}
	return PossibleStr{}, false
}

type domainTrace struct {
	regs     [32]domainValue
	base, pc uint64
	mask     uint8 // words of the element loaded so far
}

func domainSum(a, b domainValue, scale uint64) (domainValue, bool) {
	if a.negative || b.negative {
		return domainValue{}, false
	}
	if a.stride == 0 && b.stride == 0 {
		return domainValue{}, true
	}
	known := a != domainValue{} && b != domainValue{}
	if !known || a.addr != 0 && b.addr != 0 || b.addr != 0 && scale != 1 {
		return domainValue{}, false
	}
	return domainValue{addr: a.addr + b.addr, stride: a.stride + b.stride*scale}, true
}

// step evaluates one instruction. It fails if the byte, or a value computed
// from it, is used for anything but selecting an element of a single table.
func (t *domainTrace) step(in domainInst) bool {
	if in.mem && !t.access(in) {
		return false
	}
	a, b := t.regs[in.src], t.regs[in.other]
	if (a.negative || b.negative) && !in.subtract {
		return false
	}
	var v domainValue
	ok := true
	switch in.kind {
	case boundsReject:
		return false
	case boundsMove, boundsShift:
		if in.bits != 0 && a.stride*(domainCount-1)>>in.bits != 0 || a.addr != 0 && a.stride != 0 && (in.bits != 0 || in.kind == boundsShift) {
			return false
		}
		v = a
		if in.kind == boundsShift {
			v.stride *= uint64(in.scale)
		}
		if a.stride == 0 && (in.bits != 0 || in.kind == boundsShift) {
			v = domainValue{}
		}
	case boundsAddress:
		v.addr = in.imm
	case boundsOffset:
		ok = a.stride == 0 || in.imm == 0
		if v = a; a.addr != 0 {
			v.addr += in.imm
		}
	case boundsAdd:
		switch {
		case !in.subtract:
			v, ok = domainSum(a, b, uint64(in.scale))
		case in.scale == 4 && in.src == in.other && a == (domainValue{stride: 1}):
			v = domainValue{stride: 3, negative: true}
		case in.scale == 8 && a.addr != 0 && a.stride == 0 && b == (domainValue{stride: 3, negative: true}):
			v = domainValue{addr: a.addr, stride: domainStride}
		default:
			ok = a.stride == 0 && b.stride == 0
		}
		ok = ok && (v.stride == 0 || in.imm == 0)
	default:
		for _, r := range in.uses {
			if t.regs[r].stride != 0 {
				return false
			}
		}
	}
	if !ok || v.stride > domainStride {
		return false
	}
	if in.writeback {
		t.regs[in.base] = domainValue{}
	}
	t.regs[in.dst], t.regs[in.pair] = v, domainValue{}
	t.regs[0] = domainValue{} // absent registers are always unknown
	return true
}

func (t *domainTrace) access(in domainInst) bool {
	v := t.regs[in.base]
	if in.index != 0 {
		var ok bool
		if v, ok = domainSum(v, t.regs[in.index], uint64(in.times)); !ok {
			return false
		}
	}
	if v.stride == 0 {
		return true
	}
	if v.addr == 0 || v.stride != domainStride || t.base != 0 && t.base != v.addr {
		return false
	}
	if !in.load || in.opaque || in.writeback || in.disp < 0 || in.disp%8 != 0 || in.width != 8 && in.width != 16 || in.disp+int64(in.width) > domainStride {
		return false
	}
	t.base = v.addr
	t.mask |= (1<<(in.width/8) - 1) << (in.disp / 8)
	return true
}
