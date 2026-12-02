package state_test

import (
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"topofabric/internal/model"
	"topofabric/internal/state"
)

func tf4StateInventory() model.Inventory {
	mk := func(id, addr string) model.Function {
		return model.Function{ID: id, PCIAddress: addr, PF: "pf0", VFIndex: 0, IOMMUGroup: 1, NUMANode: 0, Health: model.Healthy, Generation: 1,
			Nodes: []model.DeviceNode{{Path: "/dev/" + id, Type: "c", Major: 1, Minor: 1, Permissions: "rw"}}}
	}
	return model.Inventory{Generation: 1, ObservedAt: time.Unix(1, 0).UTC(), Functions: map[string]model.Function{"vf0": mk("vf0", "0000:00:00.1"), "vf1": mk("vf1", "0000:00:00.2")}, Aliases: map[string]string{}}
}

// Concurrent CommitAllocation calls for the same function must result in
// exactly one owner; the loser gets a reservation conflict and no event.
func TestTF4ConcurrentCommitAllocationSingleOwner(t *testing.T) {
	dir := t.TempDir()
	s, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Observe(tf4StateInventory()); err != nil {
		t.Fatal(err)
	}
	const n = 16
	var wg sync.WaitGroup
	errs := make([]error, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			a := model.Allocation{ID: "alloc-" + strconv.Itoa(i), RequestID: "req-" + strconv.Itoa(i), ObservationGeneration: 1, ManifestGeneration: 2, FunctionIDs: []string{"vf0"}, CreatedAt: time.Now()}
			errs[i] = s.CommitAllocation(a)
		}()
	}
	close(start)
	wg.Wait()
	won := 0
	var winner string
	for i, err := range errs {
		if err == nil {
			won++
			winner = "req-" + strconv.Itoa(i)
		}
	}
	if won != 1 {
		t.Fatalf("exactly one commit must win, got %d wins; errors: %v", won, errs)
	}
	view := s.View()
	if view.Reserved["vf0"] == "" {
		t.Fatal("winner reservation missing")
	}
	ownerAlloc := view.Allocations[view.Reserved["vf0"]]
	if ownerAlloc.RequestID != winner {
		t.Fatalf("reserved owner %s request %s does not match winner %s", view.Reserved["vf0"], ownerAlloc.RequestID, winner)
	}
	if len(view.Allocations) != 1 {
		t.Fatalf("allocations=%d want 1", len(view.Allocations))
	}
}

// Refresh must replay events appended by another Store handle on the same
// directory and re-anchor the chain so further appends stay valid.
func TestTF4RefreshPicksUpForeignEvents(t *testing.T) {
	dir := t.TempDir()
	a, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err := a.Observe(tf4StateInventory()); err != nil {
		t.Fatal(err)
	}
	b, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	foreign := model.Allocation{ID: "alloc-foreign", RequestID: "foreign", ObservationGeneration: 1, ManifestGeneration: 2, FunctionIDs: []string{"vf0"}, CreatedAt: time.Now()}
	if err := a.CommitAllocation(foreign); err != nil {
		t.Fatal(err)
	}
	if b.View().Reserved["vf0"] != "" {
		t.Fatal("store b should not see foreign commit before refresh")
	}
	if err := b.Refresh(); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if b.View().Reserved["vf0"] != "alloc-foreign" {
		t.Fatalf("refresh did not pick up foreign reservation: %v", b.View().Reserved)
	}
	mine := model.Allocation{ID: "alloc-mine", RequestID: "mine", ObservationGeneration: 1, ManifestGeneration: 2, FunctionIDs: []string{"vf1"}, CreatedAt: time.Now()}
	if err := b.CommitAllocation(mine); err != nil {
		t.Fatalf("commit after refresh: %v", err)
	}
	c, err := state.Open(filepath.Join(dir))
	if err != nil {
		t.Fatalf("reopen after cross-handle appends: %v", err)
	}
	defer c.Close()
	v := c.View()
	if v.Reserved["vf0"] != "alloc-foreign" || v.Reserved["vf1"] != "alloc-mine" {
		t.Fatalf("replayed reservations wrong: %v", v.Reserved)
	}
}
