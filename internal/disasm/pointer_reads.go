package disasm

import (
	"math/bits"
	"sort"

	"golang.org/x/arch/x86/x86asm"
)

// A pointer table lookup has three separate memory operations: a slice
// header load, a scaled pointer load from the slice and one or more field
// reads through the result. Only follow copies of the two pointer values.
// In particular, the spacing of the pointed-to objects proves no size.
type pointerAccess struct {
	base, index, dst, src uint8 // one-based, zero means absent
	disp                  int64
	width                 uint8
	read, indexed, store  bool
	address               bool
	length, checked       uint8 // second result of LDP, or operands of CMP
}

func pointerAccessX86(code []byte) pointerAccess {
	var inst x86asm.Inst
	if !decodeX86(&inst, code) || inst.AddrSize != 64 {
		return pointerAccess{}
	}
	if inst.Op == x86asm.CMP && inst.DataSize == 64 && inst.MemBytes == 0 {
		return pointerAccess{checked: boundsRegX86(inst.Args[0]), length: boundsRegX86(inst.Args[1])}
	}
	if inst.Op == x86asm.LEA {
		if m, ok := inst.Args[1].(x86asm.Mem); ok && m.Base == x86asm.RSP {
			return pointerAccess{address: true, disp: m.Disp}
		}
	}
	if inst.MemBytes <= 0 || inst.MemBytes > 16 {
		return pointerAccess{}
	}
	m, load := inst.Args[1].(x86asm.Mem)
	if !load {
		var ok bool
		if m, ok = inst.Args[0].(x86asm.Mem); !ok {
			return pointerAccess{}
		}
	}
	if m.Segment != 0 {
		return pointerAccess{}
	}
	a := pointerAccess{base: boundsRegX86(m.Base), index: boundsRegX86(m.Index), disp: m.Disp, width: uint8(inst.MemBytes)}
	switch inst.Op {
	case x86asm.MOV:
		if load {
			a.read = true
			a.dst = boundsRegX86(inst.Args[0])
			a.indexed = a.index != 0 && m.Scale == 8
		} else {
			a.store = true
			a.src = boundsRegX86(inst.Args[1])
		}
	case x86asm.CMP, x86asm.TEST:
		a.read = true
	case x86asm.MOVZX, x86asm.MOVSX, x86asm.MOVSXD, x86asm.ADD, x86asm.SUB, x86asm.IMUL, x86asm.OR, x86asm.AND, x86asm.XOR:
		a.read = load
		a.store = !load
	default:
		a.store = !load
	}
	return a
}

func pointerAccessARM(code []byte) pointerAccess {
	ins := arrayLE.Uint32(code)
	if ins&0xffe0fc1f == 0xeb00001f { // CMP Xn, Xm
		return pointerAccess{checked: uint8(ins>>5&31) + 1, length: uint8(ins>>16&31) + 1}
	}
	if ins&0xff8003e0 == 0x910003e0 { // ADD Xd, SP, #imm
		return pointerAccess{address: true, disp: int64(ins>>10&4095) << ((ins >> 22 & 1) * 12)}
	}
	if ins&0x0a000000 != 0x08000000 {
		return pointerAccess{}
	}
	in := boundsMemoryARM(ins, uint8(ins&31)+1, uint8(ins>>5&31)+1, uint8(ins>>16&31)+1, uint8(ins>>10&31)+1)
	if !in.mem || in.opaque || in.writeback {
		return pointerAccess{}
	}
	a := pointerAccess{base: in.base, index: in.index, disp: in.disp, width: in.width, read: in.load, store: !in.load}
	if ins&0xffc00000 == 0xa9400000 { // LDP Xd, Xlen, [Xn]
		a.dst = in.dst
		a.length = in.pair
	}
	if ins>>27&7 == 7 && ins>>26&1 == 0 {
		a.dst = in.dst
		a.indexed = in.index != 0 && in.times == 8
		if !in.load {
			a.src = uint8(ins&31) + 1
		}
	}
	return a
}

type pointerFlow struct {
	ops       []descriptorOp
	mem       []pointerAccess
	pc        uint64
	stack     uint8
	code      []byte
	condition func([]byte) sliceReadCond
	budget    int
	addressed map[int64]bool
}

type pointerPath struct {
	i             int
	reg           uint8 // zero tracks a stack spill
	length, index uint8
	leaf          bool
	slot          int64
}

// A checked index can be used at the start of one successor only. Require
// the comparison to dominate the branch and consume the same slice length.
func (p *pointerFlow) checkedIndex(path pointerPath, op descriptorOp) (taken, fall uint8) {
	if path.leaf || path.i == 0 || op.kind != descriptorBranch || op.entry != 0 {
		return 0, 0
	}
	cmp := p.mem[path.i-1]
	if cmp.length != path.length {
		return 0, 0
	}
	switch p.condition(p.code[op.offset:]) {
	case sliceReadLess:
		return cmp.checked, 0
	case sliceReadGreaterEqual:
		return 0, cmp.checked
	default:
		return 0, 0
	}
}

// pointerReadSize returns only a prefix for which every byte has a read.
// It is a lower bound, never an inferred ABI size or a stride between leaves.
func (p *pointerFlow) pointerReadSize(i int) uint64 {
	a := p.mem[i]
	if a.disp != 0 {
		return 0
	}
	reg, length := a.dst, a.length
	if length == 0 && a.width == 8 && i+1 < len(p.mem) && p.mem[i+1].read && p.mem[i+1].width == 8 && p.mem[i+1].disp == 8 {
		i++
		length = p.mem[i].dst
	}
	if reg == 0 || reg == p.stack || length == 0 || length == p.stack || reg == length {
		return 0
	}
	var fields uint64
	work := []pointerPath{{i: i + 1, reg: reg, length: length}}
	seen := make(map[pointerPath]struct{})
	for len(work) > 0 {
		path := work[len(work)-1]
		work = work[:len(work)-1]
		for ; path.i < len(p.ops); path.i++ {
			p.budget--
			if p.budget < 0 {
				return 0
			}
			op := p.ops[path.i]
			if op.entry != 0 {
				if _, ok := seen[path]; ok {
					break
				}
				seen[path] = struct{}{}
			}
			if op.kind == descriptorBranch || op.kind == descriptorJump {
				taken, fall := p.checkedIndex(path, op)
				path.index = fall
				off := op.value - p.pc
				j := sort.Search(len(p.ops), func(j int) bool { return uint64(p.ops[j].offset) >= off })
				if j < len(p.ops) && uint64(p.ops[j].offset) == off {
					to := path
					to.i = j
					to.index = taken
					work = append(work, to)
				}
				if op.kind == descriptorJump {
					break
				}
				continue
			}
			if op.kind == descriptorStop || op.kind == descriptorCall || op.kind == descriptorHelper {
				break
			}
			a := p.mem[path.i]
			if path.reg == 0 {
				if op.writes&(1<<(p.stack-1)) != 0 {
					break
				}
				if a.base != p.stack {
					continue
				}
				if a.store && (a.index != 0 || a.disp < path.slot+8 && a.disp+int64(a.width) > path.slot) {
					break
				}
				if a.read && a.disp == path.slot && a.width == 8 && a.index == 0 && a.dst != 0 && a.dst != p.stack {
					work = append(work, pointerPath{i: path.i + 1, reg: a.dst, leaf: true})
				}
				continue
			}
			if op.kind == descriptorCopy && op.value == 0 && op.dst != op.src && op.dst+1 != p.stack {
				to := path
				to.index = 0
				to.i++
				switch op.src + 1 {
				case path.reg:
					to.reg = op.dst + 1
				case path.length:
					to.length = op.dst + 1
				default:
					to.reg = 0
				}
				if to.reg != 0 && to.reg != to.length {
					work = append(work, to)
				}
			}
			if a.base == path.reg && a.read {
				if !path.leaf && a.indexed && a.index == path.index && a.width == 8 && a.disp == 0 && a.dst != 0 && a.dst != p.stack {
					work = append(work, pointerPath{i: path.i + 1, reg: a.dst, leaf: true})
				}
				if path.leaf && a.index == 0 && a.disp >= 0 && a.disp <= 64-int64(a.width) {
					fields |= (uint64(1)<<a.width - 1) << a.disp
				}
			}
			if path.leaf && a.store && a.src == path.reg && a.base == p.stack && a.index == 0 && a.width == 8 && a.disp >= 0 && a.disp%8 == 0 && !p.addressed[a.disp] {
				work = append(work, pointerPath{i: path.i + 1, slot: a.disp, leaf: true})
			}
			path.index = 0
			if op.writes&(1<<(path.reg-1)) != 0 || !path.leaf && op.writes&(1<<(path.length-1)) != 0 {
				break
			}
		}
	}
	return uint64(bits.TrailingZeros64(^fields))
}

func tracePointerReads(code []byte, pc uint64, arch string, loads []uint64) []uint64 {
	if len(loads) == 0 || len(loads) > 32 || len(code) > descriptorCodeLimit || pc+uint64(len(code)) < pc {
		return nil
	}
	decode, access, stack := descriptorDecodeX86, pointerAccessX86, uint8(5)
	if arch == "arm64" {
		decode, access, stack = descriptorDecodeA64, pointerAccessARM, 32
	} else if arch != "amd64" {
		return nil
	}
	f := acquireDescriptorFlow()
	defer f.release()
	if !decode(f, code, pc) || !f.link(uint64(len(code)), pc, nil, arch) {
		return nil
	}
	p := pointerFlow{ops: f.ops, mem: make([]pointerAccess, len(f.ops)), stack: stack, pc: pc, budget: 1 << 17}
	p.code, p.condition = code, sliceReadConditionX86
	if arch == "arm64" {
		p.condition = sliceReadConditionA64
	}
	for i, op := range f.ops {
		p.mem[i] = access(code[op.offset:])
		// Compiler spill slots are private. Exclude stack words whose
		// address is materialized and could be used for indirect writes.
		if a := p.mem[i]; a.address {
			if p.addressed == nil {
				p.addressed = make(map[int64]bool)
			}
			p.addressed[a.disp&^7] = true
		}
		if arch == "arm64" && op.writes == 1<<31 {
			// CMP/CMN discard their result in ZR. They do not adjust SP.
			ins := arrayLE.Uint32(code[op.offset:])
			if ins&0x3f00001f == 0x3100001f || ins&0x3f00001f == 0x2b00001f {
				p.ops[i].writes = 0
			}
		}
	}
	sizes := make([]uint64, len(loads))
	for n, load := range loads {
		i := sort.Search(len(f.ops), func(j int) bool { return uint64(f.ops[j].offset) >= load-pc })
		if i < len(f.ops) && uint64(f.ops[i].offset) == load-pc && p.mem[i].read && p.mem[i].width >= 8 {
			sizes[n] = p.pointerReadSize(i)
		}
	}
	return sizes
}
