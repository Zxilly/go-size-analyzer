package disasm

import "golang.org/x/arch/x86/x86asm"

// wordIndex verifies the unsigned comparison guards a freshly loaded
// uint16. The compiler eliminates a redundant panic when the source checks
// the range itself. Don't propagate the limit through arbitrary arithmetic,
// truncations, or joins: the checked and scaled values must be identical.
func wordIndex(ops []arrayOp, i int, code []byte, pc uint64, arch string) uint8 {
	reg := ops[i].base
	previous := code[ops[i-1].pc-pc:]
	if arch == "amd64" {
		var inst x86asm.Inst
		if decodeX86(&inst, previous) && inst.Op == x86asm.MOVZX && inst.MemBytes == 2 &&
			inst.DataSize >= 32 && boundsRegX86(inst.Args[0]) == reg {
			return reg
		}
		return 0
	}
	ins := arrayLE.Uint32(previous)
	if ins&0xffe0ffe0 == 0xaa0003e0 && uint8(ins&31)+1 == reg && i >= 2 && !ops[i-1].join {
		reg = uint8(ins>>16&31) + 1
		ins = arrayLE.Uint32(code[ops[i-2].pc-pc:])
	}
	if ins&0xffc00000 == 0x79400000 && reg < 32 && uint8(ins&31)+1 == reg {
		return reg
	}
	return 0
}
