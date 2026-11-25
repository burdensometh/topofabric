package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"topofabric/internal/discovery"
)

func main() {
	root := flag.String("root", "./testdata/healthy", "synthetic root")
	out := flag.String("out", "./testdata/v1/inventory.json", "output file")
	flag.Parse()
	inv, err := (discovery.Scanner{Root: *root}).Scan(1)
	check(err)
	check(os.MkdirAll(filepath.Dir(*out), 0o750))
	f, err := os.Create(*out)
	check(err)
	defer f.Close()
	check(discovery.EncodeLegacyV1(f, inv))
	fmt.Println(*out)
}
func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
