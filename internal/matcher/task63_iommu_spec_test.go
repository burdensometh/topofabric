package matcher_test

import (
	"errors"
	"reflect"
	"sort"
	"testing"
	"time"
	"topofabric/internal/matcher"
	"topofabric/internal/model"
	"topofabric/internal/topology"
)

// task63IOMMUGraph builds a topology whose IOMMU groups contain several
// healthy functions each, so closure expansion is observable.
//
//	group 10 "alpha"  PF pf-a NUMA 1: a0,a1,a2 (3 healthy, category ok)
//	group 20 "beta"   PF pf-b NUMA 0: b0,b1     (2 healthy, category ok)
//	group 30 "gamma"  PF pf-c NUMA 0: c0,c1     (c1 is a disallowed device)
//	group 40 "delta"  PF pf-d NUMA 0: d0,d1     (d1 occupied by another owner)
//	group 50 "split"  PF pf-e NUMA 0/1: s0(NUMA0), s1(NUMA1)
func task63IOMMUGraph(t *testing.T) *topology.Graph {
	t.Helper()
	fs := map[string]model.Function{}
	addr := func(group, vf int) string {
		const hx = "0123456789abcdef"
		return "0000:" + string(hx[(group>>4)&0xf]) + string(hx[group&0xf]) + ":00." + string(rune('0'+vf))
	}
	add := func(id, pf string, numa, group, vf int, device string) {
		fs[id] = model.Function{
			ID: id, PCIAddress: addr(group, vf), Vendor: "0x1af4", Device: device,
			Driver: "vfio-pci", PF: pf, VFIndex: vf, IOMMUGroup: group,
			NUMANode: numa, Health: model.Healthy, Generation: 1,
			Nodes: []model.DeviceNode{{Path: "/dev/" + id, Type: "c", Major: 240, Minor: vf + group, Permissions: "rw"}},
		}
	}
	add("a0", "pf-a", 1, 10, 0, "0x1050")
	add("a1", "pf-a", 1, 10, 1, "0x1050")
	add("a2", "pf-a", 1, 10, 2, "0x1050")
	add("b0", "pf-b", 0, 20, 0, "0x1050")
	add("b1", "pf-b", 0, 20, 1, "0x1050")
	add("c0", "pf-c", 0, 30, 0, "0x1050")
	add("c1", "pf-c", 0, 30, 1, "0x9999")
	add("d0", "pf-d", 0, 40, 0, "0x1050")
	add("d1", "pf-d", 0, 40, 1, "0x1050")
	add("s0", "pf-e", 0, 50, 0, "0x1050")
	add("s1", "pf-e", 1, 50, 1, "0x1050")
	g, err := topology.Build(model.Inventory{Generation: 1, ObservedAt: time.Unix(1, 0).UTC(), Functions: fs, Aliases: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func task63PtrInt(v int) *int { return &v }

func task63IDs(r matcher.Result) []string { return append([]string(nil), r.FunctionIDs...) }

// A RequireSameIOMMU request must deliver the FULL healthy membership of the
// chosen group even when the requested Count is smaller than the group.
func TestTask63IOMMUDeliveryCoversAllHealthyFunctions(t *testing.T) {
	g := task63IOMMUGraph(t)
	m := matcher.Matcher{Graph: g, Reserved: map[string]string{}}
	r, err := m.Match(model.Request{ID: "i", Count: 2, RequireSameIOMMU: true, PreferredNUMA: task63PtrInt(1)})
	if err != nil {
		t.Fatalf("want match on full group, got %v", err)
	}
	want := []string{"a0", "a1", "a2"}
	if got := task63IDs(r); !reflect.DeepEqual(got, want) {
		t.Fatalf("delivery = %v, want full group %v", got, want)
	}
	if err := g.ValidateIOMMUClosure(r.FunctionIDs); err != nil {
		t.Fatalf("delivery does not close its IOMMU group: %v", err)
	}
	if r.Score.NUMADistance != 0 || r.Score.IOMMUCount != 1 {
		t.Fatalf("unexpected score %#v", r.Score)
	}
}

// NUMA preference chooses among complete group deliveries by total distance.
func TestTask63IOMMUDeliveryHonorsNUMAPreference(t *testing.T) {
	g := task63IOMMUGraph(t)
	m := matcher.Matcher{Graph: g, Reserved: map[string]string{}}
	preferFar, err := m.Match(model.Request{ID: "p1", Count: 2, RequireSameIOMMU: true, PreferredNUMA: task63PtrInt(1)})
	if err != nil {
		t.Fatal(err)
	}
	if got := task63IDs(preferFar); !reflect.DeepEqual(got, []string{"a0", "a1", "a2"}) {
		t.Fatalf("prefer NUMA1: got %v", got)
	}
	preferNear, err := m.Match(model.Request{ID: "p0", Count: 2, RequireSameIOMMU: true, PreferredNUMA: task63PtrInt(0)})
	if err != nil {
		t.Fatal(err)
	}
	if got := task63IDs(preferNear); !reflect.DeepEqual(got, []string{"b0", "b1"}) {
		t.Fatalf("prefer NUMA0: got %v, want [b0 b1]", got)
	}
}

// Closure expansion must not smuggle in functions outside the allowed device
// categories: a group with a disallowed healthy peer is not a valid combo.
func TestTask63IOMMUDeliveryRejectsOutOfCategoryPeers(t *testing.T) {
	g := task63IOMMUGraph(t)
	m := matcher.Matcher{Graph: g, Reserved: map[string]string{}}
	r, err := m.Match(model.Request{ID: "cat", Count: 2, RequireSameIOMMU: true, PreferredNUMA: task63PtrInt(0), AllowedDevices: []string{"0x1050"}})
	if err != nil {
		t.Fatalf("want another valid group, got %v", err)
	}
	if got := task63IDs(r); !reflect.DeepEqual(got, []string{"b0", "b1"}) {
		t.Fatalf("category-constrained choice = %v, want [b0 b1]", got)
	}

	only := map[string]model.Function{}
	for _, id := range []string{"c0", "c1"} {
		only[id] = g.Functions[id]
	}
	g2, err := topology.Build(model.Inventory{Generation: 1, ObservedAt: time.Unix(1, 0).UTC(), Functions: only, Aliases: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = (matcher.Matcher{Graph: g2, Reserved: map[string]string{}}).Match(model.Request{
		ID: "cat-only", Count: 1, RequireSameIOMMU: true, AllowedDevices: []string{"0x1050"},
	})
	if !errors.Is(err, matcher.ErrNoMatch) {
		t.Fatalf("want ErrNoMatch for trapped-only group, got %v", err)
	}
}

// Already-occupied functions exclude their whole group from selection.
func TestTask63IOMMUDeliveryExcludesOccupiedPeers(t *testing.T) {
	g := task63IOMMUGraph(t)
	reserved := map[string]string{"d1": "other-allocation"}
	m := matcher.Matcher{Graph: g, Reserved: reserved}
	r, err := m.Match(model.Request{ID: "occ", Count: 2, RequireSameIOMMU: true, PreferredNUMA: task63PtrInt(0)})
	if err != nil {
		t.Fatalf("want free group, got %v", err)
	}
	if got := task63IDs(r); !reflect.DeepEqual(got, []string{"b0", "b1"}) {
		t.Fatalf("occupied-constrained choice = %v, want [b0 b1]", got)
	}

	allReserved := map[string]string{}
	for _, id := range []string{"a0", "a1", "a2", "b0", "b1", "c0", "c1", "d0", "d1", "s0", "s1"} {
		allReserved[id] = "other"
	}
	_, err = (matcher.Matcher{Graph: g, Reserved: allReserved}).Match(model.Request{ID: "occ-all", Count: 1, RequireSameIOMMU: true})
	if !errors.Is(err, matcher.ErrNoMatch) {
		t.Fatalf("want ErrNoMatch when every group is occupied, got %v", err)
	}
}

// RequireSameNUMA remains a hard constraint over the expanded delivery.
func TestTask63IOMMUDeliveryRespectsSameNUMA(t *testing.T) {
	g := task63IOMMUGraph(t)
	m := matcher.Matcher{Graph: g, Reserved: map[string]string{}}
	r, err := m.Match(model.Request{ID: "same-numa", Count: 2, RequireSameIOMMU: true, RequireSameNUMA: true, PreferredNUMA: task63PtrInt(0)})
	if err != nil {
		t.Fatal(err)
	}
	got := task63IDs(r)
	for _, id := range got {
		if g.Functions[id].NUMANode != 0 {
			t.Fatalf("delivery %v crosses NUMA nodes", got)
		}
	}
	if !reflect.DeepEqual(got, []string{"b0", "b1"}) {
		t.Fatalf("same-NUMA choice = %v, want [b0 b1]", got)
	}

	onlySplit := map[string]model.Function{"s0": g.Functions["s0"], "s1": g.Functions["s1"]}
	g2, err := topology.Build(model.Inventory{Generation: 1, ObservedAt: time.Unix(1, 0).UTC(), Functions: onlySplit, Aliases: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = (matcher.Matcher{Graph: g2, Reserved: map[string]string{}}).Match(model.Request{
		ID: "split", Count: 2, RequireSameIOMMU: true, RequireSameNUMA: true,
	})
	if !errors.Is(err, matcher.ErrNoMatch) {
		t.Fatalf("cross-NUMA group must not match, got %v", err)
	}
}

// The exhaustive oracle must agree with the group solver on scores and
// exact deliveries for IOMMU requests.
func TestTask63IOMMUMatchAgreesWithReference(t *testing.T) {
	g := task63IOMMUGraph(t)
	m := matcher.Matcher{Graph: g, Reserved: map[string]string{"d1": "other"}}
	reqs := []model.Request{
		{ID: "r1", Count: 2, RequireSameIOMMU: true, PreferredNUMA: task63PtrInt(1)},
		{ID: "r2", Count: 2, RequireSameIOMMU: true, PreferredNUMA: task63PtrInt(0), AllowedDevices: []string{"0x1050"}},
		{ID: "r3", Count: 1, RequireSameIOMMU: true, RequireSameNUMA: true},
		{ID: "r4", Count: 3, RequireSameIOMMU: true},
	}
	for _, req := range reqs {
		fast, err := m.Match(req)
		if err != nil {
			t.Fatalf("%s match: %v", req.ID, err)
		}
		slow, err := m.Reference(req)
		if err != nil {
			t.Fatalf("%s reference: %v", req.ID, err)
		}
		if fast.Score != slow.Score {
			t.Fatalf("%s score mismatch fast=%#v slow=%#v", req.ID, fast.Score, slow.Score)
		}
		fastIDs := append([]string(nil), fast.FunctionIDs...)
		slowIDs := append([]string(nil), slow.FunctionIDs...)
		sort.Strings(fastIDs)
		sort.Strings(slowIDs)
		if !reflect.DeepEqual(fastIDs, slowIDs) {
			t.Fatalf("%s delivery mismatch fast=%v slow=%v", req.ID, fast.FunctionIDs, slow.FunctionIDs)
		}
	}
}
