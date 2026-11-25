package discovery

import (
	"bytes"
	"path/filepath"
	"testing"
	"time"
	"topofabric/internal/model"
)

func fixtureRoot(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", "..", "testdata", "healthy"))
	if err != nil {
		t.Fatal(err)
	}
	return p
}
func TestScanSyntheticTree(t *testing.T) {
	inv, err := (Scanner{Root: fixtureRoot(t), Clock: func() time.Time { return time.Unix(100, 0) }}).Scan(7)
	if err != nil {
		t.Fatal(err)
	}
	if len(inv.Functions) != 4 || len(inv.Aliases) != 4 {
		t.Fatalf("unexpected inventory sizes: %#v", inv)
	}
	if inv.Functions["vf-b1"].NUMANode != 1 {
		t.Fatal("numa not decoded")
	}
	if inv.Aliases["accelerator-c"] != "vf-b0" {
		t.Fatal("alias not indexed")
	}
}
func TestSnapshotRoundTrip(t *testing.T) {
	inv, err := (Scanner{Root: fixtureRoot(t)}).Scan(2)
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := EncodeSnapshot(&b, inv); err != nil {
		t.Fatal(err)
	}
	got, err := DecodeSnapshot(&b)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Functions) != len(inv.Functions) || got.Generation != 2 {
		t.Fatalf("roundtrip mismatch")
	}
}
func TestLegacyWriterAndReader(t *testing.T) {
	inv, err := (Scanner{Root: fixtureRoot(t)}).Scan(1)
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := EncodeLegacyV1(&b, inv); err != nil {
		t.Fatal(err)
	}
	catalog := map[string]model.DeviceNode{}
	for _, f := range inv.Functions {
		for _, n := range f.Nodes {
			catalog[n.Path] = n
		}
	}
	got, err := DecodeLegacyV1(&b, catalog)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Functions) != 4 {
		t.Fatal("legacy device count")
	}
}
