package disasm

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSliceReaderStateStorage(t *testing.T) {
	var s sliceState
	s.regs[3] = sliceConst(7)
	r := sliceReader{blocks: []sliceReadBlock{{rank: 0}, {rank: 1}, {rank: 2}}}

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
