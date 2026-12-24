package entity_test

import (
	"cmp"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/entity"
)

// referenceFinish is an independent specification-level implementation of
// FileLedger.Finish built purely on sort.Slice and plain Go maps/slices,
// without radix sort, attribute interning, lastStart coalescing, or dense
// active-ID arrays.
func referenceFinish(size uint64, claims []entity.FileClaim, groups map[string][]string, details bool) *entity.FileCoverage {
	type refEvent struct {
		at    uint64
		claim int
		delta int // +1 start, -1 end, 0 boundary
	}

	normalized := make([]entity.FileClaim, len(claims))
	events := make([]refEvent, 0, 2+2*len(claims))
	events = append(events, refEvent{at: 0}, refEvent{at: size})
	for i, c := range claims {
		if c.Class == 2 && c.Role == "" {
			c.Role = "definition"
		}
		normalized[i] = c
		if c.Size == 0 {
			continue
		}
		events = append(events,
			refEvent{at: c.Offset, claim: i, delta: 1},
			refEvent{at: c.Offset + c.Size, claim: i, delta: -1},
		)
	}
	sort.Slice(events, func(i, j int) bool { return events[i].at < events[j].at })

	result := &entity.FileCoverage{
		Version:       2,
		BySource:      map[string]uint64{},
		PackageSizes:  map[string]uint64{},
		MetadataSizes: map[string]uint64{},
	}
	active := map[int]struct{}{}
	var prev uint64
	for i := 0; i < len(events); {
		at := events[i].at
		if at > prev {
			accumulateReferenceInterval(result, prev, at-prev, normalized, active, groups, details)
		}
		for i < len(events) && events[i].at == at {
			e := events[i]
			if e.delta > 0 {
				active[e.claim] = struct{}{}
			} else if e.delta < 0 {
				delete(active, e.claim)
			}
			i++
		}
		prev = at
	}
	return result
}

// bruteForceFinish evaluates every elementary interval by linearly scanning all
// raw claims without any sweep-line state, used to double-check referenceFinish
// on small inputs.
func bruteForceFinish(size uint64, claims []entity.FileClaim, groups map[string][]string, details bool) *entity.FileCoverage {
	normalized := make([]entity.FileClaim, len(claims))
	coords := make([]uint64, 0, 2+2*len(claims))
	coords = append(coords, 0, size)
	for i, c := range claims {
		if c.Class == 2 && c.Role == "" {
			c.Role = "definition"
		}
		normalized[i] = c
		if c.Size == 0 {
			continue
		}
		coords = append(coords, c.Offset, c.Offset+c.Size)
	}
	sort.Slice(coords, func(i, j int) bool { return coords[i] < coords[j] })
	coords = slices.Compact(coords)

	result := &entity.FileCoverage{
		Version:       2,
		BySource:      map[string]uint64{},
		PackageSizes:  map[string]uint64{},
		MetadataSizes: map[string]uint64{},
	}
	for i := 0; i+1 < len(coords); i++ {
		start, end := coords[i], coords[i+1]
		if end <= start {
			continue
		}
		active := map[int]struct{}{}
		for idx, c := range normalized {
			if c.Size > 0 && c.Offset <= start && c.Offset+c.Size >= end {
				active[idx] = struct{}{}
			}
		}
		accumulateReferenceInterval(result, start, end-start, normalized, active, groups, details)
	}
	return result
}

func accumulateReferenceInterval(
	result *entity.FileCoverage,
	start, length uint64,
	claims []entity.FileClaim,
	active map[int]struct{},
	groups map[string][]string,
	details bool,
) {
	class := 0
	for idx := range active {
		if claims[idx].Class > class {
			class = claims[idx].Class
		}
	}

	sortedKeys := func(m map[string]struct{}) []string {
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}

	var name string
	var regionSources, defOwners, refOwners, owners []string
	var evidence []entity.FileEvidence

	switch class {
	case 2:
		name = "attributed"
		result.Attributed += length
		if n := len(result.AttributedRanges); n > 0 && result.AttributedRanges[n-1].Offset+result.AttributedRanges[n-1].Size == start {
			result.AttributedRanges[n-1].Size += length
		} else {
			result.AttributedRanges = append(result.AttributedRanges, entity.FileRange{Offset: start, Size: length})
		}

		defSet := map[string]struct{}{}
		refSet := map[string]struct{}{}
		srcSet := map[string]struct{}{}
		metaSet := map[string]struct{}{}
		evSet := map[entity.FileEvidence]struct{}{}

		for idx := range active {
			c := claims[idx]
			if c.Class != 2 {
				continue
			}
			if c.Source != "" {
				srcSet[c.Source] = struct{}{}
			}
			if c.Owner != "" {
				if c.Role == "reference" {
					refSet[c.Owner] = struct{}{}
				} else {
					defSet[c.Owner] = struct{}{}
				}
				if c.Metadata {
					metaSet[c.Owner] = struct{}{}
				}
			}
			if details {
				evSet[entity.FileEvidence{Owner: c.Owner, Source: c.Source, Role: c.Role, Boundary: c.Boundary}] = struct{}{}
			}
		}

		defOwners = sortedKeys(defSet)
		refOwners = sortedKeys(refSet)
		regionSources = sortedKeys(srcSet)
		if len(defOwners) > 0 {
			owners = slices.Clone(defOwners)
		} else {
			owners = slices.Clone(refOwners)
		}

		for _, s := range regionSources {
			result.BySource[s] += length
		}
		if len(owners) > 1 {
			result.Shared += length
		}
		groupSeen := map[string]struct{}{}
		for _, o := range owners {
			if _, ok := metaSet[o]; ok {
				result.MetadataSizes[o] += length
			}
			if ancestors, ok := groups[o]; ok {
				for _, g := range ancestors {
					groupSeen[g] = struct{}{}
				}
			} else {
				groupSeen[o] = struct{}{}
			}
		}
		for g := range groupSeen {
			result.PackageSizes[g] += length
		}

		if details {
			evidence = make([]entity.FileEvidence, 0, len(evSet))
			for ev := range evSet {
				evidence = append(evidence, ev)
			}
			slices.SortFunc(evidence, func(a, b entity.FileEvidence) int {
				return cmp.Or(
					cmp.Compare(a.Owner, b.Owner),
					cmp.Compare(a.Source, b.Source),
					cmp.Compare(a.Role, b.Role),
					cmp.Compare(a.Boundary, b.Boundary),
				)
			})
		}
	case 1:
		name = "recognized"
		result.Recognized += length
		if details {
			srcSet := map[string]struct{}{}
			for idx := range active {
				if c := claims[idx]; c.Class == 1 && c.Source != "" {
					srcSet[c.Source] = struct{}{}
				}
			}
			regionSources = sortedKeys(srcSet)
		}
	default:
		name = "unclassified"
		result.Unclassified += length
		if details {
			srcSet := map[string]struct{}{}
			for idx := range active {
				if c := claims[idx]; c.Class == 0 && c.Source != "" {
					srcSet[c.Source] = struct{}{}
				}
			}
			regionSources = sortedKeys(srcSet)
			if len(regionSources) == 0 {
				regionSources = []string{"unmapped-file-range"}
			}
		}
	}

	if !details {
		return
	}

	if n := len(result.Regions); n > 0 && result.Regions[n-1].Class == name {
		same := false
		if class == 2 {
			same = slices.Equal(result.Regions[n-1].Evidence, evidence)
		} else {
			same = slices.Equal(result.Regions[n-1].Sources, regionSources)
		}
		if same {
			result.Regions[n-1].Size += length
			return
		}
	}
	region := entity.FileRegion{
		FileRange: entity.FileRange{Offset: start, Size: length},
		Class:     name,
		Sources:   regionSources,
	}
	if class == 2 {
		region.Owners = owners
		region.DefinitionOwners = defOwners
		region.Referrers = refOwners
		region.Evidence = evidence
	}
	result.Regions = append(result.Regions, region)
}

func assertLedgerInvariants(t *testing.T, size uint64, cov *entity.FileCoverage, details bool) {
	t.Helper()
	require.Equal(t, size, cov.Attributed+cov.Recognized+cov.Unclassified)
	require.LessOrEqual(t, cov.Shared, cov.Attributed)

	var attributedFromRanges uint64
	var prevEnd uint64
	for i, r := range cov.AttributedRanges {
		require.Positive(t, r.Size)
		if i > 0 {
			require.Greater(t, r.Offset, prevEnd, "attributed ranges must be strictly disjoint and non-adjacent")
		}
		prevEnd = r.Offset + r.Size
		attributedFromRanges += r.Size
	}
	require.Equal(t, cov.Attributed, attributedFromRanges)

	if !details {
		require.Nil(t, cov.Regions)
		return
	}
	var offset uint64
	for _, r := range cov.Regions {
		require.Equal(t, offset, r.Offset)
		require.Positive(t, r.Size)
		offset += r.Size
	}
	require.Equal(t, size, offset)
}

func runLedger(t *testing.T, size uint64, claims []entity.FileClaim, groups map[string][]string, details bool) *entity.FileCoverage {
	t.Helper()
	l := entity.NewFileLedger(size)
	l.ReserveClaims(len(claims))
	if groups != nil {
		l.SetPackageGroups(groups)
	}
	for _, c := range claims {
		require.NoError(t, l.Add(c))
	}
	return l.Finish(details)
}

func TestFileLedgerDifferentialEdgeCases(t *testing.T) {
	groups := map[string][]string{
		"a":     {"a"},
		"a/b":   {"a/b", "a"},
		"a/b/c": {"a/b/c", "a/b", "a"},
		"x":     {"x", ""}, // explicit empty ancestor
	}
	cases := []struct {
		name   string
		size   uint64
		claims []entity.FileClaim
	}{
		{
			name: "zero size file",
			size: 0,
			claims: []entity.FileClaim{
				{FileRange: entity.FileRange{Offset: 0, Size: 0}, Class: 2, Owner: "a", Source: "symbol"},
			},
		},
		{
			name:   "empty claims",
			size:   64,
			claims: nil,
		},
		{
			name: "duplicates and touching coalescing",
			size: 100,
			claims: []entity.FileClaim{
				{FileRange: entity.FileRange{Offset: 10, Size: 10}, Class: 2, Owner: "a", Source: "s1", Role: "definition", Boundary: "b1"},
				{FileRange: entity.FileRange{Offset: 20, Size: 10}, Class: 2, Owner: "a", Source: "s1", Role: "definition", Boundary: "b1"},
				{FileRange: entity.FileRange{Offset: 15, Size: 20}, Class: 2, Owner: "a", Source: "s1", Role: "definition", Boundary: "b1"},
				{FileRange: entity.FileRange{Offset: 15, Size: 20}, Class: 2, Owner: "a", Source: "s1", Role: "definition", Boundary: "b1"},
				{FileRange: entity.FileRange{Offset: 35, Size: 0}, Class: 2, Owner: "a", Source: "s1"},
			},
		},
		{
			name: "class priority and metadata distinction with identical visible evidence",
			size: 80,
			claims: []entity.FileClaim{
				{FileRange: entity.FileRange{Offset: 0, Size: 80}, Class: 0, Source: "section:.data"},
				{FileRange: entity.FileRange{Offset: 10, Size: 60}, Class: 1, Source: "header"},
				{FileRange: entity.FileRange{Offset: 20, Size: 20}, Class: 2, Owner: "a/b", Source: "symbol", Metadata: false},
				{FileRange: entity.FileRange{Offset: 30, Size: 20}, Class: 2, Owner: "a/b", Source: "symbol", Metadata: true},
				{FileRange: entity.FileRange{Offset: 25, Size: 30}, Class: 2, Owner: "a/b/c", Source: "ref", Role: "reference", Metadata: true},
				{FileRange: entity.FileRange{Offset: 45, Size: 20}, Class: 2, Owner: "x", Source: "ref", Role: "reference"},
			},
		},
		{
			name: "priority ties and empty owner or source",
			size: 60,
			claims: []entity.FileClaim{
				{FileRange: entity.FileRange{Offset: 0, Size: 30}, Class: 2, Owner: "", Source: "", Role: "definition"},
				{FileRange: entity.FileRange{Offset: 10, Size: 30}, Class: 2, Owner: "a", Source: "s1", Role: "reference"},
				{FileRange: entity.FileRange{Offset: 10, Size: 30}, Class: 2, Owner: "a/b", Source: "s2", Role: "reference"},
				{FileRange: entity.FileRange{Offset: 20, Size: 10}, Class: 2, Owner: "a", Source: "s1", Role: "definition"},
				{FileRange: entity.FileRange{Offset: 25, Size: 15}, Class: 2, Owner: "x", Source: "", Role: "definition"},
			},
		},
		{
			name: "high uint64 offsets near MaxUint64",
			size: math.MaxUint64,
			claims: []entity.FileClaim{
				{FileRange: entity.FileRange{Offset: 0, Size: 100}, Class: 1, Source: "hdr"},
				{FileRange: entity.FileRange{Offset: math.MaxUint64 - 50, Size: 50}, Class: 2, Owner: "a", Source: "tail"},
				{FileRange: entity.FileRange{Offset: math.MaxUint64 - 80, Size: 40}, Class: 2, Owner: "a/b", Source: "tail2", Role: "reference"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, details := range []bool{false, true} {
				got := runLedger(t, tc.size, tc.claims, groups, details)
				want := referenceFinish(tc.size, tc.claims, groups, details)
				brute := bruteForceFinish(tc.size, tc.claims, groups, details)
				require.Equal(t, brute, want, "reference oracle disagrees with brute force")
				require.Equal(t, want, got)
				assertLedgerInvariants(t, tc.size, got, details)
			}
		})
	}
}

func TestFileLedgerDifferentialRandomizedAndRadix(t *testing.T) {
	groups := map[string][]string{
		"root":       {"root"},
		"root/a":     {"root/a", "root"},
		"root/b":     {"root/b", "root"},
		"root/a/sub": {"root/a/sub", "root/a", "root"},
		"leaf":       {"leaf", ""},
	}
	owners := []string{"root", "root/a", "root/b", "root/a/sub", "leaf", "unmapped", ""}
	sources := []string{"symbol", "dwarf", "pclntab", "static_read", "section:.rodata", ""}
	roles := []string{"", "definition", "reference"}
	boundaries := []string{"", "encoded", "instruction", "symbol"}

	genClaims := func(rng *rand.Rand, size uint64, count int) []entity.FileClaim {
		claims := make([]entity.FileClaim, 0, count)
		var cursor uint64
		for range count {
			var offset uint64
			switch rng.IntN(4) {
			case 0:
				offset = cursor // adjacent / coalescing stress
			case 1:
				if cursor > 0 {
					offset = cursor - min(cursor, rng.Uint64N(16)) // overlap stress
				}
			case 2:
				if size > 64 {
					offset = size - 64 + rng.Uint64N(65) // top-end boundary stress
				} else {
					offset = rng.Uint64N(size + 1)
				}
			default:
				offset = rng.Uint64N(size + 1)
			}
			span := min(rng.Uint64N(96), size-offset)
			c := entity.FileClaim{
				FileRange: entity.FileRange{Offset: offset, Size: span},
				Class:     rng.IntN(3),
				Source:    sources[rng.IntN(len(sources))],
			}
			if c.Class == 2 {
				c.Owner = owners[rng.IntN(len(owners))]
				c.Role = roles[rng.IntN(len(roles))]
				c.Boundary = boundaries[rng.IntN(len(boundaries))]
				c.Metadata = rng.IntN(3) == 0
			}
			claims = append(claims, c)
			// Inject exact duplicates occasionally to test set semantics.
			if rng.IntN(8) == 0 && len(claims) < count {
				claims = append(claims, c)
			}
			cursor = offset + span
		}
		return claims
	}

	rng := rand.New(rand.NewPCG(42, 99)) // #nosec G404 -- deterministic differential test
	configs := []struct {
		name  string
		size  uint64
		count int
		brute bool
	}{
		{"small-1", 1, 20, true},
		{"small-128", 128, 60, true},
		{"medium-2048", 1 << 11, 200, true},
		{"radix-threshold-11bit", 1<<11 + 17, 2500, false},
		{"radix-22bit", 1<<22 + 13, 3000, false},
		{"radix-34bit", 1<<34 + 7, 3000, false},
		{"radix-55bit", 1<<55 + 9, 2600, false},
	}

	for _, cfg := range configs {
		t.Run(cfg.name, func(t *testing.T) {
			claims := genClaims(rng, cfg.size, cfg.count)

			gotDetails := runLedger(t, cfg.size, claims, groups, true)
			wantDetails := referenceFinish(cfg.size, claims, groups, true)
			require.Equal(t, wantDetails, gotDetails)
			assertLedgerInvariants(t, cfg.size, gotDetails, true)

			if cfg.brute {
				require.Equal(t, bruteForceFinish(cfg.size, claims, groups, true), wantDetails)
			}

			gotSummary := runLedger(t, cfg.size, claims, groups, false)
			wantSummary := referenceFinish(cfg.size, claims, groups, false)
			require.Equal(t, wantSummary, gotSummary)
			assertLedgerInvariants(t, cfg.size, gotSummary, false)

			// Summary mode must match details mode once Regions is cleared.
			projected := *gotDetails
			projected.Regions = nil
			require.Equal(t, &projected, gotSummary)

			// Permutation invariance: shuffling claim insertion order must yield
			// the exact same physical partition.
			shuffled := slices.Clone(claims)
			rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
			require.Equal(t, gotDetails, runLedger(t, cfg.size, shuffled, groups, true))
		})
	}
}

func TestFileLedgerDifferentialIncrementalAddAfterFinish(t *testing.T) {
	const size = 1<<22 + 3
	rng := rand.New(rand.NewPCG(7, 13)) // #nosec G404 -- deterministic differential test
	groups := map[string][]string{"p": {"p"}, "p/c": {"p/c", "p"}}
	claims := make([]entity.FileClaim, 2600)
	for i := range claims {
		off := rng.Uint64N(size)
		claims[i] = entity.FileClaim{
			FileRange: entity.FileRange{Offset: off, Size: min(rng.Uint64N(128)+1, size-off)},
			Class:     rng.IntN(3),
			Owner:     []string{"p", "p/c", "q"}[rng.IntN(3)],
			Source:    fmt.Sprintf("src%d", rng.IntN(4)),
			Role:      []string{"definition", "reference"}[rng.IntN(2)],
			Metadata:  rng.IntN(4) == 0,
		}
	}

	l := entity.NewFileLedger(size)
	l.SetPackageGroups(groups)
	for i, c := range claims {
		require.NoError(t, l.Add(c))
		if i == 100 || i == 1500 || i == len(claims)-1 {
			got := l.Finish(true)
			want := referenceFinish(size, claims[:i+1], groups, true)
			require.Equal(t, want, got, "at claim %d", i)
		}
	}
}
