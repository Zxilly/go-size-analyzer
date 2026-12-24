package disasm

import (
	"bytes"

	"golang.org/x/arch/x86/x86asm"
)

// A negative immediate alone is common (especially -1). Look for the
// following jump over INCQ too, allowing alignment padding before it.
func negativeCandidateX86(code []byte) bool {
	for len(code) >= 9 {
		i := bytes.IndexByte(code, 0xc7)
		if i < 0 || i+6 >= len(code) {
			return false
		}
		if i > 0 && code[i-1]&0xfe == 0x48 && code[i+1]&0xf8 == 0xc0 && code[i+5]&0x80 != 0 {
			for j := i + 6; j+5 <= len(code) && j <= i+21; j++ {
				size := 2
				if code[j] == 0xe9 {
					size = 5
				} else if code[j] != 0xeb {
					continue
				}
				k := j + size
				if k+3 <= len(code) && code[k] == code[i-1] && code[k+1] == 0xff && code[k+2] == code[i+1] {
					return true
				}
			}
		}
		code = code[i+1:]
	}
	return false
}

// negativeArray recovers the visited prefix of a static array in a loop
// with warm-up iterations. For example:
//
//	for i := -k; i < n; i++ {
//	    step()
//	    if i >= 0 { use(table[i]) }
//	}
//
// The comparison alone says nothing about the table. Require a unit
// increment, a sign test on that same register, two direct back edges and
// an unconditional indexed read on the nonnegative path. Reject any other
// branch, call or change of the induction variable in either path.
func negativeArray(ops []arrayOp, cmp int, code []byte, pc uint64, arch string) (PossibleStr, bool) {
	var none PossibleStr
	idx, n := ops[cmp].base, ops[cmp].addr
	if idx == 0 || n < 2 || n > boundsCount || arch == "amd64" && idx == 5 {
		return none, false
	}
	first, head, ok := negativeHead(ops, cmp, idx, code, pc, arch)
	if !ok {
		return none, false
	}
	end, ok := arrayOpAt(ops, ops[cmp+1].addr)
	if !ok || end > cmp+96 {
		return none, false
	}
	// amd64 may align the exit with NOPs after the last back edge.
	for end > cmp+7 && ops[end-1].nop {
		end--
	}
	if end < cmp+7 || ops[end-1].kind != arrayJump || ops[end-1].addr != head {
		return none, false
	}
	// Some versions rematerialize the table address on the skip path.
	skip := end - 1
	if ops[skip-1].kind == arrayAddress && ops[skip-1].dst != idx {
		skip--
	}
	if ops[skip-1].kind != arrayJump || ops[skip-1].addr != head {
		return none, false
	}

	var ref PossibleStr
	signed := false
	for i := cmp + 2; i < skip-1; i++ {
		op := ops[i]
		if op.branch {
			if signed || op.addr != ops[skip].pc || !negativeSign(ops, i, idx, code, pc, arch) {
				return none, false
			}
			signed = true
			continue
		}
		in, _ := boundsDecode(code[op.pc-pc:], op.pc, arch)
		if in.kind == boundsReject || in.kind == boundsEnd || in.dst == idx || in.pair == idx || in.writeback {
			return none, false
		}
		if !in.mem {
			continue
		}
		if !in.load && in.index == idx && ref.Size != 0 {
			continue
		}
		prev := ops[i-1]
		if !signed || ref.Size != 0 || !in.load || in.opaque || in.disp != 0 || in.width == 0 || in.times != in.width ||
			prev.kind != arrayAddress || in.base != prev.dst || in.index != idx {
			return none, false
		}
		ref = PossibleStr{Addr: prev.addr, Size: n * uint64(in.width), PC: op.pc, Array: true}
	}
	if ref.Size == 0 {
		return none, false
	}
	// Another entry could bypass the initializer or the sign test.
	exit := ops[cmp+1].addr
	for _, op := range ops {
		if op.branch && (op.pc < first || op.pc >= exit) && first < op.addr && op.addr < exit {
			return none, false
		}
	}
	return ref, true
}

func negativeHead(ops []arrayOp, cmp int, idx uint8, code []byte, pc uint64, arch string) (start, increment uint64, ok bool) {
	// Look back through the increment and register moves at the loop join.
	j := cmp - 1
	for ; j >= 2 && cmp-j <= 4 && ops[j].kind != arrayInc; j-- {
		in, _ := boundsDecode(code[ops[j].pc-pc:], ops[j].pc, arch)
		if in.mem || in.kind == boundsReject || in.kind == boundsEnd || in.dst == idx || in.pair == idx {
			return 0, 0, false
		}
	}
	if j < 2 || ops[j].kind != arrayInc || ops[j].dst != idx || ops[j].base != idx ||
		ops[j-1].kind != arrayJump || ops[j-1].addr != ops[cmp].pc {
		return 0, 0, false
	}
	k := j - 2
	for k > 0 && ops[k].nop {
		k--
	}
	first := ops[k]
	if first.dst != idx {
		return 0, 0, false
	}
	if arch == "arm64" {
		return first.pc, ops[j].pc, arrayLE.Uint32(code[first.pc-pc:])&0xffe00000 == 0x92800000 // MOVN X
	}
	return first.pc, ops[j].pc, first.kind == arrayConst && int64(first.addr) < 0
}

func negativeSign(ops []arrayOp, i int, idx uint8, code []byte, pc uint64, arch string) bool {
	if arch == "arm64" {
		ins := arrayLE.Uint32(code[ops[i].pc-pc:])
		return ins&0xfff80000 == 0xb7f80000 && uint8(ins&31)+1 == idx // TBNZ $63
	}
	var inst x86asm.Inst
	return ops[i].kind == arrayLT && decodeX86(&inst, code[ops[i-1].pc-pc:]) &&
		inst.Op == x86asm.TEST && inst.DataSize == 64 && boundsRegX86(inst.Args[0]) == idx && inst.Args[0] == inst.Args[1]
}
