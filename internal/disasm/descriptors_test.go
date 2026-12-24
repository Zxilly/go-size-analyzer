package disasm

import (
	"encoding/binary"
	"math/rand"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	descPC, descHelper, descPanic, descBarrier = 0x1000, 0x9000, 0x9100, 0x9200
	descA, descB                               = 0x20010, 0x30020
)

func descriptorCalls(helper string) map[uint64]string {
	return map[uint64]string{descHelper: helper, descPanic: "panicdottypeE", descBarrier: "gcWriteBarrier2"}
}

// descX86 appends raw bytes; rel32 fields are resolved against the PC.
type descX86 []byte

func (c descX86) raw(b ...byte) descX86 { return append(c, b...) }
func (c descX86) rel(target uint64, op ...byte) descX86 {
	c = append(c, op...)
	return binary.LittleEndian.AppendUint32(c, uint32(target-(descPC+uint64(len(c))+4)))
}
func (c descX86) rax(a uint64) descX86  { return c.rel(a, 0x48, 0x8d, 0x05) }
func (c descX86) rbx(a uint64) descX86  { return c.rel(a, 0x48, 0x8d, 0x1d) }
func (c descX86) rcx(a uint64) descX86  { return c.rel(a, 0x48, 0x8d, 0x0d) }
func (c descX86) call(a uint64) descX86 { return c.rel(a, 0xe8) }
func (c descX86) refs(h string) []PossibleStr {
	return DescriptorReferences(c, descPC, "amd64", descriptorCalls(h))
}

func TestDescriptorX86(t *testing.T) {
	assert := []PossibleStr{{Addr: descA, Helper: TypeAssert}}
	move := []PossibleStr{{Addr: descB, TypeAddr: descA, Helper: WBMove}}
	var e descX86
	require.Equal(t, assert, e.rax(descA).call(descHelper).refs("typeAssert"))
	require.Equal(t, move, e.rbx(descB).rax(descA).call(descHelper).raw(0xc3).refs("wbMove"))
	require.Equal(t, move, e.rcx(descB-8).raw(0x48, 0x89, 0xcb, 0x48, 0x83, 0xc3, 8).rax(descA).call(descHelper).refs("wbMove"))
	require.Empty(t, e.rax(descA).call(descHelper).refs("wbMove"), "destination unknown")
	require.Empty(t, e.rbx(descB).call(descHelper).refs("wbMove"), "type unknown")
	require.Empty(t, e.rax(descA).call(descHelper).refs("memmove"))
	require.Empty(t, e.rax(descA).call(descHelper+1).refs("typeAssert"))
	require.Empty(t, e.rax(descA).call(descHelper).call(descHelper).refs("typeAssert")[1:], "results replace arguments")

	for name, b := range map[string][]byte{
		"nop": {0x66, 0x90}, "spill": {0x48, 0x89, 0x54, 0x24, 8}, "mov rbx, rdx": {0x48, 0x89, 0xd3},
		"movups": {0x0f, 0x10, 0x02}, "test": {0x48, 0x85, 0xc0}, "store": {0x48, 0x89, 0x02},
	} {
		require.Equal(t, assert, e.rax(descA).raw(b...).call(descHelper).refs("typeAssert"), name)
	}
	require.Equal(t, assert, e.rax(descA).call(descBarrier).call(descHelper).refs("typeAssert"))
	for name, b := range map[string][]byte{
		"xor eax": {0x31, 0xc0}, "mov al": {0xb0, 1}, "mov ah": {0xb4, 1}, "mov eax": {0x89, 0xc8}, "cmovne": {0x48, 0x0f, 0x45, 0xc1},
		"xchg": {0x48, 0x91}, "mul": {0x48, 0xf7, 0xe1}, "cmpxchg": {0xf0, 0x48, 0x0f, 0xb1, 0x0a}, "xadd": {0x48, 0x0f, 0xc1, 0x02},
		"pop": {0x58}, "syscall": {0x0f, 0x05}, "load": {0x48, 0x8b, 0x02}, "lea index": {0x48, 0x8d, 0x04, 0x08}, "lea 32": {0x8d, 0x01},
		"call rcx": {0xff, 0xd1}, "movq xmm": {0x66, 0x48, 0x0f, 0x7e, 0xc0}, "ret": {0xc3}, "jmp rcx": {0xff, 0xe1}, "vex": {0xc5, 0xf8, 0x77},
		"stack": {0x48, 0x8d, 0x44, 0x24, 8}, "into instruction": {0x74, 0x01},
	} {
		require.Empty(t, e.rax(descA).raw(b...).call(descHelper).refs("typeAssert"), name)
	}
	require.Empty(t, e.rax(descA).call(0x9900).call(descHelper).refs("typeAssert"), "unknown call")

	// JE over the second LEA joins two definitions.
	require.Empty(t, e.rax(descA).raw(0x74, 7).rax(descB).call(descHelper).refs("typeAssert"))
	require.Equal(t, assert, e.rax(descA).raw(0x74, 7).rax(descA).call(descHelper).refs("typeAssert"))
	require.Empty(t, e.raw(0x74, 7).rax(descA).call(descHelper).refs("typeAssert"), "path from entry")
	// JMP over a panic call and its padding.
	require.Equal(t, assert, e.rax(descA).raw(0xeb, 6).call(descPanic).raw(0x90).call(descHelper).refs("typeAssert"))
	require.Empty(t, e.rax(descA).raw(0xeb, 6).call(0x9900).raw(0x90).call(descHelper).refs("typeAssert"))
	// A loop with no exit of its own, and one that changes the register.
	require.Equal(t, assert, e.rax(descA).raw(0x90, 0x75, 0xfd).call(descHelper).refs("typeAssert"))
	require.Empty(t, e.rax(descA).raw(0x48, 0x83, 0xc0, 8, 0x75, 0xfa).call(descHelper).refs("typeAssert"))
}

type descA64 []uint32

func (c descA64) add(w ...uint32) descA64 { return append(slices.Clone(c), w...) }
func (c descA64) addr(rd uint32, a uint64) descA64 {
	page := uint32((a>>12 - (descPC+uint64(len(c))*4)>>12) & 0x1fffff)
	return c.add(0x90000000|(page&3)<<29|page>>2<<5|rd, 0x91000000|uint32(a&0xfff)<<10|rd<<5|rd)
}

func (c descA64) call(a uint64) descA64 {
	return c.add(0x94000000 | uint32((a-descPC-uint64(len(c))*4)/4)&0x3ffffff)
}

func (c descA64) bytes() []byte {
	var code []byte
	for _, w := range c {
		code = binary.LittleEndian.AppendUint32(code, w)
	}
	return code
}

func (c descA64) refs(h string) []PossibleStr {
	return DescriptorReferences(c.bytes(), descPC, "arm64", descriptorCalls(h))
}

func TestDescriptorPassOrder(t *testing.T) {
	calls := descriptorCalls("typeAssert")
	calls[descHelper+4] = "typedmemmove"
	// The indirect tail precludes whole-function slice facts. Both direct
	// calls before it still have known arguments, in instruction order.
	for arch, code := range map[string][]byte{
		"amd64": descX86{}.rax(descB).call(descHelper).rbx(descB).rax(descA).call(descHelper+4).raw(0xff, 0xe1),
		"arm64": descA64{}.addr(0, descB).call(descHelper).addr(1, descB).addr(0, descA).call(descHelper + 4).add(0xd61f0220).bytes(),
	} {
		t.Run(arch, func(t *testing.T) {
			want := []PossibleStr{{Addr: descB, Helper: TypeAssert}, {Addr: descB, TypeAddr: descA, Helper: TypedMemMove}}
			require.Equal(t, want, DescriptorReferences(code, descPC, arch, calls))
			_, ok := InitSliceFacts(code, descPC, arch, calls)
			require.False(t, ok)
			var addresses []uint64
			StaticAddresses(code, descPC, arch, func(addr, _ uint64) { addresses = append(addresses, addr) })
			require.Equal(t, []uint64{descB, descB, descA}, addresses)
			require.Equal(t, want, DescriptorReferences(code, descPC, arch, calls))
		})
	}
}

func TestDescriptorA64(t *testing.T) {
	const movR0R4, movR1R2 = 0xaa0403e0, 0xaa0203e1
	want := []PossibleStr{{Addr: descA, Helper: InterfaceSwitch}}
	var e descA64
	require.Equal(t, want, e.addr(0, descA).call(descHelper).refs("interfaceSwitch"))
	require.Equal(t, []PossibleStr{{Addr: descB, TypeAddr: descA, Helper: TypedMemMove}},
		e.addr(1, descB).add(0xaa0303e2).addr(0, descA).call(descHelper).refs("typedmemmove"))
	require.Empty(t, e.addr(0, descA).add(0x910023e1).call(descHelper).refs("wbMove"), "stack destination")

	// The compiled shape: LDAR of the cache, then a lookup loop, then the miss.
	cache := e.addr(4, descA).add(0xc8dffc85, 0xf94000a6) // LDAR X5,[X4]; LDR X6,[X5]
	loop := func(head descA64, body uint32) []PossibleStr {
		c := head.add(0x14000002).call(descPanic) // B over an unrelated panic
		c = c.add(body, 0x91000463, 0xb5ffffc9)   // ADD X3,X3,#1; CBNZ X9,body
		return c.add(movR0R4, movR1R2).call(descHelper).refs("interfaceSwitch")
	}
	for name, w := range map[string]uint32{
		"load": 0xf8676909, "store X4": 0xf90007e4, "store pair": 0xa9011464, "cmp": 0xeb01013f, "ccmp": 0xfa411084,
		"nop": 0xd503201f, "stlr": 0xc89ffc85, "dmb": 0xd5033bbf, "fp load 4": 0xfd400044,
	} {
		require.Equal(t, want, loop(cache, w), name)
	}
	for name, w := range map[string]uint32{
		"load": 0xf9400044, "load pair second": 0xa9401043, "post-index base": 0xf8408487, "pair writeback": 0xa8c11c86,
		"movz": 0xd2800004, "movk": 0xf2a00004, "add": 0x91002084, "mov w": 0x2a0403e4, "ldxr": 0xc85f7c44, "casp": 0x48237c40,
		"swp": 0xf8238044, "ld64b": 0xf83fd040, "mrs": 0xd53bd044, "fmov": 0x9e660004, "blr": 0xd63f0040, "literal": 0x58000044,
		"svc": 0xd4000001, "simd post-index": 0x4cdf7080,
	} {
		require.Empty(t, loop(cache, w), name)
	}
	// A descriptor in the same function is not enough: CBZ skips its setup.
	require.Empty(t, loop(e.add(0xb40000a5).add(cache...), 0xd503201f))
	require.Equal(t, want, loop(e.add(0xd503201f).add(cache...), 0xd503201f))
	require.Empty(t, e.add(0xb4000060).addr(4, descA).add(movR0R4).call(descHelper).refs("interfaceSwitch"))
	require.Empty(t, e.addr(4, descA).add(0xc8dffc85, 0xaa0703e0).call(descHelper).refs("interfaceSwitch"), "R0 is not the descriptor")
	require.Empty(t, e.addr(0, descA).add(0xd61f0220).call(descHelper).refs("interfaceSwitch"), "only a jump table arrives")
}

func TestDescriptorBounds(t *testing.T) {
	calls := descriptorCalls("typeAssert")
	full := descX86{}.rbx(descB).rax(descA).call(descHelper)
	for i := range full {
		require.Empty(t, DescriptorReferences(full[:i], descPC, "amd64", calls))
	}
	require.Nil(t, DescriptorReferences(full, descPC, "wasm", calls))
	require.Nil(t, DescriptorReferences(full, ^uint64(0)-4, "amd64", calls))
	require.Nil(t, DescriptorReferences(make([]byte, descriptorCodeLimit+4), 0, "arm64", calls))

	// Every call has to cross the same long run of branches, so without a
	// shared budget the work would be the product of the two counts.
	long := descX86{}.rax(descA)
	for range 20000 {
		long = long.raw(0x74, 0)
	}
	for range 2000 {
		long = long.raw(0x74, 5).call(descHelper)
	}
	f := new(descriptorFlow)
	require.True(t, descriptorDecodeX86(f, long, descPC))
	require.True(t, f.link(uint64(len(long)), descPC, calls, "amd64"))
	require.LessOrEqual(t, len(DescriptorReferences(long, descPC, "amd64", calls)), 1)

	r := rand.New(rand.NewSource(1)) //nolint:gosec // Fixed noise makes decoder failures reproducible.
	noise := make([]byte, 4096)
	for range 200 {
		_, err := r.Read(noise)
		require.NoError(t, err)
		copy(noise[2048:], full)
		DescriptorReferences(noise, descPC, "amd64", calls)
		binary.LittleEndian.PutUint32(noise[2048:], 0x94000000|uint32(descHelper-descPC-2048)/4)
		DescriptorReferences(noise, descPC, "arm64", calls)
	}
	plain := make([]byte, 4096)
	for _, arch := range []string{"amd64", "arm64"} {
		require.Zero(t, testing.AllocsPerRun(100, func() { DescriptorReferences(plain, descPC, arch, calls) }), arch)
	}
}
