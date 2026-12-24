package disasm

import (
	"slices"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

// FieldRuntime identifies runtime call targets. DUFFZERO and DUFFCOPY
// enter at offsets inside their functions, which vary by build and target.
type FieldRuntime struct {
	Entries            map[uint64]string
	DuffZero, DuffCopy entity.AddrPos
}

func (rt *FieldRuntime) duff(pc uint64) bool {
	return (pc >= rt.DuffZero.Addr && pc-rt.DuffZero.Addr < rt.DuffZero.Size) ||
		(pc >= rt.DuffCopy.Addr && pc-rt.DuffCopy.Addr < rt.DuffCopy.Size)
}

const stringBytes = 16

// FieldSliceUse is a parameter whose memory holds a slice with 16-byte
// elements. With a Stride the parameter is a slice of structs, its length is
// parameter Arg+1, and every struct has the field. Otherwise Arg points to one
// struct.
type FieldSliceUse struct {
	Arg           int
	Stride, Field uint64
}

// FieldSliceCall is a direct call that receives the address of a stack object.
// The object holds all three words of the static slice header Slot at Offset.
type FieldSliceCall struct {
	Target, Slot, Offset uint64
	Arg                  int
	Count                uint64 // constant in parameter Arg+1, or zero
}

// FieldSliceCalls finds static slice headers that a function copies into a
// struct or array on its stack before it passes the address of that object to
// a direct call. wanted limits the static headers followed. runtimeCalls.Entries maps
// runtime entry points to function names without the package prefix.
//
// A header only counts while the function has made no other call since the
// copy. Stack slots are shared between variables whose lifetimes do not
// overlap, and a callee can initialize the next variable in a slot unseen.
func FieldSliceCalls(code []byte, pc uint64, arch string, runtimeCalls FieldRuntime, wanted func(uint64) bool) []FieldSliceCall {
	f := newFieldFlow(code, pc, arch, runtimeCalls)
	if f == nil {
		return nil
	}
	defer f.release()
	f.wanted = wanted
	if !f.run() {
		return nil
	}
	return f.calls
}

// FieldSliceUses proves the element size of slices that a function reads from
// memory behind its register parameters.
//
// The proof is a loop. The element pointer starts as the word at Field and
// advances by 16 bytes; a counter covers the length word next to it in steps of
// one; the loop condition compares that counter; and the body, which runs only
// after the comparison, loads both words of the element. The loop then visits
// exactly len elements of 16 bytes. The outer loop over an array of structs
// needs the same evidence. All of this describes the type of a memory location,
// so it holds even if the program stores another slice there.
//
// The caller must only use this for functions with the register ABI.
func FieldSliceUses(code []byte, pc uint64, arch string, runtimeCalls FieldRuntime) []FieldSliceUse {
	f := newFieldFlow(code, pc, arch, runtimeCalls)
	if f == nil {
		return nil
	}
	defer f.release()
	if !f.run() || f.outgoing {
		return nil
	}
	return f.uses()
}

// fieldLoop describes a phi with one initial value and one constant step.
type fieldLoop struct {
	init  fieldValue
	step  uint64
	steps []bool // for each predecessor, whether it is the step
}

func (f *fieldFlow) loop(v fieldValue) (int, fieldLoop, bool) {
	var l fieldLoop
	if v.kind != fieldSym || v.off != 0 || f.symbols[v.sym].kind != symPhi {
		return 0, l, false
	}
	phi := f.symbols[v.sym]
	b := int(phi.block)
	if b == 0 { // the caller is another predecessor
		return 0, l, false
	}
	initial := false
	for _, p := range f.cfg.Blocks[b].Preds {
		if f.blocks[p].out == nil {
			continue // unreachable
		}
		var in fieldValue
		if phi.slot {
			in = f.blocks[p].out.slots[phi.loc]
		} else {
			in = f.blocks[p].out.regs[phi.loc]
		}
		if in.kind == fieldSym && in.sym == v.sym {
			if in.off == 0 || l.step != 0 && l.step != in.off {
				return 0, l, false
			}
			l.step = in.off
			l.steps = append(l.steps, true)
			continue
		}
		if in.kind <= fieldUnknown || initial && in != l.init {
			return 0, l, false
		}
		l.init, initial = in, true
		l.steps = append(l.steps, false)
	}
	return b, l, initial && l.step != 0
}

// guard finds the successor of a loop header that runs while elements remain.
// The header must compare a counter that covers length in steps of one and
// that moves together with the element pointer.
func (f *fieldFlow) guard(b int, length fieldValue, steps []bool) (int, bool) {
	cfgBlock := &f.cfg.Blocks[b]
	block := &f.blocks[b]
	op := &f.cfg.Ops[cfgBlock.Last-1]
	if op.Kind != effBranch || !block.out.compared || cfgBlock.Taken == cfgBlock.Next || cfgBlock.Taken < 0 || cfgBlock.Next < 0 {
		return 0, false
	}
	left, right, cond := block.out.left, block.out.right, fieldCond(op.Cond)
	if left == length || left.kind == fieldConst {
		left, right = right, left
		switch cond {
		case fieldLT:
			cond = fieldGT
		case fieldGT:
			cond = fieldLT
		case fieldGE:
			cond = fieldLE
		case fieldLE:
			cond = fieldGE
		default:
		}
	}
	at, count, ok := f.loop(left)
	if !ok || at != b || !slices.Equal(count.steps, steps) {
		return 0, false
	}
	zero := fieldValue{kind: fieldConst}
	switch {
	case right == zero && count.init == length && count.step == ^uint64(0): // counts down
		switch cond {
		case fieldGT, fieldNE:
			return cfgBlock.Taken, true
		case fieldLE, fieldEQ:
			return cfgBlock.Next, true
		default:
		}
	case right == length && count.init == zero && count.step == 1: // counts up
		switch cond {
		case fieldLT, fieldNE:
			return cfgBlock.Taken, true
		case fieldGE, fieldEQ:
			return cfgBlock.Next, true
		default:
		}
	default:
	}
	return 0, false
}

// dominated reports whether every path to target uses the edge from b to succ.
func (f *fieldFlow) dominated(target, b, succ int) bool {
	seen := make([]bool, len(f.cfg.Blocks))
	seen[0] = true
	work := []int{0}
	for len(work) > 0 {
		at := work[len(work)-1]
		work = work[:len(work)-1]
		if at == target {
			return false
		}
		for _, next := range [2]int{f.cfg.Blocks[at].Taken, f.cfg.Blocks[at].Next} {
			if next >= 0 && !seen[next] && (at != b || next != succ) {
				seen[next] = true
				work = append(work, next)
			}
		}
	}
	return true
}

func (f *fieldFlow) uses() []FieldSliceUse {
	var result []FieldSliceUse
	seen := make(map[uint32]bool)
	for _, read := range f.reads {
		if id := read.addr.sym; !seen[id] && len(seen) < fieldUseLimit {
			seen[id] = true
			if use, ok := f.use(fieldValue{kind: fieldSym, sym: id}); ok && !slices.Contains(result, use) {
				result = append(result, use)
			}
		}
	}
	return result
}

// use proves that element points to 16-byte elements of a slice that is a
// field of a parameter.
func (f *fieldFlow) use(element fieldValue) (FieldSliceUse, bool) {
	var none FieldSliceUse
	b, l, ok := f.loop(element)
	if !ok || l.step != stringBytes || l.init.kind != fieldSym || l.init.off != 0 || f.symbols[l.init.sym].kind != symLoad {
		return none, false
	}
	field := f.symbols[l.init.sym].addr
	if field.kind != fieldSym || field.off > fieldOffsetMax {
		return none, false
	}
	body, ok := f.guard(b, f.symbol(fieldSymbol{kind: symLoad, addr: field.add(8)}), l.steps)
	if !ok {
		return none, false
	}
	var words [2]bool
	for _, read := range f.reads {
		if read.addr.sym == element.sym && (read.addr.off == 0 || read.addr.off == 8) && !words[read.addr.off/8] {
			words[read.addr.off/8] = f.dominated(read.block, b, body)
		}
	}
	if !words[0] || !words[1] {
		return none, false
	}

	param := f.symbols[field.sym]
	if param.kind == symParam {
		return FieldSliceUse{Arg: int(param.loc), Field: field.off}, true
	}
	outer, l, ok := f.loop(fieldValue{kind: fieldSym, sym: field.sym})
	if !ok || l.init.kind != fieldSym || l.init.off != 0 || f.symbols[l.init.sym].kind != symParam || l.step > fieldOffsetMax || field.off+24 > l.step {
		return none, false
	}
	param = f.symbols[l.init.sym]
	if int(param.loc)+1 >= len(f.params) {
		return none, false
	}
	body, ok = f.guard(outer, f.symbol(fieldSymbol{kind: symParam, loc: param.loc + 1}), l.steps)
	if !ok || !f.dominated(b, outer, body) {
		return none, false
	}
	return FieldSliceUse{Arg: int(param.loc), Stride: l.step, Field: field.off}, true
}
