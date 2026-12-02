package state

import (
	"testing"
	"time"

	"topofabric/internal/model"
)

func tf4RecoveryInventory() model.Inventory {
	mk := func(id, addr string) model.Function {
		return model.Function{ID: id, PCIAddress: addr, PF: "pf0", VFIndex: 0, IOMMUGroup: 1, NUMANode: 0, Health: model.Healthy, Generation: 1,
			Nodes: []model.DeviceNode{{Path: "/dev/" + id, Type: "c", Major: 1, Minor: 1, Permissions: "rw"}}}
	}
	return model.Inventory{Generation: 1, ObservedAt: time.Unix(1, 0).UTC(), Functions: map[string]model.Function{"vf0": mk("vf0", "0000:00:00.1"), "vf1": mk("vf1", "0000:00:00.2")}, Aliases: map[string]string{}}
}

// TF4ReconcileOrphans removes reservations whose owner allocation vanished
// (the crash-between-reservation-and-event case at the state layer).
func TestTF4ReconcileOrphansRemovesOwnerlessReservations(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Observe(tf4RecoveryInventory()); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.snapshot.Reserved["vf0"] = "ghost-allocation"
	s.snapshot.Reserved["vf1"] = "real-allocation"
	s.snapshot.Allocations["real-allocation"] = model.Allocation{ID: "real-allocation", RequestID: "r", FunctionIDs: []string{"vf1"}}
	orphans := s.reconcileOrphansLocked()
	s.mu.Unlock()
	if len(orphans) != 1 || orphans[0] != "vf0" {
		t.Fatalf("orphans=%v want [vf0]", orphans)
	}
	view := s.View()
	if _, ok := view.Reserved["vf0"]; ok {
		t.Fatal("ownerless reservation survived reconciliation")
	}
	if view.Reserved["vf1"] != "real-allocation" {
		t.Fatal("legitimate reservation was removed")
	}
	if got := s.RecoveredOrphans(); len(got) != 1 || got[0] != "vf0" {
		t.Fatalf("RecoveredOrphans=%v", got)
	}
}
