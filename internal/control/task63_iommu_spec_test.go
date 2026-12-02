package control_test

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"topofabric/internal/control"
	"topofabric/internal/discovery"
	"topofabric/internal/manifest"
	"topofabric/internal/model"
	"topofabric/internal/state"
)

type task63IOMMUFn struct {
	ID     string
	NUMA   int
	Dev    string
	Health string
}

// task63WriteIOMMUFixture materializes a synthetic sysfs tree whose functions
// all share one IOMMU group, with the device-node backing files the scanner
// requires.
func task63WriteIOMMUFixture(t *testing.T, root string, group int, fns []task63IOMMUFn) {
	t.Helper()
	devicesRoot := filepath.Join(root, "sys", "bus", "pci", "devices")
	nodeRoot := filepath.Join(root, "dev", "topofabric")
	if err := os.MkdirAll(nodeRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	for i, fn := range fns {
		dir := filepath.Join(devicesRoot, fmt.Sprintf("0000_5e_00.%d", i+1))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		dev := fn.Dev
		if dev == "" {
			dev = "0x1050"
		}
		health := fn.Health
		if health == "" {
			health = "healthy"
		}
		files := map[string]string{
			"function_id": fn.ID,
			"vendor":      "0x1af4",
			"device":      dev,
			"driver":      "vfio-pci",
			"physfn":      "pf-iommu",
			"vf_index":    strconv.Itoa(i),
			"iommu_group": strconv.Itoa(group),
			"numa_node":   strconv.Itoa(fn.NUMA),
			"health":      health,
			"aliases":     "",
			"nodes.json":  fmt.Sprintf(`[{"Path":"/dev/topofabric/%s","ContainerPath":"/dev/topofabric/%s","Type":"c","Major":240,"Minor":%d,"Permissions":"rw"}]`, fn.ID, fn.ID, i+1),
		}
		for name, content := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(nodeRoot, fn.ID), []byte("synthetic-node\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func task63IOMMUService(t *testing.T, root string) (*control.Service, *state.Store, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	svc := &control.Service{Store: store, Publisher: manifest.Publisher{Dir: filepath.Join(dir, "cdi")}}
	if _, err := svc.Observe(discovery.Scanner{Root: root}); err != nil {
		t.Fatal(err)
	}
	return svc, store, dir
}

// A successful IOMMU allocation through the control plane must reserve and
// publish EVERY healthy function of the selected group, not just Count of
// them, and the published CDI spec must read back valid.
func TestTask63AllocateIOMMUGroupDeliversAllHealthy(t *testing.T) {
	root := t.TempDir()
	task63WriteIOMMUFixture(t, root, 77, []task63IOMMUFn{
		{ID: "ig-a", NUMA: 0},
		{ID: "ig-b", NUMA: 0},
		{ID: "ig-c", NUMA: 0},
	})
	svc, store, _ := task63IOMMUService(t, root)

	n := 0
	receipt, err := svc.Allocate(model.Request{ID: "ig-full", Count: 2, RequireSameIOMMU: true, PreferredNUMA: &n})
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Operation != "allocated" || receipt.Allocation == nil || receipt.ManifestPath == "" {
		t.Fatalf("bad receipt %#v", receipt)
	}
	want := []string{"ig-a", "ig-b", "ig-c"}
	if got := receipt.Allocation.FunctionIDs; !reflect.DeepEqual(got, want) {
		t.Fatalf("allocation functions = %v, want full group %v", got, want)
	}
	view := store.View()
	if len(view.Allocations) != 1 {
		t.Fatalf("allocations = %d, want 1", len(view.Allocations))
	}
	for _, id := range want {
		if owner := view.Reserved[id]; owner != receipt.Allocation.ID {
			t.Fatalf("function %s reserved by %q, want %q", id, owner, receipt.Allocation.ID)
		}
	}
	validations, err := svc.Inspect()
	if err != nil {
		t.Fatal(err)
	}
	if len(validations) != 1 || !validations[0].Valid {
		t.Fatalf("readback invalid: %#v", validations)
	}
	spec, _, err := manifest.Read(receipt.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if names := manifest.DeviceNames(spec); !reflect.DeepEqual(names, want) {
		t.Fatalf("CDI devices = %v, want %v", names, want)
	}
}

// When no combination satisfies every constraint the service must queue the
// request and leave inventory, reservations and allocations untouched and
// must not publish a manifest.
func TestTask63IOMMUUnsatisfiedQueuesAndKeepsInventory(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", "testdata", "healthy"))
	if err != nil {
		t.Fatal(err)
	}
	svc, store, dir := task63IOMMUService(t, root)
	gen := store.View().Inventory.Generation

	receipt, err := svc.Allocate(model.Request{ID: "iommu-wait", Count: 2, RequireSameIOMMU: true})
	if err != nil {
		t.Fatalf("queue-on-failure must not return a Go error: %v", err)
	}
	if receipt.Operation != "queued" || receipt.Pending == nil {
		t.Fatalf("want queued receipt, got %#v", receipt)
	}
	if receipt.Pending.LastError == "" {
		t.Fatal("pending record should carry the match error")
	}
	view := store.View()
	if view.Inventory.Generation != gen {
		t.Fatalf("inventory generation changed to %d", view.Inventory.Generation)
	}
	if len(view.Allocations) != 0 {
		t.Fatalf("allocations mutated: %#v", view.Allocations)
	}
	if len(view.Reserved) != 0 {
		t.Fatalf("reservations mutated: %#v", view.Reserved)
	}
	pending, ok := view.Pending["iommu-wait"]
	if !ok {
		t.Fatal("request not persisted as pending")
	}
	if pending.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1", pending.Attempts)
	}
	if entries, err := os.ReadDir(filepath.Join(dir, "cdi")); err == nil && len(entries) != 0 {
		t.Fatalf("manifest published despite no match: %s", entries)
	}
}

// Occupied functions exclude their whole IOMMU group: the first allocation
// takes the full group; a second IOMMU request that can only use that group
// must queue while the first allocation and its reservations stay intact.
func TestTask63IOMMUDOccupiedGroupQueuesLaterRequest(t *testing.T) {
	root := t.TempDir()
	task63WriteIOMMUFixture(t, root, 77, []task63IOMMUFn{
		{ID: "ig-a", NUMA: 0},
		{ID: "ig-b", NUMA: 0},
		{ID: "ig-c", NUMA: 0},
	})
	svc, store, _ := task63IOMMUService(t, root)

	first, err := svc.Allocate(model.Request{ID: "ig-first", Count: 2, RequireSameIOMMU: true})
	if err != nil {
		t.Fatal(err)
	}
	if first.Allocation == nil || len(first.Allocation.FunctionIDs) != 3 {
		t.Fatalf("first allocation should cover the group: %#v", first)
	}

	second, err := svc.Allocate(model.Request{ID: "ig-second", Count: 1, RequireSameIOMMU: true})
	if err != nil {
		t.Fatalf("occupied-group failure should queue, not error: %v", err)
	}
	if second.Pending == nil || second.Pending.Request.ID != "ig-second" {
		t.Fatalf("second request should enter waiting: %#v", second)
	}
	view := store.View()
	if len(view.Allocations) != 1 {
		t.Fatalf("expected exactly the first allocation, got %d", len(view.Allocations))
	}
	if len(view.Reserved) != 3 {
		t.Fatalf("expected 3 reservations from first allocation, got %#v", view.Reserved)
	}
	if _, ok := view.Pending["ig-second"]; !ok {
		t.Fatal("second request missing from pending")
	}
	if _, ok := view.Pending["ig-first"]; ok {
		t.Fatal("successful request must not remain pending")
	}
	validations, err := svc.Inspect()
	if err != nil {
		t.Fatal(err)
	}
	if len(validations) != 1 || !validations[0].Valid {
		t.Fatalf("first allocation readback broken: %#v", validations)
	}
}

// A pending IOMMU request waits while the group lacks enough healthy
// functions; when the last member recovers and a health observation advances
// the generation, the pending request is rematched and delivers the full group.
func TestTask63IOMMUPendingRematchesAfterHealthRecovers(t *testing.T) {
	root := t.TempDir()
	task63WriteIOMMUFixture(t, root, 77, []task63IOMMUFn{
		{ID: "ig-a", NUMA: 0},
		{ID: "ig-b", NUMA: 0},
		{ID: "ig-c", NUMA: 0, Health: "unhealthy"},
	})
	svc, store, _ := task63IOMMUService(t, root)

	// Count=3 needs all three healthy group members; only two are healthy.
	queued, err := svc.Allocate(model.Request{ID: "iommu-recover", Count: 3, RequireSameIOMMU: true})
	if err != nil {
		t.Fatal(err)
	}
	if queued.Pending == nil {
		t.Fatalf("request should wait while the group is incomplete: %#v", queued)
	}
	if view := store.View(); len(view.Allocations) != 0 || len(view.Reserved) != 0 {
		t.Fatalf("inventory mutated while waiting: %#v", view.Reserved)
	}

	result, err := svc.SetHealth("ig-c", model.Healthy)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.StillPending) != 0 {
		t.Fatalf("request still pending after recovery: %v", result.StillPending)
	}
	if len(result.Rematched) != 1 {
		t.Fatalf("expected one rematched receipt, got %#v", result.Rematched)
	}
	receipt := result.Rematched[0]
	if receipt.Allocation == nil || !reflect.DeepEqual(receipt.Allocation.FunctionIDs, []string{"ig-a", "ig-b", "ig-c"}) {
		t.Fatalf("rematch delivered wrong set: %#v", receipt.Allocation)
	}
	view := store.View()
	if len(view.Allocations) != 1 {
		t.Fatalf("expected one allocation after rematch, got %d", len(view.Allocations))
	}
	if _, ok := view.Pending["iommu-recover"]; ok {
		t.Fatal("rematched request must be dequeued")
	}
	if len(view.Reserved) != 3 {
		t.Fatalf("expected all three group functions reserved, got %#v", view.Reserved)
	}
}
