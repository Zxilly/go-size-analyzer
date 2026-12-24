package disasm

import (
	"slices"
	"strings"
)

const (
	substringCode   = 128 << 10 // bytes of code in one function
	substringSize   = 1 << 30   // bytes in one sliced object
	substringStubs  = 6         // instructions before the call of a panic block
	substringFacts  = 16        // ordering facts and comparisons kept on one path
	substringTerms  = 3         // symbols in one linear value
	substringClaims = 64        // slices whose pointer is still being followed
)

var substringBuffers opBuffer[substringOp]

// SubstringReferences finds static byte sequences which are sliced at variable
// offsets. For s[lo:hi] with a constant len(s) the compiler emits
//
//	if hi > len(s) { panicSliceAlen }   // unsigned
//	if lo > hi     { panicSliceB }      // unsigned
//	ptr = &s[0] + lo&((lo-hi)>>63)
//
// and for s[lo:] only the second check, against len(s). The mask keeps an empty
// result from pointing past the object, and it is the evidence which ties the
// static address to the checked offsets. Neither a check nor an address is
// enough on its own. calls names the runtime panic functions by address. The
// caller has to verify that a result lies in read-only data.
func SubstringReferences(code []byte, pc uint64, arch string, calls map[uint64]string) []PossibleStr {
	if len(calls) == 0 || len(code) < 16 || len(code) > substringCode || pc+uint64(len(code)) < pc {
		return nil
	}
	var decode func([]substringOp, []byte, uint64) []substringOp
	switch arch {
	case "amd64":
		if !substringCandidateX86(code, pc, calls) {
			return nil
		}
		decode = substringDecodeX86
	case "arm64":
		if !substringCandidateARM(code, pc, calls) {
			return nil
		}
		decode = substringDecodeARM
	default:
		return nil
	}
	buf := substringBuffers.get()
	ops := decode(reserveOps(*buf, code), code, pc)
	var joins []uint64
	// Slots at or above an address-taken local can be changed by an
	// indirect store, even when the address was formed before the guard.
	stackLimit := int64(1 << 30)
	for _, op := range ops {
		if op.stack == compressedAddress && (op.pc != pc || arch != "amd64" || !stackCheckX86(code)) {
			stackLimit = min(stackLimit, op.slot)
		}
		if op.kind == substringBranch || op.kind == substringJump {
			joins = append(joins, op.imm)
		}
	}
	slices.Sort(joins)
	t := substringTrace{code: code, pc: pc, arch: arch, calls: calls, stackLimit: stackLimit}
	t.reset()
	for _, op := range ops {
		if len(joins) > 0 && joins[0] <= op.pc {
			for len(joins) > 0 && joins[0] <= op.pc {
				joins = joins[1:]
			}
			t.reset()
		}
		t.step(op)
	}
	t.reset()
	substringBuffers.put(buf, ops)
	return t.refs
}

// substringOp is one instruction. Registers use one-based indices; zero reads
// as the constant 0 and discards writes.
type substringOp struct {
	pc, imm        uint64 // branch target, constant, address or addend
	kind, dst, src uint8
	other, scale   uint8
	pair, base     uint8 // second register written; memory base
	index          uint8 // memory index
	cond           uint8
	flags          bool // may change the condition flags
	narrow         bool // the result is zero extended from at most 32 bits
	stack          compressedOp
	slot           int64 // offset from the stack pointer
}

const (
	substringOther    uint8 = iota // dst and pair become unknown
	substringReset                 // calls, returns and anything not modeled
	substringJump                  // unconditional
	substringBranch                // conditional
	substringConst                 // dst = imm
	substringAddress               // dst = imm, a static address
	substringAdd                   // dst = src + other*scale + imm
	substringSub                   // dst = src - other*scale - imm
	substringMove32                // dst = uint32(src)
	substringScaleLow              // dst = (src % imm) * scale
	substringSign                  // dst = src >> 63
	substringAnd                   // dst = src & other
	substringAndN                  // dst = src & imm
	substringAndSign               // dst = src & other>>63
	substringCmp                   // flags of src - other
	substringCmpN                  // flags of src - imm
)

const (
	substringAnyCond uint8 = iota
	substringAbove         // unsigned >
	substringBelow         // unsigned <
)

// substringLinear is an exact sum of unknown register contents, modulo 1<<64.
// Unused terms are zero and the used ones are sorted by symbol.
type substringLinear struct {
	terms [substringTerms]struct {
		symbol uint32
		factor uint64
	}
	value uint64
}

func (l substringLinear) constant() bool { return l.terms[0].factor == 0 }

// plus returns l + r*scale. It fails if there are too many symbols.
func (l substringLinear) plus(r substringLinear, scale uint64) (substringLinear, bool) {
	sum := substringLinear{value: l.value + r.value*scale}
	n, i, j := 0, 0, 0
	for {
		a, b := i < substringTerms && l.terms[i].factor != 0, j < substringTerms && r.terms[j].factor != 0
		if !a && !b {
			return sum, true
		}
		term := l.terms[min(i, substringTerms-1)]
		switch {
		case a && (!b || term.symbol < r.terms[j].symbol):
			i++
		case b && (!a || r.terms[j].symbol < term.symbol):
			term = r.terms[j]
			term.factor *= scale
			j++
		default:
			term.factor += r.terms[j].factor * scale
			i, j = i+1, j+1
		}
		if term.factor == 0 {
			continue
		}
		if n == substringTerms {
			return substringLinear{}, false
		}
		sum.terms[n] = term
		n++
	}
}

const (
	substringNumber uint8 = iota // num
	substringStatic              // static address num.value
	substringMask                // sign >> 63
	substringOffset              // num & sign>>63
)

type substringValue struct {
	kind      uint8
	narrow    bool
	num, sign substringLinear
	array     compressedOffset // for substringOffset, if proven
}

type substringOrder struct{ lo, hi substringLinear }

// substringClaim is a pointer formed under the checks numbered guard. A second
// base for the same offset leaves the owner of the checks unknown.
type substringClaim struct {
	ref       PossibleStr
	offset    substringValue
	guard     int
	ambiguous bool
}

type substringTrace struct {
	code  []byte
	pc    uint64
	arch  string
	calls map[uint64]string
	refs  []PossibleStr

	symbols    uint32
	regs       [33]substringValue
	cmp        substringOrder // operands of the last comparison
	compared   bool
	limit      substringLinear // checked against size by the latest guard
	size       uint64          // zero without a usable guard
	kind       uint8
	guard      int
	lower      []substringOrder  // lo <= hi, established by slice checks
	conditions []substringLinear // operands of ordinary conditional branches
	claims     []substringClaim
	slots      []compressedSlot
	stackLimit int64
	reloaded   substringLinear // low bound reloaded after a call
	capacity   uint64
	extension  substringLinear
	extended   substringLinear
	modulus    uint64
}

// reset forgets everything known on the current path and settles its claims.
func (t *substringTrace) reset() {
	for _, claim := range t.claims {
		if !claim.ambiguous && !slices.Contains(t.refs, claim.ref) {
			t.refs = append(t.refs, claim.ref)
		}
	}
	t.claims, t.lower, t.conditions = t.claims[:0], t.lower[:0], t.conditions[:0]
	t.slots = t.slots[:0]
	t.capacity = 0
	t.modulus = 0
	t.size, t.compared, t.symbols = 0, false, 0
	for i := range t.regs {
		t.regs[i] = t.unknown(false)
	}
	t.regs[0] = substringValue{}
}

func (t *substringTrace) unknown(narrow bool) substringValue {
	t.symbols++
	v := substringValue{narrow: narrow}
	v.num.terms[0].symbol, v.num.terms[0].factor = t.symbols, 1
	return v
}

func (t *substringTrace) set(reg uint8, v substringValue) {
	if reg != 0 {
		t.regs[reg] = v
	}
}

func (t *substringTrace) step(op substringOp) {
	// Indexing memory through a masked offset uses a base of its own.
	if op.base != 0 || op.index != 0 {
		t.conflict(t.regs[op.base])
		t.conflict(t.regs[op.index])
	}
	if op.stack != compressedNone && t.stack(op) {
		return
	}
	a, b := t.regs[op.src], t.regs[op.other]
	v := t.unknown(op.narrow)
	number := a.kind == substringNumber && b.kind == substringNumber
	switch op.kind {
	case substringReset, substringJump:
		slots := t.slots
		t.reset()
		if op.stack == compressedCall {
			t.slots = slots
		}
		return
	case substringBranch:
		t.branch(op)
		return
	case substringCmp, substringCmpN:
		t.compared = number
		t.cmp = substringOrder{a.num, b.num}
		if op.kind == substringCmpN {
			t.cmp.hi = substringLinear{value: op.imm}
		}
		return
	case substringConst:
		v = substringValue{num: substringLinear{value: op.imm}}
	case substringAddress:
		v = substringValue{kind: substringStatic, num: substringLinear{value: op.imm}}
	case substringAdd:
		v = t.add(a, b, op, v)
	case substringSub:
		if number {
			if sum, ok := a.num.plus(b.num, -uint64(op.scale)); ok {
				sum.value -= op.imm
				v = substringValue{num: sum}
			}
		}
	case substringMove32:
		if a.kind == substringNumber && (a.narrow || a.num.constant() && a.num.value>>32 == 0) {
			v = a
		}
	case substringScaleLow:
		if a.kind != substringNumber {
			break
		}
		if op.scale == 1 {
			t.extension, t.extended, t.modulus = a.num, v.num, op.imm
			break
		}
		if t.modulus == op.imm && t.extension == a.num {
			a.num = t.extended
		}
		// The unsigned slice checks prove lo <= hi <= cap. Only then
		// can a repeated zero extension be treated as a plain shift.
		if t.checkedLow(a.num) && t.size < op.imm {
			if sum, ok := (substringLinear{}).plus(a.num, uint64(op.scale)); ok {
				v = substringValue{num: sum}
			}
		}
	case substringSign:
		if a.kind == substringNumber {
			v = substringValue{kind: substringMask, sign: a.num}
		}
	case substringAnd:
		if op.scale > 1 {
			scaled, ok := (substringLinear{}).plus(b.num, uint64(op.scale))
			if !ok || b.kind != substringNumber || a.kind != substringMask {
				break
			}
			b.num = scaled
		}
		if a.kind == substringMask {
			a, b = b, a
		}
		if a.kind == substringNumber && b.kind == substringMask {
			v = substringValue{kind: substringOffset, num: a.num, sign: b.sign, array: t.offset(a.num, b.sign)}
		}
	case substringAndN:
		if a.kind == substringMask {
			v = substringValue{kind: substringOffset, num: substringLinear{value: op.imm}, sign: a.sign}
		}
	case substringAndSign:
		if number {
			v = substringValue{kind: substringOffset, num: a.num, sign: b.num, array: t.offset(a.num, b.num)}
		}
	default:
	}
	if op.flags {
		t.compared = false
	}
	t.set(op.dst, v)
	t.set(op.pair, t.unknown(false))
}

func (t *substringTrace) add(a, b substringValue, op substringOp, fallback substringValue) substringValue {
	if a.kind == substringOffset || b.kind == substringOffset {
		offset, base := a, b
		if b.kind == substringOffset {
			offset, base = b, a
		}
		plain := op.imm == 0 && op.scale <= 1
		if plain && base == (substringValue{}) {
			return offset // a register copy
		}
		if base.kind == substringStatic && op.imm == 0 && (op.scale <= 1 || b.kind == substringOffset) &&
			t.array(offset.array, base.num.value, uint64(op.scale), op.pc) {
			return fallback
		}
		if !plain || base.kind != substringStatic {
			t.conflict(offset)
			return fallback
		}
		t.claim(offset, base.num.value, op.pc)
		return fallback
	}
	if b == (substringValue{}) && (op.imm == 0 || a.kind == substringStatic) {
		a.num.value += op.imm
		return a
	}
	if a.kind == substringNumber && b.kind == substringNumber {
		if sum, ok := a.num.plus(b.num, uint64(op.scale)); ok {
			sum.value += op.imm
			return substringValue{num: sum}
		}
	}
	return fallback
}

// conflict records the use of an offset with an address that is not static.
// The checks then belong to that object, whichever is addressed first.
func (t *substringTrace) conflict(offset substringValue) {
	if offset.kind != substringOffset {
		return
	}
	for i := range t.claims {
		if t.claims[i].offset == offset {
			t.claims[i].ambiguous = true
		}
	}
	if len(t.claims) < substringClaims {
		t.claims = append(t.claims, substringClaim{offset: offset, guard: t.guard, ambiguous: true})
	}
}

func (t *substringTrace) claim(offset substringValue, base, pc uint64) {
	claim := substringClaim{offset: offset, guard: t.guard, ref: PossibleStr{Addr: base, Size: t.size, PC: pc, Read: true}}
	for i := range t.claims {
		if c := &t.claims[i]; c.guard == t.guard && c.offset == offset && c.ref.Addr != base {
			c.ambiguous, claim.ambiguous = true, true
		}
	}
	if t.size == 0 || base == 0 || base+t.size < base || len(t.claims) >= substringClaims {
		return
	}
	lo := offset.num
	open, ok := lo.plus(substringLinear{value: t.size}, ^uint64(0))
	if !ok {
		return
	}
	if lo == t.limit {
		// s[lo:]: the size itself is part of the mask.
		if t.kind == substringCheckHigh || offset.sign != open {
			return
		}
	} else {
		if t.kind == substringCheckLow || !slices.Contains(t.lower, substringOrder{lo, t.limit}) {
			return
		}
		// The capacity of a sliced array is taken from its end, otherwise the
		// mask only involves both offsets. Then an earlier condition on hi
		// may have removed the check of a smaller object.
		between, ok := lo.plus(t.limit, ^uint64(0))
		if offset.sign != open && (!ok || offset.sign != between || slices.Contains(t.conditions, t.limit)) {
			return
		}
	}
	t.claims = append(t.claims, claim)
}

const (
	substringCheckNone uint8 = iota
	substringCheckAny        // panicBounds does not name the failed check
	substringCheckHigh       // hi against the length or capacity
	substringCheckLow        // lo against hi, or against the length for s[lo:]
)

func substringCheck(name string) uint8 {
	name = strings.TrimPrefix(name, "runtime.")
	switch {
	case strings.HasPrefix(name, "panicBounds"):
		return substringCheckAny
	case strings.HasPrefix(name, "panicSliceAlen"), strings.HasPrefix(name, "panicSliceAcap"):
		return substringCheckHigh
	case strings.HasPrefix(name, "panicSliceB"):
		return substringCheckLow
	}
	return substringCheckNone
}

func (t *substringTrace) branch(op substringOp) {
	lo, hi, compared := t.cmp.lo, t.cmp.hi, t.compared
	if op.cond == substringBelow {
		lo, hi = hi, lo
	}
	check := substringCheckNone
	if compared && op.cond != substringAnyCond && op.imm > op.pc {
		check = substringStub(t.code, t.pc, op.imm, t.arch, t.calls)
	}
	if check == substringCheckNone {
		// An ordinary condition, or a check that is not about a slice.
		t.size = 0
		if compared && len(t.conditions) < substringFacts {
			t.conditions = append(t.conditions, t.cmp.lo, t.cmp.hi)
		} else if compared {
			t.reset()
		}
		return
	}
	switch {
	case hi.constant() && !lo.constant():
		t.guard++
		t.limit, t.size, t.kind = lo, hi.value, check
		if t.size > substringSize {
			t.size = 0
		}
	case check != substringCheckHigh && len(t.lower) < substringFacts:
		t.lower = append(t.lower, substringOrder{lo, hi})
		if hi != t.limit {
			t.size = 0
		}
	default:
		t.size = 0
	}
}

// substringStub classifies the panic block at target, which may only move the
// offending values into place before it calls the runtime.
func substringStub(code []byte, pc, target uint64, arch string, calls map[uint64]string) uint8 {
	for range substringStubs {
		if target < pc || target-pc >= uint64(len(code)) {
			return substringCheckNone
		}
		var callee uint64
		var size int
		if arch == "amd64" {
			callee, size = substringStubX86(code[target-pc:], target)
		} else {
			callee, size = substringStubARM(code[target-pc:], target)
		}
		if callee != 0 {
			return substringCheck(calls[callee])
		}
		if size == 0 {
			return substringCheckNone
		}
		target += uint64(size)
	}
	return substringCheckNone
}
