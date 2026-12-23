package disasm

import "testing"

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
		f := fieldFlow{runtimeCalls: map[uint64]string{100: tc.name}, params: []uint8{0, 3, 1, 7, 6}, sp: 4, escaped: fieldTop, index: make(map[fieldSymbol]uint32)}
		state := f.entry()
		state.regs[f.params[tc.arg]] = fieldValue{kind: fieldFrame, off: ^uint64(63)}
		state.slots[-24] = state.regs[0]
		f.call(state, &fieldOp{kind: fopCall, value: 100})
		if _, ok := state.slots[-24]; ok != tc.preserved {
			t.Errorf("call %q with pointer in register argument %d preserved slot = %t", tc.name, tc.arg, ok)
		}
	}
}
