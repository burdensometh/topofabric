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
	return s.allocateLocked(req, true)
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
	rematched, stillPending, err := s.rematchPendingLocked()
	if err != nil {
		return HealthResult{}, err
	}
	result.Rematched = rematched
	result.StillPending = stillPending
	return result, nil
}

// rematchPendingLocked retries every queued request against the current
// inventory and reservations. Requests that now match are committed and
// dequeued; the rest stay queued. It is called after any event that changes
// the pool of usable functions (health transitions, explicit releases) so
// pending state never diverges from what the inventory could satisfy.
func (s *Service) rematchPendingLocked() (rematched []model.Receipt, stillPending []string, err error) {
	view := s.Store.View()
	for _, id := range view.PendingIDs() {
		p := view.Pending[id]
		receipt, aerr := s.allocateLocked(p.Request, false)
		if aerr != nil {
			stillPending = append(stillPending, id)
			continue
		}
		if derr := s.Store.Dequeue(id); derr != nil && s.Store.View().Pending[id].Request.ID != "" {
			return nil, nil, derr
		}
		rematched = append(rematched, receipt)
	}
	sort.Strings(stillPending)
	return rematched, stillPending, nil
}

// ReleaseResult describes the consistent end state produced by Release:
// the allocation is gone along with its reservations and manifest record,
// and every queued request has been retried against the freed functions.
type ReleaseResult struct {
	Released     string          `json:"released"`
	Rematched    []model.Receipt `json:"rematched,omitempty"`
	StillPending []string        `json:"still_pending,omitempty"`
}

// Release drops an allocation explicitly. Reservations, the manifest record
// and the manifest file are removed as one outcome: if the file cannot be
// removed (and is not already gone) nothing is released and the caller can
// retry. Afterwards pending requests are rematched so freed functions are
// either reallocated or the requests verifiably remain queued.
func (s *Service) Release(allocationID string) (ReleaseResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	view := s.Store.View()
	if _, ok := view.Allocations[allocationID]; !ok {
		return ReleaseResult{}, fmt.Errorf("allocation %s absent", allocationID)
	}
	if record, ok := view.Manifests[allocationID]; ok {
		if err := removeManifest(record.Path, s.Publisher.Dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			return ReleaseResult{}, fmt.Errorf("release %s: remove manifest: %w", allocationID, err)
		}
	}
	if err := s.Store.Release(allocationID); err != nil {
		return ReleaseResult{}, err
	}
	rematched, stillPending, err := s.rematchPendingLocked()
	if err != nil {
		return ReleaseResult{}, err
	}
	return ReleaseResult{Released: allocationID, Rematched: rematched, StillPending: stillPending}, nil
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
		v := manifest.ValidateReadback(spec, view.Inventory)
		if a, ok := view.Allocations[id]; ok && a.Stale {
			v.Stale = true
			v.StaleReason = a.StaleReason
		}
		out = append(out, v)
	}
	return out, nil
}
func (s *Service) now() time.Time {
	if s.Clock != nil {
		return s.Clock().UTC()
	}
	return time.Now().UTC()
}
