package matcher

import (
	"errors"
	"testing"
	"time"
	"topofabric/internal/model"
	"topofabric/internal/topology"
)

func graph(t *testing.T) *topology.Graph {
	t.Helper()
	fs := map[string]model.Function{}
	add := func(id, pf string, numa, group, vf int) {
		fs[id] = model.Function{ID: id, PCIAddress: "0000:00:0" + string(rune('0'+vf)) + ".0", PF: pf, VFIndex: vf, IOMMUGroup: group, NUMANode: numa, Health: model.Healthy, Generation: 1, Nodes: []model.DeviceNode{{Path: "/dev/" + id, Type: "c", Major: 1, Minor: vf, Permissions: "rw"}}}
	}
	add("a0", "a", 0, 1, 0)
	add("a1", "a", 0, 2, 1)
	add("b0", "b", 0, 3, 2)
	add("c0", "c", 1, 4, 3)
	g, err := topology.Build(model.Inventory{Generation: 1, ObservedAt: time.Now(), Functions: fs, Aliases: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	return g
}
func TestDistinctPFAndNUMA(t *testing.T) {
	n := 0
	r, err := (Matcher{Graph: graph(t), Reserved: map[string]string{}}).Match(model.Request{ID: "r", Count: 2, PreferredNUMA: &n, RequireSameNUMA: true, RequireDistinctPF: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.FunctionIDs) != 2 || r.Score.NUMADistance != 0 {
		t.Fatalf("bad result %#v", r)
	}
}
func TestReservationExcludesOwner(t *testing.T) {
	m := Matcher{Graph: graph(t), Reserved: map[string]string{"a0": "other", "a1": "other", "b0": "other"}}
	_, err := m.Match(model.Request{ID: "r", Count: 2, RequireSameNUMA: true})
	if !errors.Is(err, ErrNoMatch) {
		t.Fatalf("want no match, got %v", err)
	}
}
func TestOptimizedMatchesReference(t *testing.T) {
	m := Matcher{Graph: graph(t), Reserved: map[string]string{}}
	for _, r := range []model.Request{{ID: "x", Count: 1}, {ID: "y", Count: 2, RequireDistinctPF: true}, {ID: "z", Count: 2, RequireSameNUMA: true}} {
		fast, err := m.Match(r)
		if err != nil {
			t.Fatal(err)
		}
		slow, err := m.Reference(r)
		if err != nil {
			t.Fatal(err)
		}
		if fast.Score != slow.Score {
			t.Fatalf("%s score mismatch fast=%#v slow=%#v", r.ID, fast.Score, slow.Score)
		}
	}
}
