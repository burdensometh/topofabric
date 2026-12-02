package control

import (
	"path/filepath"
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

func newService(t *testing.T) (*Service, string, string) {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", "testdata", "healthy"))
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
	return service, dir, root
}

// A failed rematch must persist the refreshed attempt count and last
// no-solution reason while keeping the original queue timestamp; the updated
// pending state must survive a process restart, and later health recovery must
// still re-match the same request.
func TestRematchFailurePersistsAttemptsAcrossRestart(t *testing.T) {
	service, dir, _ := newService(t)
	receipt, err := service.Allocate(model.Request{ID: "big", Count: 5})
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Pending == nil || receipt.Pending.Attempts != 1 {
		t.Fatalf("want queued with one attempt, got %#v", receipt)
	}
	queuedAt := receipt.Pending.QueuedAt
	firstError := receipt.Pending.LastError
	if firstError == "" {
		t.Fatal("queued request must record the no-solution reason")
	}

	// A health observation re-drives the pending request, which still cannot
	// match: the attempt information must be updated durably.
	result, err := service.SetHealth("vf-a0", model.Unhealthy)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Rematched) != 0 || len(result.StillPending) != 1 || result.StillPending[0] != "big" {
		t.Fatalf("unexpected rematch result %#v", result)
	}
	pending := service.Store.View().Pending["big"]
	if pending.Attempts != 2 {
		t.Fatalf("want attempts 2, got %d", pending.Attempts)
	}
	if pending.LastError == "" {
		t.Fatal("refreshed no-solution reason missing")
	}
	if !pending.QueuedAt.Equal(queuedAt) {
		t.Fatalf("queue timestamp changed: %s vs %s", pending.QueuedAt, queuedAt)
	}

	// Restart: the pending request and the refreshed attempt state replay.
	service.Store.Close()
	reopened, report, err := Reopen(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if len(report.Errors) != 0 {
		t.Fatalf("reopen errors: %v", report.Errors)
	}
	replayed := reopened.View().Pending["big"]
	if replayed.Request.ID != "big" || replayed.Attempts != 2 || replayed.LastError == "" {
		t.Fatalf("pending state lost across restart: %#v", replayed)
	}
	if !replayed.QueuedAt.Equal(queuedAt) {
		t.Fatalf("queue timestamp lost across restart: %s vs %s", replayed.QueuedAt, queuedAt)
	}

	// Another failed rematch after recovery reuses the same queue entry and
	// advances the attempt counter again.
	recovered := &Service{Store: reopened, Publisher: manifest.Publisher{Dir: filepath.Join(dir, "cdi")}}
	result, err = recovered.SetHealth("vf-a0", model.Healthy)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.StillPending) != 1 {
		t.Fatalf("count-5 request must stay pending: %#v", result)
	}
	if got := reopened.View().Pending["big"].Attempts; got != 3 {
		t.Fatalf("want attempts 3 after second rematch, got %d", got)
	}
}

// Once a health generation successfully allocates a waiting request, repeated
// notifications and process restarts must never produce a second allocation or
// manifest for that request.
func TestRematchAllocatesOnceAcrossRestartAndNotifications(t *testing.T) {
	service, dir, _ := newService(t)
	// Drop to three healthy functions so a four-device request must queue.
	if _, err := service.SetHealth("vf-b1", model.Unhealthy); err != nil {
		t.Fatal(err)
	}
	receipt, err := service.Allocate(model.Request{ID: "big", Count: 4})
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Pending == nil {
		t.Fatal("request should queue")
	}

	// Restart while the request is still waiting.
	service.Store.Close()
	store, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	service = &Service{Store: store, Publisher: manifest.Publisher{Dir: filepath.Join(dir, "cdi")}}

	// Health recovery re-matches exactly once.
	result, err := service.SetHealth("vf-b1", model.Healthy)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Rematched) != 1 || len(result.StillPending) != 0 {
		t.Fatalf("unexpected rematch result %#v", result)
	}
	view := store.View()
	if len(view.Pending) != 0 || len(view.Allocations) != 1 || len(view.Manifests) != 1 {
		t.Fatalf("unexpected view after rematch: pending=%d allocations=%d manifests=%d", len(view.Pending), len(view.Allocations), len(view.Manifests))
	}
	allocationID := result.Rematched[0].Allocation.ID
	manifestPath := result.Rematched[0].ManifestPath

	// Repeated health notifications must not allocate or publish again.
	for _, h := range []model.Health{model.Unhealthy, model.Healthy, model.Unknown} {
		if _, err := service.SetHealth("vf-a0", h); err != nil {
			t.Fatal(err)
		}
	}
	view = store.View()
	if len(view.Allocations) != 1 || len(view.Manifests) != 1 || len(view.Pending) != 0 {
		t.Fatalf("duplicate notification created state: allocations=%d manifests=%d pending=%d", len(view.Allocations), len(view.Manifests), len(view.Pending))
	}
	if view.Manifests[allocationID].Path != manifestPath {
		t.Fatal("manifest record changed after repeated notifications")
	}

	// A second restart still shows exactly the one durable allocation.
	store.Close()
	reopened, report, err := Reopen(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if len(report.Allocations) != 1 || report.Allocations[0].ID != allocationID || len(report.Errors) != 0 {
		t.Fatalf("bad reopen report %#v", report)
	}
}

// A queue entry whose request already holds a durable allocation (the
// crash-after-commit-before-dequeue window) is dropped without republishing.
func TestStalePendingWithAllocationDoesNotRepublish(t *testing.T) {
	service, _, _ := newService(t)
	receipt, err := service.Allocate(model.Request{ID: "r", Count: 2})
	if err != nil {
		t.Fatal(err)
	}
	taken := map[string]bool{}
	for _, id := range receipt.Allocation.FunctionIDs {
		taken[id] = true
	}
	// Recreate a stale queue entry for the already-allocated request.
	stale := model.Pending{Request: model.Request{ID: "r", Count: 2}, QueuedAt: service.now().Add(-time.Hour), Attempts: 1, LastError: "historical failure"}
	if err := service.Store.Queue(stale); err != nil {
		t.Fatal(err)
	}
	// Flip a function outside the existing allocation so it does not go stale.
	victim := "vf-a0"
	for id := range taken {
		if !taken[id] {
			victim = id
			break
		}
	}
	before := len(service.Store.View().Manifests)
	result, err := service.SetHealth(victim, model.Unhealthy)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Rematched) != 0 {
		t.Fatalf("stale pending must not rematch: %#v", result.Rematched)
	}
	view := service.Store.View()
	if _, ok := view.Pending["r"]; ok {
		t.Fatal("stale pending entry not removed")
	}
	if len(view.Manifests) != before {
		t.Fatal("stale pending republished a manifest")
	}

	// Direct re-allocation attempts for the same request are rejected.
	if _, err := service.Allocate(model.Request{ID: "r", Count: 1}); err == nil {
		t.Fatal("duplicate allocation for allocated request accepted")
	}
	if len(service.Store.View().Manifests) != before {
		t.Fatal("rejected allocation changed manifest set")
	}
}

// Pending requests are re-driven in original queue (FIFO) order.
func TestRematchFollowsQueueOrder(t *testing.T) {
	service, _, _ := newService(t)
	base := time.Unix(1000, 0).UTC()
	service.Clock = func() time.Time { return base }
	// Three healthy functions remain: both requests must queue.
	if _, err := service.SetHealth("vf-b1", model.Unhealthy); err != nil {
		t.Fatal(err)
	}
	service.Clock = func() time.Time { return base.Add(time.Second) }
	if _, err := service.Allocate(model.Request{ID: "z-first", Count: 4}); err != nil {
		t.Fatal(err)
	}
	service.Clock = func() time.Time { return base.Add(2 * time.Second) }
	if _, err := service.Allocate(model.Request{ID: "a-second", Count: 4}); err != nil {
		t.Fatal(err)
	}
	order := service.Store.View().QueuedOrder()
	if len(order) != 2 || order[0] != "z-first" || order[1] != "a-second" {
		t.Fatalf("queue order not FIFO: %v", order)
	}

	// With four healthy functions only the first queued request can take four.
	result, err := service.SetHealth("vf-b1", model.Healthy)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Rematched) != 1 || result.Rematched[0].Allocation.RequestID != "z-first" {
		t.Fatalf("FIFO order not honored: %#v", result.Rematched)
	}
	if got := service.Store.View().Pending["a-second"].Attempts; got != 2 {
		t.Fatalf("second request should record a failed rematch attempt, got %d", got)
	}
}
