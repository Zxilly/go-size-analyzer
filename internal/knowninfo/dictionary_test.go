package knowninfo

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

func TestDictionaryArgument(t *testing.T) {
	for name, want := range map[string]int{
		"main.Box[go.shape.int]":                                                      0,
		"example.com/a.b/c-d.Box[go.shape.int]":                                       0,
		"internal/sync.(*HashTrieMap[go.shape.int]).Get":                              1,
		"a/b.(*T).Map[go.shape.int]":                                                  1,
		"a/b.(*T[go.shape.int]).Map[go.shape.int]":                                    1,
		"a.F[go.shape.struct { X [2]b/c.D; Y int \"j:\\\"]\\\"\" },go.shape.[]uint8]": 0,
		"a.(*T[go.shape.struct { X [2]b/c.D }]).M":                                    1,
		"main.Box[int]":                     -1, // unshaped wrapper
		"main.Box[...]":                     -1,
		"main.(*T[int]).Map[go.shape.int]":  -1,
		"type:.eq.a/b.T[go.shape.int]":      -1,
		"main.Box[go.shape.int":             -1,
		"main.Box":                          -1, // not generic
		"main.(*T).Get":                     -1,
		"main.Box[go.shape.int].func1":      -1, // closure
		"main.Box[go.shape.int].func1.2":    -1,
		"main.Box[go.shape.int]-range1":     -1,
		"main.(*T[go.shape.int]).Get-fm":    -1,
		"main.(*T[go.shape.int]).Get.func1": -1,
		"main.T[go.shape.int].Get":          -1, // value receiver
		"main.T.Map[go.shape.int]":          -1,
		"type:.eq.main.T[go.shape.int]":     -1,
		"main.Box[go.shape.int].gowrap1":    -1,
		"[go.shape.int]":                    -1,
		"":                                  -1,
	} {
		arg, ok := dictionaryArgument(name)
		assert.Equal(t, want >= 0, ok, name)
		if ok {
			assert.Equal(t, want, int(arg), name)
		}
	}
}

func TestDictionaryWalkAMD64(t *testing.T) {
	const pc, callee = 0x1000, 0x1100
	callees := map[uint64]dictionaryCallee{callee: {arg: 0}, pc: {arg: 0}}
	for _, tt := range []struct {
		name, code string
		arg        uint8
		size       uint64
		passes     []dictionaryPass
	}{
		{"load", "488b4808 c3", 0, 16, nil},
		{"second argument", "488b4b10 c3", 1, 24, nil},
		{"other register", "488b4b10 c3", 0, 0, nil},
		{"copied register", "4889c1 488b5108 c3", 0, 16, nil},
		{"overwritten", "31c0 488b4808 c3", 0, 0, nil},
		{"partly overwritten", "b001 488b4808 c3", 0, 0, nil},
		{"loaded word is not the dictionary", "488b00 488b4820 c3", 0, 8, nil},
		{"nil check", "8400 c3", 0, 0, nil},
		{"narrow load", "8b4008 c3", 0, 0, nil},
		{"address only", "488d4808 c3", 0, 0, nil},
		{"indexed", "488b4cc808 c3", 0, 0, nil},
		{"misaligned", "488b4803 c3", 0, 0, nil},
		{"negative", "488b48f8 c3", 0, 0, nil},
		{"too far", "488b8800001000 c3", 0, 0, nil},
		{"after return", "c3 488b4808", 0, 0, nil},
		{"both branches", "7405 488b4808 c3 488b4818 c3", 0, 32, nil},
		{"loop", "488b4808 ebfa", 0, 16, nil},
		{"lost in call", "e8fb000000 488b4808 c3", 0, 0, []dictionaryPass{{callee: callee, self: true}}},
		{"word passed", "488b4008 e8f7000000 c3", 0, 16, []dictionaryPass{{callee: callee, off: 8}}},
		{"tail call", "488b4008 e9f7000000", 0, 16, []dictionaryPass{{callee: callee, off: 8}}},
		{"restart is no call", "90 ebfd", 0, 0, nil},
		// SUBQ $0x18, SP; MOVQ AX, 0x20(SP); CALL; MOVQ 0x20(SP), AX; MOVQ 8(AX), CX
		{"argument spill", "4883ec18 4889442420 e800200000 488b442420 488b4808 c3", 0, 16, nil},
		{"shared spill slot", "4883ec18 4889442410 e800200000 488b442410 488b4808 c3", 0, 0, nil},
		{"overwritten spill", "4883ec18 4889442420 48895c2420 488b442420 488b4808 c3", 0, 0, nil},
		{"unknown stack pointer", "4889442408 4889cc 488b442408 488b4808 c3", 0, 0, nil},
		{"truncated", "488b", 0, 0, nil},
		{"empty", "", 0, 0, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			code, err := hex.DecodeString(strings.ReplaceAll(tt.code, " ", ""))
			require.NoError(t, err)
			body := walkDictionaryAMD64(code, pc, tt.arg, callees)
			assert.Equal(t, tt.size, body.size)
			assert.Equal(t, tt.passes, body.passes)
		})
	}
}

func TestDictionaryWalkARM64(t *testing.T) {
	const pc, callee = 0x1000, 0x1100
	const ret, bl = 0xd65f03c0, 0x94000000
	callees := map[uint64]dictionaryCallee{callee: {arg: 1}}
	for _, tt := range []struct {
		name   string
		code   []uint32
		arg    uint8
		size   uint64
		passes []dictionaryPass
	}{
		{"load", []uint32{0xf9400402, ret}, 0, 16, nil},
		{"second argument", []uint32{0xf9400822, ret}, 1, 24, nil},
		{"pair", []uint32{0xa9410c02, ret}, 0, 32, nil},
		{"overwritten", []uint32{0xd2800000, 0xf9400402, ret}, 0, 0, nil},
		{"narrow", []uint32{0xb9400802, ret}, 0, 0, nil},
		{"after return", []uint32{ret, 0xf9400402}, 0, 0, nil},
		{"both branches", []uint32{0xb4000063, 0xf9400402, ret, 0xf9400c02, ret}, 0, 32, nil},
		{"word passed", []uint32{0xf9400401, bl | (callee-pc-4)/4, ret}, 0, 16, []dictionaryPass{{callee: callee, off: 8}}},
		{"lost in call", []uint32{bl | 0x800, 0xf9400402, ret}, 0, 0, nil},
		// STR LR, [SP, #-32]!; STR X0, [SP, #40]; BL; LDR X0, [SP, #40]; LDR X2, [X0, #8]
		{"argument spill", []uint32{0xf81e0ffe, 0xf90017e0, bl | 0x800, 0xf94017e0, 0xf9400402, ret}, 0, 16, nil},
		// SUB X20, SP, #0x90; STP X29, X30, [X20, #-8]; MOV SP, X20, then as above.
		{"large frame", []uint32{0xd10243f4, 0xa93ffa9d, 0x9100029f, 0xf9004fe0, bl | 0x800, 0xf9404fe0, 0xf9400402, ret}, 0, 16, nil},
		{"shared spill slot", []uint32{0xf81e0ffe, 0xf9000be0, bl | 0x800, 0xf9400be0, 0xf9400402, ret}, 0, 0, nil},
		{"loop", []uint32{0xf9400402, 0x17ffffff}, 0, 16, nil},
		{"unknown instruction", []uint32{0, 0xf9400402}, 0, 0, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var code []byte
			for _, ins := range tt.code {
				code = binary.LittleEndian.AppendUint32(code, ins)
			}
			body := walkDictionaryARM64(code, pc, tt.arg, callees)
			assert.Equal(t, tt.size, body.size)
			assert.Equal(t, tt.passes, body.passes)
		})
	}
	assert.Zero(t, walkDictionaryARM64([]byte{1, 2, 3}, pc, 0, nil).size)
	assert.Zero(t, walkDictionaryARM64(nil, pc, 7, nil).size)
}

const (
	dictOuter, dictInner = uint64(0x8000), uint64(0x8040)
	dictTypeA, dictFunc  = uint64(0x9000), uint64(0x1100)
)

// dictionaryFixture has a function at 0x1000 that loads two words and passes
// the first one on to a function at 0x1100, which loads three words.
func dictionaryFixture(t *testing.T) (r *dictionaryReader, memory map[uint64]uint64, user, generic *entity.Package) {
	t.Helper()
	user, generic = entity.NewPackage(), entity.NewPackage()
	user.Name, generic.Name = "main", "lib"
	code := make([]byte, 0x120)
	outer, err := hex.DecodeString("488b4808488b00e8f4000000c3")
	require.NoError(t, err)
	copy(code, outer)
	copy(code[0x100:], "\x48\x8b\x48\x10\xc3")
	memory = map[uint64]uint64{
		dictOuter: dictInner, dictOuter + 8: dictTypeA,
		dictInner: dictFunc, dictInner + 8: dictTypeA, dictInner + 16: 0,
	}
	r = &dictionaryReader{
		facts: &dictionaryFacts{
			callees: map[uint64]dictionaryCallee{0x1000: {pkg: generic, size: 0x20}, 0x1100: {pkg: generic, size: 0x20}},
			seen:    map[dictionaryUse]struct{}{},
		},
		read: func(addr, size uint64) ([]byte, error) {
			if addr < 0x8000 {
				return code[addr-0x1000:][:size], nil
			}
			var data []byte
			for off := uint64(0); off < size; off += 8 {
				word, ok := memory[addr+off]
				if !ok {
					return nil, errors.New("unmapped")
				}
				data = binary.LittleEndian.AppendUint64(data, word)
			}
			return data, nil
		},
		resolve: func(raw, _ uint64) uint64 { return raw },
		isData:  func(addr, size uint64) bool { return addr >= 0x8000 && addr+size <= 0xa000 },
		isText:  func(addr, size uint64) bool { return addr >= 0x1000 && addr+size <= 0x1120 },
		isFunc:  func(addr uint64) bool { return addr == dictFunc },
		extent:  func(_, proven uint64) uint64 { return proven },
		walk:    walkDictionaryAMD64,
	}
	r.facts.add(dictionaryUse{addr: dictOuter, callee: 0x1000, pkg: user})
	return r, memory, user, generic
}
