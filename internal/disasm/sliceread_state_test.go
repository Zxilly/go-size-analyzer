package disasm

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSliceReaderStateStorage(t *testing.T) {
	var s sliceState
	s.regs[3] = sliceConst(7)
	r := sliceReader{sliceReadGraph: &sliceReadGraph{blocks: []sliceReadBlock{{rank: 0}, {rank: 1}, {rank: 2}}}}

	// Edges that leave the function or close a loop do not keep the state.
	require.Zero(t, testing.AllocsPerRun(100, func() {
		r.enter(-1, s)
		r.enter(0, s)
	}))

	r.enter(1, s)
	first := r.blocks[1].in
	require.Equal(t, s, *first)

	// Reused storage must not show what an earlier block left behind.
	first.guards, first.compared = []sliceGuard{{index: 1}}, true
	r.blocks[1].in, r.free = nil, append(r.free, first)
	s.regs[3] = sliceConst(9)
	r.enter(1, s)
	require.Same(t, first, r.blocks[1].in)
	require.Equal(t, s, *first)

	// Storage in use belongs to one block only.
	r.enter(2, s)
	require.NotSame(t, r.blocks[1].in, r.blocks[2].in)
}

func TestSliceReaderPredecessors(t *testing.T) {
	f := descriptorFlow{ops: []descriptorOp{
		{offset: 0, kind: descriptorBranch, value: 3},
		{offset: 1, kind: descriptorBranch, value: 3},
		{offset: 2, kind: descriptorBranch, value: 3},
		{offset: 3, kind: descriptorBranch, value: 1},
		{offset: 4, kind: descriptorStop},
		{offset: 5, kind: descriptorStop},
	}}
	require.True(t, f.link(6, 0, nil, "amd64"))
	r := sliceReader{sliceReadGraph: acquireSliceReadGraph(), f: &f, code: make([]byte, 6)}
	defer r.sliceReadGraph.release()
	r.split()
	r.order()
	// Block 2 has the same target for its branch and fallthrough.
	require.Equal(t, []int{0, 3}, r.blocks[1].preds)
	require.Equal(t, []int{0, 1, 2, 2}, r.blocks[3].preds)
	require.Equal(t, []int{0, 1, 2, 3, 4}, r.rpo)
	require.Equal(t, -1, r.blocks[5].rank)
	for i := range r.blocks {
		require.Zero(t, r.blocks[i].seen)
	}
}
