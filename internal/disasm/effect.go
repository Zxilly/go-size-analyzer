package disasm

import (
	"slices"
	"sync"
)

// Locations in InstEffect: general-purpose registers 0..31, two 64-bit words
// per vector register starting at effVector, and sentinel values for zero,
// static RIP-relative memory, and absent operands.
const (
	effVector = 32
	effRegs   = effVector + 64
	effZero   = 253 // reads as zero, ignores writes (ARM64 XZR/WZR)
	effStatic = 254 // memory operand with a static address
	effNone   = 255
)

type effectKind uint8

const (
	effOther    effectKind = iota // clobbers general registers in Writes
	effBarrier                    // unknown effect on registers, memory, or SP
	effStop                       // control does not continue
	effGoto                       // unconditional direct branch to Imm
	effBranch                     // conditional direct branch to Imm with Cond
	effCall                       // call to Imm (0 for indirect)
	effDuff                       // DUFFZERO or DUFFCOPY (classified post-decode)
	effDispatch                   // jump table dispatch: table Base + Imm, index Index
	effCompare                    // flags = Base <=> Index (or Imm when Index == effNone)
	effConst                      // Regs[0] = Imm (zero-extended from Width bits)
	effAddress                    // Regs[0] = static address Imm
	effCopy                       // Regs[0] = zero-extended low Width bits of Base
	effMove                       // Regs[0] = Base + Imm
	effMix                        // Regs[0] depends on Base and Index
	effBound                      // Regs[0] = unknown, at most Imm (Width-bit zero-ext)
	effLoad                       // Regs[:N] = loads of Width bits each from Base + Imm
	effStore                      // store Regs[:N] (Width bits each) to Base + Imm
	effClear                      // overwrite Width bytes at Base + Imm with unknown value
	effWild                       // store to unknown offset from Base
	effVectorOp                   // clobbers vector registers Regs[:N] (or all when N == 0)
)

type effectFlags uint8

const (
	effFlagSetsFlags effectFlags = 1 << iota // modifies CPU condition flags
	effFlagPush                              // stack push or pre-index SP store
	effFlagVector                            // load/store operands are vector words
	effFlagSignExt                           // sign-extending load
	effFlagTestZero                          // x86 TEST reg, reg (not unsigned CMP)
	effFlagNegImm                            // x86 CMP reg, negative imm
	effFlagIndirect                          // indirect jump/branch
)

type effectCond uint8

const (
	condAlways effectCond = iota // unmodeled condition
	condEQ                       // ==
	condNE                       // !=
	condULT                      // unsigned <
	condUGE                      // unsigned >=
	condUGT                      // unsigned >
	condULE                      // unsigned <=
	condSLT                      // signed <
	condSGE                      // signed >=
	condSGT                      // signed >
	condSLE                      // signed <=
	condCBZ                      // ARM64 64-bit CBZ (Base == 0)
	condCBNZ                     // ARM64 64-bit CBNZ (Base != 0)
	condCXZ                      // x86 JCXZ/JECXZ/JRCXZ
)

// InstEffect is a compact, pointer-free representation of one lowered
// machine-instruction effect shared by jump-table and field-slice analyses.
type InstEffect struct {
	Imm    uint64
	Offset uint32
	Writes uint32
	Kind   effectKind
	Flags  effectFlags
	Cond   effectCond
	N      uint8
	Width  uint8
	Base   uint8
	Index  uint8
	Regs   [4]uint8
}

func (e InstEffect) setsFlags() bool { return e.Flags&effFlagSetsFlags != 0 }

func (e InstEffect) terminates() bool {
	return e.Kind == effStop || e.Kind == effGoto || e.Kind == effDispatch
}

// BasicBlock is a straight-line slice [First, Last) of FuncCFG.Ops.
type BasicBlock struct {
	First, Last int
	Taken, Next int
	Preds       []int
}

// FuncCFG holds decoded instruction effects, an O(1) offset-to-op map, and an
// optional lazy basic-block graph. Pooled across functions; callers must call
// release before returning.
type FuncCFG struct {
	PC             uint64
	Size           uint64
	Arch           string
	SP, BP         uint8
	Ops            []InstEffect
	OffsetToOp     []int32 // code offset -> op index + 1; zero inside instructions
	Blocks         []BasicBlock
	BadDecode      bool
	HasIndirect    bool
	HasUnknownFlow bool
}

var cfgPool sync.Pool

func acquireFuncCFG(code []byte, pc uint64, arch string) *FuncCFG {
	c, ok := cfgPool.Get().(*FuncCFG)
	if !ok {
		c = &FuncCFG{Ops: make([]InstEffect, 0, max(len(code)/4, 64))}
	}
	c.PC, c.Size, c.Arch = pc, uint64(len(code)), arch
	c.Ops = reserveOps(c.Ops, code)
	if cap(c.OffsetToOp) < len(code) {
		c.OffsetToOp = make([]int32, len(code))
	} else {
		c.OffsetToOp = c.OffsetToOp[:len(code)]
		clear(c.OffsetToOp)
	}
	for i := range c.Blocks {
		c.Blocks[i].Preds = nil
	}
	c.Blocks = c.Blocks[:0]
	c.BadDecode, c.HasIndirect, c.HasUnknownFlow = false, false, false
	switch arch {
	case "amd64":
		c.SP, c.BP = 4, 5
	case "arm64":
		c.SP, c.BP = 31, 29
	default:
		c.SP, c.BP = effNone, effNone
	}
	return c
}

func (c *FuncCFG) release() {
	if c == nil {
		return
	}
	if cap(c.Ops) <= maxPooledOps && cap(c.OffsetToOp) <= 32<<10 {
		for i := range c.Blocks {
			c.Blocks[i].Preds = nil
		}
		c.Ops = c.Ops[:0]
		c.Blocks = c.Blocks[:0]
		cfgPool.Put(c)
	}
}

// begin records an instruction boundary at byte offset.
func (c *FuncCFG) begin(offset int) {
	c.OffsetToOp[offset] = int32(len(c.Ops)) + 1
}

func (c *FuncCFG) emit(e InstEffect) {
	c.Ops = append(c.Ops, e)
}

func (c *FuncCFG) stampOffset(first int, offset uint32) {
	for i := first; i < len(c.Ops); i++ {
		c.Ops[i].Offset = offset
	}
}

func (c *FuncCFG) opAt(addr uint64) (int, bool) {
	if addr < c.PC || addr-c.PC >= c.Size {
		return 0, false
	}
	i := c.OffsetToOp[addr-c.PC]
	return int(i) - 1, i != 0
}

// decodeFuncCFG decodes code for arch into a pooled FuncCFG.
func decodeFuncCFG(code []byte, pc uint64, arch string) *FuncCFG {
	cfg := acquireFuncCFG(code, pc, arch)
	switch arch {
	case "amd64":
		decodeEffectsX86(cfg, code, pc)
	case "arm64":
		decodeEffectsA64(cfg, code, pc)
	default:
		cfg.release()
		return nil
	}
	return cfg
}

// buildBlocks partitions Ops into basic blocks. It returns false if any
// in-function branch targets the middle of an instruction or if the number of
// blocks exceeds limit.
func (c *FuncCFG) buildBlocks(limit int) bool {
	if len(c.Ops) == 0 {
		return false
	}
	starts := []int{0}
	for i := range c.Ops {
		op := &c.Ops[i]
		if op.Kind == effBranch || op.Kind == effGoto {
			if t := op.Imm - c.PC; t < c.Size {
				target, ok := c.opAt(op.Imm)
				if !ok {
					return false
				}
				starts = append(starts, target)
			}
		}
		if (op.Kind == effBranch || op.Kind == effGoto || op.Kind == effStop || op.Kind == effDispatch) && i+1 < len(c.Ops) {
			starts = append(starts, i+1)
		}
	}
	slices.Sort(starts)
	starts = slices.Compact(starts)
	if len(starts) > limit {
		return false
	}
	c.Blocks = c.Blocks[:0]
	for i, first := range starts {
		last := len(c.Ops)
		if i+1 < len(starts) {
			last = starts[i+1]
		}
		c.Blocks = append(c.Blocks, BasicBlock{First: first, Last: last, Taken: -1, Next: -1})
	}
	for i := range c.Blocks {
		b := &c.Blocks[i]
		op := &c.Ops[b.Last-1]
		if (op.Kind == effBranch || op.Kind == effGoto) && op.Imm-c.PC < c.Size {
			target, _ := c.opAt(op.Imm)
			b.Taken, _ = slices.BinarySearch(starts, target)
		}
		if op.Kind != effGoto && op.Kind != effStop && op.Kind != effDispatch && i+1 < len(c.Blocks) {
			b.Next = i + 1
		}
	}
	for i, b := range c.Blocks {
		if b.Taken >= 0 {
			c.Blocks[b.Taken].Preds = append(c.Blocks[b.Taken].Preds, i)
		}
		if b.Next >= 0 && b.Next != b.Taken {
			c.Blocks[b.Next].Preds = append(c.Blocks[b.Next].Preds, i)
		}
	}
	return true
}
