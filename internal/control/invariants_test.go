package control_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"topofabric/internal/control"
	"topofabric/internal/manifest"
	"topofabric/internal/model"
	"topofabric/internal/state"
)

// tf4Inventory is a minimal topology with exactly one healthy function, so
// every request of count 1 can match it alone — the contested-function
// scenario from the task.
func tf4Inventory() model.Inventory {
	f := model.Function{
		ID: "vf0", PCIAddress: "0000:00:00.1", Vendor: "0x1af4", Device: "0x1050",
		Driver: "vfio-pci", PF: "pf0", VFIndex: 0, IOMMUGroup: 1, NUMANode: 0,
		Health: model.Healthy, Generation: 1,
		Nodes:   []model.DeviceNode{{Path: "/dev/vf0", Type: "c", Major: 1, Minor: 1, Permissions: "rw"}},
		Aliases: map[string]string{"accel": "/dev/vf0"},
	}
	return model.Inventory{Generation: 1, ObservedAt: time.Unix(1, 0).UTC(), Functions: map[string]model.Function{"vf0": f}, Aliases: map[string]string{}}
}

func tf4NewService(t *testing.T) (*control.Service, *state.Store, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := state.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := store.Observe(tf4Inventory()); err != nil {
		t.Fatalf("observe inventory: %v", err)
	}
	svc := &control.Service{Store: store, Publisher: manifest.Publisher{Dir: filepath.Join(dir, "cdi")}}
	t.Cleanup(func() { _ = store.Close() })
	return svc, store, dir
}

func tf4CountJournalType(t *testing.T, dir, typ string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	return strings.Count(string(b), `"type":"`+typ+`"`)
}

func tf4MapKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Two distinct concurrent requests that each match the only function: exactly
// one allocation may hold it; every loser must be queued.
func TestTF4ConcurrentDistinctRequestsSingleWinnerQueues(t *testing.T) {
	svc, store, dir := tf4NewService(t)
	const n = 8
	receipts := make([]model.Receipt, n)
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("contend-%02d", i)
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			<-start
			receipts[i], errs[i] = svc.Allocate(model.Request{ID: id, Count: 1})
		}(i, id)
	}
	close(start)
	wg.Wait()

	allocated, queued := 0, 0
	winnerID := ""
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("request %d returned error: %v", i, errs[i])
		}
		switch receipts[i].Operation {
		case "allocated":
			allocated++
			a := receipts[i].Allocation
			if a == nil || len(a.FunctionIDs) != 1 || a.FunctionIDs[0] != "vf0" {
				t.Fatalf("winner %d has bad allocation %#v", i, a)
			}
			if receipts[i].ManifestPath == "" {
				t.Fatalf("winner %d missing manifest path", i)
			}
			winnerID = a.ID
		case "queued":
			queued++
			if receipts[i].Pending == nil || receipts[i].Pending.Request.ID != fmt.Sprintf("contend-%02d", i) {
				t.Fatalf("loser %d has bad queued receipt %#v", i, receipts[i].Pending)
			}
		default:
			t.Fatalf("request %d unexpected operation %q", i, receipts[i].Operation)
		}
	}
	if allocated != 1 || queued != n-1 {
		t.Fatalf("want 1 allocated and %d queued, got allocated=%d queued=%d", n-1, allocated, queued)
	}
	view := store.View()
	if len(view.Allocations) != 1 {
		t.Fatalf("want exactly 1 allocation, got %d: %v", len(view.Allocations), tf4MapKeys(view.Allocations))
	}
	if len(view.Pending) != n-1 {
		t.Fatalf("want %d pending, got %d (%v)", n-1, len(view.Pending), view.PendingIDs())
	}
	if len(view.Reserved) != 1 || view.Reserved["vf0"] != winnerID {
		t.Fatalf("reserved=%v want vf0->%s", view.Reserved, winnerID)
	}
	if got := tf4CountJournalType(t, dir, "allocation.committed"); got != 1 {
		t.Fatalf("journal has %d allocation.committed events, want 1", got)
	}
	if got := tf4CountJournalType(t, dir, "request.queued"); got != n-1 {
		t.Fatalf("journal has %d request.queued events, want %d", got, n-1)
	}
}

// A retry of a completed request returns the identical existing result and
// never claims devices or writes a second manifest. A retry of a queued
// request returns the same queued receipt.
func TestTF4RetryReturnsExistingResult(t *testing.T) {
	svc, store, dir := tf4NewService(t)
	req := model.Request{ID: "retry-me", Count: 1}
	first, err := svc.Allocate(req)
	if err != nil || first.Allocation == nil {
		t.Fatalf("first allocate: %v receipt=%#v", err, first)
	}
	firstID := first.Allocation.ID
	firstPath := first.ManifestPath
	firstFuncs := append([]string(nil), first.Allocation.FunctionIDs...)

	// Sequential retries must replay the stored outcome.
	for i := 0; i < 4; i++ {
		got, err := svc.Allocate(req)
		if err != nil {
			t.Fatalf("retry %d error: %v", i, err)
		}
		if got.Operation != "allocated" || got.Allocation == nil {
			t.Fatalf("retry %d did not replay allocation: %#v", i, got)
		}
		if got.Allocation.ID != firstID || got.ManifestPath != firstPath {
			t.Fatalf("retry %d changed identity: id=%q path=%q want %q/%q", i, got.Allocation.ID, got.ManifestPath, firstID, firstPath)
		}
		if strings.Join(got.Allocation.FunctionIDs, ",") != strings.Join(firstFuncs, ",") {
			t.Fatalf("retry %d selected different functions %v vs %v", i, got.Allocation.FunctionIDs, firstFuncs)
		}
	}

	// Concurrent retries (duplicate in-flight client requests) all get the
	// same result; only one allocation/manifest may ever exist.
	const r = 8
	var wg sync.WaitGroup
	receipts := make([]model.Receipt, r)
	errs := make([]error, r)
	for i := 0; i < r; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			receipts[i], errs[i] = svc.Allocate(req)
		}(i)
	}
	wg.Wait()
	for i := 0; i < r; i++ {
		if errs[i] != nil {
			t.Fatalf("concurrent retry %d: %v", i, errs[i])
		}
		if receipts[i].Allocation == nil || receipts[i].Allocation.ID != firstID || receipts[i].ManifestPath != firstPath {
			t.Fatalf("concurrent retry %d returned different result %#v", i, receipts[i])
		}
	}

	view := store.View()
	if len(view.Allocations) != 1 || view.Allocations[firstID].RequestID != req.ID {
		t.Fatalf("allocations after retries: %#v", view.Allocations)
	}
	if len(view.Manifests) != 1 {
		t.Fatalf("manifests after retries: %d", len(view.Manifests))
	}
	if _, queued := view.Pending[req.ID]; queued {
		t.Fatal("successful request must not appear in pending after retry")
	}
	files, err := filepath.Glob(filepath.Join(dir, "cdi", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || filepath.Clean(files[0]) != filepath.Clean(firstPath) {
		t.Fatalf("manifest files=%v want only %s", files, firstPath)
	}
	if got := tf4CountJournalType(t, dir, "allocation.committed"); got != 1 {
		t.Fatalf("allocation events=%d want 1", got)
	}
	if got := tf4CountJournalType(t, dir, "manifest.published"); got != 1 {
		t.Fatalf("manifest events=%d want 1", got)
	}
	if got := tf4CountJournalType(t, dir, "request.queued"); got != 0 {
		t.Fatalf("retry of allocated request produced %d queue events", got)
	}

	// Retrying a request that is still queued replays the queued receipt.
	qreq := model.Request{ID: "queued-retry", Count: 2}
	q1, err := svc.Allocate(qreq)
	if err != nil || q1.Pending == nil {
		t.Fatalf("queue setup: err=%v receipt=%#v", err, q1)
	}
	q2, err := svc.Allocate(qreq)
	if err != nil {
		t.Fatalf("queued retry error: %v", err)
	}
	if q2.Operation != "queued" || q2.Pending == nil || !q2.Pending.QueuedAt.Equal(q1.Pending.QueuedAt) {
		t.Fatalf("queued retry did not return existing pending: q1=%#v q2=%#v", q1.Pending, q2.Pending)
	}
	if got := tf4CountJournalType(t, dir, "request.queued"); got != 1 {
		t.Fatalf("queue events=%d want 1 (retry must not re-queue)", got)
	}
}

// TestTF4CrashHelperProcess is the re-executed crash helper. It is a normal
// test during `go test ./...` (skips) and runs as a subprocess when the
// parent test sets TF4_CRASH_HELPER=1.
func TestTF4CrashHelperProcess(t *testing.T) {
	if os.Getenv("TF4_CRASH_HELPER") != "1" {
		t.Skip("subprocess crash helper")
	}
	dir := os.Getenv("TF4_STATE_DIR")
	id := os.Getenv("TF4_REQUEST_ID")
	store, err := state.Open(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "helper open:", err)
		os.Exit(2)
	}
	svc := &control.Service{Store: store, Publisher: manifest.Publisher{Dir: filepath.Join(dir, "cdi")}}
	// Kill the process inside the journal append, in the window after the
	// allocation was chosen/reserved but before the event line is durable.
	store.Journal().BeforeSync = func(e state.Event) error {
		if e.Type == "allocation.committed" {
			os.Exit(7)
		}
		return nil
	}
	if _, err := svc.Allocate(model.Request{ID: id, Count: 1}); err != nil {
		fmt.Fprintln(os.Stderr, "helper allocate:", err)
		os.Exit(3)
	}
	os.Exit(0)
}

// TestTF4AllocHelperProcess is a re-executed allocation worker used by the
// cross-process concurrency test.
func TestTF4AllocHelperProcess(t *testing.T) {
	if os.Getenv("TF4_ALLOC_HELPER") != "1" {
		t.Skip("subprocess alloc helper")
	}
	dir := os.Getenv("TF4_STATE_DIR")
	id := os.Getenv("TF4_REQUEST_ID")
	store, err := state.Open(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "helper open:", err)
		os.Exit(2)
	}
	svc := &control.Service{Store: store, Publisher: manifest.Publisher{Dir: filepath.Join(dir, "cdi")}}
	receipt, err := svc.Allocate(model.Request{ID: id, Count: 1})
	if err != nil {
		fmt.Fprintln(os.Stderr, "helper allocate:", err)
		os.Exit(3)
	}
	b, err := json.Marshal(receipt)
	if err != nil {
		os.Exit(4)
	}
	if err := os.WriteFile(filepath.Join(dir, "result-"+id+".json"), b, 0o640); err != nil {
		fmt.Fprintln(os.Stderr, "helper write result:", err)
		os.Exit(4)
	}
	_ = store.Close()
	os.Exit(0)
}

// A real process death in the reservation→event window must leave no orphan
// reservation after reopen, and the same request must be allocatable again.
func TestTF4CrashBetweenReservationAndEventReopensClean(t *testing.T) {
	dir := t.TempDir()
	setup, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := setup.Observe(tf4Inventory()); err != nil {
		t.Fatal(err)
	}
	if err := setup.Close(); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestTF4CrashHelperProcess$")
	cmd.Env = append(os.Environ(), "TF4_CRASH_HELPER=1", "TF4_STATE_DIR="+dir, "TF4_REQUEST_ID=crash-req")
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 {
		t.Fatalf("crash helper: err=%v output=%s (want exit 7)", err, string(out))
	}

	reopened, report, err := control.Reopen(dir)
	if err != nil {
		t.Fatalf("reopen after crash: %v", err)
	}
	if len(report.Errors) != 0 {
		t.Fatalf("reopen errors after crash: %v", report.Errors)
	}
	if len(report.RecoveredOrphans) != 0 {
		t.Fatalf("reopen reclaimed unexpected orphans: %v", report.RecoveredOrphans)
	}
	view := reopened.View()
	if len(view.Allocations) != 0 || len(view.Reserved) != 0 || len(view.Pending) != 0 {
		t.Fatalf("orphaned state after crash reopen: allocations=%v reserved=%v pending=%v",
			tf4MapKeys(view.Allocations), view.Reserved, view.PendingIDs())
	}
	_ = reopened.Close()

	// The crashed request can be retried in a fresh store and now completes
	// exactly once.
	store2, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	svc2 := &control.Service{Store: store2, Publisher: manifest.Publisher{Dir: filepath.Join(dir, "cdi")}}
	receipt, err := svc2.Allocate(model.Request{ID: "crash-req", Count: 1})
	if err != nil {
		t.Fatalf("retry after crash: %v", err)
	}
	if receipt.Operation != "allocated" || receipt.Allocation == nil || len(receipt.Allocation.FunctionIDs) != 1 || receipt.Allocation.FunctionIDs[0] != "vf0" {
		t.Fatalf("post-crash retry bad receipt: %#v", receipt)
	}
	if err := store2.Close(); err != nil {
		t.Fatal(err)
	}
	final, report2, err := control.Reopen(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer final.Close()
	if len(report2.Errors) != 0 {
		t.Fatalf("final reopen errors: %v", report2.Errors)
	}
	if len(final.View().Allocations) != 1 || final.View().Reserved["vf0"] != receipt.Allocation.ID {
		t.Fatalf("final state wrong: %#v", final.View())
	}
}

// Two independent OS processes allocating against one shared state directory
// and one contested function: flock + journal refresh must yield one winner
// and one queued request with a coherent journal.
func TestTF4CrossProcessConcurrentAllocations(t *testing.T) {
	dir := t.TempDir()
	setup, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := setup.Observe(tf4Inventory()); err != nil {
		t.Fatal(err)
	}
	if err := setup.Close(); err != nil {
		t.Fatal(err)
	}

	runHelper := func(id string) error {
		cmd := exec.Command(os.Args[0], "-test.run=^TestTF4AllocHelperProcess$")
		cmd.Env = append(os.Environ(), "TF4_ALLOC_HELPER=1", "TF4_STATE_DIR="+dir, "TF4_REQUEST_ID="+id)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("helper %s: %w output=%s", id, err, string(out))
		}
		return nil
	}
	errCh := make(chan error, 2)
	go func() { errCh <- runHelper("proc-a") }()
	go func() { errCh <- runHelper("proc-b") }()
	for i := 0; i < 2; i++ {
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
	}

	readResult := func(id string) model.Receipt {
		b, err := os.ReadFile(filepath.Join(dir, "result-"+id+".json"))
		if err != nil {
			t.Fatalf("read result %s: %v", id, err)
		}
		var r model.Receipt
		if err := json.Unmarshal(b, &r); err != nil {
			t.Fatalf("decode result %s: %v", id, err)
		}
		return r
	}
	ra, rb := readResult("proc-a"), readResult("proc-b")
	ops := map[string]int{}
	winnerID := ""
	for _, r := range []model.Receipt{ra, rb} {
		ops[r.Operation]++
		if r.Operation == "allocated" {
			if r.Allocation == nil || len(r.Allocation.FunctionIDs) != 1 || r.Allocation.FunctionIDs[0] != "vf0" {
				t.Fatalf("cross-process winner bad receipt: %#v", r.Allocation)
			}
			winnerID = r.Allocation.ID
		}
		if r.Operation == "queued" && r.Pending == nil {
			t.Fatalf("cross-process loser has no pending: %#v", r)
		}
	}
	if ops["allocated"] != 1 || ops["queued"] != 1 {
		t.Fatalf("cross-process ops=%v want one allocated one queued (a=%s b=%s)", ops, ra.Operation, rb.Operation)
	}

	reopened, report, err := control.Reopen(dir)
	if err != nil {
		t.Fatalf("reopen after cross-process run: %v", err)
	}
	defer reopened.Close()
	if len(report.Errors) != 0 {
		t.Fatalf("reopen errors: %v", report.Errors)
	}
	view := reopened.View()
	if len(view.Allocations) != 1 {
		t.Fatalf("allocations=%d want 1 (%v)", len(view.Allocations), tf4MapKeys(view.Allocations))
	}
	if len(view.Pending) != 1 {
		t.Fatalf("pending=%d want 1 (%v)", len(view.Pending), view.PendingIDs())
	}
	if len(view.Reserved) != 1 || view.Reserved["vf0"] != winnerID {
		t.Fatalf("reserved=%v want vf0->%s", view.Reserved, winnerID)
	}
	if got := tf4CountJournalType(t, dir, "allocation.committed"); got != 1 {
		t.Fatalf("journal allocation events=%d want 1", got)
	}
}
