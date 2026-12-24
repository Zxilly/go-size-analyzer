package disasm

import (
	"reflect"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
)

func TestInstEffectCompactAndPointerFree(t *testing.T) {
	require.LessOrEqual(t, unsafe.Sizeof(InstEffect{}), uintptr(48))
	typ := reflect.TypeFor[InstEffect]()
	for i := range typ.NumField() {
		f := typ.Field(i)
		require.NotEqual(t, reflect.Pointer, f.Type.Kind(), f.Name)
		require.NotEqual(t, reflect.Slice, f.Type.Kind(), f.Name)
		require.NotEqual(t, reflect.Map, f.Type.Kind(), f.Name)
		require.NotEqual(t, reflect.String, f.Type.Kind(), f.Name)
		require.NotEqual(t, reflect.Interface, f.Type.Kind(), f.Name)
	}
}

func TestEffectCondSignedUnsignedDistinction(t *testing.T) {
	// amd64: JA (+0), JG (+0), JB (+0), JL (+0), JAE (+0), JGE (+0), JBE (+0), JLE (+0)
	code := []byte{0x77, 0, 0x7f, 0, 0x72, 0, 0x7c, 0, 0x73, 0, 0x7d, 0, 0x76, 0, 0x7e, 0}
	cfg := decodeFuncCFG(code, 0x1000, "amd64")
	defer cfg.release()
	want := []effectCond{condUGT, condSGT, condULT, condSLT, condUGE, condSGE, condULE, condSLE}
	require.Len(t, cfg.Ops, len(want))
	for i, w := range want {
		require.Equal(t, effBranch, cfg.Ops[i].Kind)
		require.Equal(t, w, cfg.Ops[i].Cond)
	}

	// arm64: B.HI, B.GT, B.LO, B.LT, B.HS, B.GE, B.LS, B.LE, CBZ X0, CBNZ X0, CBZ W0
	arm := descA64{
		0x54000008, 0x5400000c, 0x54000003, 0x5400000b,
		0x54000002, 0x5400000a, 0x54000009, 0x5400000d,
		0xb4000000, 0xb5000000, 0x34000000,
	}.bytes()
	acfg := decodeFuncCFG(arm, 0x1000, "arm64")
	defer acfg.release()
	wantArm := append(want, condCBZ, condCBNZ, condAlways)
	require.Len(t, acfg.Ops, len(wantArm))
	for i, w := range wantArm {
		require.Equal(t, effBranch, acfg.Ops[i].Kind)
		require.Equal(t, w, acfg.Ops[i].Cond)
	}
}

func TestFuncCFGBlocksAndPooling(t *testing.T) {
	// JMP +1 lands in the middle of a 2-byte XORL EAX, EAX (0x31 0xc0).
	mid := []byte{0xeb, 0x01, 0x31, 0xc0, 0xc3}
	cfg := decodeFuncCFG(mid, 0x1000, "amd64")
	require.False(t, cfg.buildBlocks(fieldBlockLimit))
	cfg.release()

	// Subsequent acquire must not retain BadDecode/HasIndirect/Blocks state.
	clean := []byte{0x31, 0xc0, 0xc3}
	cfg2 := decodeFuncCFG(clean, 0x2000, "amd64")
	defer cfg2.release()
	require.False(t, cfg2.BadDecode)
	require.False(t, cfg2.HasIndirect)
	require.False(t, cfg2.HasUnknownFlow)
	require.True(t, cfg2.buildBlocks(fieldBlockLimit))
	require.Len(t, cfg2.Blocks, 1)
}

func TestEffectSPClobberBarrier(t *testing.T) {
	// LEAVE writes RBP and RSP; both jump and field_slice must reject it.
	cfg := decodeFuncCFG([]byte{0xc9, 0xc3}, 0x1000, "amd64")
	defer cfg.release()
	require.True(t, cfg.Ops[0].writesSP(cfg.SP))
	require.Nil(t, newFieldFlow([]byte{0xc9, 0xc3}, 0x1000, "amd64", FieldRuntime{}))

	// ARM64 AND SP, X0, #0xf writes SP.
	andSP := descA64{0x92400c1f, 0xd65f03c0}.bytes()
	acfg := decodeFuncCFG(andSP, 0x1000, "arm64")
	defer acfg.release()
	require.True(t, acfg.Ops[0].writesSP(acfg.SP))
	require.Nil(t, newFieldFlow(andSP, 0x1000, "arm64", FieldRuntime{}))
}
