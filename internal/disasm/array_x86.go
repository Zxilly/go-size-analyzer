package disasm

import (
	"bytes"

	"golang.org/x/arch/x86/x86asm"
)

// stackCheckX86 recognizes the Go entry sequence computing the prospective
// SP in R12, comparing it to g.stackguard0 and branching to morestack.
// No address in the new frame has been exposed by this check.
func stackCheckX86(code []byte) bool {
	var n int
	switch {
	case len(code) >= 5 && string(code[:4]) == "\x4c\x8d\x64\x24" && int8(code[4]) < 0:
		n = 5
	case len(code) >= 8 && string(code[:4]) == "\x4c\x8d\xa4\x24" && int32(arrayLE.Uint32(code[4:])) < 0:
		n = 8
	default:
		return false
	}
	return len(code) >= n+6 && string(code[n:n+4]) == "\x4d\x3b\x66\x10" &&
		(code[n+4] == 0x76 || code[n+4] == 0x0f && code[n+5] == 0x86)
}

func arrayCandidateX86(code []byte, pc uint64, calls map[uint64]string) bool {
	if negativeCandidateX86(code) {
		return true
	}
	// Reject functions without a matching runtime call before decoding.
	var hasBounds bool
	for i := 0; i+5 <= len(code); {
		n := bytes.IndexByte(code[i:], 0xe8)
		if n < 0 || i+n+5 > len(code) {
			break
		}
		i += n + 1
		name := calls[pc+uint64(i+4)+uint64(int32(arrayLE.Uint32(code[i:])))]
		if name == "" {
			continue
		}
		if mapAssign(name) {
			// The loop starts with XOR reg,reg; JMP compare.
			for j := max(i-160, 0); j+2 < i; j++ {
				if code[j] == 0x31 && (code[j+2] == 0xeb || code[j+2] == 0xe9) {
					return true
				}
			}
		}
		hasBounds = hasBounds || isBoundsCall(name)
	}
	if !hasBounds {
		return wordGuardX86(code)
	}
	// Look for MOVQ global(SB),reg followed by a second MOVQ or a
	// comparison. Allow alignment NOPs (cmd/internal/obj/x86.fillnop)
	// before the comparison. The decoder checks instruction boundaries.
	for i := 0; i+10 < len(code); {
		n := bytes.IndexByte(code[i:], 0x8b)
		if n < 0 {
			break
		}
		i += n + 1
		if i >= 2 && i+8 < len(code) && code[i-2]&0xfb == 0x48 && code[i]&0xc7 == 5 &&
			(code[i+6] == 0x39 || code[i+6] == 0x3b || code[i+6] == 0x8b && code[i+7]&0xc7 == 5 ||
				code[i+5] == 0x90 || code[i+5] == 0x66 || code[i+5] == 0x0f && code[i+6] == 0x1f) {
			return true
		}
	}
	return boundsCandidateX86(code) || arrayBaseCandidateX86(code) || wordGuardX86(code)
}

// Look for CMPW reg, imm16 followed by JAE. Only the full decoder checks
// the preceding load and instruction boundaries.
func wordGuardX86(code []byte) bool {
	for len(code) >= 6 {
		i := bytes.IndexByte(code, 0x66)
		if i < 0 || len(code)-i < 6 {
			return false
		}
		code = code[i+1:]
		rest := code
		if rest[0]&0xf0 == 0x40 {
			rest = rest[1:]
		}
		switch {
		case rest[0] == 0x81 && rest[1]&0xf8 == 0xf8:
			rest = rest[4:]
		case rest[0] == 0x83 && rest[1]&0xf8 == 0xf8:
			rest = rest[3:]
		case rest[0] == 0x3d:
			rest = rest[3:]
		default:
			continue
		}
		if len(rest) >= 2 && (rest[0] == 0x73 || rest[0] == 0x0f && rest[1] == 0x83) {
			return true
		}
	}
	return false
}

func arrayDecodeX86(ops []arrayOp, code []byte, pc uint64) []arrayOp {
	var inst x86asm.Inst
	for len(code) > 0 {
		if !decodeX86(&inst, code) {
			break
		}
		op := arrayOp{pc: pc}
		pc += uint64(inst.Len)
		code = code[inst.Len:]
		dst, src := inst.Args[0], inst.Args[1]
		op.dst = uint8(x86Register(dst) + 1)
		reg := uint8(x86Register(src) + 1)
		imm, isImm := src.(x86asm.Imm)
		if rel, ok := dst.(x86asm.Rel); ok && inst.Op != x86asm.CALL {
			op.addr, op.branch = pc+uint64(rel), true
		}
		switch inst.Op {
		case x86asm.JMP, x86asm.JL, x86asm.JGE, x86asm.JAE, x86asm.JBE, x86asm.CALL:
			if rel, ok := dst.(x86asm.Rel); ok {
				op.addr = pc + uint64(rel)
				switch inst.Op {
				case x86asm.JMP:
					op.kind = arrayJump
				case x86asm.JL:
					op.kind = arrayLT
				case x86asm.JGE:
					op.kind = arrayGE
				case x86asm.JAE:
					op.kind = arrayHS
				case x86asm.JBE:
					op.kind = arrayLS
				case x86asm.CALL:
					op.kind = arrayCall
				default:
					op.kind = arrayStop
				}
			}
		case x86asm.CMP:
			op.base = op.dst
			if inst.DataSize == 16 && isImm {
				op.kind, op.addr, op.base = arrayCmpWord, uint64(imm), boundsRegX86(dst)
			}
			if inst.DataSize == 64 {
				if isImm {
					op.kind = arrayCmpN
					op.addr = uint64(imm)
				} else if reg != 0 && op.base != 0 {
					op.kind = arrayCmp
					op.index = reg
				}
			}
		case x86asm.INC:
			if inst.DataSize == 64 {
				op.kind = arrayInc
				op.base = op.dst
			}
		case x86asm.NOP:
			op.kind = arrayPass
			op.nop = true
		case x86asm.XOR:
			if op.dst != 0 && op.dst == reg {
				op.kind = arrayZero
			}
		case x86asm.SHL:
			if inst.DataSize == 64 && isImm && imm > 0 && imm <= 6 {
				op.kind = arrayShift
				op.base = op.dst
				op.scale = 1 << imm
			}
		case x86asm.SHR, x86asm.SAR:
			if op.dst != 0 {
				op.kind = arrayClear
			}
		case x86asm.ADD:
			if inst.DataSize == 64 && reg != 0 && op.dst != 0 {
				op.kind = arrayAdd
				op.base = op.dst
				op.index = reg
				op.scale = 1
			}
		case x86asm.LEA, x86asm.MOV, x86asm.MOVSXD, x86asm.MOVZX, x86asm.MOVSX, x86asm.MOVUPS, x86asm.MOVDQU:
			decodeArrayOperand(&op, &inst, pc, reg)
		default:
			op.kind = arrayStop
		}
		ops = append(ops, op)
	}
	return ops
}

func decodeArrayOperand(op *arrayOp, inst *x86asm.Inst, pc uint64, reg uint8) {
	dst, src := inst.Args[0], inst.Args[1]
	if r, ok := dst.(x86asm.Reg); ok && r < x86asm.EAX {
		return // a partial register write is not tracked
	}
	switch mem := src.(type) {
	case x86asm.Mem:
		if mem.Segment != 0 || inst.AddrSize != 64 {
			break
		}
		switch {
		case mem.Base == x86asm.RIP && mem.Index == 0 && inst.DataSize == 64:
			op.addr = pc + uint64(int32(mem.Disp))
			switch inst.Op {
			case x86asm.LEA:
				op.kind = arrayAddress
			case x86asm.MOV:
				op.kind = arrayGlobal
			default:
				op.kind = arrayStop
			}
		case mem.Base == x86asm.RSP && mem.Index == 0:
			op.kind = arrayClear
			if inst.Op == x86asm.MOV && inst.DataSize == 64 {
				op.kind = arrayRestore
				op.addr = uint64(mem.Disp)
			}
		default:
			op.base = uint8(x86Register(mem.Base) + 1)
			op.index = uint8(x86Register(mem.Index) + 1)
			op.addr = uint64(mem.Disp)
			op.scale = mem.Scale
			if inst.Op == x86asm.LEA {
				if inst.DataSize == 64 && mem.Disp == 0 {
					op.kind = arrayAdd
				} else if inst.DataSize == 64 && mem.Index == 0 && mem.Disp > 0 && mem.Disp < 64 {
					op.kind = arrayOffset
				}
			} else if inst.MemBytes > 0 {
				op.kind = arrayLoad
				op.width = uint8(inst.MemBytes)
			}
		}
	case x86asm.Reg:
		if m, ok := dst.(x86asm.Mem); ok {
			op.kind = arrayPass
			if inst.Op == x86asm.MOV && m.Base == x86asm.RSP && m.Index == 0 && inst.DataSize == 64 {
				op.kind = arraySpill
				op.addr = uint64(m.Disp)
				op.dst = reg
			}
		} else if op.dst != 0 {
			op.kind = arrayClear
			if inst.Op == x86asm.MOV && inst.DataSize == 64 {
				op.kind = arrayMove
				op.base = reg
			}
		}
	case x86asm.Imm:
		if _, ok := dst.(x86asm.Mem); ok {
			op.kind = arrayPass
		} else if op.dst != 0 {
			op.kind = arrayConst
			op.addr = uint64(mem)
			if inst.DataSize == 32 {
				op.addr = uint64(uint32(mem))
			}
		}
	default:
		op.kind = arrayStop
	}
}
