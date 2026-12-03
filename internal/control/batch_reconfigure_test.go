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

// TestQueueReconfigurationDrainsBatchWithSharedTopology seeds four queued
// Count-1 requests against the four-VF healthy fixture and advances health
// once. The single SetHealth reconfiguration must rematch the whole batch in
// queue order, each later request seeing the functions occupied by earlier
// ones (a0, a1, b0, b1), and persist four allocations.
func TestQueueReconfigurationDrainsBatchWithSharedTopology(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", "testdata", "healthy"))
	if err != nil {
		t.Fatal(err)
	}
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
	for i, id := range []string{"q-a0", "q-a1", "q-b0", "q-b1"} {
		p := model.Pending{
			Request:   model.Request{ID: id, Count: 1},
			QueuedAt:  time.Unix(int64(i+1), 0).UTC(),
			Attempts:  1,
			LastError: "initial capacity probe",
		}
		if err := store.Queue(p); err != nil {
			t.Fatal(err)
		}
	}

	result, err := service.SetHealth("vf-a0", model.Healthy)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Rematched) != 4 {
		t.Fatalf("rematched=%d want 4 (still pending=%v): %+v", len(result.Rematched), result.StillPending, result)
	}
	if len(result.StillPending) != 0 {
		t.Fatalf("unexpected still-pending: %v", result.StillPending)
	}
	view := store.View()
	if len(view.Allocations) != 4 {
		t.Fatalf("allocations=%d want 4", len(view.Allocations))
	}
	wantOwners := map[string]string{
		"vf-a0": "alloc-q-a0-g2",
		"vf-a1": "alloc-q-a1-g2",
		"vf-b0": "alloc-q-b0-g2",
		"vf-b1": "alloc-q-b1-g2",
	}
	for fid, owner := range wantOwners {
		if got := view.Reserved[fid]; got != owner {
			t.Fatalf("reserved[%s]=%q want %q (all reserved=%v)", fid, got, owner, view.Reserved)
		}
	}
	// Queue must be fully drained.
	if len(view.Pending) != 0 {
		t.Fatalf("pending not drained: %v", view.Pending)
	}
	// Every rematched receipt carries a published manifest path.
	for _, receipt := range result.Rematched {
		if receipt.Allocation == nil || receipt.ManifestPath == "" {
			t.Fatalf("bad rematch receipt: %+v", receipt)
		}
	}
}

// TestQueueReconfigurationReportsUnresolvableRequest keeps the existing
// queue-on-failure behavior inside a batch drain: a request that cannot be
// satisfied stays pending and is reported in StillPending while siblings
// still get processed.
func TestQueueReconfigurationBatchPartialFailure(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", "testdata", "healthy"))
	if err != nil {
		t.Fatal(err)
	}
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
	zero := 0
	queued := []model.Pending{
		{Request: model.Request{ID: "ok-one", Count: 1}, QueuedAt: time.Unix(1, 0).UTC()},
		{Request: model.Request{ID: "too-many", Count: 4, RequireDistinctPF: true}, QueuedAt: time.Unix(2, 0).UTC()},
		{Request: model.Request{ID: "ok-two", Count: 1}, QueuedAt: time.Unix(3, 0).UTC()},
		{Request: model.Request{ID: "same-numa-pair", Count: 2, PreferredNUMA: &zero, RequireSameNUMA: true, RequireDistinctPF: true}, QueuedAt: time.Unix(4, 0).UTC()},
	}
	for _, p := range queued {
		if err := store.Queue(p); err != nil {
			t.Fatal(err)
		}
	}
	result, err := service.SetHealth("vf-b1", model.Healthy)
	if err != nil {
		t.Fatal(err)
	}
	// PendingIDs sorts ids lexicographically: ok-one, ok-two, same-numa-pair,
	// too-many. Count-1 requests consume a0 and a1 first; the Count-2 pair
	// then cannot form (NUMA0 distinct-PF pair needs b0 plus a PF-a VF, but
	// a0/a1 are consumed by the two Count-1 requests... note ordering puts
	// same-numa-pair before too-many but after ok-one/ok-two).
	if len(result.Rematched) < 2 {
		t.Fatalf("expected at least the two Count-1 requests rematched, got %d: %+v", len(result.Rematched), result)
	}
	if len(result.StillPending) == 0 {
		t.Fatalf("expected unsatisfiable requests in StillPending, result=%+v", result)
	}
	view := store.View()
	if len(view.Allocations) != len(result.Rematched) {
		t.Fatalf("allocations %d != rematched receipts %d", len(view.Allocations), len(result.Rematched))
	}
}
