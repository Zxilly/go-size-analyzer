package disasm

import "golang.org/x/arch/x86/x86asm"

// packedMap finds the loop that fills a map by copying consecutive words
// of a constant string to a stack buffer. The compiler can prove i+8 is
// in bounds on every iteration, so the only length is in the loop test.
// Check both edges of the copy's pointer-equality fast path, the load
// width, and the spill that carries i across mapassign.
func packedMap(ops []arrayOp, start int, code []byte, pc uint64, arch string, calls map[uint64]string) (PossibleStr, bool) {
	var none PossibleStr
	idx := ops[start].dst
	test, ok := arrayOpAt(ops, ops[start+1].addr)
	if !ok || idx == 0 || test < start+5 || test > start+48 {
		return none, false
	}
	restore, inc := ops[test-2], ops[test-1]
	if restore.kind != arrayRestore || restore.dst == 0 || restore.addr > 1<<20 {
		return none, false
	}
	cmp := test
	size := ops[cmp].addr
	if ops[test].kind == arrayConst && arch == "arm64" {
		cmp++
		if cmp >= len(ops) || ops[cmp].kind != arrayCmp || ops[test].dst == idx || ops[test].dst == 0 || ops[cmp].index != ops[test].dst {
			return none, false
		}
	} else if ops[test].kind != arrayCmpN {
		return none, false
	}
	if cmp+11 >= len(ops) || ops[cmp].base != idx || size < 16 || size > boundsSize || size%8 != 0 {
		return none, false
	}
	// The loop exits or saves i, compares &data[i] to &buf, then
	// conditionally copies one word before the map insertion.
	exit, save, base := ops[cmp+1], ops[cmp+2], ops[cmp+3]
	src, dst, compare, skip := ops[cmp+4], ops[cmp+5], ops[cmp+6], ops[cmp+7]
	load, store, back := ops[cmp+8], ops[cmp+9], ops[cmp+10]
	body := ops[start+2].pc
	if exit.kind != arrayGE || exit.addr != ops[cmp+11].pc || !skip.branch || skip.addr != body || back.kind != arrayJump || back.addr != body ||
		save.kind != arraySpill || save.dst != idx || save.addr != restore.addr ||
		base.kind != arrayAddress || base.dst == 0 || base.dst == idx || base.addr == 0 || base.addr+size < base.addr {
		return none, false
	}
	comparesPointers := compare.base == dst.dst && compare.index == src.dst || compare.base == src.dst && compare.index == dst.dst
	if src.kind != arrayAdd || src.base != base.dst || src.index != idx || src.scale != 1 || src.dst == 0 || src.dst == base.dst || src.dst == idx ||
		dst.dst == 0 || dst.dst == base.dst || dst.dst == idx || dst.dst == src.dst || compare.kind != arrayCmp ||
		!comparesPointers ||
		load.kind != arrayLoad || load.base != base.dst || load.index != idx || load.scale != 1 || load.addr != 0 || load.width != 8 || load.dst == 0 {
		return none, false
	}
	// The loop body must reach the increment without replacing the
	// saved index, changing SP or escaping to a different block.
	assigned := false
	for _, op := range ops[start+2 : test-2] {
		if op.kind == arrayCall {
			if assigned || !mapAssign(calls[op.addr]) {
				return none, false
			}
			assigned = true
			continue
		}
		if !packedBodyOp(code[op.pc-pc:], arch, save.addr, assigned) {
			return none, false
		}
	}
	if !assigned {
		return none, false
	}
	var matched bool
	if arch == "amd64" {
		matched = packedX86(code, pc, restore, inc, dst, skip, load, store, idx)
	} else {
		matched = packedARM(code, pc, restore, inc, dst, skip, load, store, idx)
	}
	if !matched {
		return none, false
	}
	return PossibleStr{Addr: base.addr, Size: size, PC: load.pc, Array: true}, true
}

func packedX86(code []byte, pc uint64, restore, inc, dst, skip, load, store arrayOp, idx uint8) bool {
	decode := func(op arrayOp) x86asm.Inst {
		var i x86asm.Inst
		if !decodeX86(&i, code[op.pc-pc:]) {
			return x86asm.Inst{}
		}
		return i
	}
	add := decode(inc)
	if restore.dst != idx || add.Op != x86asm.ADD || add.DataSize != 64 || inc.dst != idx || add.Args[1] != x86asm.Imm(8) || decode(skip).Op != x86asm.JE {
		return false
	}
	lea, mov := decode(dst), decode(store)
	stack, ok := lea.Args[1].(x86asm.Mem)
	return lea.Op == x86asm.LEA && lea.DataSize == 64 && ok && stack.Base == x86asm.RSP && stack.Index == 0 && stack.Segment == 0 && stack.Disp >= 0 &&
		uint64(stack.Disp)+8 <= restore.addr && mov.Op == x86asm.MOV && mov.DataSize == 64 && mov.Args[0] == stack && boundsRegX86(mov.Args[1]) == load.dst
}

func packedARM(code []byte, pc uint64, restore, inc, dst, skip, load, store arrayOp, idx uint8) bool {
	word := func(op arrayOp) uint32 { return arrayLE.Uint32(code[op.pc-pc:]) }
	// ADD $8, saved, i; ADD $offset, SP, buf; BEQ; STUR or STR.
	if word(inc)&0xfffffc00 != 0x91002000 || inc.base != restore.dst || inc.dst != idx ||
		word(dst)&0xffc003e0 != 0x910003e0 || word(skip)&0xff00001f != 0x54000000 || store.dst != load.dst {
		return false
	}
	offset := uint64(word(dst) >> 10 & 4095)
	if offset+8 > restore.addr {
		return false
	}
	switch {
	case word(store)&0xffe00fe0 == 0xf80003e0:
		return offset < 256 && uint64(word(store)>>12&511) == offset
	case store.kind == arraySpill:
		return store.addr == offset
	default:
		return false
	}
}

// packedBodyOp accepts scalar unpacking and the store to the map slot.
// The map assignment call may clobber registers but preserves local slots.
func packedBodyOp(code []byte, arch string, saved uint64, afterCall bool) bool {
	if arch == "arm64" {
		v := arrayLE.Uint32(code)
		switch {
		case v&0x9f000000 == 0x90000000, v&0xffc00000 == 0xf9400000, v&0xffc00000 == 0xb9400000, v&0xffc00000 == 0x29400000, v&0xfffffc00 == 0x5ac00800, v == 0xd503201f:
			return true // ADRP, LDR, LDPW, REVW, NOP
		case v&0xffc00000 == 0x91000000:
			return v&31 != 31 // ADD without writing SP
		case v&0xffc003e0 == 0xb90003e0:
			return uint64(v>>10&4095)*4+4 <= saved // STR W to a lower stack slot
		default:
			return afterCall && v&0xffffffe0 == 0xb9000000 // STR W, [R0]
		}
	}
	var i x86asm.Inst
	if !decodeX86(&i, code) {
		return false
	}
	switch i.Op {
	case x86asm.NOP:
		return true
	case x86asm.BSWAP, x86asm.MOV, x86asm.LEA:
		if r, ok := i.Args[0].(x86asm.Reg); ok {
			return boundsRegX86(r) != 5 // SP
		}
		m, ok := i.Args[0].(x86asm.Mem)
		if !ok || i.Op != x86asm.MOV || m.Segment != 0 || m.Index != 0 || m.Disp < 0 {
			return false
		}
		return m.Base == x86asm.RSP && uint64(m.Disp)+uint64(i.MemBytes) <= saved || afterCall && m.Base == x86asm.RAX && m.Disp == 0
	default:
		return false
	}
}
