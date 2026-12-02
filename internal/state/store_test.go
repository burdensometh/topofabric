package state

import (
	"os"
	"path/filepath"
	"strings"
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

// withHealth returns a fresh inventory at gen holding vf0 with the given
// health, or no functions at all when missing is true.
func withHealth(gen uint64, health model.Health, missing bool) model.Inventory {
	inv := inventory()
	inv.Generation = gen
	if missing {
		inv.Functions = map[string]model.Function{}
		inv.Aliases = map[string]string{}
		return inv
	}
	f := inv.Functions["vf0"]
	f.Health = health
	f.Generation = gen
	inv.Functions["vf0"] = f
	return inv
}

func commitOne(t *testing.T, s *Store) {
	t.Helper()
	a := model.Allocation{ID: "a", RequestID: "r", ObservationGeneration: 1, ManifestGeneration: 2, FunctionIDs: []string{"vf0"}, CreatedAt: time.Now()}
	if err := s.CommitAllocation(a); err != nil {
		t.Fatal(err)
	}
}

func TestStaleReasonPreciseAndRecoveryKeepsStale(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Observe(inventory()); err != nil {
		t.Fatal(err)
	}
	commitOne(t, s)
	if err := s.Observe(withHealth(2, model.Unhealthy, false)); err != nil {
		t.Fatal(err)
	}
	a := s.View().Allocations["a"]
	if !a.Stale {
		t.Fatal("allocation not stale after health drop")
	}
	for _, want := range []string{"vf0", "unhealthy", "generation 2"} {
		if !strings.Contains(a.StaleReason, want) {
			t.Fatalf("stale reason %q missing %q", a.StaleReason, want)
		}
	}
	// A later observation must not rewrite the first-cause reason.
	if err := s.Observe(withHealth(3, model.Unknown, false)); err != nil {
		t.Fatal(err)
	}
	if got := s.View().Allocations["a"].StaleReason; got != a.StaleReason {
		t.Fatalf("stale reason rewritten: %q -> %q", a.StaleReason, got)
	}
	// Recovery must not flip the allocation back to usable.
	if err := s.Observe(withHealth(4, model.Healthy, false)); err != nil {
		t.Fatal(err)
	}
	view := s.View()
	if !view.Allocations["a"].Stale {
		t.Fatal("recovery un-staled allocation")
	}
	if view.Reserved["vf0"] != "a" {
		t.Fatal("stale function lost its reservation")
	}
}

func TestStaleReasonWhenFunctionDisappears(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Observe(inventory()); err != nil {
		t.Fatal(err)
	}
	commitOne(t, s)
	if err := s.Observe(withHealth(2, model.Healthy, true)); err != nil {
		t.Fatal(err)
	}
	a := s.View().Allocations["a"]
	if !a.Stale {
		t.Fatal("allocation not stale after function disappeared")
	}
	if !strings.Contains(a.StaleReason, "vf0") || !strings.Contains(a.StaleReason, "missing") {
		t.Fatalf("unexpected stale reason %q", a.StaleReason)
	}
}

func TestCommitRejectsUnhealthyFunction(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Observe(withHealth(1, model.Unhealthy, false)); err != nil {
		t.Fatal(err)
	}
	a := model.Allocation{ID: "a", RequestID: "r", ObservationGeneration: 1, ManifestGeneration: 2, FunctionIDs: []string{"vf0"}, CreatedAt: time.Now()}
	if err := s.CommitAllocation(a); err == nil {
		t.Fatal("committed allocation on unhealthy function")
	}
}

func TestReleaseDropsReservationAndManifest(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Observe(inventory()); err != nil {
		t.Fatal(err)
	}
	commitOne(t, s)
	if err := s.RecordManifest(ManifestRecord{AllocationID: "a", Generation: 2, Path: filepath.Join(dir, "cdi", "a.json"), SHA256: "deadbeef"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Release("a"); err != nil {
		t.Fatal(err)
	}
	view := s.View()
	if _, ok := view.Allocations["a"]; ok {
		t.Fatal("allocation survived release")
	}
	if _, ok := view.Manifests["a"]; ok {
		t.Fatal("manifest record survived release")
	}
	if owner := view.Reserved["vf0"]; owner != "" {
		t.Fatalf("reservation survived release: %s", owner)
	}
	if err := s.Release("a"); err == nil {
		t.Fatal("double release accepted")
	}
}
