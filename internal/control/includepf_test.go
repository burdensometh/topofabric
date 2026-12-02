package control

import (
	"path/filepath"
	"testing"
	"topofabric/internal/discovery"
	"topofabric/internal/manifest"
	"topofabric/internal/model"
	"topofabric/internal/state"
)

func withPFService(t *testing.T) (*Service, string) {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", "testdata", "with-pf"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	store, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	service := &Service{Store: store, Publisher: manifest.Publisher{Dir: filepath.Join(dir, "cdi")}}
	if _, err := service.Observe(discovery.Scanner{Root: root}); err != nil {
		t.Fatal(err)
	}
	return service, dir
}

func TestAllocateWithPFEndToEnd(t *testing.T) {
	service, _ := withPFService(t)
	receipt, err := service.Allocate(model.Request{ID: "dom-a", Count: 1, IncludePF: true})
	if err != nil {
		t.Fatal(err)
	}
	alloc := receipt.Allocation
	if alloc == nil {
		t.Fatal("missing allocation")
	}
	if len(alloc.RequestedFunctionIDs) != 1 {
		t.Fatalf("count must stay 1, requested=%v", alloc.RequestedFunctionIDs)
	}
	if len(alloc.AttachedPFFunctionIDs) != 1 {
		t.Fatalf("one attached PF expected, got %v", alloc.AttachedPFFunctionIDs)
	}
	requested := alloc.RequestedFunctionIDs[0]
	attached := alloc.AttachedPFFunctionIDs[0]
	view := service.Store.View()
	vf := view.Inventory.Functions[requested]
	if vf.VFIndex < 0 {
		t.Fatalf("requested function %s is not a VF", requested)
	}
	pf := view.Inventory.Functions[attached]
	if pf.VFIndex >= 0 {
		t.Fatalf("attached function %s is not a PF", attached)
	}
	if pf.PF != vf.PF {
		t.Fatalf("attached PF %s does not own VF %s (pf=%s)", attached, requested, vf.PF)
	}
	// Both VF and PF are reserved for the same allocation.
	if view.Reserved[requested] != alloc.ID || view.Reserved[attached] != alloc.ID {
		t.Fatalf("reservation incomplete: %v", view.Reserved)
	}
	if len(alloc.FunctionIDs) != 2 {
		t.Fatalf("closure must contain VF+PF, got %v", alloc.FunctionIDs)
	}

	// Read-back separates requested VFs from attached PFs.
	validations, err := service.Inspect()
	if err != nil {
		t.Fatal(err)
	}
	if len(validations) != 1 || !validations[0].Valid {
		t.Fatalf("readback invalid: %#v", validations)
	}
	v := validations[0]
	if len(v.RequestedDevices) != 1 || v.RequestedDevices[0] != requested {
		t.Fatalf("requested readback wrong: %v", v.RequestedDevices)
	}
	if len(v.AttachedPFDevices) != 1 || v.AttachedPFDevices[0] != attached {
		t.Fatalf("attached readback wrong: %v", v.AttachedPFDevices)
	}

	// Release returns VF and PF together.
	if err := service.Release(alloc.ID); err != nil {
		t.Fatal(err)
	}
	after := service.Store.View()
	if _, ok := after.Allocations[alloc.ID]; ok {
		t.Fatal("allocation not removed")
	}
	if after.Reserved[requested] != "" || after.Reserved[attached] != "" {
		t.Fatalf("reservations not released: %v", after.Reserved)
	}
	if _, ok := after.Manifests[alloc.ID]; ok {
		t.Fatal("manifest record not removed")
	}
}

func TestAttachedPFReservationBlocksOtherDomain(t *testing.T) {
	service, _ := withPFService(t)
	first, err := service.Allocate(model.Request{ID: "dom-a", Count: 1, IncludePF: true})
	if err != nil {
		t.Fatal(err)
	}
	heldPF := first.Allocation.AttachedPFFunctionIDs[0]

	// A second include_pf request must not grab the held PF: it has to land on
	// the other PF (fixture has two).
	second, err := service.Allocate(model.Request{ID: "dom-b", Count: 1, IncludePF: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range second.Allocation.AttachedPFFunctionIDs {
		if id == heldPF {
			t.Fatalf("domain b bypassed reservation on %s", heldPF)
		}
	}

	// A VF-only request never pulls in or reserves a PF.
	plain, err := service.Allocate(model.Request{ID: "dom-c", Count: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(plain.Allocation.AttachedPFFunctionIDs) != 0 {
		t.Fatalf("plain request attached PFs: %v", plain.Allocation.AttachedPFFunctionIDs)
	}
	if len(plain.Allocation.FunctionIDs) != 1 {
		t.Fatalf("plain closure must be exactly one VF: %v", plain.Allocation.FunctionIDs)
	}
}

func TestIncludePFQueuesWhenAllPFsReserved(t *testing.T) {
	service, _ := withPFService(t)
	if _, err := service.Allocate(model.Request{ID: "dom-a", Count: 1, IncludePF: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Allocate(model.Request{ID: "dom-b", Count: 1, IncludePF: true}); err != nil {
		t.Fatal(err)
	}
	// Both PFs are now held; a third include_pf request must queue rather than
	// bypass a reservation.
	receipt, err := service.Allocate(model.Request{ID: "dom-c", Count: 1, IncludePF: true})
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Pending == nil {
		t.Fatalf("request should queue, receipt=%#v", receipt)
	}
}

func TestUnhealthyPFDefeatsInclusionAndQueues(t *testing.T) {
	service, _ := withPFService(t)
	// No prior allocation: mark pf-a unhealthy, then an include_pf request must
	// avoid pf-a's VFs and attach the healthy pf-b instead.
	if _, err := service.SetHealth("pf-a", model.Unhealthy); err != nil {
		t.Fatal(err)
	}
	receipt, err := service.Allocate(model.Request{ID: "dom-a", Count: 1, IncludePF: true})
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Allocation == nil {
		t.Fatalf("should match against healthy pf-b: %#v", receipt)
	}
	if len(receipt.Allocation.AttachedPFFunctionIDs) != 1 || receipt.Allocation.AttachedPFFunctionIDs[0] != "pf-b" {
		t.Fatalf("want pf-b only, got %v", receipt.Allocation.AttachedPFFunctionIDs)
	}

	// With both PFs unhealthy the request queues.
	if _, err := service.SetHealth("pf-b", model.Unhealthy); err != nil {
		t.Fatal(err)
	}
	queued, err := service.Allocate(model.Request{ID: "dom-b", Count: 1, IncludePF: true})
	if err != nil {
		t.Fatal(err)
	}
	if queued.Pending == nil {
		t.Fatalf("include_pf must queue when no PF is healthy: %#v", queued)
	}
}

func TestAttachedPFGoingUnhealthyStalesAllocation(t *testing.T) {
	service, _ := withPFService(t)
	receipt, err := service.Allocate(model.Request{ID: "dom-a", Count: 1, IncludePF: true})
	if err != nil {
		t.Fatal(err)
	}
	attachedPF := receipt.Allocation.AttachedPFFunctionIDs[0]
	result, err := service.SetHealth(attachedPF, model.Unhealthy)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, id := range result.StaleAllocations {
		if id == receipt.Allocation.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("allocation with unhealthy attached PF must be stale: %v", result.StaleAllocations)
	}
}

func TestIncludePFSurvivesReopen(t *testing.T) {
	service, dir := withPFService(t)
	receipt, err := service.Allocate(model.Request{ID: "dom-a", Count: 1, IncludePF: true})
	if err != nil {
		t.Fatal(err)
	}
	service.Store.Close()

	reopened, report, err := Reopen(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if len(report.Allocations) != 1 || !report.Allocations[0].Valid {
		t.Fatalf("reopen validation failed: %#v", report)
	}
	view := reopened.View()
	alloc := view.Allocations[receipt.Allocation.ID]
	if len(alloc.RequestedFunctionIDs) != 1 || len(alloc.AttachedPFFunctionIDs) != 1 {
		t.Fatalf("role split lost across replay: %#v", alloc)
	}
	for _, id := range alloc.FunctionIDs {
		if view.Reserved[id] != alloc.ID {
			t.Fatalf("replayed reservation missing for %s", id)
		}
	}
}
