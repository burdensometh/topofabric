package topology

import (
	"errors"
	"fmt"
	"testing"
	"time"
	"topofabric/internal/model"
)

// pfGraph builds two PFs (a, b), each owning two VFs. PFs are healthy and
// occupy their own IOMMU groups.
func pfGraph(t *testing.T) *Graph {
	t.Helper()
	fs := map[string]model.Function{}
	add := func(id, pf string, vf, group, numa int, health model.Health) {
		fs[id] = model.Function{
			ID: id, PCIAddress: fmt.Sprintf("0000:%02x:%02x.%d", group/8, group%8, vf&0x7),
			PF: pf, VFIndex: vf, IOMMUGroup: group, NUMANode: numa, Health: health, Generation: 1,
			Nodes: []model.DeviceNode{{Path: "/dev/" + id, ContainerPath: "/dev/" + id, Type: "c", Major: 1, Minor: group, Permissions: "rw"}},
		}
	}
	add("pf-a", "pf-a", -1, 40, 0, model.Healthy)
	add("pf-b", "pf-b", -1, 50, 0, model.Healthy)
	add("a0", "pf-a", 0, 41, 0, model.Healthy)
	add("a1", "pf-a", 1, 42, 0, model.Healthy)
	add("b0", "pf-b", 0, 51, 1, model.Healthy)
	g, err := Build(model.Inventory{Generation: 1, ObservedAt: time.Unix(1, 0).UTC(), Functions: fs, Aliases: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestClosureWithoutPFKeepsCount(t *testing.T) {
	g := pfGraph(t)
	requested, attached, err := g.ClosureDetail([]string{"a0", "b0"}, false, map[string]string{}, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if len(requested) != 2 || len(attached) != 0 {
		t.Fatalf("want 2 requested and no attached PF, got %v / %v", requested, attached)
	}
	merged, err := g.Closure([]string{"a0", "b0"}, false, nil, "r1")
	if err != nil || len(merged) != 2 {
		t.Fatalf("plain closure changed: %v %v", merged, err)
	}
}

func TestClosureAttachesDistinctPFsOnce(t *testing.T) {
	g := pfGraph(t)
	// Two VFs under the same PF must attach that PF exactly once, and the PF
	// must not appear among the requested (counted) functions.
	requested, attached, err := g.ClosureDetail([]string{"a0", "a1"}, true, map[string]string{}, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if len(requested) != 2 || joined(requested) != "a0|a1" {
		t.Fatalf("requested set wrong: %v", requested)
	}
	if len(attached) != 1 || attached[0] != "pf-a" {
		t.Fatalf("want single attached pf-a, got %v", attached)
	}
}

func TestClosureAcrossTwoPFs(t *testing.T) {
	g := pfGraph(t)
	requested, attached, err := g.ClosureDetail([]string{"a0", "b0"}, true, map[string]string{}, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if len(requested) != 2 || len(attached) != 2 {
		t.Fatalf("want 2 VFs + 2 PFs, got %v / %v", requested, attached)
	}
}

func TestClosureRejectsPFReservedByOtherDomain(t *testing.T) {
	g := pfGraph(t)
	// pf-a is already held by another allocation. The request may not bypass
	// the reservation by pulling the PF in as an attachment.
	reserved := map[string]string{"pf-a": "alloc-other"}
	_, _, err := g.ClosureDetail([]string{"a0"}, true, reserved, "r1")
	if !errors.Is(err, ErrAttachedPFReserved) {
		t.Fatalf("want ErrAttachedPFReserved, got %v", err)
	}
	// The same owner re-attaching its own PF is idempotent and allowed.
	if _, _, err := g.ClosureDetail([]string{"a0"}, true, map[string]string{"pf-a": "r1"}, "r1"); err != nil {
		t.Fatalf("same-owner attachment rejected: %v", err)
	}
}

func TestClosureRejectsUnhealthyAndMissingPF(t *testing.T) {
	g := pfGraph(t)
	bad := pfGraph(t)
	pf := bad.Functions["pf-a"]
	pf.Health = model.Unhealthy
	bad.Functions["pf-a"] = pf
	_, _, err := bad.ClosureDetail([]string{"a0"}, true, map[string]string{}, "r1")
	if !errors.Is(err, ErrAttachedPFUnhealthy) {
		t.Fatalf("want ErrAttachedPFUnhealthy, got %v", err)
	}

	// Drop the physical function entirely: inclusion must fail loudly instead
	// of silently returning just the VF.
	delete(g.Functions, "pf-a")
	g.ByPF["pf-a"] = []string{"a0", "a1"}
	_, _, err = g.ClosureDetail([]string{"a0"}, true, map[string]string{}, "r1")
	if !errors.Is(err, ErrAttachedPFMissing) {
		t.Fatalf("want ErrAttachedPFMissing, got %v", err)
	}
}

func TestIsPhysicalFunction(t *testing.T) {
	g := pfGraph(t)
	if !g.IsPhysicalFunction("pf-a") {
		t.Fatal("pf-a must classify as physical")
	}
	if g.IsPhysicalFunction("a0") {
		t.Fatal("a0 must classify as virtual")
	}
	if g.IsPhysicalFunction("ghost") {
		t.Fatal("unknown id must not classify as physical")
	}
}

func joined(ids []string) string {
	out := ""
	for i, id := range ids {
		if i > 0 {
			out += "|"
		}
		out += id
	}
	return out
}
