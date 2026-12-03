package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"topofabric/internal/matcher"
)

type benchReport struct {
	matcher.WorkloadResult
	// Sequential is the occupancy-carrying batch comparison: the legacy
	// per-request exhaustive loop versus the constraint-catalog reuse engine,
	// each processing the same consecutive request stream.
	Sequential *matcher.SequentialComparison `json:"sequential_batch"`
}

func main() {
	pfs := flag.Int("pfs", 128, "physical functions")
	vfs := flag.Int("vfs", 8, "virtual functions per PF")
	requests := flag.Int("requests", 500, "requests")
	seed := flag.Int64("seed", 63, "seed")
	oracle := flag.Int("oracle", 8, "requests checked by exhaustive reference")
	flag.Parse()
	w, err := matcher.GenerateWorkload(*pfs, *vfs, *requests, *seed)
	check(err)
	check(matcher.CheckAgainstReference(w, *oracle))
	result, err := matcher.RunWorkload(w)
	check(err)
	comparison, err := matcher.CompareWorkload(w, *pfs, *vfs, *seed)
	check(err)
	if !comparison.Equivalent {
		fmt.Fprintln(os.Stderr, "reuse batch diverged from legacy exhaustive order:")
		for _, mismatch := range comparison.Mismatches {
			fmt.Fprintln(os.Stderr, " -", mismatch)
		}
		os.Exit(2)
	}

	printSummary(result, comparison)

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	check(enc.Encode(benchReport{WorkloadResult: result, Sequential: comparison}))
}

func printSummary(independent matcher.WorkloadResult, cmp *matcher.SequentialComparison) {
	s := cmp.Summary
	fmt.Fprintf(os.Stderr, "TopoFabric batch comparison: %d PF x %d VF = %d functions, %d consecutive requests (seed %d)\n",
		cmp.PFS, cmp.VFS, s.Functions, cmp.Requests, cmp.Seed)
	fmt.Fprintf(os.Stderr, "  independent per-request enumeration (no carry reservations, frozen RunWorkload): %d evaluated combinations\n",
		independent.Considered)
	fmt.Fprintf(os.Stderr, "  sequential with occupancy, legacy Match loop:                        %d evaluated combinations (%d matched, %d failed)\n",
		s.LegacySequentialConsidered, s.Matched, s.Failed)
	fmt.Fprintf(os.Stderr, "  sequential with occupancy, catalog reuse enumeration:                %d evaluated combinations (%d constraint key(s), %d cache hit(s), %d build(s))\n",
		s.ReusedCatalogConsidered, s.ConstraintKeys, s.CacheHits, s.CatalogBuilds)
	fmt.Fprintf(os.Stderr, "  reused per-request cached-group selection:                           %d candidate groups scored (must equal legacy total)\n",
		s.ReusedSelectionConsidered)
	fmt.Fprintf(os.Stderr, "  choices identical to legacy exhaustive order: %v (digest match=%v); failure reasons distinguishable=%v\n",
		cmp.Equivalent, cmp.DigestMatch, s.ReasonCodesDistinguished)
	if len(cmp.ReasonDifferences) > 0 {
		fmt.Fprintf(os.Stderr, "  note: %d failure-reason classification difference(s) (choices unaffected)\n", len(cmp.ReasonDifferences))
	}
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
