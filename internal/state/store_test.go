package state

import (
	"os"
	"path/filepath"
	"testing"
	"time"
	"topofabric/internal/model"
)

func inventory() model.Inventory {
	f := model.Function{ID: "vf0", PCIAddress: "0000:00:00.1", PF: "pf0", VFIndex: 0, IOMMUGroup: 1, NUMANode: 0, Health: model.Healthy, Generation: 1, Nodes: []model.DeviceNode{{Path: "/dev/vf0", Type: "c", Major: 1, Minor: 1, Permissions: "rw"}}}
	return model.Inventory{Generation: 1, ObservedAt: time.Unix(1, 0), Functions: map[string]model.Function{"vf0": f}, Aliases: map[string]string{}}
}
func TestReplayAndTruncatedTail(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Observe(inventory()); err != nil {
		t.Fatal(err)
	}
	a := model.Allocation{ID: "a", RequestID: "r", ObservationGeneration: 1, ManifestGeneration: 2, FunctionIDs: []string{"vf0"}, CreatedAt: time.Now()}
	if err := s.CommitAllocation(a); err != nil {
		t.Fatal(err)
	}
	s.Close()
	path := filepath.Join(dir, "events.jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("{truncated")
	f.Close()
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if reopened.View().Reserved["vf0"] != "a" {
		t.Fatal("reservation not replayed")
	}
}
func TestChecksumTamperRejected(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Observe(inventory()); err != nil {
		t.Fatal(err)
	}
	s.Close()
	p := filepath.Join(dir, "events.jsonl")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	b[10] ^= 1
	os.WriteFile(p, b, 0o600)
	if _, err := Open(dir); err == nil {
		t.Fatal("tamper accepted")
	}
}

func pendingRequest(id string) model.Pending {
	return model.Pending{
		Request:   model.Request{ID: id, Count: 1, AllowedVendors: []string{"0x1af4"}},
		QueuedAt:  time.Unix(100, 0).UTC(),
		Attempts:  1,
		LastError: "no device group satisfies request",
	}
}

func TestRetryUpdatesAttemptsAndPreservesQueueTime(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Observe(inventory()); err != nil {
		t.Fatal(err)
	}
	queued := pendingRequest("r1")
	if err := s.Queue(queued); err != nil {
		t.Fatal(err)
	}
	updated := "eligible=0 rejected=map[unhealthy:1]"
	if err := s.Retry("r1", 2, updated); err != nil {
		t.Fatal(err)
	}
	got := s.View().Pending["r1"]
	if got.Attempts != 2 || got.LastError != updated {
		t.Fatalf("retry state wrong: %#v", got)
	}
	if !got.QueuedAt.Equal(queued.QueuedAt) {
		t.Fatalf("queue timestamp changed: %s", got.QueuedAt)
	}
	// Retry must never move the request to the back of the queue.
	other := pendingRequest("r2")
	other.QueuedAt = queued.QueuedAt.Add(time.Minute)
	if err := s.Queue(other); err != nil {
		t.Fatal(err)
	}
	if order := s.View().QueuedOrder(); len(order) != 2 || order[0] != "r1" || order[1] != "r2" {
		t.Fatalf("retry reordered queue: %v", order)
	}
	if err := s.Retry("missing", 1, "x"); err == nil {
		t.Fatal("retry for unknown request accepted")
	}
	if err := s.Retry("r1", 1, "regression"); err == nil {
		t.Fatal("non-advancing attempt count accepted")
	}
}

func TestRetryReplaysAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Observe(inventory()); err != nil {
		t.Fatal(err)
	}
	queued := pendingRequest("r1")
	if err := s.Queue(queued); err != nil {
		t.Fatal(err)
	}
	if err := s.Retry("r1", 3, "second failure"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got := reopened.View().Pending["r1"]
	if got.Attempts != 3 || got.LastError != "second failure" {
		t.Fatalf("retry did not replay: %#v", got)
	}
	if !got.QueuedAt.Equal(queued.QueuedAt) {
		t.Fatalf("queue timestamp lost: %s", got.QueuedAt)
	}
}

func TestQueuedOrderIsFIFOWithDeterministicTiebreak(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Observe(inventory()); err != nil {
		t.Fatal(err)
	}
	stamp := time.Unix(500, 0).UTC()
	for _, id := range []string{"zeta", "alpha", "mid"} {
		p := pendingRequest(id)
		switch id {
		case "alpha":
			p.QueuedAt = stamp
		case "mid":
			p.QueuedAt = stamp.Add(time.Second)
		case "zeta":
			p.QueuedAt = stamp
		}
		if err := s.Queue(p); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"alpha", "zeta", "mid"}
	if got := s.View().QueuedOrder(); len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("want FIFO %v, got %v", want, got)
	}
}

func TestAllocationForRequest(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Observe(inventory()); err != nil {
		t.Fatal(err)
	}
	if id := s.AllocationForRequest("r"); id != "" {
		t.Fatalf("unexpected allocation %q", id)
	}
	a := model.Allocation{ID: "a", RequestID: "r", ObservationGeneration: 1, ManifestGeneration: 2, FunctionIDs: []string{"vf0"}, CreatedAt: time.Now()}
	if err := s.CommitAllocation(a); err != nil {
		t.Fatal(err)
	}
	if id := s.AllocationForRequest("r"); id != "a" {
		t.Fatalf("want allocation a, got %q", id)
	}
}
