package control

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
	"topofabric/internal/discovery"
	"topofabric/internal/manifest"
	"topofabric/internal/matcher"
	"topofabric/internal/model"
	"topofabric/internal/state"
	"topofabric/internal/topology"
)

type Service struct {
	mu        sync.Mutex
	Store     *state.Store
	Publisher manifest.Publisher
	Clock     func() time.Time
}

func (s *Service) Observe(scanner discovery.Scanner) (model.Inventory, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	view := s.Store.View()
	next := view.Inventory.Generation + 1
	if next == 0 {
		next = 1
	}
	inv, err := scanner.Scan(next)
	if err != nil {
		return model.Inventory{}, err
	}
	if err := s.Store.Observe(inv); err != nil {
		return model.Inventory{}, err
	}
	return inv, nil
}

func (s *Service) Allocate(req model.Request) (model.Receipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Coordinate with other processes sharing this state directory and catch
	// up on journal events they durably appended (for example a concurrent
	// allocator that won the contested function). The lock is released by the
	// kernel if this process is killed mid-transaction.
	lock, err := state.AcquireFileLock(filepath.Join(s.Store.Dir(), "topofabric.lock"))
	if err != nil {
		return model.Receipt{}, fmt.Errorf("acquire allocation lock: %w", err)
	}
	defer lock.Release()
	if err := s.Store.Refresh(); err != nil {
		return model.Receipt{}, fmt.Errorf("refresh state before allocation: %w", err)
	}
	// Idempotency keyed by request ID: a retry returns the outcome already
	// persisted for this request instead of claiming another device set or
	// rendering a second manifest.
	if receipt, found := s.replayExistingLocked(req); found {
		return receipt, nil
	}
	return s.allocateLocked(req, true)
}

// replayExistingLocked returns the durable outcome previously recorded for
// req.ID. The caller holds s.mu and the state-directory lock.
func (s *Service) replayExistingLocked(req model.Request) (model.Receipt, bool) {
	view := s.Store.View()
	for _, a := range view.Allocations {
		if a.RequestID != req.ID {
			continue
		}
		alloc := a
		receipt := model.Receipt{
			Operation:             "allocated",
			ObservationGeneration: alloc.ObservationGeneration,
			Allocation:            &alloc,
		}
		if record, ok := view.Manifests[alloc.ID]; ok {
			receipt.ManifestPath = record.Path
			return receipt, true
		}
		// The allocation committed (and therefore owns its reservations) but
		// the manifest record is missing — the process likely exited between
		// publication and the manifest event. Complete the SAME allocation's
		// publication instead of allocating again.
		if path, repairErr := s.repairManifestLocked(alloc, view.Inventory); repairErr == nil {
			receipt.ManifestPath = path
		}
		return receipt, true
	}
	if p, ok := view.Pending[req.ID]; ok {
		pending := p
		return model.Receipt{Operation: "queued", ObservationGeneration: view.Inventory.Generation, Pending: &pending}, true
	}
	return model.Receipt{}, false
}

// repairManifestLocked re-registers an already-published manifest or
// re-publishes the same allocation's deterministic manifest document. It never
// creates a new allocation or a second manifest path.
func (s *Service) repairManifestLocked(a model.Allocation, inv model.Inventory) (string, error) {
	path := s.Publisher.PathFor(a.ID)
	if _, pub, err := manifest.Read(path); err == nil {
		record := state.ManifestRecord{AllocationID: a.ID, Generation: a.ManifestGeneration, Path: pub.Path, SHA256: pub.SHA256, PublishedAt: s.now()}
		if err := s.Store.RecordManifest(record); err != nil {
			return "", err
		}
		return pub.Path, nil
	}
	spec, err := manifest.Render(inv, a)
	if err != nil {
		return "", err
	}
	pub, err := s.Publisher.Publish(a.ID, spec)
	if err != nil {
		return "", err
	}
	record := state.ManifestRecord{AllocationID: a.ID, Generation: a.ManifestGeneration, Path: pub.Path, SHA256: pub.SHA256, PublishedAt: s.now()}
	if err := s.Store.RecordManifest(record); err != nil {
		return "", err
	}
	return pub.Path, nil
}

func (s *Service) allocateLocked(req model.Request, queueOnFailure bool) (model.Receipt, error) {
	view := s.Store.View()
	if view.Inventory.Generation == 0 {
		return model.Receipt{}, errors.New("no inventory observed")
	}
	graph, err := topology.Build(view.Inventory)
	if err != nil {
		return model.Receipt{}, err
	}
	result, err := (matcher.Matcher{Graph: graph, Reserved: view.Reserved}).Match(req)
	if err != nil {
		if !queueOnFailure {
			return model.Receipt{}, err
		}
		p := model.Pending{Request: req, QueuedAt: s.now(), Attempts: 1, LastError: err.Error()}
		if qerr := s.Store.Queue(p); qerr != nil {
			return model.Receipt{}, qerr
		}
		return model.Receipt{Operation: "queued", ObservationGeneration: view.Inventory.Generation, Pending: &p}, nil
	}
	allocationID := fmt.Sprintf("alloc-%s-g%d", req.ID, view.Inventory.Generation)
	nodes := map[string]string{}
	for _, id := range result.FunctionIDs {
		f := view.Inventory.Functions[id]
		for alias, path := range f.Aliases {
			nodes[alias] = path
		}
	}
	a := model.Allocation{ID: allocationID, RequestID: req.ID, ObservationGeneration: view.Inventory.Generation, ManifestGeneration: view.Sequence + 2, FunctionIDs: result.FunctionIDs, ResolvedNodes: nodes, CreatedAt: s.now()}
	if err := s.Store.CommitAllocation(a); err != nil {
		return model.Receipt{}, err
	}
	spec, err := manifest.Render(view.Inventory, a)
	if err != nil {
		_ = s.Store.MarkStale(a.ID, "manifest render failed: "+err.Error())
		return model.Receipt{}, err
	}
	publication, err := s.Publisher.Publish(a.ID, spec)
	if err != nil {
		_ = s.Store.MarkStale(a.ID, "manifest publication failed: "+err.Error())
		return model.Receipt{}, err
	}
	record := state.ManifestRecord{AllocationID: a.ID, Generation: a.ManifestGeneration, Path: publication.Path, SHA256: publication.SHA256, PublishedAt: s.now()}
	if err := s.Store.RecordManifest(record); err != nil {
		return model.Receipt{}, err
	}
	return model.Receipt{Operation: "allocated", ObservationGeneration: view.Inventory.Generation, Allocation: &a, ManifestPath: publication.Path}, nil
}

type HealthResult struct {
	Inventory        model.Inventory `json:"inventory"`
	StaleAllocations []string        `json:"stale_allocations"`
	Rematched        []model.Receipt `json:"rematched"`
	StillPending     []string        `json:"still_pending"`
}

func (s *Service) SetHealth(functionID string, health model.Health) (HealthResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if health != model.Healthy && health != model.Unhealthy && health != model.Unknown {
		return HealthResult{}, fmt.Errorf("invalid health %s", health)
	}
	view := s.Store.View()
	f, ok := view.Inventory.Functions[functionID]
	if !ok {
		return HealthResult{}, fmt.Errorf("function %s absent", functionID)
	}
	inv := model.CloneInventory(view.Inventory)
	inv.Generation++
	inv.ObservedAt = s.now()
	f.Health = health
	f.Generation = inv.Generation
	inv.Functions[functionID] = f
	if err := s.Store.Observe(inv); err != nil {
		return HealthResult{}, err
	}
	next := s.Store.View()
	result := HealthResult{Inventory: inv}
	for id, a := range next.Allocations {
		if a.Stale {
			result.StaleAllocations = append(result.StaleAllocations, id)
		}
	}
	sort.Strings(result.StaleAllocations)
	for _, id := range next.PendingIDs() {
		p := next.Pending[id]
		receipt, err := s.allocateLocked(p.Request, false)
		if err != nil {
			result.StillPending = append(result.StillPending, id)
			continue
		}
		// Committing the allocation removes the pending request in the same
		// journal apply (the allocation event deletes Pending[RequestID]).
		// Dequeue only as a defensive fallback if it is somehow still tracked.
		if s.Store.View().Pending[id].Request.ID != "" {
			if err := s.Store.Dequeue(id); err != nil {
				return HealthResult{}, err
			}
		}
		result.Rematched = append(result.Rematched, receipt)
	}
	sort.Strings(result.StillPending)
	return result, nil
}

func (s *Service) Release(allocationID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	view := s.Store.View()
	record, ok := view.Manifests[allocationID]
	if ok {
		_ = removeManifest(record.Path, s.Publisher.Dir)
	}
	return s.Store.Release(allocationID)
}
func removeManifest(path, dir string) error {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(absDir, absPath)
	if err != nil {
		return err
	}
	if rel == ".." || filepath.IsAbs(rel) {
		return errors.New("manifest path escapes publication directory")
	}
	return removeFile(absPath)
}

var removeFile = os.Remove

func (s *Service) Inspect() ([]manifest.Validation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	view := s.Store.View()
	ids := make([]string, 0, len(view.Manifests))
	for id := range view.Manifests {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]manifest.Validation, 0, len(ids))
	for _, id := range ids {
		spec, _, err := manifest.Read(view.Manifests[id].Path)
		if err != nil {
			return nil, fmt.Errorf("read manifest for %s: %w", id, err)
		}
		out = append(out, manifest.ValidateReadback(spec, view.Inventory))
	}
	return out, nil
}
func (s *Service) now() time.Time {
	if s.Clock != nil {
		return s.Clock().UTC()
	}
	return time.Now().UTC()
}
