package matcher

import (
	"testing"
	"topofabric/internal/model"
)

func TestMatchBatchReservesAttachedPFs(t *testing.T) {
	m := Matcher{Graph: pfGraph(t), Reserved: map[string]string{}}
	batch, err := m.MatchBatch([]model.Request{
		{ID: "dom-a", Count: 1, IncludePF: true},
		{ID: "dom-b", Count: 1, IncludePF: true},
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Results) != 2 {
		t.Fatalf("both requests should succeed: failed=%v", batch.Failed)
	}
	// The two requests must land on different PFs because the first domain's
	// attached PF stays reserved for it.
	first := batch.Results["dom-a"]
	second := batch.Results["dom-b"]
	if len(first.AttachedPFIDs) != 1 || len(second.AttachedPFIDs) != 1 {
		t.Fatalf("each domain must attach one PF: %#v %#v", first, second)
	}
	if first.AttachedPFIDs[0] == second.AttachedPFIDs[0] {
		t.Fatalf("both domains attached the same PF %s", first.AttachedPFIDs)
	}
	for _, pf := range first.AttachedPFIDs {
		if batch.Reserved[pf] != "dom-a" {
			t.Fatalf("attached PF %s not reserved for dom-a: %q", pf, batch.Reserved[pf])
		}
	}
}

func TestMatchBatchFailsWhenNoPFRemains(t *testing.T) {
	g := pfGraph(t)
	m := Matcher{Graph: g, Reserved: map[string]string{"pf-a": "seed", "pf-b": "seed"}}
	batch, err := m.MatchBatch([]model.Request{
		{ID: "dom-a", Count: 1, IncludePF: true},
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Results) != 0 || batch.Failed["dom-a"] == "" {
		t.Fatalf("request must queue when every PF is pre-reserved: %#v", batch)
	}
	// Seed reservations remain untouched.
	for _, pf := range []string{"pf-a", "pf-b"} {
		if batch.Reserved[pf] != "seed" {
			t.Fatalf("reservation for %s altered: %q", pf, batch.Reserved[pf])
		}
	}
}
