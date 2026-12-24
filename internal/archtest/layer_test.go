package archtest

// v0.9.0 spec §4 Layer-2 seam: the session transport packages, and the
// negotiation layer internal/p2p reaches through internal/lend, never reach
// a platform driver (ADB, screen, iOS) through their non-test dependency
// closure on any shipped GOOS. Drivers plug in through internal/hostcap,
// and only the composition root (internal/cli) imports the Android driver.

import (
	"os/exec"
	"strings"
	"testing"
)

const modPath = "github.com/loaful/device-slot/"

// layer2Pkgs are the packages whose transitive closure must stay
// driver-free.
var layer2Pkgs = []string{"internal/session", "internal/tunnel", "internal/p2p", "internal/lend", "internal/hostcap", "internal/relayproto", "internal/route", "internal/roomroute", "internal/leaseconn"}

// driverPkgs are the platform driver packages Layer 2 may never reach.
var driverPkgs = []string{
	"internal/adb", "internal/adbproto", "internal/adbbridge", "internal/adbadapter",
	"internal/adbcap", "internal/androidhost", "internal/screen",
	"internal/ios", "internal/ioscap", "internal/ioshost",
	"internal/usbmux", "internal/wda",
}

func goListDeps(t *testing.T, root, goos string, pkgs ...string) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, p := range pkgs {
		cmd := exec.Command("go", "list", "-deps", "./"+p)
		cmd.Dir = root
		cmd.Env = append(cmd.Environ(), "GOOS="+goos, "CGO_ENABLED=0")
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go list -deps ./%s (GOOS=%s): %v\n%s", p, goos, err, b)
		}
		out[p] = strings.Fields(string(b))
	}
	return out
}

// layer2Violations returns "<start> reaches <driver>" for every driver
// package in the closure of each start package.
func layer2Violations(t *testing.T, root, goos string, starts []string) []string {
	t.Helper()
	var bad []string
	for start, deps := range goListDeps(t, root, goos, starts...) {
		for _, d := range deps {
			rel, ok := strings.CutPrefix(d, modPath)
			if !ok {
				continue
			}
			for _, drv := range driverPkgs {
				if rel == drv {
					bad = append(bad, start+" reaches "+rel+" (GOOS="+goos+")")
				}
			}
		}
	}
	return bad
}

func TestLayer2NeverReachesPlatformDrivers(t *testing.T) {
	root := moduleRoot(t)
	for _, goos := range []string{"darwin", "linux"} {
		for _, v := range layer2Violations(t, root, goos, layer2Pkgs) {
			t.Error(v)
		}
	}
}

func TestLayer2NeverReachesPlatformDriversCatchesPlantedViolations(t *testing.T) {
	root := moduleRoot(t)
	// internal/adbcap is a driver that legitimately reaches adbbridge: as a
	// start package the checker must flag it.
	bad := layer2Violations(t, root, "darwin", []string{"internal/adbcap"})
	found := false
	for _, v := range bad {
		if strings.Contains(v, "reaches internal/adbbridge") {
			found = true
		}
	}
	if !found {
		t.Fatalf("checker missed adbcap -> adbbridge: %v", bad)
	}
}

// TestHostcapImportsOnlyTransportTypes keeps the driver seam pure: hostcap
// imports nothing in the module but internal/session, internal/tunnel, and
// internal/envelope.
func TestHostcapImportsOnlyTransportTypes(t *testing.T) {
	root := moduleRoot(t)
	cmd := exec.Command("go", "list", "-f", `{{join .Imports "\n"}}`, "./internal/hostcap")
	cmd.Dir = root
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, b)
	}
	for _, imp := range strings.Fields(string(b)) {
		rel, ok := strings.CutPrefix(imp, modPath)
		if ok && rel != "internal/session" && rel != "internal/tunnel" && rel != "internal/envelope" {
			t.Errorf("internal/hostcap imports %s; only internal/session, internal/tunnel, and internal/envelope are allowed", rel)
		}
	}
}

// TestRouteHoldsNoSocketNoQUICNoSession keeps the route selector a state
// machine over an injected clock: everything it may import is listed here.
func TestRouteHoldsNoSocketNoQUICNoSession(t *testing.T) {
	cmd := exec.Command("go", "list", "-f", `{{join .Imports "\n"}}`, "./internal/route")
	cmd.Dir = moduleRoot(t)
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list ./internal/route: %v\n%s", err, b)
	}
	allowed := " crypto/aes crypto/cipher crypto/hkdf crypto/hmac crypto/sha256 encoding/binary errors hash slices sync time "
	for _, imp := range strings.Fields(string(b)) {
		if !strings.Contains(allowed, " "+imp+" ") {
			t.Errorf("internal/route imports %s", imp)
		}
	}
}

// TestLeaseTransportWiring: the composition root alone joins the lease
// transport to its routes, and only the transport itself speaks QUIC.
func TestLeaseTransportWiring(t *testing.T) {
	cmd := exec.Command("go", "list", "-f", `{{.ImportPath}} {{join .Imports " "}}`, "./...")
	cmd.Dir = moduleRoot(t)
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, b)
	}
	only := map[string]string{
		modPath + "internal/leaseconn": "internal/cli internal/leaseconn/leasetest",
		modPath + "internal/roomroute": "internal/cli internal/leaseconn/leasetest",
		"github.com/quic-go/quic-go":   "internal/leaseconn",
	}
	speaksQUIC := false
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		f := strings.Fields(line)
		rel := strings.TrimPrefix(f[0], modPath)
		for _, imp := range f[1:] {
			users, ok := only[imp]
			if ok && !strings.Contains(" "+users+" ", " "+rel+" ") {
				t.Errorf("%s imports %s; only %s may", rel, imp, users)
			}
			speaksQUIC = speaksQUIC || rel == "internal/leaseconn" && imp == "github.com/quic-go/quic-go"
		}
	}
	if !speaksQUIC {
		t.Error("internal/leaseconn does not import quic-go: the check looks at the wrong names")
	}
}

// TestAndroidHostImportedOnlyByCLI: the Android driver is wired only at the
// composition root (tests may import it).
func TestAndroidHostImportedOnlyByCLI(t *testing.T) {
	root := moduleRoot(t)
	cmd := exec.Command("go", "list", "-f", `{{.ImportPath}} {{join .Imports " "}}`, "./...")
	cmd.Dir = root
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, b)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		for _, imp := range f[1:] {
			if imp == modPath+"internal/androidhost" && f[0] != modPath+"internal/cli" {
				t.Errorf("%s imports internal/androidhost; only internal/cli may", f[0])
			}
		}
	}
}

// TestIOSHostImportedOnlyByCLI: the iOS driver is wired only at the
// composition root (tests may import it), mirroring TestAndroidHostImportedOnlyByCLI.
func TestIOSHostImportedOnlyByCLI(t *testing.T) {
	root := moduleRoot(t)
	cmd := exec.Command("go", "list", "-f", `{{.ImportPath}} {{join .Imports " "}}`, "./...")
	cmd.Dir = root
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, b)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		for _, imp := range f[1:] {
			if imp == modPath+"internal/ioshost" && f[0] != modPath+"internal/cli" {
				t.Errorf("%s imports internal/ioshost; only internal/cli may", f[0])
			}
		}
	}
}
