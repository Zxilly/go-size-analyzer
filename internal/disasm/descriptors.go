package disasm

import (
	"slices"
	"sort"
	"strings"
	"sync"
)

// RuntimeHelper identifies the ABI layout of an unresolved instruction
// reference. A small tag keeps PossibleStr pointer-free in the hot path.
type RuntimeHelper uint8

const (
	NoHelper RuntimeHelper = iota
	TypeAssert
	InterfaceSwitch
	WBMove
	TypedMemMove
)

func (h RuntimeHelper) String() string {
	switch h {
	case TypeAssert:
		return "typeAssert"
	case InterfaceSwitch:
		return "interfaceSwitch"
	case WBMove:
		return "wbMove"
	case TypedMemMove:
		return "typedmemmove"
	}
	return ""
}

func descriptorHelperKind(name string) RuntimeHelper {
	switch name {
	case "typeAssert":
		return TypeAssert
	case "interfaceSwitch":
		return InterfaceSwitch
	case "wbMove":
		return WBMove
	case "typedmemmove":
		return TypedMemMove
	}
	return NoHelper
}

const (
	descriptorCodeLimit = 256 << 10
	descriptorAll       = ^uint32(0)
)

// Scratch holds no pointers to the input. Like arrayBuffers, storage from an
// unusually large function is not kept.
var descriptorBuffers = sync.Pool{New: func() any { return new(descriptorFlow) }}

// DescriptorReferences finds static arguments of the runtime helpers that the
// compiler calls with a descriptor or a type:
//
//	typeAssert(s *abi.TypeAssert, t *_type)
//	interfaceSwitch(s *abi.InterfaceSwitch, t *_type)
//	wbMove(typ *_type, dst, src unsafe.Pointer)
//	typedmemmove(typ *abi.Type, dst, src unsafe.Pointer)
//
// Addr is the descriptor, or the destination of a move; TypeAddr is set for
// moves only. There is one result per call site. The caller must still check
// the descriptor or type contents and the extent of the destination.
//
// Arguments are read from ABIInternal registers, so the caller must only name
// helpers in binaries that use the register ABI. calls maps entry points to
// names without the "runtime." prefix. Besides the helpers it should name the
// panic functions and gcWriteBarrier1-8: a call to an unnamed function is
// assumed to return with every register clobbered, which only loses results.
//
// An argument is accepted when all known paths into the call supply the same
// static address. arm64 needs this rather than a look at the preceding
// instructions, because it materializes a descriptor before the inline cache
// lookup and moves it into R0 on the miss path. The targets of an indirect
// jump are not known here. A block reached only that way is rejected, but a
// table edge into a block that also has direct predecessors is not seen; the
// address found still reaches the call along a direct path.
func DescriptorReferences(code []byte, pc uint64, arch string, calls map[uint64]string) []PossibleStr {
	if len(calls) == 0 || !validDescriptorRange(code, pc) {
		return nil
	}
	const typeReg = 0 // RAX or R0
	var destReg uint8
	switch arch {
	case "amd64":
		if !descriptorCandidateX86(code, pc, calls) {
			return nil
		}
		destReg = 3 // RBX
	case "arm64":
		if !descriptorCandidateA64(code, pc, calls) {
			return nil
		}
		destReg = 1 // R1
	default:
		return nil
	}

	f := acquireDescriptorFlow()
	defer f.release()
	if !f.decodeAndLink(code, pc, arch, calls) {
		return nil
	}
	f.budget = 16*len(f.ops) + 1024
	var refs []PossibleStr
	for i := range f.ops {
		if f.ops[i].kind != descriptorHelper {
			continue
		}
		name := calls[f.ops[i].value]
		ref := PossibleStr{Helper: descriptorHelperKind(name)}
		var ok bool
		if ref.Addr, ok = f.resolve(i, typeReg); !ok {
			continue
		}
		if descriptorMove(name) {
			ref.TypeAddr = ref.Addr
			if ref.Addr, ok = f.resolve(i, destReg); !ok {
				continue
			}
		}
		refs = append(refs, ref)
	}
	return refs
}

func descriptorMove(name string) bool { return name == "wbMove" || name == "typedmemmove" }

func isDescriptorHelper(name string) bool {
	return descriptorHelperKind(name) != NoHelper
}

// descriptorNoReturn follows the compiler, which ends a block at these calls.
// The next instruction belongs to an unrelated block.
func descriptorNoReturn(name string) bool {
	switch name {
	case "gopanic", "throw", "block":
		return true
	}
	return (strings.HasPrefix(name, "panic") || strings.HasPrefix(name, "goPanic")) &&
		!strings.HasPrefix(name, "panicCheck")
}

func isWriteBarrier(name string) bool {
	n, ok := strings.CutPrefix(name, "gcWriteBarrier")
	return ok && len(n) == 1 && n[0] >= '1' && n[0] <= '8'
}

const (
	descriptorPlain   uint8 = iota // continues to the next instruction
	descriptorNop                  // the same, and may be padding
	descriptorAddress              // dst = value
	descriptorCopy                 // dst = src + value
	descriptorBranch               // may go to value
	descriptorJump                 // always goes to value
	descriptorCall                 // calls value
	descriptorHelper               // calls value, one of the wanted helpers
	descriptorStop                 // never continues
)

// writes has a bit for every general register that may change. It includes
// dst; a write without a known value is what makes a path fail.
type descriptorOp struct {
	value          uint64
	offset, writes uint32
	entry          uint32 // one plus the first edge into this instruction
	kind, dst, src uint8
}

// An edge is a direct branch. The first edge of each target also records the
// register last wanted there, which bounds the walk around loops.
type descriptorEdge struct {
	delta          uint64
	target, source uint32
	walk           uint32
	reg            uint8
}

type descriptorDemand struct {
	delta uint64
	op    int
	reg   uint8
}

type descriptorFlow struct {
	ops      []descriptorOp
	edges    []descriptorEdge
	pending  []descriptorDemand
	walk     uint32
	budget   int
	indirect bool
}

// Check the span before even the cheap candidate scans. Some passes accept
// empty ranges, so the minimum size is left to the caller.
func validDescriptorRange(code []byte, pc uint64) bool {
	return len(code) <= descriptorCodeLimit && pc+uint64(len(code)) >= pc
}

func (f *descriptorFlow) decode(code []byte, pc uint64, arch string) bool {
	switch arch {
	case "amd64":
		return descriptorDecodeX86(f, code, pc)
	case "arm64":
		return descriptorDecodeA64(f, code, pc)
	default:
		return false
	}
}

// A missed instruction boundary could hide a branch or register write.
// Link only a complete decode. Each pass decides whether indirect jumps
// invalidate its proof.
func (f *descriptorFlow) decodeAndLink(code []byte, pc uint64, arch string, calls map[uint64]string) bool {
	return f.decode(code, pc, arch) && f.link(uint64(len(code)), pc, calls, arch)
}

func acquireDescriptorFlow() *descriptorFlow {
	f, ok := descriptorBuffers.Get().(*descriptorFlow)
	if !ok {
		return new(descriptorFlow)
	}
	f.reset()
	return f
}

func (f *descriptorFlow) reset() {
	f.ops, f.edges, f.pending = f.ops[:0], f.edges[:0], f.pending[:0]
	f.walk, f.indirect, f.budget = 0, false, 0
}

func (f *descriptorFlow) release() {
	if cap(f.ops) > maxPooledOps {
		*f = descriptorFlow{}
	}
	descriptorBuffers.Put(f)
}

// link classifies calls and attaches direct branches to their targets.
func (f *descriptorFlow) link(size, pc uint64, calls map[uint64]string, arch string) bool {
	for i := range f.ops {
		op := &f.ops[i]
		switch op.kind {
		case descriptorCall:
			name := calls[op.value]
			switch {
			case isDescriptorHelper(name):
				op.kind = descriptorHelper
			case descriptorNoReturn(name):
				op.kind = descriptorStop
			case isWriteBarrier(name):
				// See LoweredWB in cmd/compile/internal/ssa/_gen.
				op.kind = descriptorPlain
				op.writes = 1 << 11
				if arch == "arm64" {
					op.writes = 1<<16 | 1<<17 | 1<<25 | 1<<30
				}
			default:
				continue
			}
		case descriptorBranch, descriptorJump:
			// Anything outside the function is a tail call.
			if target := op.value - pc; target < size {
				f.edges = append(f.edges, descriptorEdge{target: uint32(target), source: uint32(i)})
			}
		default:
			continue
		}
	}
	slices.SortFunc(f.edges, func(a, b descriptorEdge) int { return int(a.target) - int(b.target) })
	for i := range f.edges {
		target := f.edges[i].target
		if i > 0 && f.edges[i-1].target == target {
			continue
		}
		n := sort.Search(len(f.ops), func(n int) bool { return f.ops[n].offset >= target })
		if n == len(f.ops) || f.ops[n].offset != target {
			return false // a branch into the middle of an instruction
		}
		f.ops[n].entry = uint32(i) + 1
	}
	return true
}

// resolve walks back from a call over every known path. It fails if one path
// has no static value for reg, or if two paths disagree.
func (f *descriptorFlow) resolve(call int, reg uint8) (uint64, bool) {
	f.walk++
	f.pending = append(f.pending[:0], descriptorDemand{op: call, reg: reg})
	var found uint64
	for len(f.pending) > 0 {
		d := f.pending[len(f.pending)-1]
		f.pending = f.pending[:len(f.pending)-1]
		for {
			// d describes the state before ops[d.op]. The function entry
			// has a caller, whose registers are unknown.
			if f.budget--; f.budget < 0 || d.op == 0 {
				return 0, false
			}
			op := &f.ops[d.op]
			if op.entry != 0 {
				first := &f.edges[op.entry-1]
				if first.walk == f.walk {
					if first.reg != d.reg || first.delta != d.delta {
						return 0, false
					}
					break
				}
				first.walk, first.reg, first.delta = f.walk, d.reg, d.delta
				for _, e := range f.edges[op.entry-1:] {
					if e.target != op.offset {
						break
					}
					// Branches write no registers, so the state before
					// the branch is also the state at its target.
					if f.budget--; f.budget < 0 {
						return 0, false
					}
					f.pending = append(f.pending, descriptorDemand{op: int(e.source), reg: d.reg, delta: d.delta})
				}
			}
			if f.unreachable(d.op) {
				if op.entry == 0 {
					return 0, false // only an unseen jump can get here
				}
				break
			}
			d.op--
			prev := &f.ops[d.op]
			if prev.writes&(1<<d.reg) == 0 {
				continue
			}
			if prev.kind == descriptorCopy && prev.dst == d.reg {
				d.reg = prev.src
				d.delta += prev.value
				continue
			}
			addr := prev.value + d.delta
			if prev.kind != descriptorAddress || prev.dst != d.reg || addr == 0 || found != 0 && addr != found {
				return 0, false
			}
			found = addr
			break
		}
	}
	return found, found != 0
}

// unreachable reports whether control cannot fall into ops[i] from above.
// Padding after a panic call is not a path into the block behind it, unless an
// indirect jump might start there.
func (f *descriptorFlow) unreachable(i int) bool {
	for i--; i > 0 && !f.indirect && f.ops[i].kind == descriptorNop && f.ops[i].entry == 0; i-- {
		if f.budget--; f.budget < 0 {
			return false
		}
	}
	return f.ops[i].kind == descriptorJump || f.ops[i].kind == descriptorStop
}
