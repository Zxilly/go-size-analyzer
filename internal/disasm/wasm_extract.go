package disasm

import (
	"math"

	"github.com/eliben/watgo/wasmir"
)

const wasmCopyHeaderBudget = 1 << 16

type wasmValue struct {
	word     trackedWord
	relative bool
	base     int
	offset   int64
}

// ExtractWasm follows statically known words and stack-relative addresses.
// Control boundaries discard state; dynamic program strings are not evaluated.
func (e *Extractor) ExtractWasm(body []wasmir.Instruction) []PossibleStr {
	s := newWordTracker()
	word := e.wordSize()
	s.wordSize = int64(word)
	s.constantPointers = true
	remaining := wasmCopyHeaderBudget
	// Allocate identities on first use. Neither index space has a fixed
	// upper bound below the other, including on a 32-bit host.
	nextBase := 0
	fresh := func() wasmValue {
		nextBase++
		return wasmValue{relative: true, base: nextBase}
	}
	var stack []wasmValue
	locals := map[uint32]wasmValue{}
	globals := map[uint32]wasmValue{}
	reset := func() { s.reset(); stack = nil; clear(locals); clear(globals) }
	pop := func() wasmValue {
		if len(stack) == 0 {
			return wasmValue{}
		}
		v := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		return v
	}
	push := func(v wasmValue) {
		if len(stack) >= 64 {
			reset()
			return
		}
		stack = append(stack, v)
	}
	constant := func(n uint64) wasmValue {
		return wasmValue{word: trackedWord{kind: wordConstant, value: n, age: s.clock}}
	}
	for _, inst := range body {
		s.clock++
		switch inst.Kind {
		case wasmir.InstrI32Const:
			push(constant(uint64(uint32(inst.I32Const))))
		case wasmir.InstrI64Const:
			push(constant(uint64(inst.I64Const)))
		case wasmir.InstrLocalGet:
			v, ok := locals[inst.LocalIndex]
			if !ok {
				v = fresh()
				locals[inst.LocalIndex] = v
			}
			push(v)
		case wasmir.InstrGlobalGet:
			v, ok := globals[inst.GlobalIndex]
			if !ok {
				v = fresh()
				globals[inst.GlobalIndex] = v
			}
			push(v)
		case wasmir.InstrLocalSet, wasmir.InstrLocalTee:
			v := pop()
			if !v.relative && v.word.kind == wordUnknown {
				v = fresh()
			}
			locals[inst.LocalIndex] = v
			if inst.Kind == wasmir.InstrLocalTee {
				push(v)
			}
		case wasmir.InstrGlobalSet:
			globals[inst.GlobalIndex] = pop()
		case wasmir.InstrI32WrapI64:
			v := pop()
			if !v.relative && v.word.kind == wordConstant {
				v.word.value = uint64(uint32(v.word.value))
			}
			push(v)
		case wasmir.InstrI64ExtendI32U, wasmir.InstrI64ExtendI32S:
			v := pop()
			if !v.relative && v.word.kind == wordConstant {
				if inst.Kind == wasmir.InstrI64ExtendI32S {
					v.word.value = uint64(int64(int32(v.word.value)))
				} else {
					v.word.value = uint64(uint32(v.word.value))
				}
			}
			push(v)
		case wasmir.InstrI32Add, wasmir.InstrI64Add, wasmir.InstrI32Sub, wasmir.InstrI64Sub:
			b, a := pop(), pop()
			sub := inst.Kind == wasmir.InstrI32Sub || inst.Kind == wasmir.InstrI64Sub
			if !sub && b.relative && !a.relative {
				a, b = b, a
			}
			if b.word.kind != wordConstant || b.relative {
				push(wasmValue{})
				continue
			}
			delta := b.word.value
			if sub {
				delta = 0 - delta
			}
			if a.relative {
				if inst.Kind == wasmir.InstrI32Add || inst.Kind == wasmir.InstrI32Sub {
					a.offset = int64(int32(a.offset + int64(delta)))
				} else {
					a.offset += int64(delta)
				}
				push(a)
			} else if a.word.kind == wordConstant {
				n := a.word.value + delta
				if inst.Kind == wasmir.InstrI32Add || inst.Kind == wasmir.InstrI32Sub {
					n = uint64(uint32(n))
				}
				push(constant(n))
			} else {
				push(wasmValue{})
			}
		case wasmir.InstrI64Load, wasmir.InstrI32Load, wasmir.InstrI64Load32U, wasmir.InstrI64Load32S:
			if word == 8 && inst.Kind != wasmir.InstrI64Load {
				reset()
				continue
			}
			addr := pop()
			v := wasmValue{}
			// Go uses memory32 even when uintptr is 64 bits. The offset
			// immediate is added without wrapping the effective address.
			if !addr.relative && addr.word.kind == wordConstant && inst.MemoryIndex == 0 &&
				addr.word.value <= math.MaxUint32 && inst.MemoryOffset <= math.MaxUint32-addr.word.value {
				v.word = trackedWord{kind: wordLoad, value: addr.word.value + inst.MemoryOffset, age: s.clock}
				width := word
				if word == 4 && inst.Kind == wasmir.InstrI64Load {
					v.word.kind = wordHeaderLoad
					width = 8
				}
				if v.word.value <= 1<<32-width {
					s.result[PossibleStr{Addr: v.word.value, Size: width, Read: true}] = struct{}{}
				} else {
					v = wasmValue{}
				}
			}
			push(v)
		case wasmir.InstrI64Store, wasmir.InstrI32Store, wasmir.InstrI64Store32:
			value, addr := pop(), pop()
			if inst.MemoryIndex != 0 || (word == 8 && inst.Kind != wasmir.InstrI64Store) {
				reset()
				continue
			}
			if word == 4 && inst.Kind == wasmir.InstrI64Store {
				// wasm32 can copy a complete string header with one i64 load/store.
				if value.word.kind == wordHeaderLoad && s.valid(value.word) {
					s.result[PossibleStr{Addr: value.word.value, Header: true}] = struct{}{}
				}
				s.stores = [16]memoryWord{}
				continue
			}
			if word == 4 && value.word.kind == wordConstant {
				value.word.value = uint64(uint32(value.word.value))
			}
			if inst.MemoryOffset > math.MaxUint32 {
				s.stores = [16]memoryWord{}
				continue
			}
			if addr.relative {
				s.store(addr.base, addr.offset+int64(inst.MemoryOffset), value.word)
			} else if addr.word.kind == wordConstant && addr.word.value <= math.MaxUint32-inst.MemoryOffset {
				s.store(0, int64(addr.word.value+inst.MemoryOffset), value.word)
			} else {
				s.stores = [16]memoryWord{}
			}
		case wasmir.InstrMemoryCopy:
			length, source, _ := pop(), pop(), pop()
			if !source.relative && !length.relative && source.word.kind == wordConstant && length.word.kind == wordConstant && inst.MemoryIndex == 0 && inst.SourceMemoryIndex == 0 &&
				source.word.value <= math.MaxUint32 && length.word.value <= 1<<32-source.word.value {
				s.result[PossibleStr{Addr: source.word.value, Size: length.word.value, Copy: true}] = struct{}{}
				// The compiler copies static aggregates with memory.copy. Inspect
				// pointer-aligned headers with both per-copy and per-function limits.
				for offset := uint64(0); remaining > 0 && offset+2*word <= min(length.word.value, 64*1024); offset += word {
					remaining--
					s.result[PossibleStr{Addr: source.word.value + offset, Header: true}] = struct{}{}
				}
			}
			s.stores = [16]memoryWord{}
		case wasmir.InstrDrop:
			pop()
		case wasmir.InstrNop:
		default:
			reset()
		}
	}
	return s.candidates()
}
