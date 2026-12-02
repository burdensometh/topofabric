// Command migrate converts a legacy v1 TopoFabric device snapshot into the
// generation-bearing v2 snapshot format, enriching the missing device-node
// numbers from the caller-supplied node directory. The publish is atomic and
// the command is safe to re-run after an interruption.
package main

import (
	"fmt"
	"os"

	"topofabric/internal/migration"
)

func main() {
	if err := migration.RunCLI(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "migrate:", err)
		os.Exit(1)
	}
}
