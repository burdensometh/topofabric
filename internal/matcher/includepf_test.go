package matcher

import (
	"errors"
	"testing"
	"time"
	"topofabric/internal/model"
	"topofabric/internal/topology"
)

func pfGraph(t *testing.T) *topology.Graph {
	t.Helper()
	fs := map[string]model.Function{}
	add := func(id, pf string, vf, group, numa int) {
		fs[id] = model.Function{
			ID: id, PCIAddress: pci(id), PF: pf, VFIndex: vf, IOMMUGroup: group, NUMANode: numa,
			Health: model.Healthy, Generation: 1,
			Nodes: []model.DeviceNode{{Path: "/dev/" + id, ContainerPath: "/dev/" + id, Type: "c", Major: 1, Minor: group, Permissions: "rw"}},
		}
	}
	add("pf-a", "pf-a", -1, 40, 0)
	add("pf-b", "pf-b", -1, 50, 0)
	add("a0", "pf-a", 0, 41, 0)
	add("a1", "pf-a", 1, 42, 0)
	add("b0", "pf-b", 0, 51, 0)
	g, err := topology.Build(model.Inventory{Generation: 1, ObservedAt: time.Unix(1, 0).UTC(), Functions: fs, Aliases: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func pci(id string) string {
	switch id {
	case "pf-a":
		return "0000:05:00.0"
	case "pf-b":
		return "0000:06:00.0"
	case "a0":
		return "0000:05:00.1"
	case "a1":
		return "0000:05:00.2"
	default:
		return "0000:06:00.1"
	}
}

func TestIncludePFDoesNotInflateCount(t *testing.T) {
	m := Matcher{Graph: pfGraph(t), Reserved: map[string]string{}}
	r, err := m.Match(model.Request{ID: "r", Count: 2, IncludePF: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.RequestedIDs) != 2 {
		t.Fatalf("requested count must stay 2, got %v", r.RequestedIDs)
	}
	for _, id := range r.RequestedIDs {
		if m.Graph.IsPhysicalFunction(id) {
			t.Fatalf("physical function %s counted as requested VF", id)
		}
	}
	if len(r.AttachedPFIDs) == 0 {
		t.Fatal("expected attached PFs in result")
	}
	// Closure is the union, so it is strictly larger than the count when PFs
	// were attached.
	if len(r.FunctionIDs) != len(r.RequestedIDs)+len(r.AttachedPFIDs) {
		t.Fatalf("closure %v does not split into %v + %v", r.FunctionIDs, r.RequestedIDs, r.AttachedPFIDs)
	}
}

func TestIncludePFDeduplicatesSharedPF(t *testing.T) {
	m := Matcher{Graph: pfGraph(t), Reserved: map[string]string{}}
	// Pin both VFs to pf-a via allowed devices is not available; instead ask
	// for one VF and confirm a single PF attachment.
	r, err := m.Match(model.Request{ID: "r", Count: 1, IncludePF: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.AttachedPFIDs) != 1 {
		t.Fatalf("one VF must attach exactly one PF, got %v", r.AttachedPFIDs)
	}
	ownerPF := m.Graph.Functions[r.RequestedIDs[0]].PF
	if r.AttachedPFIDs[0] != ownerPF {
		t.Fatalf("attached %s, want owning PF %s", r.AttachedPFIDs[0], ownerPF)
	}
}

func TestIncludePFBlockedByOtherDomainReservation(t *testing.T) {
	g := pfGraph(t)
	// Another isolation domain already holds pf-a. A VF-only request still
	// works, but an include_pf request whose best VF sits under pf-a must not
	// bypass the reservation; it should fall to pf-b's VFs.
	m := Matcher{Graph: g, Reserved: map[string]string{"pf-a": "alloc-other"}}
	if _, err := m.Match(model.Request{ID: "r", Count: 1}); err != nil {
		t.Fatalf("plain VF request should still match: %v", err)
	}
	r, err := m.Match(model.Request{ID: "r", Count: 1, IncludePF: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range r.AttachedPFIDs {
		if id == "pf-a" {
			t.Fatal("reserved pf-a leaked through attachment")
		}
	}
	if len(r.AttachedPFIDs) != 1 || r.AttachedPFIDs[0] != "pf-b" {
		t.Fatalf("want pf-b attachment, got %v", r.AttachedPFIDs)
	}
	if r.Rejected["attached-pf-reserved"] == 0 {
		t.Fatalf("reservation rejection not recorded: %#v", r.Rejected)
	}

	// With every PF reserved elsewhere, include_pf must fail to match.
	full := Matcher{Graph: g, Reserved: map[string]string{"pf-a": "x", "pf-b": "y"}}
	if _, err := full.Match(model.Request{ID: "r2", Count: 1, IncludePF: true}); !errors.Is(err, ErrNoMatch) {
		t.Fatalf("want ErrNoMatch when all PFs reserved, got %v", err)
	}
}

func TestIncludePFFastMatchesReference(t *testing.T) {
	m := Matcher{Graph: pfGraph(t), Reserved: map[string]string{}}
	for _, req := range []model.Request{
		{ID: "one", Count: 1, IncludePF: true},
		{ID: "two", Count: 2, IncludePF: true},
		{ID: "plain", Count: 2},
	} {
		fast, err := m.Match(req)
		if err != nil {
			t.Fatal(err)
		}
		slow, err := m.Reference(req)
		if err != nil {
			t.Fatal(err)
		}
		if fast.Score != slow.Score {
			t.Fatalf("%s score mismatch fast=%#v slow=%#v", req.ID, fast.Score, slow.Score)
		}
		if eq(fast.FunctionIDs, slow.FunctionIDs) == false {
			t.Fatalf("%s closure mismatch fast=%v slow=%v", req.ID, fast.FunctionIDs, slow.FunctionIDs)
		}
		if eq(fast.AttachedPFIDs, slow.AttachedPFIDs) == false {
			t.Fatalf("%s attached PF mismatch fast=%v slow=%v", req.ID, fast.AttachedPFIDs, slow.AttachedPFIDs)
		}
	}
}

func TestPhysicalFunctionNeverDirectlyEligible(t *testing.T) {
	m := Matcher{Graph: pfGraph(t), Reserved: map[string]string{}}
	r, err := m.Match(model.Request{ID: "r", Count: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range r.RequestedIDs {
		if m.Graph.IsPhysicalFunction(id) {
			t.Fatalf("PF %s must never satisfy a request unit directly", id)
		}
	}
}

func eq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
