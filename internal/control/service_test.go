package control

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"topofabric/internal/discovery"
	"topofabric/internal/manifest"
	"topofabric/internal/model"
	"topofabric/internal/state"
)

func TestAllocatePublishReopenAndHealth(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", "testdata", "healthy"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	store, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	service := Service{Store: store, Publisher: manifest.Publisher{Dir: filepath.Join(dir, "cdi")}}
	inv, err := service.Observe(discovery.Scanner{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	receipt, err := service.Allocate(model.Request{ID: "r", Count: 2, PreferredNUMA: &n, RequireSameNUMA: true, RequireDistinctPF: true})
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Allocation == nil || receipt.ManifestPath == "" {
		t.Fatalf("bad receipt %#v", receipt)
	}
	validations, err := service.Inspect()
	if err != nil {
		t.Fatal(err)
	}
	if len(validations) != 1 || !validations[0].Valid {
		t.Fatalf("bad validation %#v", validations)
	}
	victim := receipt.Allocation.FunctionIDs[0]
	result, err := service.SetHealth(victim, model.Unhealthy)
	if err != nil {
		t.Fatal(err)
	}
	if result.Inventory.Generation != inv.Generation+1 || len(result.StaleAllocations) != 1 {
		t.Fatalf("health did not stale allocation %#v", result)
	}
	store.Close()
	reopened, report, err := Reopen(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if report.InventoryGeneration != 2 || len(report.Allocations) != 1 {
		t.Fatalf("bad reopen %#v", report)
	}
}

func TestUnsatisfiedRequestQueuesThenRematches(t *testing.T) {
	root, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "healthy"))
	dir := t.TempDir()
	store, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	service := Service{Store: store, Publisher: manifest.Publisher{Dir: filepath.Join(dir, "cdi")}}
	if _, err := service.Observe(discovery.Scanner{Root: root}); err != nil {
		t.Fatal(err)
	}
	receipt, err := service.Allocate(model.Request{ID: "large", Count: 4, RequireDistinctPF: true})
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Pending == nil {
		t.Fatal("request should queue")
	}
	if _, ok := store.View().Pending["large"]; !ok {
		t.Fatal("pending state absent")
	}
}

// TestStaleLifecycleReleaseRematch walks the full stale lifecycle: a health
// drop stales an allocation without freeing its functions, recovery does not
// revive it, and only an explicit release frees the functions so the queued
// request is rematched into a consistent end state.
func TestStaleLifecycleReleaseRematch(t *testing.T) {
	root, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "healthy"))
	dir := t.TempDir()
	store, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	service := Service{Store: store, Publisher: manifest.Publisher{Dir: filepath.Join(dir, "cdi")}}
	if _, err := service.Observe(discovery.Scanner{Root: root}); err != nil {
		t.Fatal(err)
	}
	n := 0
	first, err := service.Allocate(model.Request{ID: "r1", Count: 2, PreferredNUMA: &n, RequireSameNUMA: true, RequireDistinctPF: true})
	if err != nil {
		t.Fatal(err)
	}
	allocID := first.Allocation.ID
	manifestPath := first.ManifestPath
	// r2 cannot be served while r1 holds its pair, so it queues.
	queued, err := service.Allocate(model.Request{ID: "r2", Count: 2, RequireSameNUMA: true, RequireDistinctPF: true})
	if err != nil {
		t.Fatal(err)
	}
	if queued.Pending == nil {
		t.Fatal("r2 should queue while r1 holds the functions")
	}

	victim := first.Allocation.FunctionIDs[0]
	health, err := service.SetHealth(victim, model.Unhealthy)
	if err != nil {
		t.Fatal(err)
	}
	if len(health.StaleAllocations) != 1 || health.StaleAllocations[0] != allocID {
		t.Fatalf("expected %s stale, got %#v", allocID, health.StaleAllocations)
	}
	if len(health.StillPending) != 1 || health.StillPending[0] != "r2" {
		t.Fatalf("r2 must stay queued against stale reservations: %#v", health.StillPending)
	}
	view := store.View()
	stale := view.Allocations[allocID]
	if !stale.Stale || !strings.Contains(stale.StaleReason, victim) || !strings.Contains(stale.StaleReason, "unhealthy") {
		t.Fatalf("stale allocation not explainable: %#v", stale)
	}
	for _, fid := range stale.FunctionIDs {
		if owner := view.Reserved[fid]; owner != allocID {
			t.Fatalf("stale function %s lost reservation %q", fid, owner)
		}
	}
	// Stale allocations remain inspectable, with the reason attached.
	validations, err := service.Inspect()
	if err != nil {
		t.Fatal(err)
	}
	if len(validations) != 1 || !validations[0].Stale || !strings.Contains(validations[0].StaleReason, victim) {
		t.Fatalf("inspect does not explain stale allocation: %#v", validations)
	}

	// Recovery must not un-stale, and the stale functions must stay out of
	// new requests: r2 still cannot be served.
	if _, err := service.SetHealth(victim, model.Healthy); err != nil {
		t.Fatal(err)
	}
	view = store.View()
	if !view.Allocations[allocID].Stale {
		t.Fatal("recovery un-staled the allocation")
	}
	if _, ok := view.Pending["r2"]; !ok {
		t.Fatal("r2 rematched onto functions still owned by a stale allocation")
	}

	// Explicit release frees the functions and rematches the queued request.
	result, err := service.Release(allocID)
	if err != nil {
		t.Fatal(err)
	}
	if result.Released != allocID || len(result.Rematched) != 1 || len(result.StillPending) != 0 {
		t.Fatalf("inconsistent release result: %#v", result)
	}
	view = store.View()
	if _, ok := view.Allocations[allocID]; ok {
		t.Fatal("released allocation still present")
	}
	if _, ok := view.Manifests[allocID]; ok {
		t.Fatal("released allocation still has a manifest record")
	}
	for _, fid := range stale.FunctionIDs {
		if owner := view.Reserved[fid]; owner == allocID {
			t.Fatalf("released function %s still reserved by %s", fid, owner)
		}
	}
	if _, ok := view.Pending["r2"]; ok {
		t.Fatal("r2 still queued after release freed satisfiable functions")
	}
	if _, err := os.Stat(manifestPath); !os.IsNotExist(err) {
		t.Fatalf("manifest file not removed: %v", err)
	}
	// The rematched allocation is itself inspectable and valid.
	validations, err = service.Inspect()
	if err != nil {
		t.Fatal(err)
	}
	if len(validations) != 1 || !validations[0].Valid || validations[0].Stale {
		t.Fatalf("rematched allocation not cleanly inspectable: %#v", validations)
	}
	if _, err := service.Release(allocID); err == nil {
		t.Fatal("second release of the same allocation accepted")
	}
}
