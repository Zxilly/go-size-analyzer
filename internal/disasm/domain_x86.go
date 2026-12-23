package disasm

import (
	"bytes"

	"golang.org/x/arch/x86/x86asm"
)

// domainTripleX86 matches LEAQ (reg)(reg*2), dst. RBP and R13 need an explicit
// zero displacement.
func domainTripleX86(code []byte) bool {
	if len(code) < 5 || code[0]&0xf8 != 0x48 || code[1] != 0x8d || code[2]&7 != 4 || code[0]>>1&1 != code[0]&1 {
		return false
	}
	sib := code[3]
	if sib>>6 != 1 || sib>>3&7 != sib&7 {
		return false
	}
	mode := code[2] >> 6
	return mode == 0 && sib&7 != 5 || mode == 1 && code[4] == 0
}

// domainCandidateX86 requires a byte load, then an index multiplied by three
// close to a RIP-relative LEAQ. The decoder checks instruction boundaries.
func domainCandidateX86(code []byte) bool {
	first := bytes.Index(code, []byte{0x0f, 0xb6})
	if first < 0 {
		return false
	}
	for i := first + 1; i < len(code); i++ {
		n := bytes.IndexByte(code[i:], 0x8d)
		if n < 0 {
			return false
		}
		if i += n; !domainTripleX86(code[i-1:]) {
			continue
		}
		window := code[max(i-64, 0):min(i+64, len(code))]
		for j := 1; j+1 < len(window); j++ {
			if window[j] == 0x8d && window[j-1]&0xfb == 0x48 && window[j+1]&0xc7 == 5 {
				return true
			}
		}
	}
	return false
}

func domainFlowX86(code []byte) []domainOp {
	ops := make([]domainOp, 0, len(code)/4)
	for off := 0; off < len(code); {
		var inst x86asm.Inst
		if !decodeX86(&inst, code[off:]) {
			break
		}
		op := domainOp{off: off}
		off += inst.Len
		rel, direct := inst.Args[0].(x86asm.Rel)
		op.target = off + int(rel)
		switch {
		case inst.Op == x86asm.CALL:
			op.flow = domainCall
		case inst.Op == x86asm.JMP && direct:
			op.flow = domainJump
		case direct:
			op.flow = domainBranch
		case inst.Op == x86asm.JMP, inst.Op == x86asm.RET, inst.Op == x86asm.UD2, inst.Op == x86asm.INT:
			op.flow = domainEnd
		default:
			op.flow = domainNext
		}
		ops = append(ops, op)
	}
	return ops
}

func domainDecodeX86(code []byte, pc uint64) domainInst {
	var inst x86asm.Inst
	if !decodeX86(&inst, code) {
		return domainInst{}
	}
	for _, p := range inst.Prefix {
		if p&0xfff == x86asm.PrefixLOCK {
			return domainInst{}
		}
	}
	in := domainInst{boundsInst: boundsLowerX86(&inst, pc+uint64(inst.Len))}
	if in.kind != boundsOther {
		return in
	}
	in.uses = domainUses{in.src, in.other, in.third}
	if in.dst == 0 && inst.Op != x86asm.NOP {
		// Comparisons and stores. The lowered form omits what they read.
		for i, arg := range inst.Args {
			in.uses[i] = boundsRegX86(arg)
		}
	}
	if inst.DataSize < 32 {
		return in
	}
	switch src := inst.Args[1].(type) {
	case x86asm.Mem:
		in.byteLoad = inst.Op == x86asm.MOVZX && inst.MemBytes == 1 && !in.opaque && src.Base != x86asm.RSP
	case x86asm.Reg:
		low := src >= x86asm.AL && src <= x86asm.BL || src >= x86asm.SPB && src <= x86asm.R15B
		if inst.Op == x86asm.MOVZX && low {
			in.kind, in.bits = boundsMove, 8
		} else if inst.Op == x86asm.MOV && inst.DataSize == 32 && in.dst != 0 && in.src != 0 {
			in.kind, in.bits = boundsMove, 32
		}
	default:
	}
	return in
}
