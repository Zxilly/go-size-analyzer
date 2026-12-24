package knowninfo

import "cmp"

// keepLowest is only used after an evidence table fills. Heapify once on
// first overflow, then replace the largest retained item in logarithmic
// time. The caller owns the fixed-size slice and removes the returned
// item from its lookup table.
func keepLowest[T any](items []T, candidate T, compare func(T, T) int, first bool) T {
	siftDown := func(i int) {
		for child := 2*i + 1; child < len(items); child = 2*i + 1 {
			if child+1 < len(items) && compare(items[child], items[child+1]) < 0 {
				child++
			}
			if compare(items[i], items[child]) >= 0 {
				break
			}
			items[i], items[child] = items[child], items[i]
			i = child
		}
	}
	if first {
		for i := len(items)/2 - 1; i >= 0; i-- {
			siftDown(i)
		}
	}
	if len(items) == 0 || compare(candidate, items[0]) >= 0 {
		return candidate
	}
	dropped := items[0]
	items[0] = candidate
	siftDown(0)
	return dropped
}

func compareDictionaryUse(a, b dictionaryUse) int {
	if c := cmp.Compare(a.addr, b.addr); c != 0 {
		return c
	}
	if c := cmp.Compare(a.callee, b.callee); c != 0 {
		return c
	}
	return cmp.Compare(a.pkg.Name, b.pkg.Name)
}
