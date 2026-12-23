package disasm

import (
	"encoding/binary"

	"golang.org/x/arch/x86/x86asm"
)

// ScalarLookup recognizes the leaf-function form of walk.tryLookupTable.
// The unsigned guard must skip precisely one scaled load and its return.
// These are scalar values, unlike a jump table containing code pointers.
func ScalarLookup(code []byte, pc uint64, arch string) (PossibleStr, bool) {
	if len(code) < 16 || pc+uint64(len(code)) < pc {
		return PossibleStr{}, false
	}
	var base, count, width uint64
	switch arch {
	case "amd64":
		base, count, width = lookupX86(code, pc)
	case "arm64":
		base, count, width = lookupARM(code, pc)
	default:
		return PossibleStr{}, false
	}
	// The compiler requires at least four cases. Keep bounds independent
	// of the size of the untrusted input, even for a synthetic comparison.
	if base == 0 || width == 0 || count < 4 || count > 1<<20 || base%width != 0 || base+count*width < base {
		return PossibleStr{}, false
	}
	return PossibleStr{Addr: base, Size: count * width, Array: true}, true
}

func lookupX86(code []byte, pc uint64) (address, count, width uint64) {
	if code[0]&0xfe != 0x48 || code[1] != 0x83 && code[1] != 0x81 {
		return 0, 0, 0
	}
	cmp, err := x86asm.Decode(code, 64)
	idx, isReg := cmp.Args[0].(x86asm.Reg)
	last, isImm := cmp.Args[1].(x86asm.Imm)
	if err != nil || cmp.Op != x86asm.CMP || cmp.DataSize != 64 || !isReg || !isImm || last < 0 {
		return 0, 0, 0
	}
	code = code[cmp.Len:]
	branch, err := x86asm.Decode(code, 64)
	rel, ok := branch.Args[0].(x86asm.Rel)
	if err != nil || !ok || branch.Op != x86asm.JA || rel <= 0 || int(rel) >= len(code)-branch.Len {
		return 0, 0, 0
	}
	code = code[branch.Len:][:rel]
	lea, err := x86asm.Decode(code, 64)
	dst, isReg := lea.Args[0].(x86asm.Reg)
	mem, isMem := lea.Args[1].(x86asm.Mem)
	if err != nil || lea.Op != x86asm.LEA || lea.DataSize != 64 || lea.AddrSize != 64 || !isReg || !isMem || dst == idx {
		return 0, 0, 0
	}
	addr, ok := ripAddress(mem, pc+uint64(cmp.Len+branch.Len), lea.Len)
	if !ok {
		return 0, 0, 0
	}
	code = code[lea.Len:]
	load, err := x86asm.Decode(code, 64)
	if err != nil || load.Len+1 != len(code) || code[load.Len] != 0xc3 {
		return 0, 0, 0
	}
	switch load.Op {
	case x86asm.MOV, x86asm.MOVZX, x86asm.MOVSX, x86asm.MOVSXD:
	default:
		return 0, 0, 0
	}
	m, ok := load.Args[1].(x86asm.Mem)
	if !ok || load.AddrSize != 64 || m.Base != dst || m.Index != idx || m.Segment != 0 || m.Disp != 0 || int(m.Scale) != load.MemBytes {
		return 0, 0, 0
	}
	return addr, uint64(last) + 1, uint64(m.Scale)
}

func lookupARM(code []byte, pc uint64) (address, count, width uint64) {
	if len(code) < 28 {
		return 0, 0, 0
	}
	u := binary.LittleEndian.Uint32
	cmp := u(code)
	// CMP Xidx, #last; B.HI default; ADRP + ADD; LDR; RET
	if cmp&0xffc0001f != 0xf100001f || u(code[4:]) != 0x540000a8 || u(code[20:]) != 0xd65f03c0 {
		return 0, 0, 0
	}
	page, add, load := u(code[8:]), u(code[12:]), u(code[16:])
	base, idx := page&31, cmp>>5&31
	if page&0x9f000000 != 0x90000000 || base == idx || base == 31 || idx == 31 ||
		add&0xffc003ff != 0x91000000|base<<5|base {
		return 0, 0, 0
	}
	if load>>5&31 != base || load>>16&31 != idx {
		return 0, 0, 0
	}
	switch load & 0xffe0fc00 {
	case 0x38606800, 0x78607800, 0xb8607800, 0xb8a07800, 0xf8607800: // LDRB/H/W, LDRSW, LDR X
	default:
		return 0, 0, 0
	}
	delta := signExtend(((page>>5)&0x7ffff)<<2|(page>>29)&3, 21) << 12
	addr := ((pc + 8) &^ 4095) + uint64(delta) + uint64(add>>10&4095)
	return addr, uint64(cmp>>10&4095) + 1, 1 << (load >> 30)
}
