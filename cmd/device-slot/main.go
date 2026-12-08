// Command device-slot leases local and remote mobile devices (Android and iOS)
// with per-slot fencing and adb-slot compatibility. Everything lives under
// internal/; see internal/cli.
package main

import (
	"os"

	_ "github.com/loaful/device-slot/internal/envscrub"

	"github.com/loaful/device-slot/internal/cli"
)

func main() { os.Exit(cli.Main()) }
