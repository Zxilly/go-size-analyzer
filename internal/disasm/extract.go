package disasm

import "golang.org/x/arch/x86/x86asm"

var (
	extractFuncs  = map[string]extractorFunc{"amd64": extractAmd64, "arm64": extractArm64}
	amd64ABI      = [...]int{0, 3, 1, 7, 6, 8, 9, 10, 11}
	amd64Position = func() [16]int {
		var positions [16]int
		for i := range positions {
			positions[i] = -1
		}
		for i, reg := range amd64ABI {
			positions[reg] = i
		}
		return positions
	}()
)

func x86Register(arg x86asm.Arg) int {
	r, ok := arg.(x86asm.Reg)
	if !ok {
		return -1
	}
	switch {
	case r >= x86asm.RAX && r <= x86asm.R15:
		return int(r - x86asm.RAX)
	case r >= x86asm.EAX && r <= x86asm.R15L:
		return int(r - x86asm.EAX)
	default:
		return -1
	}
}

func ripAddress(mem x86asm.Mem, pc uint64, n int) (uint64, bool) {
	if mem.Base != x86asm.RIP || mem.Index != 0 || mem.Segment != 0 {
		return 0, false
	}
	return pc + uint64(n) + uint64(int64(int32(mem.Disp))), true
}

func extractAmd64(code []byte, pc uint64) []PossibleStr {
	return extractAmd64WithCalls(code, pc, nil, nativeCalls{})
}

func extractAmd64WithCalls(code []byte, pc uint64, calls barrierCalls, mem nativeCalls) []PossibleStr {
	s := newWordTracker()
	var barrierEnd uint64
	var inst x86asm.Inst
	for len(code) > 0 {
		s.clock++
		if pc == barrierEnd {
			s.endBarrier(1 << 11)
			barrierEnd = 0
		}
		if !decodeX86(&inst, code) {
			s.reset()
			code = code[1:]
			pc++
			continue
		}
		dst := x86Register(inst.Args[0])
		captureX86Load(&s, &inst, pc)
		w := trackedWord{}
		switch inst.Op {
		case x86asm.NOP, x86asm.CMP, x86asm.TEST:
		case x86asm.CALL, x86asm.JMP:
			rel, ok := inst.Args[0].(x86asm.Rel)
			target := pc + uint64(inst.Len) + uint64(rel)
			if ok {
				s.dictionaryOperand(amd64ABI[:], target, mem)
			}
			if inst.Op == x86asm.CALL && ok && target != 0 && (target == mem.equal || target == mem.move) {
				s.memoryOperands(amd64ABI[:], target == mem.move)
			}
			if inst.Op == x86asm.CALL && barrierEnd > pc && ok && calls[target] {
				s.regs = [32]trackedWord{}
			} else {
				s.reset()
			}
		case x86asm.JE, x86asm.JNE:
			rel, ok := inst.Args[0].(x86asm.Rel)
			if ok && rel > 0 && int64(rel) <= int64(len(code)-inst.Len) && x86BarrierBlock(code[inst.Len:inst.Len+int(rel)], pc+uint64(inst.Len), calls) {
				s.beginBarrier()
				barrierEnd = pc + uint64(inst.Len) + uint64(rel)
			} else {
				s.reset()
			}
		case x86asm.MOVUPS, x86asm.MOVUPD, x86asm.MOVDQU, x86asm.MOVDQA, x86asm.MOVAPS:
			if _, store := inst.Args[0].(x86asm.Mem); store {
				s.stores = [16]memoryWord{}
			}
			// Static aggregate copies can carry an entire string header in XMM.
			if mem, ok := inst.Args[1].(x86asm.Mem); ok && mem.Index == 0 && mem.Segment == 0 {
				addr, known := ripAddress(mem, pc, inst.Len)
				if !known {
					base := s.get(x86Register(mem.Base))
					known = base.kind == wordAddress
					addr = base.value + uint64(mem.Disp)
				}
				if known {
					s.result[PossibleStr{Addr: addr, Header: true}] = struct{}{}
				}
			}
		case x86asm.LEA:
			if mem, ok := inst.Args[1].(x86asm.Mem); ok && inst.DataSize == 64 {
				if addr, ok := ripAddress(mem, pc, inst.Len); ok {
					w = trackedWord{kind: wordAddress, value: addr}
				}
			}
			s.set(dst, w)
			if dst >= 0 && w.kind != wordUnknown {
				s.registerPairs(amd64ABI[:], amd64Position[dst])
			}
		case x86asm.MOV:
			switch src := inst.Args[1].(type) {
			case x86asm.Imm:
				w = trackedWord{kind: wordConstant, value: uint64(src)}
			case x86asm.Reg:
				w = s.get(x86Register(src))
			case x86asm.Mem:
				if addr, ok := ripAddress(src, pc, inst.Len); ok && inst.DataSize == 64 {
					w = trackedWord{kind: wordLoad, value: addr}
				}
			default:
			}
			if dst >= 0 {
				if inst.DataSize == 32 {
					if w.kind != wordConstant {
						w = trackedWord{}
					} else {
						w.value = uint64(uint32(w.value))
					}
				}
				s.set(dst, w)
				if w.kind != wordUnknown {
					s.registerPairs(amd64ABI[:], amd64Position[dst])
				}
			} else if mem, ok := inst.Args[0].(x86asm.Mem); ok {
				trackX86Store(&s, mem, inst.MemBytes, w, barrierEnd > pc)
			} else if _, ok := inst.Args[0].(x86asm.Reg); ok {
				s.reset()
			}
		case x86asm.ADD, x86asm.SUB, x86asm.AND, x86asm.OR, x86asm.XOR, x86asm.SHL, x86asm.SHR, x86asm.SAR, x86asm.INC, x86asm.DEC:
			// Conditional branches, calls and instructions with implicit writes form
			// an evidence boundary. Known arithmetic writes invalidate their target.
			if dst >= 0 {
				s.set(dst, trackedWord{})
			} else {
				s.reset()
			}
		default:
			s.reset()
		}
		code = code[inst.Len:]
		pc += uint64(inst.Len)
	}
	return s.candidates()
}

func trackX86Store(s *wordTracker, mem x86asm.Mem, width int, w trackedWord, inBarrier bool) {
	base := x86Register(mem.Base)
	switch {
	case width <= 0 || mem.Index != 0 || mem.Segment != 0 || base < 0:
		s.stores = [16]memoryWord{}
	case width != 8:
		s.clobber(base, mem.Disp, int64(width))
	case !inBarrier || mem.Base != x86asm.R11:
		s.store(base, mem.Disp, w)
	default:
		// Writes through R11 during a barrier do not describe an ordinary store.
	}
}

// A fixed-width load proves access to exactly MemBytes at this address.
// Unknown indices, segment bases and address-only LEA are not data reads.
func captureX86Load(s *wordTracker, inst *x86asm.Inst, pc uint64) {
	switch inst.Op {
	case x86asm.MOV, x86asm.MOVZX, x86asm.MOVSX, x86asm.MOVSXD,
		x86asm.MOVSS, x86asm.MOVSD_XMM, x86asm.MOVUPS, x86asm.MOVUPD,
		x86asm.MOVDQU, x86asm.MOVDQA, x86asm.MOVAPS, x86asm.MOVAPD:
	default:
		return
	}
	mem, ok := inst.Args[1].(x86asm.Mem)
	if !ok || mem.Index != 0 || mem.Segment != 0 || inst.MemBytes <= 0 || inst.MemBytes > 64 {
		return
	}
	addr, known := ripAddress(mem, pc, inst.Len)
	if !known {
		base := s.get(x86Register(mem.Base))
		known = base.kind == wordAddress
		addr = base.value + uint64(mem.Disp)
	}
	if known {
		s.result[PossibleStr{Addr: addr, Size: uint64(inst.MemBytes), Read: true}] = struct{}{}
	}
}
