package wrapper

import (
	"cmp"
	"slices"
)

// addrInterval is a half-open [start, end) address range.
type addrInterval struct {
	start, end uint64
}

// mergeAddrIntervals sorts and merges overlapping or adjacent [start, end)
// intervals in place, dropping empty ranges where end <= start.
func mergeAddrIntervals(intervals []addrInterval) []addrInterval {
	kept := intervals[:0]
	for _, r := range intervals {
		if r.end > r.start {
			kept = append(kept, r)
		}
	}
	if len(kept) <= 1 {
		return kept
	}
	slices.SortFunc(kept, func(a, b addrInterval) int {
		return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(a.end, b.end))
	})
	out := kept[:0]
	cur := kept[0]
	for _, r := range kept[1:] {
		if r.start <= cur.end {
			cur.end = max(cur.end, r.end)
			continue
		}
		out = append(out, cur)
		cur = r
	}
	return append(out, cur)
}

// containsAddrInterval reports whether [addr, addr+size) lies wholly within
// one interval of a sorted, merged slice.
func containsAddrInterval(intervals []addrInterval, addr, size uint64) bool {
	if len(intervals) == 0 || size == 0 || size > ^uint64(0)-addr {
		return false
	}
	end := addr + size
	i, _ := slices.BinarySearchFunc(intervals, addr, func(r addrInterval, v uint64) int {
		return cmp.Compare(r.start, v)
	})
	if i > 0 && intervals[i-1].start <= addr && end <= intervals[i-1].end {
		return true
	}
	return i < len(intervals) && intervals[i].start <= addr && end <= intervals[i].end
}

// intersectAddrIntervalsSize returns the total byte length of the overlap
// between two sorted, merged interval slices.
func intersectAddrIntervalsSize(a, b []addrInterval) uint64 {
	var total uint64
	for i, j := 0, 0; i < len(a) && j < len(b); {
		x, y := a[i], b[j]
		switch {
		case x.end <= y.start:
			i++
		case y.end <= x.start:
			j++
		default:
			lo, hi := max(x.start, y.start), min(x.end, y.end)
			if lo < hi {
				total += hi - lo
			}
			if x.end <= y.end {
				i++
			} else {
				j++
			}
		}
	}
	return total
}
