package control

import (
	"path/filepath"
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
