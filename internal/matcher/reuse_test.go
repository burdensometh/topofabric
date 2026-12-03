package matcher

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"topofabric/internal/model"
	"topofabric/internal/topology"
)

// TestBenchmarkLoad32PFx4VFx100 pins the task's comparison load and proves
// the reuse batch makes exactly the same sequential choices as the legacy
// exhaustive-order solver while enumerating the shared candidate space once.
func TestBenchmarkLoad32PFx4VFx100(t *testing.T) {
	w, err := GenerateWorkload(32, 4, 100, 63)
	if err != nil {
		t.Fatal(err)
	}

	// The frozen, non-occupancy benchmark number must stay unchanged.
	independent, err := RunWorkload(w)
	if err != nil {
		t.Fatal(err)
	}
	if independent.Considered != 179200 {
		t.Fatalf("frozen considered changed: got %d want 179200", independent.Considered)
	}
	if independent.Digest != 5356669979064157968 {
		t.Fatalf("frozen digest changed: got %d", independent.Digest)
	}

	cmp, err := CompareWorkload(w, 32, 4, 63)
	if err != nil {
		t.Fatal(err)
	}
	if !cmp.Equivalent || !cmp.DigestMatch {
		t.Fatalf("reuse batch not equivalent to legacy sequential order: %v digest=%v mismatches=%v",
			cmp.Equivalent, cmp.DigestMatch, cmp.Mismatches)
	}
	s := cmp.Summary
	if s.Functions != 128 {
		t.Fatalf("functions=%d want 128", s.Functions)
	}
	if s.Matched != 64 || s.Failed != 36 {
		t.Fatalf("capacity accounting wrong: matched=%d failed=%d", s.Matched, s.Failed)
	}
	if cmp.Legacy.FailureReasons["reserved"] != 36 || cmp.Reused.FailureReasons["reserved"] != 36 {
		t.Fatalf("failure reasons not preserved: legacy=%v reused=%v",
			cmp.Legacy.FailureReasons, cmp.Reused.FailureReasons)
	}
	// Every request shares one hard constraint signature; the catalog is built
	// once and the other 99 requests are cache hits.
	if s.ConstraintKeys != 1 || s.CatalogBuilds != 1 || s.CacheHits != 99 {
		t.Fatalf("reuse accounting wrong: keys=%d builds=%d hits=%d", s.ConstraintKeys, s.CatalogBuilds, s.CacheHits)
	}
	// The symmetric 32x4 topology has 1792 valid Same-NUMA distinct-PF pairs
	// (4 nodes * (C(32,2) - 8*C(4,2))).
	if s.ReusedCatalogConsidered != 1792 {
		t.Fatalf("catalog enumerated=%d want 1792", s.ReusedCatalogConsidered)
	}
	// Per-request cached selection evaluates exactly the same admissible
	// groups the legacy walk counts under the same evolving reservations.
	if s.LegacySequentialConsidered != 41612 {
		t.Fatalf("legacy sequential considered=%d want pinned 41612", s.LegacySequentialConsidered)
	}
	if s.ReusedSelectionConsidered != s.LegacySequentialConsidered {
		t.Fatalf("selection count %d != legacy %d", s.ReusedSelectionConsidered, s.LegacySequentialConsidered)
	}
	if s.GroupsScanned != s.LegacySequentialConsidered {
		t.Fatalf("groups scanned %d != legacy considered %d", s.GroupsScanned, s.LegacySequentialConsidered)
	}
	if !s.ReasonCodesDistinguished {
		t.Fatal("no-solution reasons should be distinguishable")
	}
	// Every successful outcome must carry identical ids and score between engines.
	for i := range cmp.Legacy.Outcomes {
		a, b := cmp.Legacy.Outcomes[i], cmp.Reused.Outcomes[i]
		if a.OK && (!slices.Equal(a.FunctionIDs, b.FunctionIDs) || a.Score != b.Score) {
			t.Fatalf("outcome %d differs: %+v vs %+v", i, a, b)
		}
		if !a.OK && (a.Reason == "" || a.Reason != b.Reason) {
			t.Fatalf("failure reason at %d not preserved: legacy=%q reused=%q", i, a.Reason, b.Reason)
		}
	}
}

// TestReuseMatchesReferenceSequential runs three sequential occupancy loops
// (pruned Match, catalog ReusingMatcher, exhaustive Reference) over several
// workload shapes and requires item-by-item agreement.
func TestReuseMatchesReferenceSequential(t *testing.T) {
	cases := []struct {
		pfs, vfs, reqs int
		seed           int64
	}{
		{6, 2, 12, 1},
		{8, 3, 20, 7},
		{4, 4, 16, 42},
		{10, 1, 12, 99},
	}
	for _, tc := range cases {
		w, err := GenerateWorkload(tc.pfs, tc.vfs, tc.reqs, tc.seed)
		if err != nil {
			t.Fatal(err)
		}
		g, err := topology.Build(w.Inventory)
		if err != nil {
			t.Fatal(err)
		}
		legacyReserved := map[string]string{"vf-0000-000": "prior-owner"}
		reuseReserved := map[string]string{"vf-0000-000": "prior-owner"}
		refReserved := map[string]string{"vf-0000-000": "prior-owner"}
		planner := NewReusingMatcher(g)
		for i, req := range w.Requests {
			lr, lerr := (Matcher{Graph: g, Reserved: legacyReserved}).Match(req)
			rr, rerr := planner.Match(req, reuseReserved)
			rf, ferr := (Matcher{Graph: g, Reserved: refReserved}).Reference(req)
			if (lerr == nil) != (rerr == nil) || (lerr == nil) != (ferr == nil) {
				t.Fatalf("case %+v req %d status mismatch: legacy=%v reuse=%v ref=%v", tc, i, lerr, rerr, ferr)
			}
			if lerr != nil {
				if !errors.Is(lerr, ErrNoMatch) || !errors.Is(rerr, ErrNoMatch) || !errors.Is(ferr, ErrNoMatch) {
					t.Fatalf("case %+v req %d errors not ErrNoMatch: %v %v %v", tc, i, lerr, rerr, ferr)
				}
				continue
			}
			if !slices.Equal(lr.FunctionIDs, rr.FunctionIDs) || lr.Score != rr.Score {
				t.Fatalf("case %+v req %d reuse differs from legacy: %v/%#v vs %v/%#v", tc, i, lr.FunctionIDs, lr.Score, rr.FunctionIDs, rr.Score)
			}
			if !slices.Equal(lr.FunctionIDs, rf.FunctionIDs) || lr.Score != rf.Score {
				t.Fatalf("case %+v req %d legacy differs from Reference: %v/%#v vs %v/%#v", tc, i, lr.FunctionIDs, lr.Score, rf.FunctionIDs, rf.Score)
			}
			if err := Reserve(legacyReserved, req.ID, lr.FunctionIDs); err != nil {
				t.Fatal(err)
			}
			if err := Reserve(reuseReserved, req.ID, rr.FunctionIDs); err != nil {
				t.Fatal(err)
			}
			if err := Reserve(refReserved, req.ID, rf.FunctionIDs); err != nil {
				t.Fatal(err)
			}
		}
		if planner.Stats.CatalogBuilds != 1 {
			t.Fatalf("case %+v: expected one shared catalog build, got %d", tc, planner.Stats.CatalogBuilds)
		}
	}
}

// TestConstraintKeyExcludesPreference proves PreferredNUMA does not fragment
// the reuse key and that cached results equal independent legacy matches.
func TestConstraintKeyExcludesPreference(t *testing.T) {
	w, err := GenerateWorkload(8, 4, 8, 1)
	if err != nil {
		t.Fatal(err)
	}
	g, err := topology.Build(w.Inventory)
	if err != nil {
		t.Fatal(err)
	}
	rm := NewReusingMatcher(g)
	for i, req := range w.Requests {
		got, err := rm.Match(req, map[string]string{})
		if err != nil {
			t.Fatalf("req %d: %v", i, err)
		}
		want, err := (Matcher{Graph: g}).Match(req)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got.FunctionIDs, want.FunctionIDs) || got.Score != want.Score {
			t.Fatalf("req %d mismatch: cached=%v/%#v legacy=%v/%#v", i, got.FunctionIDs, got.Score, want.FunctionIDs, want.Score)
		}
		k1 := ConstraintKeyOf(req).CacheKey()
		for _, other := range w.Requests {
			if ConstraintKeyOf(other).CacheKey() != k1 {
				t.Fatalf("preference changed constraint key: %s vs %s", k1, ConstraintKeyOf(other).CacheKey())
			}
		}
	}
	if rm.Stats.CatalogBuilds != 1 || rm.Stats.CacheHits != 7 {
		t.Fatalf("stats builds=%d hits=%d want 1/7", rm.Stats.CatalogBuilds, rm.Stats.CacheHits)
	}
}

// TestCacheInvalidatedAfterNUMAOrPFUpdate verifies old groupings are never
// reused after topology relationship updates, both via a rebuilt Graph and via
// in-place mutation of the bound graph.
func TestCacheInvalidatedAfterNUMAOrPFUpdate(t *testing.T) {
	w, err := GenerateWorkload(8, 4, 4, 1)
	if err != nil {
		t.Fatal(err)
	}
	g1, err := topology.Build(w.Inventory)
	if err != nil {
		t.Fatal(err)
	}
	if TopologyFingerprint(g1) == "" {
		t.Fatal("empty fingerprint")
	}

	// --- NUMA relationship update through a fresh inventory + Graph ---
	invNUMA := model.CloneInventory(w.Inventory)
	f := invNUMA.Functions["vf-0000-000"]
	f.NUMANode = 3
	invNUMA.Functions["vf-0000-000"] = f
	gNUMA, err := topology.Build(invNUMA)
	if err != nil {
		t.Fatal(err)
	}
	if TopologyFingerprint(g1) == TopologyFingerprint(gNUMA) {
		t.Fatal("NUMA update did not change fingerprint")
	}
	rm := NewReusingMatcher(g1)
	req := w.Requests[0]
	if _, err := rm.Match(req, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if rm.Stats.CatalogBuilds != 1 {
		t.Fatalf("initial builds=%d want 1", rm.Stats.CatalogBuilds)
	}
	rm.UseGraph(gNUMA)
	if _, err := rm.Match(req, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if rm.Stats.CatalogBuilds != 2 {
		t.Fatalf("catalog reused across NUMA update: builds=%d want 2", rm.Stats.CatalogBuilds)
	}
	cat := rm.cache.cats[ConstraintKeyOf(req).CacheKey()]
	moved := gNUMA.Functions["vf-0000-000"]
	for _, group := range cat.Groups {
		if !catalogGroupHasID(group, "vf-0000-000") {
			continue
		}
		for _, id := range group.IDs {
			if gNUMA.Functions[id].NUMANode != moved.NUMANode {
				t.Fatalf("stale catalog group %v crosses updated NUMA node %d", group.IDs, moved.NUMANode)
			}
		}
	}

	// --- PF relationship update: move vf-0004-000 into pf-0000 ---
	invPF := model.CloneInventory(w.Inventory)
	f = invPF.Functions["vf-0004-000"]
	f.PF = "pf-0000"
	invPF.Functions["vf-0004-000"] = f
	gPF, err := topology.Build(invPF)
	if err != nil {
		t.Fatal(err)
	}
	if TopologyFingerprint(g1) == TopologyFingerprint(gPF) {
		t.Fatal("PF update did not change fingerprint")
	}
	rm2 := NewReusingMatcher(g1)
	if _, err := rm2.Match(req, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	oldCat := rm2.cache.cats[ConstraintKeyOf(req).CacheKey()]
	if !catalogHasPair(oldCat, "vf-0000-000", "vf-0004-000") {
		t.Fatal("precondition: old catalog should contain the distinct-PF pair")
	}
	rm2.UseGraph(gPF)
	if _, err := rm2.Match(req, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	newCat := rm2.cache.cats[ConstraintKeyOf(req).CacheKey()]
	if catalogHasPair(newCat, "vf-0000-000", "vf-0004-000") {
		t.Fatal("stale grouping reused after PF merge: pair now shares PF")
	}
	if rm2.Stats.CatalogBuilds != 2 {
		t.Fatalf("PF update builds=%d want 2", rm2.Stats.CatalogBuilds)
	}

	// --- In-place mutation of the same Graph pointer is detected by fingerprint ---
	rm3 := NewReusingMatcher(g1)
	if _, err := rm3.Match(req, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	mut := g1.Functions["vf-0001-000"]
	mut.NUMANode = 2
	g1.Functions["vf-0001-000"] = mut
	if _, err := rm3.Match(req, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if rm3.Stats.Invalidations < 1 || rm3.Stats.CatalogBuilds != 2 {
		t.Fatalf("in-place mutation not detected: invalidations=%d builds=%d", rm3.Stats.Invalidations, rm3.Stats.CatalogBuilds)
	}
}

func catalogGroupHasID(g CandidateGroup, id string) bool {
	for _, x := range g.IDs {
		if x == id {
			return true
		}
	}
	return false
}

func catalogHasPair(cat *Catalog, a, b string) bool {
	for _, g := range cat.Groups {
		hasA, hasB := false, false
		for _, id := range g.IDs {
			if id == a {
				hasA = true
			}
			if id == b {
				hasB = true
			}
		}
		if hasA && hasB {
			return true
		}
	}
	return false
}

// TestNoMatchReasonsDistinguishable checks the structured reason taxonomy on
// reserved-only, impossible-constraint and IOMMU-closure failures, through
// both the legacy solver and the reuse engine.
func TestNoMatchReasonsDistinguishable(t *testing.T) {
	g := graph(t)

	// All functions reserved -> "reserved".
	reservedAll := map[string]string{"a0": "x", "a1": "x", "b0": "x", "c0": "x"}
	reqReserved := model.Request{ID: "r-resv", Count: 2, RequireSameNUMA: true}
	_, err := (Matcher{Graph: g, Reserved: reservedAll}).Match(reqReserved)
	nm, ok := AsNoMatch(err)
	if !ok {
		t.Fatalf("want *NoMatchError, got %T %v", err, err)
	}
	if !errors.Is(err, ErrNoMatch) {
		t.Fatal("NoMatchError must wrap ErrNoMatch")
	}
	if nm.PrimaryReason() != "reserved" || len(nm.ReasonCodes()) != 1 || nm.ReasonCodes()[0] != "reserved" {
		t.Fatalf("bad reserved diagnosis: primary=%q codes=%v rejected=%v", nm.PrimaryReason(), nm.ReasonCodes(), nm.Rejected)
	}
	rm := NewReusingMatcher(g)
	_, err = rm.Match(reqReserved, reservedAll)
	if got := PrimaryReason(err); got != "reserved" {
		t.Fatalf("reuse reason=%q want reserved (%v)", got, err)
	}

	// Pairwise constraint impossible (same NUMA required, only one NUMA-1 fn
	// and NUMA-0 has three but... graph has a0,a1,b0 all numa0 -> a pair
	// exists; use SameIOMMU where every group is distinct).
	reqIOMMU := model.Request{ID: "r-iommu", Count: 2, RequireSameIOMMU: true}
	_, err = (Matcher{Graph: g}).Match(reqIOMMU)
	if got := PrimaryReason(err); got != "no-candidate-group" {
		t.Fatalf("want no-candidate-group, got %q (%v)", got, err)
	}
	_, err = rm.Match(reqIOMMU, map[string]string{})
	if got := PrimaryReason(err); got != "no-candidate-group" {
		t.Fatalf("reuse iommu reason=%q want no-candidate-group (%v)", got, err)
	}

	// IOMMU closure failure -> "group-constraint" with counts.
	closureGraph := closureGraph(t)
	reqClosure := model.Request{ID: "r-closure", Count: 2, RequireSameIOMMU: true}
	_, err = (Matcher{Graph: closureGraph}).Match(reqClosure)
	nm, ok = AsNoMatch(err)
	if !ok {
		t.Fatalf("want NoMatchError for closure case: %v", err)
	}
	if nm.Rejected["group-constraint"] == 0 || nm.PrimaryReason() != "group-constraint" {
		t.Fatalf("want group-constraint diagnosis, got %#v", nm)
	}
	rmClosure := NewReusingMatcher(closureGraph)
	_, err = rmClosure.Match(reqClosure, map[string]string{})
	if got := PrimaryReason(err); got != "group-constraint" {
		t.Fatalf("reuse closure reason=%q want group-constraint (%v)", got, err)
	}
}

// TestConstraintKeyNormalization proves filter lists that differ only in case
// or ordering (and duplicates) produce the same reuse key and catalog.
func TestConstraintKeyNormalization(t *testing.T) {
	w, err := GenerateWorkload(8, 2, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	g, err := topology.Build(w.Inventory)
	if err != nil {
		t.Fatal(err)
	}
	zero := 0
	base := w.Requests[0]
	base.PreferredNUMA = &zero
	a := base
	a.ID = "filter-a"
	a.AllowedVendors = []string{"0x1AF4"}
	a.AllowedDevices = []string{"0x1050"}
	a.AllowedDrivers = []string{"VFIO-PCI"}
	b := base
	b.ID = "filter-b"
	b.AllowedVendors = []string{"0x1af4"}
	b.AllowedDevices = []string{"0X1050"}
	b.AllowedDrivers = []string{"vfio-pci", "VFIO-PCI"}

	if ConstraintKeyOf(a).CacheKey() != ConstraintKeyOf(b).CacheKey() {
		t.Fatalf("normalized keys differ:\n%s\n%s", ConstraintKeyOf(a).CacheKey(), ConstraintKeyOf(b).CacheKey())
	}
	rm := NewReusingMatcher(g)
	ra, err := rm.Match(a, map[string]string{})
	if err != nil {
		t.Fatalf("a: %v", err)
	}
	rb, err := rm.Match(b, map[string]string{})
	if err != nil {
		t.Fatalf("b: %v", err)
	}
	if !slices.Equal(ra.FunctionIDs, rb.FunctionIDs) || ra.Score != rb.Score {
		t.Fatalf("equivalent filters produced different choices: %v/%#v vs %v/%#v",
			ra.FunctionIDs, ra.Score, rb.FunctionIDs, rb.Score)
	}
	want, err := (Matcher{Graph: g}).Match(a)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ra.FunctionIDs, want.FunctionIDs) || ra.Score != want.Score {
		t.Fatalf("cached filter match diverged from legacy: %v/%#v vs %v/%#v",
			ra.FunctionIDs, ra.Score, want.FunctionIDs, want.Score)
	}
	if rm.Stats.CatalogBuilds != 1 || rm.Stats.CacheHits != 1 {
		t.Fatalf("expected one shared catalog and one hit, got builds=%d hits=%d",
			rm.Stats.CatalogBuilds, rm.Stats.CacheHits)
	}
}

// TestMatchBatchUsesReuseAndPreservesOrder verifies the batch API shares
// catalogs, keeps per-request results and the Failed map, and supports strict.
func TestMatchBatchUsesReuseAndPreservesOrder(t *testing.T) {
	g := graph(t)
	zero := 0
	reqs := []model.Request{
		{ID: "b1", Count: 2, PreferredNUMA: &zero, RequireSameNUMA: true, RequireDistinctPF: true},
		{ID: "b2", Count: 2, PreferredNUMA: &zero, RequireSameNUMA: true, RequireDistinctPF: true},
		{ID: "b3", Count: 1},
	}
	m := Matcher{Graph: g, Reserved: map[string]string{}}
	out, err := m.MatchBatch(reqs, false)
	if err != nil {
		t.Fatal(err)
	}
	if out.Stats == nil {
		t.Fatal("batch stats missing")
	}
	if out.Stats.CatalogBuilds != 2 { // Count=2 key and Count=1 key
		t.Fatalf("catalog builds=%d want 2 (stats=%+v)", out.Stats.CatalogBuilds, out.Stats)
	}
	r1, ok := out.Results["b1"]
	if !ok || !slices.Equal(r1.FunctionIDs, []string{"a0", "b0"}) {
		t.Fatalf("b1 result wrong: %+v", out.Results["b1"])
	}
	if _, ok := out.Results["b2"]; ok {
		t.Fatal("b2 should fail after b1 occupies a0/b0")
	}
	if out.Failed["b2"] == "" {
		t.Fatalf("b2 failure reason missing: %+v", out.Failed)
	}
	if !strings.Contains(out.Failed["b2"], "reserved") {
		t.Fatalf("b2 failure should distinguish reserved occupancy: %s", out.Failed["b2"])
	}
	r3 := out.Results["b3"]
	if !slices.Equal(r3.FunctionIDs, []string{"a1"}) {
		t.Fatalf("b3 should pick next best free function a1, got %v", r3.FunctionIDs)
	}
	if out.Reserved["a0"] != "b1" || out.Reserved["b0"] != "b1" || out.Reserved["a1"] != "b3" {
		t.Fatalf("reserved map wrong: %v", out.Reserved)
	}

	// Strict mode aborts on the first impossible request and wraps ErrNoMatch.
	_, err = m.MatchBatch([]model.Request{{ID: "too-big", Count: 99}}, true)
	if !errors.Is(err, ErrNoMatch) {
		t.Fatalf("strict error must wrap ErrNoMatch: %v", err)
	}
}

// closureGraph builds three healthy VFs in one IOMMU group so any Count-2
// SameIOMMU selection partially selects the group and fails closure.
func closureGraph(t *testing.T) *topology.Graph {
	t.Helper()
	fs := map[string]model.Function{}
	for _, id := range []string{"x0", "x1", "x2"} {
		idx := int(id[1] - '0')
		fs[id] = model.Function{
			ID: id, PCIAddress: "0000:00:0" + string(rune('0'+idx)) + ".0",
			PF: "px", VFIndex: idx, IOMMUGroup: 9, NUMANode: 0,
			Vendor: "0x1af4", Device: "0x1050", Driver: "vfio-pci",
			Health: model.Healthy, Generation: 1,
			Nodes: []model.DeviceNode{{Path: "/dev/" + id, Type: "c", Major: 1, Minor: idx, Permissions: "rw"}},
		}
	}
	g, err := topology.Build(model.Inventory{Generation: 1, Functions: fs, Aliases: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	return g
}
