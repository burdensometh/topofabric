package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"topofabric/internal/control"
	"topofabric/internal/discovery"
	"topofabric/internal/manifest"
	"topofabric/internal/model"
	"topofabric/internal/state"
)

func main() {
	if len(os.Args) < 2 {
		fatal("usage: topofabric <demo|inspect|health|replace|resume> [flags]")
	}
	switch os.Args[1] {
	case "demo":
		demo(os.Args[2:])
	case "inspect":
		inspect(os.Args[2:])
	case "health":
		health(os.Args[2:])
	case "replace":
		replaceCmd(os.Args[2:])
	case "resume":
		resumeCmd(os.Args[2:])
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

func replaceCmd(args []string) {
	fs := flag.NewFlagSet("replace", flag.ExitOnError)
	stateDir := fs.String("state", "./var", "state directory")
	allocationID := fs.String("allocation", "", "allocation id to replace a device in")
	victimID := fs.String("victim", "", "function id of the device to replace")
	incomingID := fs.String("incoming", "", "optional explicit replacement function id (auto-selected when empty)")
	replacementID := fs.String("replacement-id", "", "resume a specific replacement id")
	count := fs.Int("count", 0, "group size; 0 reuses the constraints stored with the allocation")
	sameNUMA := fs.Bool("same-numa", true, "require one NUMA node (used when --count is set)")
	sameIOMMU := fs.Bool("same-iommu", false, "require one IOMMU group with full closure (used when --count is set)")
	distinctPF := fs.Bool("distinct-pf", true, "require distinct physical functions (used when --count is set)")
	preferNUMA := fs.Int("prefer-numa", -1, "preferred NUMA node (-1 = no preference)")
	vendors := fs.String("allowed-vendors", "", "comma-separated allowed vendor ids")
	devices := fs.String("allowed-devices", "", "comma-separated allowed device ids")
	drivers := fs.String("allowed-drivers", "", "comma-separated allowed drivers")
	nodeAlias := fs.String("node-alias", "", "require this device alias")
	fs.Parse(args)
	if *allocationID == "" || *victimID == "" {
		fatal("replace requires --allocation and --victim")
	}
	store, err := state.Open(*stateDir)
	check(err)
	defer store.Close()
	service := control.Service{Store: store, Publisher: manifest.Publisher{Dir: filepath.Join(*stateDir, "cdi")}}
	req := model.Request{
		ID:                "replace-" + *allocationID,
		Count:             *count,
		RequireSameNUMA:   *sameNUMA,
		RequireSameIOMMU:  *sameIOMMU,
		RequireDistinctPF: *distinctPF,
		NodeAlias:         *nodeAlias,
		AllowedVendors:    splitCSV(*vendors),
		AllowedDevices:    splitCSV(*devices),
		AllowedDrivers:    splitCSV(*drivers),
	}
	if *preferNUMA >= 0 {
		n := *preferNUMA
		req.PreferredNUMA = &n
	}
	receipt, err := service.Replace(control.ReplaceRequest{
		AllocationID:  *allocationID,
		VictimID:      *victimID,
		IncomingID:    *incomingID,
		ReplacementID: *replacementID,
		Request:       req,
	})
	check(err)
	printJSON(receipt)
}

func resumeCmd(args []string) {
	fs := flag.NewFlagSet("resume", flag.ExitOnError)
	stateDir := fs.String("state", "./var", "state directory")
	fs.Parse(args)
	store, err := state.Open(*stateDir)
	check(err)
	defer store.Close()
	service := control.Service{Store: store, Publisher: manifest.Publisher{Dir: filepath.Join(*stateDir, "cdi")}}
	report := service.Recover()
	printJSON(report)
	if len(report.Failed) > 0 {
		os.Exit(2)
	}
}

func splitCSV(v string) []string {
	if v == "" {
		return nil
	}
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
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
