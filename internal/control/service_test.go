package control

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestReopenDetectsIdentityConflictAfterReuse(t *testing.T) {
	root, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "healthy"))
	dir := t.TempDir()
	store, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	service := Service{Store: store, Publisher: manifest.Publisher{Dir: filepath.Join(dir, "cdi")}}
	if _, err := service.Observe(discovery.Scanner{Root: root}); err != nil {
		t.Fatal(err)
	}
	n := 0
	receipt, err := service.Allocate(model.Request{ID: "r", Count: 2, PreferredNUMA: &n, RequireSameNUMA: true, RequireDistinctPF: true})
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Allocation == nil {
		t.Fatalf("bad receipt %#v", receipt)
	}
	// Re-observe an inventory where the same PCI addresses are now held by
	// different function ids recorded in a newer observation generation.
	view := store.View()
	next := model.Inventory{Generation: view.Inventory.Generation + 1, ObservedAt: time.Now(), Functions: map[string]model.Function{}, Aliases: map[string]string{}}
	for _, f := range view.Inventory.Functions {
		nf := f
		nf.ID = "reused-" + f.ID
		nf.Generation = next.Generation
		next.Functions[nf.ID] = nf
		for alias := range f.Aliases {
			next.Aliases[alias] = nf.ID
		}
	}
	if err := store.Observe(next); err != nil {
		t.Fatal(err)
	}
	store.Close()
	reopened, report, err := Reopen(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if len(report.Allocations) != 1 {
		t.Fatalf("bad reopen %#v", report)
	}
	if report.Allocations[0].Valid {
		t.Fatalf("reused pci must not validate: %#v", report.Allocations[0])
	}
	conflict := false
	for _, e := range report.Errors {
		if strings.Contains(e, "identity conflict") {
			conflict = true
		}
	}
	if !conflict {
		t.Fatalf("identity conflict not reported: %#v", report.Errors)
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
