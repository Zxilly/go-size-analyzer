package wrapper

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAddrIntervalsMergeContainsAndIntersect(t *testing.T) {
	merged := mergeAddrIntervals([]addrInterval{
		{start: 30, end: 40},
		{start: 10, end: 10}, // empty, dropped
		{start: 20, end: 15}, // inverted, dropped
		{start: 10, end: 20},
		{start: 20, end: 25}, // adjacent, merged
		{start: 15, end: 18}, // nested, merged
		{start: 35, end: 45}, // overlapping, merged
	})
	require.Equal(t, []addrInterval{
		{start: 10, end: 25},
		{start: 30, end: 45},
	}, merged)

	require.True(t, containsAddrInterval(merged, 10, 15))
	require.True(t, containsAddrInterval(merged, 12, 8))
	require.True(t, containsAddrInterval(merged, 30, 1))
	require.False(t, containsAddrInterval(merged, 10, 0))
	require.False(t, containsAddrInterval(merged, 24, 2))
	require.False(t, containsAddrInterval(merged, 25, 5))
	require.False(t, containsAddrInterval(merged, math.MaxUint64, 2))

	other := mergeAddrIntervals([]addrInterval{
		{start: 0, end: 12},
		{start: 22, end: 33},
		{start: 40, end: 50},
	})
	// Overlaps: [10,12)=2, [22,25)=3, [30,33)=3, [40,45)=5 => 13
	require.Equal(t, uint64(13), intersectAddrIntervalsSize(merged, other))
	require.Equal(t, uint64(13), intersectAddrIntervalsSize(other, merged))
	require.Zero(t, intersectAddrIntervalsSize(merged, nil))
}
