// Command margit prints its version.
// Commands are added as features land.
package main

import (
	"fmt"
	"os"
	"runtime/debug"
)

func main() {
	version := "unknown"
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		version = info.Main.Version
	}
	if _, err := fmt.Fprintln(os.Stdout, "margit", version); err != nil {
		os.Exit(1)
	}
}
