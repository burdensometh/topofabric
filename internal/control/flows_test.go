package control_test

import (
	"path/filepath"
	"testing"
	"time"

	"topofabric/internal/control"
	"topofabric/internal/manifest"
	"topofabric/internal/model"
	"topofabric/internal/state"
)

func tf4UnhealthyInventory() model.Inventory {
	f := model.Function{ID: "vf0", PCIAddress: "0000:00:00.1", Vendor: "0x1af4", Device: "0x1050", Driver: "vfio-pci", PF: "pf0", VFIndex: 0, IOMMUGroup: 1, NUMANode: 0, Health: model.Unhealthy, Generation: 1, Nodes: []model.DeviceNode{{Path: "/dev/vf0", Type: "c", Major: 1, Minor: 1, Permissions: "rw"}}}
	return model.Inventory{Generation: 1, ObservedAt: time.Unix(1, 0).UTC(), Functions: map[string]model.Function{"vf0": f}, Aliases: map[string]string{}}
}

// A request that queued because its only candidate was unhealthy is rematched
// once health advances; the pending entry is removed and a retry replays the
// resulting allocation.
func TestTF4QueuedRequestRematchesAfterHealth(t *testing.T) {
	dir := t.TempDir()
	store, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Observe(tf4UnhealthyInventory()); err != nil {
		t.Fatal(err)
	}
	svc := &control.Service{Store: store, Publisher: manifest.Publisher{Dir: filepath.Join(dir, "cdi")}}
	r1, err := svc.Allocate(model.Request{ID: "q", Count: 1})
	if err != nil {
		t.Fatal(err)
	}
	if r1.Pending == nil {
		t.Fatalf("expected queued receipt, got %#v", r1)
	}
	res, err := svc.SetHealth("vf0", model.Healthy)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rematched) != 1 || len(res.StillPending) != 0 {
		t.Fatalf("rematch result wrong: %+v", res)
	}
	view := store.View()
	if len(view.Allocations) != 1 || len(view.Pending) != 0 {
		t.Fatalf("after rematch allocations=%d pending=%v", len(view.Allocations), view.PendingIDs())
	}
	if view.Reserved["vf0"] != "alloc-q-g2" {
		t.Fatalf("reserved=%v want alloc-q-g2", view.Reserved)
	}
	r2, err := svc.Allocate(model.Request{ID: "q", Count: 1})
	if err != nil {
		t.Fatal(err)
	}
	if r2.Operation != "allocated" || r2.Allocation == nil || r2.Allocation.ID != "alloc-q-g2" || r2.ManifestPath == "" {
		t.Fatalf("retry after rematch did not replay allocation: %#v", r2)
	}
}

// If the process died after the allocation commit and manifest publication but
// before the manifest record event, a retry re-registers the SAME manifest
// and never creates a second allocation.
func TestTF4RetryRepairsUnrecordedManifest(t *testing.T) {
	dir := t.TempDir()
	store, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	inv := tf4Inventory()
	if err := store.Observe(inv); err != nil {
		t.Fatal(err)
	}
	a := model.Allocation{ID: "alloc-broken-g1", RequestID: "broken", ObservationGeneration: 1, ManifestGeneration: 3, FunctionIDs: []string{"vf0"}, ResolvedNodes: map[string]string{}, CreatedAt: time.Now()}
	if err := store.CommitAllocation(a); err != nil {
		t.Fatal(err)
	}
	spec, err := manifest.Render(inv, a)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := (manifest.Publisher{Dir: filepath.Join(dir, "cdi")}).Publish(a.ID, spec)
	if err != nil {
		t.Fatal(err)
	}
	if len(store.View().Manifests) != 0 {
		t.Fatal("setup should have no manifest record")
	}
	svc := &control.Service{Store: store, Publisher: manifest.Publisher{Dir: filepath.Join(dir, "cdi")}}
	receipt, err := svc.Allocate(model.Request{ID: "broken", Count: 1})
	if err != nil {
		t.Fatalf("repair retry: %v", err)
	}
	if receipt.Operation != "allocated" || receipt.Allocation == nil || receipt.Allocation.ID != a.ID || receipt.ManifestPath == "" {
		t.Fatalf("repair receipt bad: %#v", receipt)
	}
	view := store.View()
	if len(view.Allocations) != 1 || len(view.Manifests) != 1 {
		t.Fatalf("after repair alloc=%d manifests=%d", len(view.Allocations), len(view.Manifests))
	}
	if view.Manifests[a.ID].SHA256 != pub.SHA256 {
		t.Fatal("re-registered manifest digest mismatch")
	}
}
