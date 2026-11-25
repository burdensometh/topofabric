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
