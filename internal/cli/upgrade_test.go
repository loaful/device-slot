package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/upgrade"
	"github.com/loaful/device-slot/internal/upgrade/upgradetest"
)

type upgradeDoc struct {
	OK       bool          `json:"ok"`
	Data     UpgradeReport `json:"data"`
	Warnings []string      `json:"warnings"`
	Error    *struct {
		Code       string            `json:"code"`
		Message    string            `json:"message"`
		NextAction string            `json:"next_action"`
		Details    map[string]string `json:"details"`
	} `json:"error"`
}

func decodeUpgrade(t *testing.T, out string) upgradeDoc {
	t.Helper()
	var d upgradeDoc
	if err := json.Unmarshal([]byte(out), &d); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	return d
}

func writeExec(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// standaloneInstall is a temp "device-slot" reporting v0.1.0, next to an
// adb-slot symlink as a release tarball installs it.
func standaloneInstall(t *testing.T) (dir, exe string) {
	t.Helper()
	dir = t.TempDir()
	exe = filepath.Join(dir, "device-slot")
	writeExec(t, exe, upgradetest.ScriptReporting("v0.1.0"))
	if err := os.Symlink("device-slot", filepath.Join(dir, "adb-slot")); err != nil {
		t.Fatal(err)
	}
	return dir, exe
}

func serveRelease(t *testing.T, tag, binary string) *upgradetest.Server {
	return upgradetest.Serve(t, upgradetest.Release{Tag: tag, GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, Binary: binary})
}

func upgradeProcess(srv *upgradetest.Server, exe string, env map[string]string) Process {
	return Process{
		Releases:   srv.Source(),
		Executable: func() (string, error) { return exe, nil },
		Getenv:     func(k string) string { return env[k] },
		Environ: func() []string {
			var out []string
			for k, v := range env {
				out = append(out, k+"="+v)
			}
			return out
		},
	}
}

func TestUpgradeCheckAndDryRunChangeNothing(t *testing.T) {
	withVersion(t, "v0.1.0")
	dir, exe := standaloneInstall(t)
	srv := serveRelease(t, "v0.2.0", upgradetest.ScriptReporting("v0.2.0"))
	for _, flag := range []string{"--check", "--dry-run"} {
		code, out, errOut := runWith(t, "device-slot", []string{"upgrade", flag}, upgradeProcess(srv, exe, nil))
		d := decodeUpgrade(t, out)
		if code != 0 || errOut != "" || !d.OK {
			t.Fatalf("upgrade %s: code=%d err=%q out=%s", flag, code, errOut, out)
		}
		r := d.Data
		if !r.DryRun || r.Changed || !r.UpdateAvailable || r.Latest != "v0.2.0" || r.Method != "replace" {
			t.Fatalf("upgrade %s report = %+v", flag, r)
		}
		wantAsset := upgrade.AssetName("v0.2.0", runtime.GOOS, runtime.GOARCH)
		if r.Asset != wantAsset || !strings.HasSuffix(r.AssetURL, "/releases/download/v0.2.0/"+wantAsset) || !strings.HasSuffix(r.ChecksumsURL, "/v0.2.0/SHA256SUMS") {
			t.Fatalf("upgrade %s plan = %+v", flag, r)
		}
	}
	if srv.Downloads() != 0 {
		t.Fatalf("--check/--dry-run downloaded %d release assets", srv.Downloads())
	}
	if got := readFile(t, exe); got != upgradetest.ScriptReporting("v0.1.0") {
		t.Fatal("--check/--dry-run changed the binary")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Fatalf("--check/--dry-run left files in the install dir: %v", entries)
	}
}

func TestUpgradeReplacesStandaloneBinaryAfterVerification(t *testing.T) {
	withVersion(t, "v0.1.0")
	dir, exe := standaloneInstall(t)
	newBin := upgradetest.ScriptReporting("v0.2.0")
	srv := serveRelease(t, "v0.2.0", newBin)
	code, out, errOut := runWith(t, "device-slot", []string{"upgrade"}, upgradeProcess(srv, exe, nil))
	d := decodeUpgrade(t, out)
	if code != 0 || errOut != "" || !d.OK || !d.Data.Changed || d.Data.Installed != "v0.2.0" || d.Data.DryRun {
		t.Fatalf("upgrade: code=%d err=%q out=%s", code, errOut, out)
	}
	if readFile(t, exe) != newBin {
		t.Fatal("the standalone binary was not replaced")
	}
	if fi, _ := os.Stat(exe); fi.Mode().Perm() != 0o755 {
		t.Fatalf("replaced binary mode %v", fi.Mode().Perm())
	}
	if target, err := os.Readlink(filepath.Join(dir, "adb-slot")); err != nil || target != "device-slot" {
		t.Fatalf("adb-slot symlink disturbed: %q %v", target, err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Fatalf("upgrade left work files behind: %v", entries)
	}

	// Rerunning on the latest release is a no-op that downloads nothing.
	withVersion(t, "v0.2.0")
	before := srv.Downloads()
	code, out, _ = runWith(t, "device-slot", []string{"upgrade"}, upgradeProcess(srv, exe, nil))
	if d := decodeUpgrade(t, out); code != 0 || d.Data.Changed || d.Data.UpdateAvailable || srv.Downloads() != before {
		t.Fatalf("upgrade on latest: code=%d out=%s downloads=%d", code, out, srv.Downloads()-before)
	}
}

// TestUpgradeReplacesCommitBuild: a build with no version order is not
// reported as outdated, but an explicit upgrade replaces it.
func TestUpgradeReplacesCommitBuild(t *testing.T) {
	withVersion(t, "36dddf0")
	_, exe := standaloneInstall(t)
	newBin := upgradetest.ScriptReporting("v0.2.0")
	srv := serveRelease(t, "v0.2.0", newBin)
	code, out, _ := runWith(t, "device-slot", []string{"upgrade", "--check"}, upgradeProcess(srv, exe, nil))
	if d := decodeUpgrade(t, out); code != 0 || d.Data.UpdateAvailable || d.Data.Comparable || len(d.Warnings) == 0 || d.Data.Changed {
		t.Fatalf("upgrade --check on a commit build: code=%d out=%s", code, out)
	}
	code, out, _ = runWith(t, "device-slot", []string{"upgrade"}, upgradeProcess(srv, exe, nil))
	if d := decodeUpgrade(t, out); code != 0 || !d.Data.Changed || d.Data.Installed != "v0.2.0" || readFile(t, exe) != newBin {
		t.Fatalf("upgrade on a commit build: code=%d out=%s", code, out)
	}
}

func TestUpgradeRefusesReleaseThatFailsVerification(t *testing.T) {
	withVersion(t, "v0.1.0")
	for name, tc := range map[string]struct {
		binary string
		sums   *string
		code   envelope.Code
	}{
		"checksum mismatch":            {upgradetest.ScriptReporting("v0.2.0"), ptr(strings.Repeat("0", 64) + "  " + upgrade.AssetName("v0.2.0", runtime.GOOS, runtime.GOARCH) + "\n"), envelope.CodeReleaseVerificationFailed},
		"binary reports wrong version": {upgradetest.ScriptReporting("v0.1.5"), nil, envelope.CodeReleaseVerificationFailed},
		"binary does not run":          {"#!/bin/sh\nexit 3\n", nil, envelope.CodeReleaseVerificationFailed},
	} {
		t.Run(name, func(t *testing.T) {
			dir, exe := standaloneInstall(t)
			srv := upgradetest.Serve(t, upgradetest.Release{Tag: "v0.2.0", GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, Binary: tc.binary, Sums: tc.sums})
			code, out, errOut := runWith(t, "device-slot", []string{"upgrade"}, upgradeProcess(srv, exe, nil))
			d := decodeUpgrade(t, out)
			if code != 1 || errOut != "" || d.OK || d.Error == nil || d.Error.Code != string(tc.code) {
				t.Fatalf("want %s exit 1, got code=%d err=%q out=%s", tc.code, code, errOut, out)
			}
			if readFile(t, exe) != upgradetest.ScriptReporting("v0.1.0") {
				t.Fatal("a refused release replaced the binary")
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 2 {
				t.Fatalf("a refused release left files behind: %v", entries)
			}
		})
	}
}

func ptr(s string) *string { return &s }

// homebrewInstall lays out <prefix>/bin/device-slot -> ../Cellar/device-slot/0.1.0/bin/device-slot.
func homebrewInstall(t *testing.T) (prefix, link, keg string) {
	t.Helper()
	prefix = t.TempDir()
	keg = filepath.Join(prefix, "Cellar", "device-slot", "0.1.0", "bin", "device-slot")
	writeExec(t, keg, upgradetest.ScriptReporting("v0.1.0"))
	link = filepath.Join(prefix, "bin", "device-slot")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../Cellar/device-slot/0.1.0/bin/device-slot", link); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(prefix, "opt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../Cellar/device-slot/0.1.0", filepath.Join(prefix, "opt", "device-slot")); err != nil {
		t.Fatal(err)
	}
	return prefix, link, keg
}

// fakeBrew writes a brew that, like `brew upgrade`, installs a v0.2.0 keg and
// repoints the formula's opt link and the prefix bin link, recording its args.
func fakeBrew(t *testing.T, prefix, link string) (toolDir, argsFile string) {
	t.Helper()
	toolDir = t.TempDir()
	argsFile = filepath.Join(toolDir, "brew-args")
	writeExec(t, filepath.Join(toolDir, "brew"), `#!/bin/sh
printf '%s ' "$@" > `+argsFile+`
mkdir -p `+prefix+`/Cellar/device-slot/0.2.0/bin
printf '%s\n' '#!/bin/sh' "printf '%s\\n' '{\"ok\":true,\"data\":{\"version\":\"v0.2.0\"}}'" > `+prefix+`/Cellar/device-slot/0.2.0/bin/device-slot
chmod 755 `+prefix+`/Cellar/device-slot/0.2.0/bin/device-slot
ln -sfn ../Cellar/device-slot/0.2.0/bin/device-slot `+link+`
ln -sfn ../Cellar/device-slot/0.2.0 `+prefix+`/opt/device-slot
echo "==> Upgrading loaful/tap/device-slot"
`)
	return toolDir, argsFile
}

func TestUpgradeDelegatesHomebrewInstallToBrew(t *testing.T) {
	withVersion(t, "v0.1.0")
	prefix, link, keg := homebrewInstall(t)
	srv := serveRelease(t, "v0.2.0", upgradetest.ScriptReporting("v0.2.0"))
	toolDir, argsFile := fakeBrew(t, prefix, link)
	env := map[string]string{"PATH": toolDir + ":/usr/bin:/bin"}

	code, out, _ := runWith(t, "device-slot", []string{"upgrade", "--dry-run"}, upgradeProcess(srv, link, env))
	if d := decodeUpgrade(t, out); code != 0 || d.Data.Method != "brew" || d.Data.Command != "brew upgrade loaful/tap/device-slot" || !d.Data.DryRun {
		t.Fatalf("homebrew dry run: code=%d out=%s", code, out)
	}
	if _, err := os.Stat(argsFile); !os.IsNotExist(err) {
		t.Fatal("--dry-run ran brew")
	}

	code, out, errOut := runWith(t, "device-slot", []string{"upgrade"}, upgradeProcess(srv, link, env))
	d := decodeUpgrade(t, out)
	if code != 0 || errOut != "" || !d.OK || !d.Data.Changed || d.Data.Installed != "v0.2.0" || !strings.Contains(d.Data.BrewOutput, "Upgrading") {
		t.Fatalf("homebrew upgrade: code=%d err=%q out=%s", code, errOut, out)
	}
	if got := strings.TrimSpace(readFile(t, argsFile)); got != "upgrade loaful/tap/device-slot" {
		t.Fatalf("brew args = %q", got)
	}
	if readFile(t, keg) != upgradetest.ScriptReporting("v0.1.0") {
		t.Fatal("device-slot wrote inside the Homebrew Cellar")
	}
	if srv.Downloads() != 0 {
		t.Fatalf("a Homebrew upgrade downloaded %d release assets itself", srv.Downloads())
	}
}

func TestUpgradeHomebrewWithoutBrewFailsWithNextAction(t *testing.T) {
	withVersion(t, "v0.1.0")
	_, link, keg := homebrewInstall(t)
	srv := serveRelease(t, "v0.2.0", upgradetest.ScriptReporting("v0.2.0"))
	failing := t.TempDir()
	writeExec(t, filepath.Join(failing, "brew"), "#!/bin/sh\necho 'Error: no tap' >&2\nexit 1\n")
	for name, path := range map[string]string{"brew missing": t.TempDir(), "brew fails": failing} {
		t.Run(name, func(t *testing.T) {
			code, out, errOut := runWith(t, "device-slot", []string{"upgrade"}, upgradeProcess(srv, link, map[string]string{"PATH": path}))
			d := decodeUpgrade(t, out)
			if code != 1 || errOut != "" || d.Error == nil || d.Error.Code != string(envelope.CodePackageManagerUnavailable) || d.Error.NextAction != "brew upgrade loaful/tap/device-slot" {
				t.Fatalf("want package_manager_unavailable with brew next_action, got code=%d err=%q out=%s", code, errOut, out)
			}
			if name == "brew fails" && !strings.Contains(d.Error.Details["brew_output"], "no tap") {
				t.Fatalf("brew output not carried in details: %s", out)
			}
			if readFile(t, keg) != upgradetest.ScriptReporting("v0.1.0") {
				t.Fatal("device-slot wrote inside the Homebrew Cellar")
			}
		})
	}
}

func TestUpgradeIsNativeOnly(t *testing.T) {
	code, out, _ := runWith(t, "adb-slot", []string{"upgrade", "--check"}, Process{})
	if code != 2 {
		t.Fatalf("adb-slot upgrade must be a usage error: code=%d out=%s", code, out)
	}
	if _, out, _ := runWith(t, "adb-slot", []string{"schema"}, Process{}); strings.Contains(out, `"upgrade"`) {
		t.Fatal("adb-slot schema lists upgrade")
	}
	code, out, _ = runWith(t, "device-slot", []string{"upgrade"}, Process{})
	if d := decodeUpgrade(t, out); code != 1 || d.Error == nil || d.Error.Code != string(envelope.CodeInternal) {
		t.Fatalf("upgrade without a release source must fail without dialing out: code=%d out=%s", code, out)
	}
}

// TestUpgradeHomebrewRunFromKegProbesTheOptLink: invoked by the keg's own
// path, the report still reads the version brew linked in (review S3-3).
func TestUpgradeHomebrewRunFromKegProbesTheOptLink(t *testing.T) {
	withVersion(t, "v0.1.0")
	prefix, link, keg := homebrewInstall(t)
	srv := serveRelease(t, "v0.2.0", upgradetest.ScriptReporting("v0.2.0"))
	toolDir, _ := fakeBrew(t, prefix, link)
	env := map[string]string{"PATH": toolDir + ":/usr/bin:/bin"}
	code, out, _ := runWith(t, "device-slot", []string{"upgrade"}, upgradeProcess(srv, keg, env))
	if d := decodeUpgrade(t, out); code != 0 || !d.Data.Changed || d.Data.Installed != "v0.2.0" {
		t.Fatalf("upgrade from the keg path: code=%d out=%s", code, out)
	}
}

// TestUpgradeHomebrewUnreadableResultIsIncomplete: when brew succeeds but no
// installed binary answers, the result is incomplete, not changed:false.
func TestUpgradeHomebrewUnreadableResultIsIncomplete(t *testing.T) {
	withVersion(t, "v0.1.0")
	prefix, link, keg := homebrewInstall(t)
	srv := serveRelease(t, "v0.2.0", upgradetest.ScriptReporting("v0.2.0"))
	toolDir := t.TempDir()
	// This brew removes the old keg and links nothing in its place.
	writeExec(t, filepath.Join(toolDir, "brew"), "#!/bin/sh\nrm -rf "+prefix+"/Cellar/device-slot/0.1.0 "+prefix+"/opt/device-slot "+link+"\n")
	code, out, _ := runWith(t, "device-slot", []string{"upgrade"}, upgradeProcess(srv, keg, map[string]string{"PATH": toolDir + ":/usr/bin:/bin"}))
	var doc struct {
		OK   bool `json:"ok"`
		Meta struct {
			Complete bool `json:"complete"`
		} `json:"meta"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	if code != 0 || !doc.OK || doc.Meta.Complete || len(doc.Warnings) == 0 {
		t.Fatalf("unreadable brew result must be ok but incomplete with a warning: code=%d out=%s", code, out)
	}
}

// TestUpgradeConcurrentRunIsRefused: a second upgrade of the same install dir
// fails with resource_locked and changes nothing (review S3-2).
func TestUpgradeConcurrentRunIsRefused(t *testing.T) {
	withVersion(t, "v0.1.0")
	dir, exe := standaloneInstall(t)
	srv := serveRelease(t, "v0.2.0", upgradetest.ScriptReporting("v0.2.0"))
	unlock, err := upgrade.LockDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	code, out, _ := runWith(t, "device-slot", []string{"upgrade"}, upgradeProcess(srv, exe, nil))
	d := decodeUpgrade(t, out)
	if code != 5 || d.Error == nil || d.Error.Code != string(envelope.CodeResourceLocked) {
		t.Fatalf("want resource_locked exit 5 while another upgrade holds the dir, got code=%d out=%s", code, out)
	}
	if readFile(t, exe) != upgradetest.ScriptReporting("v0.1.0") || srv.Downloads() != 0 {
		t.Fatal("a refused concurrent upgrade changed the binary or downloaded")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Fatalf("a refused concurrent upgrade left files behind: %v", entries)
	}
}

// TestUpgradeInterruptedDuringPostSwapCheckRollsBack: SIGTERM while the
// swapped-in binary is being verified kills that check, restores the previous
// binary, and reports the interruption instead of dying mid-swap (review S3-1).
func TestUpgradeInterruptedDuringPostSwapCheckRollsBack(t *testing.T) {
	withVersion(t, "v0.1.0")
	dir, exe := standaloneInstall(t)
	marks := t.TempDir()
	// First run (pre-swap smoke check) answers; the second (post-swap) marks
	// that it started and hangs until killed.
	newBin := "#!/bin/sh\nif [ -e " + marks + "/first ]; then : > " + marks + "/post-swap; exec sleep 30; fi\n: > " + marks + "/first\nprintf '%s\\n' '{\"ok\":true,\"data\":{\"version\":\"v0.2.0\"}}'\n"
	srv := serveRelease(t, "v0.2.0", newBin)
	// The test process itself receives SIGTERM: without the hold, the default
	// action would kill the whole test binary mid-swap. (No test in this
	// package runs in parallel, so nothing else sees the signal.)
	go func() {
		for i := 0; i < 400; i++ {
			if _, err := os.Stat(filepath.Join(marks, "post-swap")); err == nil {
				_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
	}()
	p := upgradeProcess(srv, exe, nil)
	start := time.Now()
	code, out, _ := runWith(t, "device-slot", []string{"upgrade"}, p)
	d := decodeUpgrade(t, out)
	if code != 1 || d.Error == nil || d.Error.Code != string(envelope.CodeUpgradeFailed) || !strings.Contains(d.Error.Message, "interrupted") || !strings.Contains(d.Error.Message, "restored") {
		t.Fatalf("want upgrade_failed naming the interruption and the restore, got code=%d out=%s", code, out)
	}
	if time.Since(start) > 20*time.Second {
		t.Fatalf("the interrupted check was not stopped promptly (%v)", time.Since(start))
	}
	if readFile(t, exe) != upgradetest.ScriptReporting("v0.1.0") {
		t.Fatal("the previous binary was not restored after the interruption")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Fatalf("an interrupted upgrade left files behind: %v", entries)
	}
}

// TestUpgradeRefusesStalePlan: when another upgrade replaces the binary while
// this one is planning, this one must not install its older plan over it
// (review S3-2).
func TestUpgradeRefusesStalePlan(t *testing.T) {
	withVersion(t, "v0.1.0")
	dir, exe := standaloneInstall(t)
	other := upgradetest.ScriptReporting("v0.3.0")
	srv := upgradetest.Serve(t, upgradetest.Release{
		Tag: "v0.2.0", GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, Binary: upgradetest.ScriptReporting("v0.2.0"),
		// Another upgrade publishes v0.3.0 by rename while this one waits on
		// the release lookup.
		OnLatest: func() {
			tmp := filepath.Join(dir, ".other")
			writeExec(t, tmp, other)
			if err := os.Rename(tmp, exe); err != nil {
				t.Error(err)
			}
		},
	})
	code, out, _ := runWith(t, "device-slot", []string{"upgrade"}, upgradeProcess(srv, exe, nil))
	d := decodeUpgrade(t, out)
	if code != 5 || d.Error == nil || d.Error.Code != string(envelope.CodeResourceLocked) {
		t.Fatalf("want resource_locked for a stale plan, got code=%d out=%s", code, out)
	}
	if readFile(t, exe) != other || srv.Downloads() != 0 {
		t.Fatalf("a stale plan overwrote the other upgrade's binary or downloaded (%d)", srv.Downloads())
	}
}

// TestUpgradeHomebrewWithoutOptLinkProbesPrefixBin: with no opt link, the
// active version is read through <prefix>/bin, never the old keg this process
// ran from (review S3-3).
func TestUpgradeHomebrewWithoutOptLinkProbesPrefixBin(t *testing.T) {
	withVersion(t, "v0.1.0")
	prefix, link, keg := homebrewInstall(t)
	srv := serveRelease(t, "v0.2.0", upgradetest.ScriptReporting("v0.2.0"))
	toolDir, _ := fakeBrew(t, prefix, link)
	if err := os.Remove(filepath.Join(prefix, "opt", "device-slot")); err != nil {
		t.Fatal(err)
	}
	// This brew installs v0.2.0 and repoints only the prefix bin link; opt
	// stays absent and the old keg stays readable.
	brew := readFile(t, filepath.Join(toolDir, "brew"))
	brew = strings.Replace(brew, "ln -sfn ../Cellar/device-slot/0.2.0 "+prefix+"/opt/device-slot\n", "", 1)
	writeExec(t, filepath.Join(toolDir, "brew"), brew)
	code, out, _ := runWith(t, "device-slot", []string{"upgrade"}, upgradeProcess(srv, keg, map[string]string{"PATH": toolDir + ":/usr/bin:/bin"}))
	if d := decodeUpgrade(t, out); code != 0 || !d.Data.Changed || d.Data.Installed != "v0.2.0" {
		t.Fatalf("want installed v0.2.0 read through prefix/bin, got code=%d out=%s", code, out)
	}
}

// TestUpgradeKeepsHigherPrereleaseWithBuildMetadata: a build ahead of the
// latest release, build metadata included, is not replaced (review S2-2).
func TestUpgradeKeepsHigherPrereleaseWithBuildMetadata(t *testing.T) {
	withVersion(t, "v0.2.0-beta-1+build.42")
	_, exe := standaloneInstall(t)
	srv := serveRelease(t, "v0.1.0", upgradetest.ScriptReporting("v0.1.0"))
	code, out, _ := runWith(t, "device-slot", []string{"upgrade"}, upgradeProcess(srv, exe, nil))
	if d := decodeUpgrade(t, out); code != 0 || d.Data.Changed || d.Data.UpdateAvailable || !d.Data.Comparable || srv.Downloads() != 0 {
		t.Fatalf("a newer prerelease must be kept: code=%d out=%s", code, out)
	}
	if readFile(t, exe) != upgradetest.ScriptReporting("v0.1.0") {
		t.Fatal("the binary changed")
	}
}
