package disasm

import (
	"encoding/binary"
	"strings"
)

// Buffers contain no pointers or input bytes. Only keep ordinary-sized
// functions between calls; one large init function must not pin its storage.
var arrayBuffers opBuffer[arrayOp]

// ArrayReferences finds static arrays read by compiler-generated loops and
// indexed loads. A Header result identifies a slice variable whose Size is
// the element stride, pending header validation.
// Other results name a statically addressed array and give a byte count.
func ArrayReferences(code []byte, pc uint64, arch string, calls map[uint64]string) []PossibleStr {
	return scanArrayReferences(code, pc, arch, calls, nil, nil, true)
}

func scanArrayReferences(code []byte, pc uint64, arch string, calls map[uint64]string, e *Extractor, sliced []PossibleStr, whole bool) []PossibleStr {
	if len(code) > 128<<10 || pc+uint64(len(code)) < pc {
		return nil
	}
	var refs []PossibleStr
	// A fragment can start with an AND after a range check in another
	// fragment. Only the function entry supplies unrestricted arguments.
	if whole {
		if ref, ok := maskedArray(code, pc, arch); ok {
			refs = append(refs, ref)
		}
	}
	if len(calls) == 0 || len(code) < 20 {
		return refs
	}
	// Only decode candidate functions. Most do not have a global slice
	// load or a loop that calls mapassign.
	var decode func([]arrayOp, []byte, uint64) []arrayOp
	switch arch {
	case "amd64":
		if !arrayCandidateX86(code, pc, calls) {
			return refs
		}
		decode = arrayDecodeX86
	case "arm64":
		if !arrayCandidateARM(code, pc, calls) {
			return refs
		}
		decode = arrayDecodeARM
	default:
		return nil
	}
	buf := arrayBuffers.get()
	ops := decode(reserveOps(*buf, code), code, pc)
	joined := false
	for i, op := range ops {
		switch op.kind {
		case arrayZero:
			if i+1 < len(ops) && ops[i+1].kind == arrayJump {
				if e != nil && len(sliced) != 0 && i > 0 && ops[i-1].kind == arrayZero {
					if key, ok := e.compressedKeys(ops, i-1, code, pc, sliced); ok {
						refs = appendBounds(refs, key)
					}
				}
				refs = mapArrays(ops, i, calls, arch, refs)
				if ref, ok := packedMap(ops, i, code, pc, arch, calls); ok {
					refs = append(refs, ref)
				}
			}
		case arrayGlobal:
			if ref, ok := sliceArray(ops, i, calls); ok {
				refs = append(refs, ref)
			}
		case arrayCmpN, arrayCmp, arrayCmpWord:
			// The loop proof must see every branch into the induction path.
			if whole && op.kind == arrayCmpN && i+1 < len(ops) && ops[i+1].kind == arrayGE {
				if ref, ok := negativeArray(ops, i, code, pc, arch); ok {
					refs = appendBounds(refs, ref)
				}
			}
			if i+2 >= len(ops) || op.kind != arrayCmpWord && !indexGuard(ops, ops[i+1], calls) {
				continue
			}
			if !joined {
				markJoins(ops)
				joined = true
			}
			ref, ok := boundsArray(ops, i, code, pc, arch)
			if ok && whole && op.kind != arrayCmpWord {
				refs = appendBounds(refs, ref)
				refs = shortCircuitArrays(refs, ref, ops, i, code, pc, arch)
				continue
			}
			if op.kind == arrayCmpWord && !ok {
				continue
			}
			if !ok {
				ref, ok = boundsArrayBase(ops, i, code, pc, arch)
			}
			if ok {
				refs = appendBounds(refs, ref)
			} else if whole {
				refs = parallelArrays(refs, ops, i, code, pc, arch)
			}
		default:
			continue
		}
	}
	arrayBuffers.put(buf, ops)
	return refs
}

// These are the limited operations needed for the two patterns. Registers
// use one-based indices; zero means absent. addr holds a PC, literal,
// displacement or static data address according to kind.
type arrayOp struct {
	pc, addr                                   uint64
	kind, dst, base, index, scale, width, pair uint8
	branch, join                               bool // addr is a branch target; pc is one
	nop                                        bool
}

const (
	arrayStop uint8 = iota
	arrayPass
	arrayClear
	arrayZero
	arrayMove
	arrayJump
	arrayCall
	arrayAddress
	arrayGlobal
	arrayLoad
	arrayAdd
	arrayOffset
	arrayShift
	arrayCmp
	arrayCmpN
	arrayLT
	arrayGE
	arrayHS
	arrayLS
	arraySpill
	arrayRestore
	arrayInc
	arrayConst
	arrayCmpWord
)

func mapAssign(name string) bool { return strings.HasPrefix(name, "mapassign") }

func isBoundsCall(name string) bool {
	return strings.HasPrefix(name, "panicIndex") || strings.HasPrefix(name, "panicBounds")
}

func panicCall(ops []arrayOp, i int, calls map[uint64]string) bool {
	// Go pads the panic block with NOPs on some targets.
	for _, op := range ops[i:min(i+5, len(ops))] {
		if op.kind == arrayCall {
			name := calls[op.addr]
			return isBoundsCall(name)
		}
		if op.kind != arrayPass && op.kind != arrayMove && op.kind != arrayConst {
			return false
		}
	}
	return false
}

// indexGuard reports whether branch leaves for a bounds-check panic when the
// preceding unsigned comparison finds the index too large.
func indexGuard(ops []arrayOp, branch arrayOp, calls map[uint64]string) bool {
	if branch.kind != arrayHS && branch.kind != arrayLS || branch.addr <= branch.pc {
		return false
	}
	target, ok := arrayOpAt(ops, branch.addr)
	return ok && panicCall(ops, target, calls)
}

// Match both loop layouts: JL back to the body, or JGE out of a
// pointer-bearing loop whose write barrier returns to the increment.
func mapArrays(ops []arrayOp, start int, calls map[uint64]string, arch string, refs []PossibleStr) []PossibleStr {
	idx, jump := ops[start].dst, ops[start+1].addr
	if idx == 0 {
		return refs
	}
	cmp := start + 2
	for cmp < len(ops) && cmp < start+48 && ops[cmp].pc < jump {
		cmp++
	}
	if cmp+1 >= len(ops) || ops[cmp].pc != jump || ops[cmp].kind != arrayCmpN || ops[cmp].base != idx {
		return refs
	}
	count := ops[cmp].addr
	if count <= 25 || count > 1<<30 {
		return refs
	}
	body, limit := start+2, cmp
	cond := ops[cmp+1]
	switch {
	case cond.kind == arrayLT && cond.addr == ops[body].pc:
	case cond.kind == arrayGE && cond.addr > cond.pc:
		body = cmp + 2
		limit = min(body+48, len(ops))
	default:
		return refs
	}
	if body >= limit || ops[body].kind != arraySpill || ops[body].dst != idx {
		return refs
	}
	// The index is saved before the call and reloaded to advance by one.
	inc := cmp - 1
	for inc > start+2 && (ops[inc].kind == arrayPass || ops[inc].kind == arrayRestore && ops[inc].dst != idx) {
		inc--
	}
	if inc <= start+2 || ops[inc].kind != arrayInc || ops[inc].dst != idx {
		return refs
	}
	spill := ops[inc-1]
	if spill.kind != arrayRestore || spill.addr != ops[body].addr || spill.dst != ops[inc].base {
		return refs
	}
	var trace arrayTrace
	trace.regs[idx].stride = 1
	for i := body + 1; i < limit; i++ {
		op := ops[i]
		if op.kind == arrayCall {
			name := calls[op.addr]
			if !mapAssign(name) || len(trace.reads) == 0 || len(trace.reads) > 2 {
				return refs
			}
			if cond.kind == arrayGE {
				back := false
				for _, branch := range ops[i+1 : limit] {
					if branch.pc >= cond.addr {
						break
					}
					if branch.kind == arrayJump && branch.addr == ops[start+2].pc {
						back = true
						break
					}
				}
				if !back {
					return refs
				}
			} else if i >= inc-1 {
				return refs
			}
			for _, a := range trace.reads {
				if !a.complete() {
					return refs
				}
			}
			// Only follow the string passed as the key. A 16-byte
			// value array can also be an unrelated pair of integers.
			keyPtr, keyLen := 2, 8 // amd64 CX, DI
			if arch == "arm64" {
				keyPtr, keyLen = 3, 4 // arm64 R2, R3
			}
			for _, a := range trace.reads {
				stringKeys := name == "mapassign_faststr" && a.stride == 16 && trace.word[keyPtr] == a.addr && trace.word[keyLen] == a.addr+8
				// A map with zero-sized values may only have a key
				// table. Require both ABI argument words for that case.
				if len(trace.reads) == 1 && !stringKeys {
					return refs
				}
				refs = append(refs, PossibleStr{Addr: a.addr, Size: count * uint64(a.stride), Array: true, StringElements: stringKeys})
			}
			return refs
		}
		if !trace.step(op) {
			return refs
		}
	}
	return refs
}

// Follow the two header loads through the bounds check, including a
// forward jump to an inlined binary-search loop. Track the length register
// independently: a pointer-shaped adjacent word is not sufficient evidence.
func sliceArray(ops []arrayOp, start int, calls map[uint64]string) (PossibleStr, bool) {
	var none PossibleStr
	var slots [32]uint64
	end := min(start+48, len(ops))
	for i := start; i+1 < end; i++ {
		op := ops[i]
		switch op.kind {
		case arrayGlobal:
			slots[op.dst] = op.addr
			if op.pair != 0 {
				slots[op.pair] = op.addr + 8
			}
		case arrayMove:
			slots[op.dst] = slots[op.base]
		case arrayZero, arrayClear, arrayAdd, arrayShift, arrayRestore, arrayLoad, arrayAddress, arrayConst, arrayInc:
			// Only the written registers lose their header word.
			slots[op.dst], slots[op.pair] = 0, 0
		case arrayPass, arraySpill:
		case arrayGE:
			if op.addr <= op.pc {
				return none, false
			}
		case arrayJump:
			if op.addr <= op.pc {
				return none, false
			}
			for i+1 < end && ops[i+1].pc < op.addr {
				i++
			}
			if i+1 >= end || ops[i+1].pc != op.addr {
				return none, false
			}
		case arrayCmp:
			cond := ops[i+1]
			idx, length := op.base, op.index
			switch cond.kind {
			case arrayLS:
				idx, length = length, idx
			case arrayHS:
			default:
				continue
			}
			if idx == 0 || slots[length] < 8 || !indexGuard(ops, cond, calls) {
				return none, false
			}
			header := slots[length] - 8
			var trace arrayTrace
			for r, slot := range slots {
				if slot == header && r != 0 {
					trace.regs[r].addr = header
				}
			}
			trace.regs[idx] = arrayValue{stride: 1}
			for _, next := range ops[i+2 : min(i+16, len(ops))] {
				if next.pc >= cond.addr {
					break
				}
				if next.kind == arrayGlobal && next.addr == header {
					trace.regs[next.pair] = arrayValue{}
					trace.regs[next.dst] = arrayValue{addr: header}
					continue
				}
				// A split load may materialize the address of the second
				// chunk separately. Only offset an already indexed element.
				if next.kind == arrayOffset {
					v := trace.regs[next.base]
					if v.addr != header || v.offset != 0 || next.addr >= uint64(v.stride) {
						break
					}
					v.offset = uint32(next.addr)
					trace.regs[next.dst] = v
					continue
				}
				if !trace.step(next) {
					break
				}
				if len(trace.reads) == 1 && trace.reads[0].addr == header && trace.reads[0].complete() {
					return PossibleStr{Array: true, Header: true, Addr: header, Size: uint64(trace.reads[0].stride)}, true
				}
			}
			return none, false
		default:
			return none, false
		}
		slots[0] = 0
	}
	return none, false
}

type arrayValue struct {
	addr   uint64
	stride uint32
	offset uint32
}
type arrayRead struct {
	arrayValue
	mask uint64
}

func (a arrayRead) complete() bool { return a.mask == (uint64(1)<<a.stride)-1 }

type arrayTrace struct {
	regs  [32]arrayValue
	reads []arrayRead
	word  [32]uint64 // origin of a loaded machine word
}

// The index is an affine byte offset. Keep the static base separate
// until an actual load proves the access. Require full element coverage
// so reading one field cannot silently turn into a whole-struct claim.
func (t *arrayTrace) step(op arrayOp) bool {
	var v arrayValue
	var word, pair uint64
	switch op.kind {
	case arraySpill, arrayPass:
		return true
	case arrayAddress:
		v.addr = op.addr
	case arrayMove:
		v = t.regs[op.base]
		word = t.word[op.base]
	case arrayShift:
		if t.regs[op.base].offset != 0 {
			return false
		}
		v.stride = t.regs[op.base].stride * uint32(op.scale)
	case arrayLoad, arrayAdd:
		a, b := t.regs[op.base], t.regs[op.index]
		if a.offset != 0 || b.offset != 0 {
			if op.kind != arrayLoad || op.index != 0 || op.addr != 0 {
				return false
			}
			op.addr = uint64(a.offset)
		}
		if b.addr != 0 && op.scale == 1 {
			a, b = b, a
		}
		if b.addr != 0 || op.index != 0 && b.stride == 0 || a == (arrayValue{}) {
			return false
		}
		v = arrayValue{addr: a.addr, stride: a.stride + b.stride*uint32(op.scale)}
		if v.stride > 64 {
			return false
		}
		if op.kind == arrayLoad {
			if v.addr == 0 || op.addr >= uint64(v.stride) || op.addr+uint64(op.width) > uint64(v.stride) {
				return false
			}
			if op.width == 8 {
				word = v.addr + op.addr
			} else if op.pair != 0 && op.width == 16 {
				word = v.addr + op.addr
				pair = word + 8
			}
			mask := (uint64(1)<<op.width - 1) << op.addr
			for i := range t.reads {
				if t.reads[i].arrayValue == v {
					t.reads[i].mask |= mask
					mask = 0
					break
				}
			}
			if mask != 0 {
				t.reads = append(t.reads, arrayRead{v, mask})
			}
			v = arrayValue{}
		}
	case arrayClear, arrayZero, arrayRestore, arrayConst:
	default:
		return false
	}
	if v.stride > 64 {
		return false
	}
	if op.dst != 0 {
		t.regs[op.dst] = v
		t.word[op.dst] = word
	}
	if op.pair != 0 {
		t.regs[op.pair] = arrayValue{}
		t.word[op.pair] = pair
	}
	return true
}

var arrayLE = binary.LittleEndian
