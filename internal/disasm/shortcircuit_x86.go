package disasm

import "golang.org/x/arch/x86/x86asm"

func shortTestX86(code []byte, loaded uint8, element bool) bool {
	var inst x86asm.Inst
	if !decodeX86(&inst, code) || inst.Op != x86asm.CMP && inst.Op != x86asm.TEST {
		return false
	}
	if _, imm := inst.Args[1].(x86asm.Imm); !imm && (inst.Op != x86asm.TEST || inst.Args[0] != inst.Args[1]) {
		return false
	}
	if _, mem := inst.Args[0].(x86asm.Mem); mem {
		return element
	}
	return loaded != 0 && boundsRegX86(inst.Args[0]) == loaded
}

// zeroExtendX86 accepts MOVL, MOVBLZX and MOVWLZX (or their 64-bit forms).
func zeroExtendX86(code []byte) bool {
	var inst x86asm.Inst
	if !decodeX86(&inst, code) {
		return false
	}
	switch inst.Op {
	case x86asm.MOVZX:
		return inst.DataSize >= 32
	case x86asm.MOV:
		if inst.DataSize != 32 {
			return false
		}
		switch inst.Args[1].(type) {
		case x86asm.Mem, x86asm.Reg:
			return true
		default:
			return false
		}
	default:
		return false
	}
}
