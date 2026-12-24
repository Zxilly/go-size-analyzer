package entity

import (
	"cmp"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSortFileEventsMatchesComparisonSort(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2)) // #nosec G404 -- reproducible test data
	for _, limit := range []uint64{0, 1, 2047, 2048, 26 << 20, 1<<33 + 7, math.MaxUint64} {
		for _, count := range []int{0, 1, 2, fileEventRadixMin - 1, fileEventRadixMin, fileEventRadixMin + 1, 9000} {
			for _, low := range []uint64{0, limit - min(limit, 3)} {
				t.Run(fmt.Sprintf("%d/%d/%d", limit, count, low), func(t *testing.T) {
					events := make([]fileEvent, count)
					for i := range events {
						at := rng.Uint64()
						if span := limit - low; span != math.MaxUint64 {
							at = low + at%(span+1)
						}
						events[i] = fileEvent{at: at, attribute: i + 1}
					}
					if count > 1 {
						events[0].at, events[count-1].at = limit, low
					}
					// Compare complete events: no offset may lose its attribute.
					order := func(a, b fileEvent) int {
						return cmp.Or(cmp.Compare(a.at, b.at), cmp.Compare(a.attribute, b.attribute))
					}
					want := slices.Clone(events)
					slices.SortFunc(want, order)

					got := sortFileEvents(events, limit)
					require.True(t, slices.IsSortedFunc(got, func(a, b fileEvent) int { return cmp.Compare(a.at, b.at) }))
					got = slices.Clone(got)
					slices.SortFunc(got, order)
					require.True(t, slices.Equal(want, got))
				})
			}
		}
	}
}

// referenceLedger retains every claim as separate comparison-sorted endpoints.
func referenceLedger(size uint64, claims []FileClaim, groups map[string][]string) *FileLedger {
	l := NewFileLedger(size)
	l.SetPackageGroups(groups)
	for _, c := range claims {
		if err := l.Add(c); err != nil {
			panic(err)
		}
		for i := range l.attributes {
			l.attributes[i].lastStart = 0
		}
	}
	slices.SortFunc(l.events, func(a, b fileEvent) int { return cmp.Compare(a.at, b.at) })
	return l
}

func randomLedgerClaims(rng *rand.Rand, size uint64, count int) []FileClaim {
	claims := make([]FileClaim, 0, count)
	var cursor uint64
	for range count {
		offset := rng.Uint64N(size + 1)
		if rng.IntN(3) > 0 {
			offset = cursor // touch the previous claim, often with its provenance
		}
		c := FileClaim{
			FileRange: FileRange{Offset: offset, Size: min(rng.Uint64N(48), size-offset)},
			Class:     rng.IntN(3), Source: fmt.Sprint("source", rng.IntN(3)),
		}
		if c.Class == 2 {
			c.Owner = []string{"p", "p/a", "p/b", ""}[rng.IntN(4)]
			c.Role = []string{"", "definition", "reference"}[rng.IntN(3)]
			c.Boundary = []string{"encoded", "instruction"}[rng.IntN(2)]
			c.Metadata = rng.IntN(4) == 0
		}
		claims = append(claims, c)
		cursor = offset + c.Size
	}
	return claims
}

func TestFileLedgerCoalescingMatchesSeparateClaims(t *testing.T) {
	groups := map[string][]string{"p": {"p"}, "p/a": {"p/a", "p"}, "p/b": {"p/b", "p"}}
	rng := rand.New(rand.NewPCG(3, 4)) // #nosec G404 -- reproducible test data
	for _, size := range []uint64{1, 700, 60_000, 1<<33 + 5} {
		for _, count := range []int{1, 40, 1000, 6000} {
			claims := randomLedgerClaims(rng, size, count)
			for _, details := range []bool{false, true} {
				got := NewFileLedger(size)
				got.SetPackageGroups(groups)
				for _, c := range claims {
					require.NoError(t, got.Add(c))
				}
				want := referenceLedger(size, claims, groups)
				require.LessOrEqual(t, len(got.events), len(want.events))
				require.Equal(t, want.Finish(details), got.Finish(details), "size=%d count=%d details=%t", size, count, details)
			}
		}
	}
}

func TestFileLedgerAddAfterFinish(t *testing.T) {
	const size = 1 << 20
	claims := randomLedgerClaims(rand.New(rand.NewPCG(5, 6)), size, 8000) // #nosec G404 -- reproducible test data
	l := NewFileLedger(size)
	for i, c := range claims {
		require.NoError(t, l.Add(c))
		if i == 1000 || i == 5000 {
			first := l.Finish(true)
			require.Equal(t, first, l.Finish(true))
			require.Equal(t, referenceLedger(size, claims[:i+1], nil).Finish(true), first)
		}
	}
	require.Equal(t, referenceLedger(size, claims, nil).Finish(true), l.Finish(true))
}

func TestFileLedgerRetainsOneRangeForAdjacentClaims(t *testing.T) {
	l := NewFileLedger(1 << 20)
	for i := range uint64(10_000) {
		for _, owner := range []string{"a", "b"} {
			require.NoError(t, l.Add(FileClaim{FileRange: FileRange{Offset: i * 16, Size: 16}, Owner: owner, Class: 2}))
		}
	}
	require.Len(t, l.events, 6)
	require.Equal(t, uint64(160_000), l.Finish(false).Shared)
}

// The mix follows a real report: interleaved provenances, partly contiguous
// ranges, about a million raw endpoints over a file of tens of megabytes.
func BenchmarkFileLedgerLarge(b *testing.B) {
	const size = 26 << 20
	rng := rand.New(rand.NewPCG(7, 8)) // #nosec G404 -- reproducible test data
	claims := make([]FileClaim, 460_000)
	cursors := make([]uint64, 200)
	for i := range claims {
		owner := i / 40 % len(cursors)
		if rng.IntN(5) > 1 || cursors[owner] > size-128 {
			cursors[owner] = rng.Uint64N(size - 128)
		}
		length := 1 + rng.Uint64N(96)
		claims[i] = FileClaim{FileRange: FileRange{Offset: cursors[owner], Size: length}, Owner: fmt.Sprint("p", owner), Source: "pclntab", Class: 2}
		cursors[owner] += length
	}
	b.ReportAllocs()
	for b.Loop() {
		l := NewFileLedger(size)
		for _, c := range claims {
			if err := l.Add(c); err != nil {
				b.Fatal(err)
			}
		}
		l.Finish(false)
	}
}
