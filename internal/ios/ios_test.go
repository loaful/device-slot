package ios

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/device-slot/internal/envelope"
)

func writeFakeXcrun(t *testing.T, dir, body string) string {
	t.Helper()
	p := filepath.Join(dir, "xcrun")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFindXcrunAndResolveDeviceSet(t *testing.T) {
	binDir := t.TempDir()
	fakeXcrun := writeFakeXcrun(t, binDir, "exit 0\n")

	r := Runner{}
	got, err := r.FindXcrun(func(k string) string {
		if k == "PATH" {
			return binDir
		}
		return ""
	})
	if err != nil || got != fakeXcrun {
		t.Fatalf("FindXcrun = (%q, %v), want %q", got, err, fakeXcrun)
	}

	if _, err := r.FindXcrun(func(string) string { return "" }); !errors.Is(err, ErrXcrunNotFound) {
		t.Fatalf("missing xcrun err = %v, want ErrXcrunNotFound", err)
	}

	home := filepath.Join(t.TempDir(), "home")
	cwd := filepath.Join(t.TempDir(), "work")
	// Default falls back to ~/Library/Developer/CoreSimulator/Devices
	defSet, err := ResolveDeviceSet("", nil, home, cwd)
	if err != nil || defSet != filepath.Join(home, "Library", "Developer", "CoreSimulator", "Devices") {
		t.Fatalf("default device set = (%q, %v)", defSet, err)
	}
	// Env override expands ~
	envSet, err := ResolveDeviceSet("", func(k string) string {
		if k == "DEVICE_SLOT_SIMULATOR_SET" {
			return "~/custom-sets/s1"
		}
		return ""
	}, home, cwd)
	if err != nil || envSet != filepath.Join(home, "custom-sets", "s1") {
		t.Fatalf("env device set = (%q, %v)", envSet, err)
	}
	// Explicit flag wins over env and resolves relative path against cwd.
	flagSet, err := ResolveDeviceSet("sets/local", func(k string) string {
		if k == "DEVICE_SLOT_SIMULATOR_SET" {
			return "/ignored"
		}
		return ""
	}, home, cwd)
	if err != nil || flagSet != filepath.Join(cwd, "sets", "local") {
		t.Fatalf("flag device set = (%q, %v)", flagSet, err)
	}
	// Invalid env value (leading '-') fails closed with invalid_input.
	if _, err := ResolveDeviceSet("", func(k string) string {
		if k == "DEVICE_SLOT_SIMULATOR_SET" {
			return "-bad"
		}
		return ""
	}, home, cwd); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("invalid env device set got %v, want invalid_input", err)
	}
	// Trailing boundary whitespace in a real path is preserved; whitespace-only fails closed.
	spaced := filepath.Join(cwd, "pool ")
	gotSpaced, err := ResolveDeviceSet(spaced, nil, home, cwd)
	if err != nil || gotSpaced != spaced {
		t.Fatalf("trailing-space device set = (%q, %v), want %q", gotSpaced, err, spaced)
	}
	if _, err := ResolveDeviceSet("   ", nil, home, cwd); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("whitespace-only device set got %v, want invalid_input", err)
	}
}

func TestRunnerListSimulatorsAndDevicectlExactCommandsAndParsing(t *testing.T) {
	tmp := t.TempDir()
	argsLog := filepath.Join(tmp, "xcrun-args.log")
	simSet := filepath.Join(tmp, "sim set with spaces")

	simJSON := `{
  "runtimes": [
    {"identifier": "com.apple.CoreSimulator.SimRuntime.iOS-27-0", "platform": "iOS", "name": "iOS 27.0"},
    {"identifier": "com.apple.CoreSimulator.SimRuntime.watchOS-12-0", "platform": "watchOS", "name": "watchOS 12.0"}
  ],
  "devices": {
    "com.apple.CoreSimulator.SimRuntime.iOS-27-0": [
      {
        "udid": "589C0CBE-9DBE-4537-8961-C899FAAAF66C",
        "name": "iPhone 17 Pro",
        "state": "Booted",
        "isAvailable": true,
        "deviceTypeIdentifier": "com.apple.CoreSimulator.SimDeviceType.iPhone-17-Pro",
        "dataPath": "/tmp/sim/589C0CBE-9DBE-4537-8961-C899FAAAF66C/data"
      },
      {
        "udid": "7535918F-455F-4792-B342-23A97286BC35",
        "name": "iPad Pro 11-inch",
        "state": "Shutdown",
        "isAvailable": true,
        "deviceTypeIdentifier": "com.apple.CoreSimulator.SimDeviceType.iPad-Pro-11-inch"
      },
      {
        "udid": "booted",
        "name": "Should Be Rejected",
        "state": "Booted",
        "isAvailable": true
      }
    ],
    "com.apple.CoreSimulator.SimRuntime.watchOS-12-0": [
      {
        "udid": "WATCH-SIM-1111",
        "name": "Apple Watch Series 10",
        "state": "Booted",
        "isAvailable": true
      }
    ]
  }
}`

	devicectlJSON := `{
  "info": {"outcome": "success", "jsonVersion": 4, "version": "636.3"},
  "result": {
    "devices": [
      {
        "identifier": "F1C710A1-81F7-4BAA-8F11-102030405060",
        "connectionProperties": {"pairingState": "paired", "tunnelState": "connected", "transportType": "wired"},
        "deviceProperties": {"name": "Lab iPhone", "developerModeStatus": "enabled"},
        "hardwareProperties": {"deviceType": "iPhone", "marketingName": "Example iPhone", "platform": "iOS", "productType": "iPhone99,1", "reality": "physical", "udid": "00008140-0011223344556677"}
      },
      {
        "identifier": "589C0CBE-9DBE-4537-8961-C899FAAAF66C",
        "connectionProperties": {"pairingState": "paired", "transportType": "sameMachine"},
        "deviceProperties": {"name": "iPhone 17 Pro"},
        "hardwareProperties": {"deviceType": "iPhone", "platform": "iOS", "reality": "simulated", "udid": "589C0CBE-9DBE-4537-8961-C899FAAAF66C"}
      },
      {
        "identifier": "ABE00892-1A48-4928-9A24-607080901020",
        "connectionProperties": {"pairingState": "paired", "tunnelState": "unavailable"},
        "deviceProperties": {"name": "Watch", "developerModeStatus": "disabled"},
        "hardwareProperties": {"deviceType": "appleWatch", "platform": "watchOS", "reality": "physical", "udid": "00008310-0077665544332211"}
      },
      {
        "identifier": "E9A1B2C3-1111-2222-3333-444455556666",
        "connectionProperties": {"pairingState": "unpaired", "tunnelState": "unavailable"},
        "deviceProperties": {"name": "Unpaired iPad"},
        "hardwareProperties": {"deviceType": "iPad", "marketingName": "iPad Air", "platform": "iPadOS", "reality": "physical", "udid": "00009999-0001"}
      }
    ]
  }
}`

	simFile := filepath.Join(tmp, "sim.json")
	dcFile := filepath.Join(tmp, "dc.json")
	if err := os.WriteFile(simFile, []byte(simJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dcFile, []byte(devicectlJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	fakeXcrun := writeFakeXcrun(t, tmp, fmt.Sprintf(`
{
  printf 'argc=%%s' "$#"
  for a in "$@"; do
    printf '|%%s' "$a"
  done
  printf '\n'
} >> %q
case "$1" in
  simctl)
    cat %q
    exit 0
    ;;
  devicectl)
    printf 'Name  Identifier  State\n' >&2
    printf 'Lab iPhone  F1C710A1-81F7-4BAA-8F11-102030405060  connected\n' >&2
    cat %q
    exit 0
    ;;
esac
exit 1
`, argsLog, simFile, dcFile))

	r := Runner{Environ: []string{"PATH=" + tmp + ":/usr/bin:/bin"}}
	sims, err := r.ListSimulators(context.Background(), fakeXcrun, simSet)
	if err != nil {
		t.Fatalf("ListSimulators failed: %v", err)
	}
	if len(sims) != 2 {
		t.Fatalf("sims len = %d (%+v), want 2 (excluding watchOS and booted)", len(sims), sims)
	}
	s1 := sims["589C0CBE-9DBE-4537-8961-C899FAAAF66C"]
	if s1.DeviceSet != simSet || SimulatorRole(s1) != "phone" {
		t.Fatalf("sim1 = %+v", s1)
	}
	if ok, st, abs := SimulatorOnlineState(s1); !ok || st != "booted" || abs != "" {
		t.Fatalf("sim1 state = (%v, %q, %q), want (true, booted, '')", ok, st, abs)
	}
	s2 := sims["7535918F-455F-4792-B342-23A97286BC35"]
	if SimulatorRole(s2) != "tablet" {
		t.Fatalf("sim2 role = %q, want tablet", SimulatorRole(s2))
	}
	if ok, st, abs := SimulatorOnlineState(s2); ok || st != "shutdown" || abs != "shutdown" {
		t.Fatalf("sim2 state = (%v, %q, %q), want (false, shutdown, shutdown)", ok, st, abs)
	}

	devs, err := r.ListPhysicalDevices(context.Background(), fakeXcrun)
	if err != nil {
		t.Fatalf("ListPhysicalDevices failed: %v", err)
	}
	if len(devs) != 2 {
		t.Fatalf("physical devs len = %d (%+v), want 2 (excluding simulated and watchOS)", len(devs), devs)
	}
	d1 := devs["F1C710A1-81F7-4BAA-8F11-102030405060"]
	if d1.UDID != "00008140-0011223344556677" || PhysicalLabel(d1) != "Lab iPhone (Example iPhone)" {
		t.Fatalf("dev1 = %+v", d1)
	}
	if ok, st, abs := PhysicalOnlineState(d1); !ok || st != "connected" || abs != "" {
		t.Fatalf("dev1 state = (%v, %q, %q)", ok, st, abs)
	}
	d2 := devs["E9A1B2C3-1111-2222-3333-444455556666"]
	if ok, st, abs := PhysicalOnlineState(d2); ok || st != "unpaired" || abs != "unpaired" {
		t.Fatalf("dev2 state = (%v, %q, %q), want unpaired", ok, st, abs)
	}

	logged, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(logged)), "\n")
	wantLines := []string{
		"argc=5|simctl|--set|" + simSet + "|list|-j",
		"argc=7|devicectl|list|devices|--json-output|-|--timeout|5",
	}
	if len(lines) != len(wantLines) || lines[0] != wantLines[0] || lines[1] != wantLines[1] {
		t.Fatalf("xcrun argv log = %q, want %q", lines, wantLines)
	}
}

func TestPhysicalAndSimulatorStateMatrix(t *testing.T) {
	// Wired paired iPhone with disconnected on-demand tunnel is available/online.
	wired := PhysicalDeviceInfo{Identifier: "ID-1", PairingState: "paired", TunnelState: "disconnected", TransportType: "wired", DeveloperMode: "enabled"}
	if ok, st, abs := PhysicalOnlineState(wired); !ok || st != "available" || abs != "" {
		t.Fatalf("wired available = (%v, %q, %q)", ok, st, abs)
	}
	// Developer Mode disabled -> unauthorized.
	noDevMode := PhysicalDeviceInfo{Identifier: "ID-2", PairingState: "paired", TunnelState: "connected", DeveloperMode: "disabled"}
	if ok, st, abs := PhysicalOnlineState(noDevMode); ok || st != "unauthorized" || abs != "unauthorized" {
		t.Fatalf("disabled dev mode = (%v, %q, %q)", ok, st, abs)
	}
	// Unplugged paired iPhone (tunnel unavailable) -> offline.
	unplugged := PhysicalDeviceInfo{Identifier: "ID-3", PairingState: "paired", TunnelState: "unavailable"}
	if ok, st, abs := PhysicalOnlineState(unplugged); ok || st != "unavailable" || abs != "offline" {
		t.Fatalf("unplugged = (%v, %q, %q)", ok, st, abs)
	}
	// Booting simulator -> absent: booting.
	booting := SimulatorInfo{UDID: "SIM-1", Available: true, State: "Booting"}
	if ok, st, abs := SimulatorOnlineState(booting); ok || st != "booting" || abs != "booting" {
		t.Fatalf("booting sim = (%v, %q, %q)", ok, st, abs)
	}
	// Unavailable simulator -> absent: offline.
	unavail := SimulatorInfo{UDID: "SIM-2", Available: false, State: "Shutdown"}
	if ok, st, abs := SimulatorOnlineState(unavail); ok || st != "unavailable" || abs != "offline" {
		t.Fatalf("unavailable sim = (%v, %q, %q)", ok, st, abs)
	}
}
