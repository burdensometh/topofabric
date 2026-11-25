package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"topofabric/internal/matcher"
)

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
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	check(enc.Encode(result))
}
func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
