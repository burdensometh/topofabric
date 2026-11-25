package manifest

import (
	"errors"
	"os"
	"testing"
	"time"
	"topofabric/internal/model"
)

func sample() (model.Inventory, model.Allocation) {
	f := model.Function{ID: "vf0", PCIAddress: "0000:00:00.1", PF: "pf0", VFIndex: 0, IOMMUGroup: 1, NUMANode: 0, Health: model.Healthy, Generation: 3, Nodes: []model.DeviceNode{{Path: "/dev/vf0", ContainerPath: "/dev/accel0", Type: "c", Major: 1, Minor: 2, Permissions: "rw"}}}
	i := model.Inventory{Generation: 3, ObservedAt: time.Now(), Functions: map[string]model.Function{"vf0": f}, Aliases: map[string]string{}}
	a := model.Allocation{ID: "a", RequestID: "r", ObservationGeneration: 3, ManifestGeneration: 4, FunctionIDs: []string{"vf0"}}
	return i, a
}
func TestPublishReadValidate(t *testing.T) {
	inv, a := sample()
	spec, err := Render(inv, a)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := (Publisher{Dir: t.TempDir()}).Publish("a", spec)
	if err != nil {
		t.Fatal(err)
	}
	got, again, err := Read(pub.Path)
	if err != nil {
		t.Fatal(err)
	}
	if pub.SHA256 != again.SHA256 {
		t.Fatal("digest mismatch")
	}
	v := ValidateReadback(got, inv)
	if !v.Valid {
		t.Fatalf("invalid: %#v", v)
	}
}
func TestFailedRenameKeepsOldManifest(t *testing.T) {
	inv, a := sample()
	spec, _ := Render(inv, a)
	dir := t.TempDir()
	p := Publisher{Dir: dir}
	first, err := p.Publish("a", spec)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(first.Path)
	p.BeforeRename = func(_, _ string) error { return errors.New("injected") }
	if _, err := p.Publish("a", spec); err == nil {
		t.Fatal("injection ignored")
	}
	after, _ := os.ReadFile(first.Path)
	if string(before) != string(after) {
		t.Fatal("old manifest changed")
	}
}
