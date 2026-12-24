package disasm

import (
	"encoding/hex"
	"testing"
)

// The fifth argument register may still point at a local struct copied by
// the outer loop. It is not passed to mapassign_faststr. An unknown callee
// could receive that pointer and overwrite the saved iteration state.
func TestFieldSliceCallClobbers(t *testing.T) {
	for _, tc := range []struct {
		name      string
		arg       int
		preserved bool
	}{
		{"mapassign_faststr", 4, true},
		{"mapassign_faststr", 2, false},
		{"", 4, false},
	} {
		f := fieldFlow{runtimeCalls: FieldRuntime{Entries: map[uint64]string{100: tc.name}}, params: []uint8{0, 3, 1, 7, 6}, sp: 4, escaped: fieldTop, index: make(map[fieldSymbol]uint32)}
		state := f.entry()
		state.regs[f.params[tc.arg]] = fieldValue{kind: fieldFrame, off: ^uint64(63)}
		state.slots[-24] = state.regs[0]
		f.call(state, &InstEffect{Kind: effCall, Imm: 100})
		if _, ok := state.slots[-24]; ok != tc.preserved {
			t.Errorf("call %q with pointer in register argument %d preserved slot = %t", tc.name, tc.arg, ok)
		}
	}
}

func TestFieldSlicePrefetch(t *testing.T) {
	for _, ins := range []uint32{0xf9800020, 0xf8800020, 0xf8a26820} {
		var cfg FuncCFG
		appendEffectA64(&cfg, ins, 0)
		if len(cfg.Ops) != 1 || cfg.Ops[0] != (InstEffect{}) {
			t.Errorf("prefetch %#x changed state: %+v", ins, cfg.Ops)
		}
	}
}

// Go 1.25 clears the array in useFields with DUFFZERO before it fills in the
// two structs. The first argument stays in its register across that call.
//
//	func useFields(n int) { consume(n, mapping{{1, 2, first}, {3, 4, second}}) }
func TestFieldSliceDuffZero(t *testing.T) {
	for _, tc := range []struct {
		arch                 string
		pc, consume, runtime uint64
		code                 string
	}{
		{"amd64", 0x47eb80, 0x47e7a0, 0x4721e0, "" +
			"493b66100f86ad000000554889e54883ec70488d7c2420488d7fd00f1f44000048896c24f0488d6c24f0e88137ffff48" +
			"8b6d0048c74424200100000048c744242802000000488b1564d60c00488b3565d60c004c8b0566d60c0048897424384c" +
			"89442440488954243048c74424480300000048c744245004000000488b154ed60c00488b354fd60c004c8b0550d60c00" +
			"48897424604c894424684889542458488d5c2420b9020000004889cfe86ffbffff4883c4705dc348894424080f1f4000" +
			"e83b13ffff488b442408e931ffffff"},
		{"arm64", 0x8bdf0, 0x8ba40, 0x7ffc0, "" +
			"900b40f9ff6330eb89040054fe0f18f8fd831ff8fd2300d1f4a300919b000010fdef3ea9fd6300d1a5d0ff97fd2300d1" +
			"e40340b2e3037fb2e48f02a9db0600b07b430991641740a9db0600b0663341f9e62700f9e49703a9e40740b2e5037eb2" +
			"e41705a9db0600b07bc30991641740a9db0600b0664341f9e63b00f9e41706a9e1a30091e20303aaf2feff97fd835ff8" +
			"fe0748f8c0035fd6e00700f9e3031eaad8c6ff97e00740f9d6ffff1700000000"},
	} {
		code, err := hex.DecodeString(tc.code)
		if err != nil {
			t.Fatal(err)
		}
		find := func(names FieldRuntime) []FieldSliceCall {
			return FieldSliceCalls(code, tc.pc, tc.arch, names, func(uint64) bool { return true })
		}
		offsets := make(map[uint64]bool)
		var rt FieldRuntime
		rt.DuffZero.Addr, rt.DuffZero.Size = tc.runtime, 384
		calls := find(rt)
		for _, call := range calls {
			offsets[call.Offset] = true
			if call.Target != tc.consume || call.Arg != 1 || call.Count != 2 {
				t.Errorf("%s: unexpected call %+v", tc.arch, call)
			}
		}
		if len(calls) != 2 || !offsets[16] || !offsets[56] {
			t.Errorf("%s: calls = %+v", tc.arch, calls)
		}
		// Any other callee may change every register.
		rt.DuffZero.Size = 16
		if calls := find(rt); len(calls) != 0 {
			t.Errorf("%s: calls past end of duffzero = %+v", tc.arch, calls)
		}
		if calls := find(FieldRuntime{}); len(calls) != 0 {
			t.Errorf("%s: calls without duffzero = %+v", tc.arch, calls)
		}
	}
}

func TestFieldSliceDuffRange(t *testing.T) {
	var rt FieldRuntime
	rt.DuffZero.Addr, rt.DuffZero.Size = 0x1014, 56
	rt.DuffCopy.Addr, rt.DuffCopy.Size = 0x2040, 80
	for target, want := range map[uint64]bool{
		1: false, 0x1013: false, 0x1014: true, 0x1014 + 55: true, 0x1014 + 56: false,
		0x203f: false, 0x2040: true, 0x2040 + 79: true, 0x2040 + 80: false,
	} {
		if got := rt.duff(target); got != want {
			t.Errorf("duff(%#x) = %t", target, got)
		}
	}
}

// DUFFZERO and DUFFCOPY keep general registers except their own operands, but
// still write to the stack behind the destination pointer.
func TestFieldSliceDuffClobbers(t *testing.T) {
	f := fieldFlow{params: []uint8{0, 3, 1, 7, 6}, helpers: []uint8{7}, duffWrites: 1<<6 | 1<<7, sp: 4, escaped: fieldTop, index: make(map[fieldSymbol]uint32)}
	state := f.entry()
	state.regs[7] = fieldValue{kind: fieldFrame, off: ^uint64(63)}
	state.regs[effVector] = state.regs[0]
	state.slots[-24], state.slots[-80] = state.regs[0], state.regs[0]
	want := state.regs
	want[6], want[7], want[effVector] = fieldValue{}, fieldValue{}, fieldValue{}
	f.call(state, &InstEffect{Kind: effDuff, Imm: 100})
	if state.regs != want {
		t.Errorf("registers = %+v", state.regs)
	}
	_, above := state.slots[-24]
	_, below := state.slots[-80]
	if above || !below {
		t.Errorf("slots = %+v", state.slots)
	}
}

func TestFieldSliceEscapedArguments(t *testing.T) {
	f := fieldFlow{params: []uint8{0, 3, 1}, sp: 4, escaped: fieldTop, index: make(map[fieldSymbol]uint32)}
	s := f.entry()
	s.regs[0] = fieldValue{} // undefined first argument
	s.regs[1] = fieldValue{kind: fieldFrame, off: ^uint64(63)}
	s.slots[-24] = s.regs[3]
	f.call(s, &InstEffect{Kind: effCall})
	if len(s.slots) != 0 {
		t.Fatal("missed pointer in later argument")
	}
}

func TestFieldSliceEscapedStores(t *testing.T) {
	for name, code := range map[string][]byte{
		"amd64":   {0x48, 0x89, 0x44, 0xcb, 0x08}, // MOV [RBX+RCX*8+8],RAX
		"arm64":   descA64{0xf8226820}.bytes(),    // STR X0,[X1,X2]
		"release": descA64{0xc89ffc20}.bytes(),    // STLR X0,[X1]
	} {
		arch := "arm64"
		if name == "amd64" {
			arch = "amd64"
		}
		cfg := decodeFuncCFG(code, 0, arch)
		if cfg == nil || cfg.BadDecode {
			t.Fatalf("%s: decode failed", name)
		}
		f := fieldFlow{cfg: cfg, sp: cfg.SP, bp: cfg.BP, escaped: fieldTop}
		s := f.entry()
		s.regs[0] = fieldValue{kind: fieldFrame, off: ^uint64(63)}
		for i := range cfg.Ops {
			f.step(s, &cfg.Ops[i], 0)
		}
		s.regs[0] = fieldValue{}
		s.slots[-24], s.slots[-80] = fieldValue{kind: fieldConst}, fieldValue{kind: fieldConst}
		f.call(s, &InstEffect{Kind: effCall})
		if len(s.slots) != 1 || s.slots[-80].kind != fieldConst {
			t.Errorf("%s: escaped=%d slots=%v", name, f.escaped, s.slots)
		}
		cfg.release()
	}
}

func TestFieldSliceCallOrderAtLimit(t *testing.T) {
	f := fieldFlow{params: []uint8{0, 1}, sp: 4, index: make(map[fieldSymbol]uint32), wanted: func(uint64) bool { return true }, calls: make([]FieldSliceCall, 1<<14-1)}
	s := f.entry()
	s.regs[1] = fieldValue{kind: fieldFrame}
	for _, off := range []int64{48, 0} {
		for i := range int64(3) {
			s.slots[off+8*i] = f.symbol(fieldSymbol{kind: symLoad, addr: fieldValue{kind: fieldAddr, off: 0x1000 + uint64(off+8*i)}})
		}
	}
	f.recordCall(s, 100)
	if len(f.calls) != 1<<14 || f.calls[len(f.calls)-1].Slot != 0x1000 {
		t.Fatal("expected earliest complete header")
	}
}
