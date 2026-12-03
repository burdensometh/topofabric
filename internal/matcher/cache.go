package matcher

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"

	"topofabric/internal/model"
	"topofabric/internal/topology"
)

// ConstraintKey identifies the candidate-group space shared by requests.
//
// It contains exactly the request properties that change which topology
// groups are admissible: the group size, the static function filters and the
// hard relationship constraints. PreferredNUMA is deliberately excluded:
// topology.Distance treats preference as ranking only, never as eligibility,
// and the winner is selected per request by the Score comparator over the
// same cached groups.
type ConstraintKey struct {
	Count             int    `json:"count"`
	AllowedVendors    string `json:"allowed_vendors"`
	AllowedDevices    string `json:"allowed_devices"`
	AllowedDrivers    string `json:"allowed_drivers"`
	NodeAlias         string `json:"node_alias"`
	RequireSameNUMA   bool   `json:"require_same_numa"`
	RequireSameIOMMU  bool   `json:"require_same_iommu"`
	RequireDistinctPF bool   `json:"require_distinct_pf"`
	IncludePF         bool   `json:"include_pf"`
}

// ConstraintKeyOf derives the reuse key for a request. Filter lists are
// normalized case-insensitively and order-independently, matching the
// case-insensitive membership performed by Matcher.filter.
func ConstraintKeyOf(r model.Request) ConstraintKey {
	return ConstraintKey{
		Count:             r.Count,
		AllowedVendors:    normalizeFilterList(r.AllowedVendors),
		AllowedDevices:    normalizeFilterList(r.AllowedDevices),
		AllowedDrivers:    normalizeFilterList(r.AllowedDrivers),
		NodeAlias:         r.NodeAlias,
		RequireSameNUMA:   r.RequireSameNUMA,
		RequireSameIOMMU:  r.RequireSameIOMMU,
		RequireDistinctPF: r.RequireDistinctPF,
		IncludePF:         r.IncludePF,
	}
}

func normalizeFilterList(in []string) string {
	if len(in) == 0 {
		return ""
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, x := range in {
		n := strings.ToLower(x)
		if seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	sort.Strings(out)
	return strings.Join(out, "\x00")
}

// CacheKey is the stable map key for a constraint signature.
func (k ConstraintKey) CacheKey() string {
	return fmt.Sprintf(
		"count=%d|vendor=%s|device=%s|driver=%s|alias=%s|numa=%t|iommu=%t|distinctpf=%t|includepf=%t",
		k.Count, k.AllowedVendors, k.AllowedDevices, k.AllowedDrivers, k.NodeAlias,
		k.RequireSameNUMA, k.RequireSameIOMMU, k.RequireDistinctPF, k.IncludePF,
	)
}

// CandidateGroup is one fully validated candidate grouping. IDs are the chosen
// member functions in canonical sorted order; Closed is the (possibly
// PF-augmented) closure produced by topology.Graph.Closure and is exactly the
// id set the legacy solver returns and reserves.
type CandidateGroup struct {
	IDs        []string `json:"ids"`
	Closed     []string `json:"closed"`
	PFCount    int      `json:"pf_count"`
	IOMMUCount int      `json:"iommu_count"`
	StableKey  string   `json:"stable_key"`
}

// Catalog is the reused enumeration result for one ConstraintKey. Groups are
// stored in canonical exhaustive (sorted function id) order. Enumerated uses
// the same leaf accounting as Matcher.Match's Result.Considered: every
// combination reached at depth Count after incremental constraint pruning.
type Catalog struct {
	Key        ConstraintKey    `json:"key"`
	Groups     []CandidateGroup `json:"groups"`
	Enumerated int              `json:"enumerated"`
	Rejected   map[string]int   `json:"rejected"`
}

// BatchStats instruments the reuse engine. All counters are cumulative for the
// lifetime of the ReusingMatcher (one queue reconfiguration, typically).
type BatchStats struct {
	Requests            int `json:"requests"`
	CatalogKeys         int `json:"catalog_keys"`
	CatalogBuilds       int `json:"catalog_builds"`
	CatalogConsidered   int `json:"catalog_considered"`
	CacheHits           int `json:"cache_hits"`
	CacheMisses         int `json:"cache_misses"`
	GroupsScanned       int `json:"groups_scanned"`
	GroupsEvaluated     int `json:"groups_evaluated"`
	SelectionConsidered int `json:"selection_considered"`
	Invalidations       int `json:"invalidations"`
}

// TopologyFingerprint hashes every matcher-relevant topology relation. A NUMA
// or PF relationship update (or any function attribute the solver reads)
// changes the fingerprint, so cached groups can never be reused against a
// stale topology even if the same Graph pointer is mutated in place.
func TopologyFingerprint(g *topology.Graph) string {
	h := sha256.New()
	if g == nil {
		return ""
	}
	fmt.Fprintf(h, "generation=%d\n", g.Generation)
	for _, id := range model.SortedFunctionIDs(g.Functions) {
		f := g.Functions[id]
		aliases := make([]string, 0, len(f.Aliases))
		for a := range f.Aliases {
			aliases = append(aliases, a)
		}
		sort.Strings(aliases)
		fmt.Fprintf(h, "%s\x00vendor=%s device=%s driver=%s pf=%s vf=%d iommu=%d numa=%d health=%s aliases=%s\n",
			id, f.Vendor, f.Device, f.Driver, f.PF, f.VFIndex, f.IOMMUGroup, f.NUMANode, f.Health, strings.Join(aliases, ","))
	}
	return hex.EncodeToString(h.Sum(nil))
}

type groupCache struct {
	fp   string
	cats map[string]*Catalog
}

// ReusingMatcher solves a consecutive batch of grouped requests against one
// topology while reusing enumerated candidate groupings for requests that
// share a ConstraintKey.
//
// Correctness contract: for every request the selection over a catalog, with
// the live reserved map applied as an occupancy filter, returns exactly the
// Result that the legacy per-request Matcher.Match returns against the same
// evolving reservations. The winner is the unique minimum under the shared
// Score comparator (StableKey breaks ties), so canonical catalog order and
// strict less-update reproduce the old exhaustive decision item by item.
//
// The cache is scoped to the Graph supplied at construction (or via UseGraph);
// a new topology after a NUMA/PF update therefore starts with an empty cache.
// A fingerprint guard additionally invalidates the cache if the bound graph
// is mutated in place.
type ReusingMatcher struct {
	Graph *topology.Graph
	Stats BatchStats

	cache *groupCache
}

// NewReusingMatcher creates a reuse engine bound to g.
func NewReusingMatcher(g *topology.Graph) *ReusingMatcher {
	return &ReusingMatcher{
		Graph: g,
		cache: &groupCache{fp: TopologyFingerprint(g), cats: map[string]*Catalog{}},
	}
}

// UseGraph rebinds the engine to a (possibly updated) topology and drops all
// cached groupings. Call this after a NUMA or PF relationship refresh.
func (rm *ReusingMatcher) UseGraph(g *topology.Graph) {
	rm.Graph = g
	rm.InvalidateCache()
}

// InvalidateCache drops every cached catalog without changing the graph.
func (rm *ReusingMatcher) InvalidateCache() {
	rm.cache = &groupCache{fp: TopologyFingerprint(rm.Graph), cats: map[string]*Catalog{}}
}

func (rm *ReusingMatcher) catalogFor(r model.Request) *Catalog {
	fp := TopologyFingerprint(rm.Graph)
	if rm.cache == nil || rm.cache.fp != fp {
		rm.cache = &groupCache{fp: fp, cats: map[string]*Catalog{}}
		rm.Stats.Invalidations++
	}
	key := ConstraintKeyOf(r)
	k := key.CacheKey()
	if cat, ok := rm.cache.cats[k]; ok {
		rm.Stats.CacheHits++
		return cat
	}
	rm.Stats.CacheMisses++
	rm.Stats.CatalogBuilds++
	cat := buildCatalog(rm.Graph, r)
	rm.cache.cats[k] = cat
	rm.Stats.CatalogKeys = len(rm.cache.cats)
	rm.Stats.CatalogConsidered += cat.Enumerated
	return cat
}

// Match is the cached equivalent of Matcher.Match. reserved is the live
// occupancy map carried across the consecutive requests of one reconfiguration;
// it is only read here (the caller applies Reserve after a successful match).
func (rm *ReusingMatcher) Match(req model.Request, reserved map[string]string) (Result, error) {
	if err := req.Validate(); err != nil {
		return Result{}, err
	}
	if rm.Graph == nil {
		return Result{}, errors.New("nil topology")
	}
	if req.Count > len(rm.Graph.Functions) {
		return Result{}, fmt.Errorf("%w: requested %d, inventory has %d", ErrNoMatch, req.Count, len(rm.Graph.Functions))
	}
	rm.Stats.Requests++
	cat := rm.catalogFor(req)

	// Function-level rejection accounting under the current occupancy, using
	// the exact same sweep and filter as Matcher.Match; attached to successful
	// results for diagnostics. No-solution errors are produced by the legacy
	// solver fallback below so their reason maps stay byte-for-byte canonical.
	diagnostic := Matcher{Graph: rm.Graph, Reserved: reserved}
	rejected := map[string]int{}
	for _, id := range rm.Graph.OrderedHealthy(req.PreferredNUMA) {
		if reason := diagnostic.filter(rm.Graph.Functions[id], req); reason != "" {
			rejected[reason]++
		}
	}

	scorer := Matcher{Graph: rm.Graph}
	best := Result{Rejected: rejected}
	found := false
	evaluated := 0
	for _, group := range cat.Groups {
		if groupOccupied(group.IDs, req.ID, reserved) {
			continue
		}
		rm.Stats.GroupsScanned++
		rm.Stats.GroupsEvaluated++
		evaluated++
		score := scorer.score(group.Closed, req)
		if !found || less(score, best.Score) {
			found = true
			best.FunctionIDs = append([]string(nil), group.Closed...)
			best.Score = score
		}
	}
	rm.Stats.SelectionConsidered += evaluated
	best.Considered = evaluated
	if !found {
		// The catalog path optimizes the happy selection. On no-solution, run
		// the canonical legacy solver against the same occupancy so callers
		// receive the identical structured diagnostic (rejection counts and
		// reason codes, including group-constraint/IOMMU-closure failures).
		_, legacyErr := (Matcher{Graph: rm.Graph, Reserved: reserved}).Match(req)
		return Result{}, legacyErr
	}
	best.Rejected = rejected
	return best, nil
}

// groupOccupied reports whether a cached group contains a function reserved by
// another owner. A reservation owned by the requesting id is treated as free,
// mirroring Matcher.filter's owner exception (duplicate request ids share an
// owner in a batch).
func groupOccupied(ids []string, requestID string, reserved map[string]string) bool {
	for _, id := range ids {
		if owner := reserved[id]; owner != "" && owner != requestID {
			return true
		}
	}
	return false
}

// buildCatalog enumerates every candidate group for the request's constraint
// signature over the whole topology, with no occupancy applied. The walk is
// the same incremental-pruning shape as Matcher.Match so the leaf count and
// validity predicates cannot drift; only the order is canonical sorted-id and
// the result is retained as a reusable catalog instead of a single winner.
func buildCatalog(g *topology.Graph, r model.Request) *Catalog {
	key := ConstraintKeyOf(r)
	cat := &Catalog{Key: key, Rejected: map[string]int{}}
	m := Matcher{Graph: g}

	eligible := make([]string, 0, len(g.Functions))
	for _, id := range model.SortedFunctionIDs(g.Functions) {
		if reason := m.filter(g.Functions[id], r); reason != "" {
			cat.Rejected[reason]++
			continue
		}
		eligible = append(eligible, id)
	}

	chosen := make([]string, 0, r.Count)
	var walk func(int)
	walk = func(pos int) {
		if len(chosen) == r.Count {
			cat.Enumerated++
			if !m.groupValid(chosen, r) {
				cat.Rejected["group-constraint"]++
				return
			}
			closed, err := g.Closure(chosen, r.IncludePF)
			if err != nil || len(closed) < r.Count {
				return
			}
			// Preference-independent score components; the per-request
			// NUMADistance is recomputed during selection with the real request.
			static := m.score(closed, model.Request{})
			ids := append([]string(nil), chosen...)
			sort.Strings(ids)
			cat.Groups = append(cat.Groups, CandidateGroup{
				IDs:        ids,
				Closed:     append([]string(nil), closed...),
				PFCount:    static.PFCount,
				IOMMUCount: static.IOMMUCount,
				StableKey:  static.StableKey,
			})
			return
		}
		remaining := r.Count - len(chosen)
		if len(eligible)-pos < remaining {
			return
		}
		for i := pos; i < len(eligible); i++ {
			id := eligible[i]
			if !m.partialValid(chosen, id, r) {
				continue
			}
			chosen = append(chosen, id)
			walk(i + 1)
			chosen = chosen[:len(chosen)-1]
		}
	}
	walk(0)
	return cat
}
