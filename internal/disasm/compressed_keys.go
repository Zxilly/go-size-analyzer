package disasm

import "slices"

// SetStringDataCheck supplies the allowed read-only range for length strings.
func (e *Extractor) SetStringDataCheck(check func(uint64, uint64) bool) {
	e.stringData = check
}

// compressedKeys looks for a map initialized from a static key array and
// consecutive slices of a payload. Only the visited prefix of keys is known:
// the actual array may have more than n elements.
//
//	for i, lo := 0, 0; i < n; i++ {
//	    hi := lo + int(lengths[i])
//	    m[keys[i]] = payload[lo:hi]
//	    lo = hi
//	}
//
// A trip count alone is insufficient. Require an unmodified induction
// variable, both loop back edges, an independently checked payload and an
// initial length string that covers the entire loop without a slice panic.
func (e *Extractor) compressedKeys(all []arrayOp, start int, code []byte, pc uint64, sliced []PossibleStr) (PossibleStr, bool) {
	var none PossibleStr
	if e.stringData == nil || e.sliceBacking == nil || e.resolvePointer == nil || e.raw == nil || e.dataCheck == nil {
		return none, false
	}
	// Go inserts alignment NOPs before comparisons, calls and jumps.
	var window [80]arrayOp
	ops := window[:0]
	for _, op := range all[start:min(start+len(window), len(all))] {
		if !op.nop {
			ops = append(ops, op)
		}
	}
	idx, lo := ops[0].dst, ops[1].dst
	c, ok := arrayOpAt(ops, ops[2].addr)
	if !ok || idx == 0 || lo == 0 || idx == lo || c != 7 || c+16 >= len(ops) ||
		ops[c].kind != arrayCmpN || ops[c].base != idx || ops[c+1].kind != arrayGE {
		return none, false
	}
	n := ops[c].addr
	end, ok := arrayOpAt(ops, ops[c+1].addr)
	if !ok || n < 2 || n > 1<<16 || end <= c+20 || end > c+64 {
		return none, false
	}
	body := ops[3].pc
	restore, inc, next := ops[4], ops[5], ops[6]
	if restore.kind != arrayRestore || inc.kind != arrayInc || inc.base != restore.dst || inc.dst != idx ||
		next.kind != arrayRestore || next.dst != lo || restore.addr == next.addr ||
		!ops[end-5].branch || ops[end-5].addr != body || ops[end-3].kind != arrayCall ||
		!isWriteBarrier(e.runtimeCalls[ops[end-3].addr]) || ops[end-1].kind != arrayJump || ops[end-1].addr != body {
		return none, false
	}

	// amd64 reads len and data separately. arm64 uses ADRP/ADD and LDP.
	base, length, guard := ops[c+5], ops[c+2], c+3
	lenReg := length.dst
	if e.goarch == "arm64" {
		base, guard = ops[c+3], c+4
		if length.kind != arrayAddress || base.width != 16 {
			return none, false
		}
		lenReg = base.pair
	} else if length.kind != arrayGlobal || length.addr != base.addr+8 {
		return none, false
	}
	read, add, capCheck := ops[c+6], ops[c+7], ops[c+8]
	hi := add.dst
	addsLength := add.base == lo && add.index == read.dst || add.index == lo && add.base == read.dst
	if base.kind != arrayGlobal || ops[guard].kind != arrayCmp || ops[guard].base != idx ||
		ops[guard].index != lenReg || ops[guard+1].kind != arrayHS || !indexGuard(all, ops[guard+1], e.runtimeCalls) ||
		read.kind != arrayLoad || read.width != 1 || read.index != idx || read.base != base.dst || read.addr != 0 ||
		add.kind != arrayAdd || add.scale != 1 || !addsLength ||
		capCheck.kind != arrayCmpN || capCheck.base != hi || capCheck.addr < 2 || capCheck.addr > boundsCount {
		return none, false
	}
	low := c + 10
	if ops[low].kind != arrayCmp || ops[low].base != lo || ops[low].index != hi || hi == lo ||
		!ops[c+9].branch || !ops[low+1].branch || ops[c+9].addr <= ops[end].pc || ops[low+1].addr <= ops[end].pc ||
		substringStub(code, pc, ops[c+9].addr, e.goarch, e.runtimeCalls) == substringCheckNone ||
		substringStub(code, pc, ops[low+1].addr, e.goarch, e.runtimeCalls) == substringCheckNone {
		return none, false
	}
	call := low + 2
	for ; call < end-5 && ops[call].kind != arrayCall; call++ {
		if ops[call].branch {
			return none, false
		}
	}
	if call < low+6 || call >= end-5 || e.runtimeCalls[ops[call].addr] != "mapassign_fast32" ||
		!compressedSpills(ops[low+2:end-1], code, pc, e.goarch, idx, hi, restore.addr, next.addr, ops[call].pc, ops[end-5].pc) {
		return none, false
	}
	table, key, typ := ops[call-3], ops[call-2], ops[call-1]
	if !e.compressedKeyRead(table, key, typ, idx, n) {
		return none, false
	}
	// Check every real instruction, including the second half of ADRP/ADD.
	for at := ops[c+2].pc; at < key.pc; {
		in, size := boundsDecode(code[at-pc:], at, e.goarch)
		if size == 0 || in.kind == boundsReject || in.dst == idx || in.pair == idx || in.writeback ||
			at < ops[low].pc && (in.dst == lo || in.pair == lo) {
			return none, false
		}
		at += uint64(size)
	}
	payload := slices.IndexFunc(sliced, func(r PossibleStr) bool {
		return r.Array && r.PC > ops[call].pc && r.PC < ops[end-5].pc && r.Size == 4*capCheck.addr &&
			e.sliceBacking(r.Addr, r.Size) && (r.Addr+r.Size <= table.addr || table.addr+n*4 <= r.Addr)
	})
	if payload < 0 || !e.checkLengths(base.addr, n, capCheck.addr) {
		return none, false
	}
	return PossibleStr{Addr: table.addr, Size: n * 4, PC: key.pc, Array: true}, true
}

func (e *Extractor) compressedKeyRead(table, key, typ arrayOp, idx uint8, n uint64) bool {
	keyReg := uint8(2) // CX
	if e.goarch == "arm64" {
		keyReg = 3 // R2
	}
	if table.kind != arrayAddress || table.dst == idx || key.kind != arrayLoad || key.dst != keyReg ||
		key.base != table.dst || key.index != idx || key.scale != 4 || key.width != 4 || key.addr != 0 ||
		typ.kind != arrayAddress || typ.dst != 1 || !e.sliceBacking(table.addr, n*4) {
		return false
	}
	return true
}

// The order of the three spills (index, next offset, length) varies. The
// first two must survive the map assignment and the write barrier.
func compressedSpills(ops []arrayOp, code []byte, pc uint64, arch string, idx, hi uint8, indexSlot, highSlot, call, barrier uint64) bool {
	decode := sliceStackX86
	if arch == "arm64" {
		decode = sliceStackA64
	}
	var savedIndex, savedHigh bool
	for i, op := range ops {
		if op.kind == arrayCall {
			if !savedHigh || !savedIndex || op.pc != call && i != len(ops)-2 {
				return false
			}
			continue
		}
		if op.branch && op.pc != barrier {
			return false
		}
		if !savedHigh {
			in, _ := boundsDecode(code[op.pc-pc:], op.pc, arch)
			if in.kind == boundsReject || in.dst == hi || in.pair == hi {
				return false
			}
		}
		s := decode(code[op.pc-pc:])
		switch s.kind {
		case sliceStackAddress, sliceStackUnknown:
			return false
		case sliceStackStore:
			if s.off < indexSlot+8 && s.off+s.size > indexSlot {
				if savedIndex || s.off != indexSlot || s.size != 8 || int(s.reg)+1 != int(idx) {
					return false
				}
				savedIndex = true
			}
			if s.off < highSlot+8 && s.off+s.size > highSlot {
				if savedHigh || s.off != highSlot || s.size != 8 || int(s.reg)+1 != int(hi) {
					return false
				}
				savedHigh = true
			}
		default:
		}
	}
	return savedIndex && savedHigh
}

func (e *Extractor) checkLengths(header, n, capacity uint64) bool {
	if header%8 != 0 || header+16 < header || !e.dataCheck(header, 16) {
		return false
	}
	buf, err := e.raw.ReadAddr(header, 16)
	if err != nil || len(buf) != 16 || arrayLE.Uint64(buf[8:]) != n {
		return false
	}
	addr := e.resolvePointer(arrayLE.Uint64(buf), header)
	if addr+n < addr || !e.stringData(addr, n) {
		return false
	}
	lengths, err := e.raw.ReadAddr(addr, n)
	if err != nil || uint64(len(lengths)) != n {
		return false
	}
	var total uint64
	for _, length := range lengths {
		total += uint64(length)
	}
	return total == capacity
}
