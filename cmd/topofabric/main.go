package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"topofabric/internal/control"
	"topofabric/internal/discovery"
	"topofabric/internal/manifest"
	"topofabric/internal/model"
	"topofabric/internal/state"
)

func main() {
	if len(os.Args) < 2 {
		fatal("usage: topofabric <demo|inspect|health|release> [flags]")
	}
	switch os.Args[1] {
	case "demo":
		demo(os.Args[2:])
	case "inspect":
		inspect(os.Args[2:])
	case "health":
		health(os.Args[2:])
	case "release":
		release(os.Args[2:])
	default:
		fatal("unknown command %s", os.Args[1])
	}
}
func demo(args []string) {
	fs := flag.NewFlagSet("demo", flag.ExitOnError)
	root := fs.String("root", "./testdata/healthy", "synthetic device root")
	stateDir := fs.String("state", "./var", "state directory")
	count := fs.Int("count", 2, "number of functions")
	sameNUMA := fs.Bool("same-numa", true, "require one NUMA node")
	fs.Parse(args)
	store, err := state.Open(*stateDir)
	check(err)
	defer store.Close()
	service := control.Service{Store: store, Publisher: manifest.Publisher{Dir: filepath.Join(*stateDir, "cdi")}}
	if store.View().Inventory.Generation == 0 {
		_, err = service.Observe(discovery.Scanner{Root: *root})
		check(err)
	}
	receipt, err := service.Allocate(model.Request{ID: "demo", Count: *count, RequireSameNUMA: *sameNUMA, RequireDistinctPF: true})
	check(err)
	printJSON(receipt)
}
func inspect(args []string) {
	fs := flag.NewFlagSet("inspect", flag.ExitOnError)
	stateDir := fs.String("state", "./var", "state directory")
	fs.Parse(args)
	store, report, err := control.Reopen(*stateDir)
	check(err)
	defer store.Close()
	printJSON(report)
	if len(report.Errors) > 0 {
		os.Exit(2)
	}
}
func health(args []string) {
	fs := flag.NewFlagSet("health", flag.ExitOnError)
	stateDir := fs.String("state", "./var", "state directory")
	id := fs.String("id", "", "function id")
	value := fs.String("value", "unhealthy", "health value")
	fs.Parse(args)
	store, err := state.Open(*stateDir)
	check(err)
	defer store.Close()
	service := control.Service{Store: store, Publisher: manifest.Publisher{Dir: filepath.Join(*stateDir, "cdi")}}
	result, err := service.SetHealth(*id, model.Health(*value))
	check(err)
	printJSON(result)
}
func release(args []string) {
	fs := flag.NewFlagSet("release", flag.ExitOnError)
	stateDir := fs.String("state", "./var", "state directory")
	id := fs.String("id", "", "allocation id")
	fs.Parse(args)
	if *id == "" {
		fatal("release requires -id")
	}
	store, err := state.Open(*stateDir)
	check(err)
	defer store.Close()
	service := control.Service{Store: store, Publisher: manifest.Publisher{Dir: filepath.Join(*stateDir, "cdi")}}
	result, err := service.Release(*id)
	check(err)
	printJSON(result)
}
func printJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	check(enc.Encode(v))
}
func check(err error) {
	if err != nil {
		fatal("%v", err)
	}
}
func fatal(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...); os.Exit(1) }
