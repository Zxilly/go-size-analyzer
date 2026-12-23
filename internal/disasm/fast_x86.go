package disasm

import "golang.org/x/arch/x86/x86asm"

// decodeX86 decodes the instruction at the start of code into inst. It reports
// false where x86asm.Decode fails or finds no operation; inst is then unspecified.
//
// x86asm interprets a table for every instruction, which dominates the cost of
// disassembly. The encodings that make up nearly all compiled code are decoded
// directly instead. For these the result is identical to x86asm's, in every
// field; anything else, including truncated input, is left to x86asm.
func decodeX86(inst *x86asm.Inst, code []byte) bool {
	if fastDecodeX86(inst, code) {
		return true
	}
	var err error
	*inst, err = x86asm.Decode(code, 64)
	return err == nil && inst.Len != 0 && inst.Op != 0
}

const (
	rexB byte = 1 << iota
	rexX
	rexR
	rexW

	rexBase = 0x40
)

var (
	fastALU = [8]x86asm.Op{x86asm.ADD, x86asm.OR, x86asm.ADC, x86asm.SBB, x86asm.AND, x86asm.SUB, x86asm.XOR, x86asm.CMP}
	// The zero entry is an undocumented alias.
	fastShift = [8]x86asm.Op{x86asm.ROL, x86asm.ROR, x86asm.RCL, x86asm.RCR, x86asm.SHL, x86asm.SHR, 0, x86asm.SAR}
	fastJcc   = [16]x86asm.Op{
		x86asm.JO, x86asm.JNO, x86asm.JB, x86asm.JAE, x86asm.JE, x86asm.JNE, x86asm.JBE, x86asm.JA,
		x86asm.JS, x86asm.JNS, x86asm.JP, x86asm.JNP, x86asm.JL, x86asm.JGE, x86asm.JLE, x86asm.JG,
	}
	fastCMOV = [16]x86asm.Op{
		x86asm.CMOVO, x86asm.CMOVNO, x86asm.CMOVB, x86asm.CMOVAE, x86asm.CMOVE, x86asm.CMOVNE, x86asm.CMOVBE, x86asm.CMOVA,
		x86asm.CMOVS, x86asm.CMOVNS, x86asm.CMOVP, x86asm.CMOVNP, x86asm.CMOVL, x86asm.CMOVGE, x86asm.CMOVLE, x86asm.CMOVG,
	}
	fastSET = [16]x86asm.Op{
		x86asm.SETO, x86asm.SETNO, x86asm.SETB, x86asm.SETAE, x86asm.SETE, x86asm.SETNE, x86asm.SETBE, x86asm.SETA,
		x86asm.SETS, x86asm.SETNS, x86asm.SETP, x86asm.SETNP, x86asm.SETL, x86asm.SETGE, x86asm.SETLE, x86asm.SETG,
	}
)

// fastMem holds the common operands disp(base), for whole words at small offsets.
// Converting a Mem to an Arg allocates, and these are most of the operands that
// compiled code uses. The table is never written after initialization.
var fastMem = func() (table [16][64]x86asm.Arg) {
	for base := range table {
		for word := range table[base] {
			m := x86asm.Mem{Base: x86asm.RAX + x86asm.Reg(base), Disp: int64(word) * 8}
			if base&7 == 4 {
				m.Scale = 1 // encoded with a SIB byte
			}
			table[base][word] = m
		}
	}
	return table
}()

func boxMem(m x86asm.Mem) x86asm.Arg {
	base, word := uint(m.Base)-uint(x86asm.RAX), uint64(m.Disp)/8
	if base < 16 && word < 64 && m.Disp&7 == 0 && m.Index == 0 && (m.Scale == 1) == (base&7 == 4) && m.Scale <= 1 {
		return fastMem[base][word]
	}
	return m
}

// fastX86 is the state of decoding one instruction. used collects the REX bits
// that had an effect, because x86asm marks a fully used prefix as implicit.
type fastX86 struct {
	code      []byte
	pos       int
	rex, used byte
	opcode    uint32

	reg, rm  byte // include their REX extension
	isMem    bool
	mem      x86asm.Mem
	disp     int // position of the displacement
	dispSize int
}

// fastDecodeX86 reports false for every encoding it does not handle. The caller
// must then decode again: inst may have been changed.
func fastDecodeX86(inst *x86asm.Inst, code []byte) bool {
	if len(code) > 15 {
		code = code[:15]
	}
	if len(code) == 0 {
		return false
	}
	d := fastX86{code: code, pos: 1}
	b := code[0]
	if b&0xf0 == 0x40 {
		if len(code) < 2 {
			return false
		}
		d.rex, d.pos = b, 2
		b = code[1]
	}
	d.opcode = uint32(b) << 24
	*inst = x86asm.Inst{Mode: 64, AddrSize: 64, DataSize: 32}
	if d.rex&rexW != 0 {
		inst.DataSize = 64
	}

	var ok bool
	if b == 0x0f {
		ok = d.twoByte(inst)
	} else {
		ok = d.oneByte(inst, b)
	}
	if !ok {
		return false
	}
	inst.Opcode, inst.Len = d.opcode, d.pos
	if d.rex != 0 {
		if d.used != 0 {
			d.used |= rexBase
		}
		inst.Prefix[0] = x86asm.Prefix(d.rex)
		if d.rex&^d.used == 0 {
			inst.Prefix[0] |= x86asm.PrefixImplicit
		}
	}
	return true
}

func (d *fastX86) oneByte(inst *x86asm.Inst, b byte) bool {
	switch {
	case b < 0x40:
		inst.Op = fastALU[b>>3]
		return b&7 < 4 && d.modrm() && d.operands(inst, b)
	case b >= 0x50 && b < 0x60:
		inst.Op = x86asm.PUSH
		if b >= 0x58 {
			inst.Op = x86asm.POP
		}
		d.used |= d.rex & (rexW | rexB)
		inst.Args[0] = x86asm.RAX + x86asm.Reg(b&7|d.rex&rexB<<3)
		return true
	case b >= 0x70 && b < 0x80:
		inst.Op = fastJcc[b&15]
		return d.relative(inst, 1)
	case b >= 0xb8 && b < 0xc0:
		if d.rex&rexW != 0 {
			return false // MOVABS
		}
		inst.Op = x86asm.MOV
		d.used |= d.rex & rexB
		inst.Args[0] = x86asm.EAX + x86asm.Reg(b&7|d.rex&rexB<<3)
		return d.immediate(inst, 1, 4)
	}
	switch b {
	case 0x84, 0x85:
		inst.Op = x86asm.TEST
		return d.modrm() && d.operands(inst, b&1)
	case 0x88, 0x89, 0x8a, 0x8b:
		inst.Op = x86asm.MOV
		return d.modrm() && d.operands(inst, b&3)
	case 0x8d:
		inst.Op = x86asm.LEA
		if !d.modrm() || !d.isMem {
			return false
		}
		inst.Args[0] = d.general(d.reg)
		d.memory(inst, 1, 0)
		return true
	case 0x63:
		if d.rex&rexW == 0 || !d.modrm() {
			return false
		}
		inst.Op = x86asm.MOVSXD
		inst.Args[0] = d.general(d.reg)
		if d.isMem {
			d.memory(inst, 1, 4)
		} else {
			inst.Args[1] = x86asm.EAX + x86asm.Reg(d.rm)
		}
		return true
	case 0x80, 0x81, 0x83:
		if !d.modrm() {
			return false
		}
		inst.Op = fastALU[d.reg&7]
		if b == 0x80 {
			d.byteOperand(inst, 0)
			return d.unsignedByte(inst, 1)
		}
		d.wordOperand(inst, 0)
		if b == 0x81 {
			return d.immediate(inst, 1, 4)
		}
		return d.immediate(inst, 1, 1)
	case 0xc1, 0xd1, 0xd3:
		if !d.modrm() || fastShift[d.reg&7] == 0 {
			return false
		}
		inst.Op = fastShift[d.reg&7]
		d.wordOperand(inst, 0)
		switch b {
		case 0xd1:
			inst.Args[1] = x86asm.Imm(1)
			return true
		case 0xd3:
			inst.Args[1] = x86asm.CL
			return true
		}
		return d.unsignedByte(inst, 1)
	case 0xc6, 0xc7:
		if !d.modrm() || d.reg&7 != 0 {
			return false
		}
		inst.Op = x86asm.MOV
		if b == 0xc6 {
			d.byteOperand(inst, 0)
			return d.unsignedByte(inst, 1)
		}
		d.wordOperand(inst, 0)
		return d.immediate(inst, 1, 4)
	case 0xf7:
		if !d.modrm() {
			return false
		}
		switch d.reg & 7 {
		case 0:
			inst.Op = x86asm.TEST
			d.wordOperand(inst, 0)
			return d.immediate(inst, 1, 4)
		case 2:
			inst.Op = x86asm.NOT
		case 3:
			inst.Op = x86asm.NEG
		case 4:
			inst.Op = x86asm.MUL
		case 5:
			inst.Op = x86asm.IMUL
		case 6:
			inst.Op = x86asm.DIV
		case 7:
			inst.Op = x86asm.IDIV
		default:
			return false
		}
		d.wordOperand(inst, 0)
		return true
	case 0xff:
		if !d.modrm() {
			return false
		}
		switch d.reg & 7 {
		case 0:
			inst.Op = x86asm.INC
		case 1:
			inst.Op = x86asm.DEC
		case 2, 4:
			if d.rex&rexW != 0 {
				return false
			}
			inst.Op = x86asm.CALL
			if d.reg&7 == 4 {
				inst.Op = x86asm.JMP
			}
			if d.isMem {
				d.memory(inst, 0, 8)
			} else {
				inst.Args[0] = x86asm.RAX + x86asm.Reg(d.rm)
			}
			return true
		default:
			return false
		}
		d.wordOperand(inst, 0)
		return true
	}
	// The compiler has no use for a REX prefix here.
	if d.rex != 0 {
		return false
	}
	switch b {
	case 0x90:
		inst.Op = x86asm.NOP
		return true
	case 0xc3:
		inst.Op = x86asm.RET
		return true
	case 0xcc:
		inst.Op = x86asm.INT
		inst.Args[0] = x86asm.Imm(3)
		return true
	case 0xe8:
		inst.Op = x86asm.CALL
		return d.relative(inst, 4)
	case 0xe9:
		inst.Op = x86asm.JMP
		return d.relative(inst, 4)
	case 0xeb:
		inst.Op = x86asm.JMP
		return d.relative(inst, 1)
	}
	return false
}

func (d *fastX86) twoByte(inst *x86asm.Inst) bool {
	if d.pos >= len(d.code) {
		return false
	}
	b := d.code[d.pos]
	d.pos++
	d.opcode |= uint32(b) << 16
	switch b & 0xf0 {
	case 0x40:
		inst.Op = fastCMOV[b&15]
		return d.modrm() && d.operands(inst, 3)
	case 0x80:
		inst.Op = fastJcc[b&15]
		return d.relative(inst, 4)
	case 0x90:
		if !d.modrm() || d.reg&7 != 0 {
			return false
		}
		inst.Op = fastSET[b&15]
		d.byteOperand(inst, 0)
		return true
	}
	switch b {
	case 0x10, 0x11, 0x57:
		if !d.modrm() {
			return false
		}
		inst.Op = x86asm.MOVUPS
		if b == 0x57 {
			inst.Op = x86asm.XORPS
		}
		reg, rm := 0, 1
		if b == 0x11 {
			reg, rm = 1, 0
		}
		inst.Args[reg] = x86asm.X0 + x86asm.Reg(d.reg)
		if d.isMem {
			d.memory(inst, rm, 16)
		} else {
			inst.Args[rm] = x86asm.X0 + x86asm.Reg(d.rm)
		}
		return true
	case 0x1f:
		if d.rex&rexW != 0 || !d.modrm() || d.reg&7 != 0 {
			return false
		}
		inst.Op = x86asm.NOP
		d.wordOperand(inst, 0)
		return true
	case 0xaf:
		inst.Op = x86asm.IMUL
		return d.modrm() && d.operands(inst, 3)
	case 0xb6, 0xbe, 0xb7, 0xbf:
		if !d.modrm() {
			return false
		}
		inst.Op = x86asm.MOVZX
		if b&8 != 0 {
			inst.Op = x86asm.MOVSX
		}
		inst.Args[0] = d.general(d.reg)
		switch {
		case b&1 == 0:
			d.byteOperand(inst, 1)
		case d.isMem:
			d.memory(inst, 1, 2)
		default:
			inst.Args[1] = x86asm.AX + x86asm.Reg(d.rm)
		}
		return true
	}
	return false
}

// modrm reads the ModR/M byte, the SIB byte and the displacement.
func (d *fastX86) modrm() bool {
	if d.pos >= len(d.code) {
		return false
	}
	b := d.code[d.pos]
	d.pos++
	d.record(b)
	d.used |= d.rex & rexR
	d.reg = b>>3&7 | d.rex&rexR<<1
	mod, rm := b>>6, b&7
	if mod == 3 {
		d.used |= d.rex & rexB
		d.rm = rm | d.rex&rexB<<3
		return true
	}
	d.isMem = true
	base := rm
	if rm == 4 {
		if d.pos >= len(d.code) {
			return false
		}
		sib := d.code[d.pos]
		d.pos++
		d.record(sib)
		d.used |= d.rex & rexX
		d.mem.Scale = 1 << (sib >> 6)
		if index := sib>>3&7 | d.rex&rexX<<2; index != 4 {
			d.mem.Index = x86asm.RAX + x86asm.Reg(index)
		}
		base = sib & 7
	}
	d.used |= d.rex & rexB
	switch {
	case mod != 0 || base != 5:
		d.mem.Base = x86asm.RAX + x86asm.Reg(base|d.rex&rexB<<3)
	case rm != 4:
		d.mem.Base = x86asm.RIP
	default:
	}
	switch {
	case mod == 1:
		if d.pos >= len(d.code) {
			return false
		}
		d.mem.Disp = int64(int8(d.code[d.pos]))
		d.disp, d.dispSize = d.pos, 1
	case mod == 2 || base == 5:
		if d.pos+4 > len(d.code) {
			return false
		}
		d.mem.Disp = int64(int32(arrayLE.Uint32(d.code[d.pos:])))
		d.disp, d.dispSize = d.pos, 4
	default:
	}
	d.pos += d.dispSize
	return true
}

// record adds the byte just read to the opcode field, which holds everything
// after the prefixes that is not a displacement or an immediate.
func (d *fastX86) record(b byte) {
	n := d.pos - 1
	if d.rex != 0 {
		n--
	}
	d.opcode |= uint32(b) << (24 - 8*n)
}

func (d *fastX86) general(r byte) x86asm.Reg {
	d.used |= d.rex & rexW
	if d.rex&rexW != 0 {
		return x86asm.RAX + x86asm.Reg(r)
	}
	return x86asm.EAX + x86asm.Reg(r)
}

func (d *fastX86) low(r byte) x86asm.Reg {
	if d.rex != 0 && r >= 4 {
		d.used |= rexBase
		return x86asm.SPB + x86asm.Reg(r-4)
	}
	return x86asm.AL + x86asm.Reg(r)
}

func (d *fastX86) memory(inst *x86asm.Inst, arg, size int) {
	inst.Args[arg] = boxMem(d.mem)
	inst.MemBytes = size
	if d.mem.Base == x86asm.RIP {
		inst.PCRel, inst.PCRelOff = d.dispSize, d.disp
	}
}

func (d *fastX86) wordOperand(inst *x86asm.Inst, arg int) {
	d.used |= d.rex & rexW
	if d.isMem {
		d.memory(inst, arg, inst.DataSize/8)
	} else {
		inst.Args[arg] = d.general(d.rm)
	}
}

func (d *fastX86) byteOperand(inst *x86asm.Inst, arg int) {
	if d.isMem {
		d.memory(inst, arg, 1)
	} else {
		inst.Args[arg] = d.low(d.rm)
	}
}

// operands sets the two operands selected by the low opcode bits: bit 0 is the
// width and bit 1 makes the register operand the destination.
func (d *fastX86) operands(inst *x86asm.Inst, form byte) bool {
	reg, rm := 1, 0
	if form&2 != 0 {
		reg, rm = 0, 1
	}
	if form&1 != 0 {
		inst.Args[reg] = d.general(d.reg)
		d.wordOperand(inst, rm)
	} else {
		inst.Args[reg] = d.low(d.reg)
		d.byteOperand(inst, rm)
	}
	return true
}

func (d *fastX86) signed(size int) (int64, bool) {
	if d.pos+size > len(d.code) {
		return 0, false
	}
	p := d.pos
	d.pos += size
	if size == 1 {
		return int64(int8(d.code[p])), true
	}
	return int64(int32(arrayLE.Uint32(d.code[p:]))), true
}

func (d *fastX86) immediate(inst *x86asm.Inst, arg, size int) bool {
	v, ok := d.signed(size)
	inst.Args[arg] = x86asm.Imm(v)
	return ok
}

// unsignedByte is the immediate of byte operations and shifts.
func (d *fastX86) unsignedByte(inst *x86asm.Inst, arg int) bool {
	v, ok := d.signed(1)
	inst.Args[arg] = x86asm.Imm(uint8(v))
	return ok
}

func (d *fastX86) relative(inst *x86asm.Inst, size int) bool {
	if d.rex != 0 {
		return false
	}
	inst.PCRelOff, inst.PCRel = d.pos, size
	v, ok := d.signed(size)
	inst.Args[0] = x86asm.Rel(v)
	return ok
}
