package matcher

import (
	"fmt"
	"slices"
	"time"

	"topofabric/internal/topology"
)

// SequentialOutcome is one request's result in a consecutive batch run.
type SequentialOutcome struct {
	Index       int      `json:"index"`
	RequestID   string   `json:"request_id"`
	OK          bool     `json:"ok"`
	FunctionIDs []string `json:"function_ids,omitempty"`
	Score       Score    `json:"score,omitempty"`
	Considered  int      `json:"considered"`
	Reason      string   `json:"reason,omitempty"`
	Error       string   `json:"error,omitempty"`
}

// SequentialRunResult is the accounting for one engine processing the same
// ordered request stream with reservations carried between requests.
type SequentialRunResult struct {
	Engine   string `json:"engine"`
	Requests int    `json:"requests"`
	Matched  int    `json:"matched"`
	Failed   int    `json:"failed"`
	// Considered sums the per-request solver evaluation counters. For the
	// legacy engine this is Matcher.Result.Considered (plus the walk counter
	// carried by NoMatchError on failure); for the reuse engine it is the
	// number of cached groups scored under live occupancy. The two totals are
	// expected to match for equivalent decisions.
	Considered     int                 `json:"considered"`
	Digest         uint64              `json:"digest"`
	FailureReasons map[string]int      `json:"failure_reasons"`
	DurationNanos  int64               `json:"duration_nanos"`
	Outcomes       []SequentialOutcome `json:"outcomes,omitempty"`
}

// ReusedSequentialRunResult pairs the reuse run with its cache statistics.
type ReusedSequentialRunResult struct {
	SequentialRunResult
	Stats BatchStats `json:"stats"`
}

// ComparisonSummary is the compact count comparison used by the benchmark.
type ComparisonSummary struct {
	Functions                  int  `json:"functions"`
	LegacySequentialConsidered int  `json:"legacy_sequential_considered"`
	ReusedCatalogConsidered    int  `json:"reused_catalog_considered"`
	ReusedSelectionConsidered  int  `json:"reused_selection_considered"`
	ConstraintKeys             int  `json:"constraint_keys"`
	CatalogBuilds              int  `json:"catalog_builds"`
	CacheHits                  int  `json:"cache_hits"`
	GroupsScanned              int  `json:"cached_groups_scanned"`
	Matched                    int  `json:"matched"`
	Failed                     int  `json:"failed"`
	Equivalent                 bool `json:"choices_equivalent"`
	ReasonCodesDistinguished   bool `json:"reason_codes_distinguished"`
}

// SequentialComparison runs the identical 100-request-style stream through
// the legacy per-request exhaustive solver and the constraint-catalog reuse
// engine, both with sequential reservation carry-over, and proves the chosen
// function lists and scores agree request by request.
type SequentialComparison struct {
	PFS               int                        `json:"pfs"`
	VFS               int                        `json:"vfs"`
	Seed              int64                      `json:"seed"`
	Requests          int                        `json:"requests"`
	Equivalent        bool                       `json:"equivalent"`
	DigestMatch       bool                       `json:"digest_match"`
	Mismatches        []string                   `json:"mismatches,omitempty"`
	ReasonDifferences []string                   `json:"reason_differences,omitempty"`
	Summary           ComparisonSummary          `json:"summary"`
	Legacy            *SequentialRunResult       `json:"legacy_sequential"`
	Reused            *ReusedSequentialRunResult `json:"reused_sequential"`
}

func digestAppend(digest uint64, ids []string) uint64 {
	for _, id := range ids {
		for _, b := range []byte(id) {
			digest = digest*1099511628211 ^ uint64(b)
		}
	}
	return digest
}

// RunLegacySequential executes w.Requests in slice order with the unmodified
// Matcher.Match and a reservation map carried across successes (the old
// exhaustive-order batch semantics).
func RunLegacySequential(w Workload) (*SequentialRunResult, error) {
	g, err := topology.Build(w.Inventory)
	if err != nil {
		return nil, err
	}
	reserved := map[string]string{}
	res := &SequentialRunResult{
		Engine:         "per-request-exhaustive",
		Requests:       len(w.Requests),
		FailureReasons: map[string]int{},
	}
	start := time.Now()
	for i, req := range w.Requests {
		out := SequentialOutcome{Index: i, RequestID: req.ID}
		r, matchErr := (Matcher{Graph: g, Reserved: reserved}).Match(req)
		if matchErr != nil {
			out.Error = matchErr.Error()
			out.Reason = PrimaryReason(matchErr)
			if nm, ok := AsNoMatch(matchErr); ok {
				out.Considered = nm.Considered
			}
			res.Failed++
			res.FailureReasons[out.Reason]++
			res.Outcomes = append(res.Outcomes, out)
			continue
		}
		if err := Reserve(reserved, req.ID, r.FunctionIDs); err != nil {
			res.DurationNanos = time.Since(start).Nanoseconds()
			return res, err
		}
		out.OK = true
		out.FunctionIDs = append([]string(nil), r.FunctionIDs...)
		out.Score = r.Score
		out.Considered = r.Considered
		res.Matched++
		res.Considered += r.Considered
		res.Digest = digestAppend(res.Digest, r.FunctionIDs)
		res.Outcomes = append(res.Outcomes, out)
	}
	res.DurationNanos = time.Since(start).Nanoseconds()
	return res, nil
}

// RunReusedSequential executes the same stream through the catalog-reuse
// engine with the same reservation carry-over.
func RunReusedSequential(w Workload) (*ReusedSequentialRunResult, error) {
	g, err := topology.Build(w.Inventory)
	if err != nil {
		return nil, err
	}
	planner := NewReusingMatcher(g)
	reserved := map[string]string{}
	res := &ReusedSequentialRunResult{
		SequentialRunResult: SequentialRunResult{
			Engine:         "constraint-catalog-reuse",
			Requests:       len(w.Requests),
			FailureReasons: map[string]int{},
		},
	}
	start := time.Now()
	for i, req := range w.Requests {
		out := SequentialOutcome{Index: i, RequestID: req.ID}
		r, matchErr := planner.Match(req, reserved)
		if matchErr != nil {
			out.Error = matchErr.Error()
			out.Reason = PrimaryReason(matchErr)
			if nm, ok := AsNoMatch(matchErr); ok {
				out.Considered = nm.Considered
			}
			res.Failed++
			res.FailureReasons[out.Reason]++
			res.Outcomes = append(res.Outcomes, out)
			continue
		}
		if err := Reserve(reserved, req.ID, r.FunctionIDs); err != nil {
			res.DurationNanos = time.Since(start).Nanoseconds()
			return res, err
		}
		out.OK = true
		out.FunctionIDs = append([]string(nil), r.FunctionIDs...)
		out.Score = r.Score
		out.Considered = r.Considered
		res.Matched++
		res.Considered += r.Considered
		res.Digest = digestAppend(res.Digest, r.FunctionIDs)
		res.Outcomes = append(res.Outcomes, out)
	}
	res.DurationNanos = time.Since(start).Nanoseconds()
	res.Stats = planner.Stats
	return res, nil
}

// CompareSequential runs both engines and verifies equivalence.
func CompareSequential(w Workload) (*SequentialComparison, error) {
	leg, err := RunLegacySequential(w)
	if err != nil {
		return nil, err
	}
	reu, err := RunReusedSequential(w)
	if err != nil {
		return nil, err
	}
	cmp := &SequentialComparison{
		Requests: len(w.Requests),
		Legacy:   leg,
		Reused:   reu,
	}
	cmp.DigestMatch = leg.Digest == reu.Digest

	n := len(leg.Outcomes)
	if len(reu.Outcomes) != n {
		cmp.Mismatches = append(cmp.Mismatches, fmt.Sprintf("outcome count differs: legacy=%d reused=%d", len(leg.Outcomes), len(reu.Outcomes)))
	}
	for i := 0; i < n && i < len(reu.Outcomes); i++ {
		a, b := leg.Outcomes[i], reu.Outcomes[i]
		if a.RequestID != b.RequestID {
			cmp.Mismatches = append(cmp.Mismatches, fmt.Sprintf("index %d request order differs: %s vs %s", i, a.RequestID, b.RequestID))
			continue
		}
		if a.OK != b.OK {
			cmp.Mismatches = append(cmp.Mismatches, fmt.Sprintf("request %s ok differs: legacy=%v reused=%v (legacy err: %s; reused err: %s)", a.RequestID, a.OK, b.OK, a.Error, b.Error))
			continue
		}
		if a.OK {
			if !slices.Equal(a.FunctionIDs, b.FunctionIDs) || a.Score != b.Score {
				cmp.Mismatches = append(cmp.Mismatches, fmt.Sprintf("request %s choice differs: legacy ids=%v score=%#v | reused ids=%v score=%#v", a.RequestID, a.FunctionIDs, a.Score, b.FunctionIDs, b.Score))
			}
		} else if a.Reason != b.Reason {
			cmp.ReasonDifferences = append(cmp.ReasonDifferences, fmt.Sprintf("request %s reason: legacy=%s reused=%s", a.RequestID, a.Reason, b.Reason))
		}
	}
	cmp.Equivalent = len(cmp.Mismatches) == 0 && cmp.DigestMatch
	distinguished := len(leg.FailureReasons) > 0
	for code := range leg.FailureReasons {
		if code == "" || code == "error" {
			distinguished = false
		}
	}
	cmp.Summary = ComparisonSummary{
		Functions:                  len(w.Inventory.Functions),
		LegacySequentialConsidered: leg.Considered,
		ReusedCatalogConsidered:    reu.Stats.CatalogConsidered,
		ReusedSelectionConsidered:  reu.Stats.SelectionConsidered,
		ConstraintKeys:             reu.Stats.CatalogKeys,
		CatalogBuilds:              reu.Stats.CatalogBuilds,
		CacheHits:                  reu.Stats.CacheHits,
		GroupsScanned:              reu.Stats.GroupsScanned,
		Matched:                    leg.Matched,
		Failed:                     leg.Failed,
		Equivalent:                 cmp.Equivalent,
		ReasonCodesDistinguished:   distinguished,
	}
	return cmp, nil
}

// CompareWorkload is CompareSequential with the generation parameters
// recorded for the report.
func CompareWorkload(w Workload, pfs, vfs int, seed int64) (*SequentialComparison, error) {
	cmp, err := CompareSequential(w)
	if err != nil {
		return nil, err
	}
	cmp.PFS, cmp.VFS, cmp.Seed = pfs, vfs, seed
	return cmp, nil
}
