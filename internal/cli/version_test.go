package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/upgrade"
)

// releaseFeed serves GitHub's /releases/latest redirect for tag and counts hits.
func releaseFeed(t *testing.T, tag string, hits *atomic.Int32) *upgrade.Source {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/"+upgrade.Repo+"/releases/latest" {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, "/"+upgrade.Repo+"/releases/tag/"+tag, http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	return &upgrade.Source{Base: srv.URL, Client: srv.Client()}
}

func runWith(t *testing.T, argv0 string, args []string, p Process) (int, string, string) {
	t.Helper()
	var out, errBuf bytes.Buffer
	p.Argv0, p.Args = argv0, args
	p.Home, p.Cwd = "/nonexistent", t.TempDir()
	p.Now = func() time.Time { return time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC) }
	p.Streams = envelope.Streams{Out: &out, Err: &errBuf}
	code := Execute(BuildFor(ProgramFromArgv0(argv0)), p)
	return code, out.String(), errBuf.String()
}

func withVersion(t *testing.T, v string) {
	t.Helper()
	old := version
	version = v
	t.Cleanup(func() { version = old })
}

type versionDoc struct {
	OK       bool        `json:"ok"`
	Data     VersionInfo `json:"data"`
	Warnings []string    `json:"warnings"`
	Error    *struct {
		Code string `json:"code"`
	} `json:"error"`
}

func decodeVersion(t *testing.T, out string) versionDoc {
	t.Helper()
	var d versionDoc
	if err := json.Unmarshal([]byte(out), &d); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	return d
}

// TestVersionWithoutCheckMakesNoRequest pins the zero-I/O default: plain
// `version` must not touch the release feed or resolve the executable.
func TestVersionWithoutCheckMakesNoRequest(t *testing.T) {
	var hits atomic.Int32
	exeCalls := 0
	p := Process{
		Releases:   releaseFeed(t, "v9.9.9", &hits),
		Executable: func() (string, error) { exeCalls++; return "", nil },
	}
	code, out, errOut := runWith(t, "device-slot", []string{"version"}, p)
	d := decodeVersion(t, out)
	if code != 0 || errOut != "" || !d.OK || d.Data.Version == "" || d.Data.Check != nil {
		t.Fatalf("version: code=%d err=%q out=%s", code, errOut, out)
	}
	if strings.Contains(out, `"check"`) {
		t.Fatalf("plain version must not carry a check object: %s", out)
	}
	if hits.Load() != 0 || exeCalls != 0 {
		t.Fatalf("plain version made %d release requests and %d executable lookups", hits.Load(), exeCalls)
	}
}

func TestVersionCheckReportsUpdateAndInstallKind(t *testing.T) {
	root := t.TempDir()
	keg := filepath.Join(root, "Cellar", "device-slot", "0.1.0", "bin")
	if err := os.MkdirAll(keg, 0o755); err != nil {
		t.Fatal(err)
	}
	brewBin := filepath.Join(keg, "device-slot")
	standalone := filepath.Join(root, "device-slot")
	foldedBrew := filepath.Join(root, "x", "cellar", "Device-Slot", "0.1.0", "bin", "device-slot")
	if err := os.MkdirAll(filepath.Dir(foldedBrew), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{brewBin, standalone, foldedBrew} {
		if err := os.WriteFile(f, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, current, latest, exe string
		update, comparable         bool
		kind                       upgrade.InstallKind
		warn                       bool
	}{
		{"brew outdated", "v0.1.0", "v0.2.0", brewBin, true, true, upgrade.InstallHomebrew, false},
		{"standalone current", "v0.2.0", "v0.2.0", standalone, false, true, upgrade.InstallStandalone, false},
		{"describe build ahead", "v0.2.0-4-gabcdef0", "v0.2.0", standalone, false, true, upgrade.InstallStandalone, false},
		{"commit build", "36dddf0", "v0.2.0", standalone, false, false, upgrade.InstallStandalone, true},
		{"prerelease of a later line", "v0.3.0-rc1", "v0.2.0", standalone, false, true, upgrade.InstallStandalone, false},
		{"case-folded Cellar path", "v0.1.0", "v0.2.0", foldedBrew, true, true, upgrade.InstallHomebrew, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withVersion(t, tc.current)
			var hits atomic.Int32
			p := Process{
				Releases:   releaseFeed(t, tc.latest, &hits),
				Executable: func() (string, error) { return tc.exe, nil },
			}
			code, out, errOut := runWith(t, "device-slot", []string{"version", "--check"}, p)
			d := decodeVersion(t, out)
			if code != 0 || errOut != "" || !d.OK || d.Data.Check == nil {
				t.Fatalf("version --check: code=%d err=%q out=%s", code, errOut, out)
			}
			c := d.Data.Check
			if c.Latest != tc.latest || c.UpdateAvailable != tc.update || c.Comparable != tc.comparable {
				t.Fatalf("check = %+v", c)
			}
			if c.Install == nil || c.Install.Kind != tc.kind {
				t.Fatalf("install = %+v, want %s", c.Install, tc.kind)
			}
			if (c.NextAction == "device-slot upgrade") != tc.update {
				t.Fatalf("next_action = %q with update_available=%v", c.NextAction, tc.update)
			}
			if (len(d.Warnings) > 0) != tc.warn {
				t.Fatalf("warnings = %v", d.Warnings)
			}
			if hits.Load() != 1 {
				t.Fatalf("version --check made %d requests, want 1", hits.Load())
			}
		})
	}
}

func TestVersionCheckFailsWithReleaseUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "rate limited", http.StatusForbidden)
	}))
	defer srv.Close()
	p := Process{Releases: &upgrade.Source{Base: srv.URL, Client: srv.Client()}}
	code, out, errOut := runWith(t, "device-slot", []string{"version", "--check"}, p)
	d := decodeVersion(t, out)
	if code != 1 || errOut != "" || d.OK || d.Error == nil || d.Error.Code != string(envelope.CodeReleaseUnreachable) {
		t.Fatalf("want release_unreachable exit 1, got code=%d err=%q out=%s", code, errOut, out)
	}
}

// TestVersionCheckWithoutReleaseSourceNeverDialsOut keeps tests hermetic by
// construction: a Process without Releases cannot reach the real feed.
func TestVersionCheckWithoutReleaseSourceNeverDialsOut(t *testing.T) {
	code, out, _ := runWith(t, "device-slot", []string{"version", "--check"}, Process{})
	if d := decodeVersion(t, out); code != 1 || d.Error == nil || d.Error.Code != string(envelope.CodeInternal) {
		t.Fatalf("want internal error without a release source, got code=%d out=%s", code, out)
	}
}

func TestLegacyVersionHasNoCheckFlag(t *testing.T) {
	var hits atomic.Int32
	code, out, _ := runWith(t, "adb-slot", []string{"version", "--check"}, Process{Releases: releaseFeed(t, "v9.9.9", &hits)})
	if code != 2 || hits.Load() != 0 {
		t.Fatalf("adb-slot version --check must be a usage error with no request: code=%d hits=%d out=%s", code, hits.Load(), out)
	}
	code, out, _ = runWith(t, "adb-slot", []string{"schema", "version"}, Process{})
	if code != 0 || strings.Contains(out, `"check"`) {
		t.Fatalf("adb-slot schema version must not list --check: %s", out)
	}
	code, out, _ = runWith(t, "device-slot", []string{"schema", "version"}, Process{})
	if code != 0 || !strings.Contains(out, `"name":"check"`) {
		t.Fatalf("device-slot schema version must list --check: %s", out)
	}
}

func TestVersionCheckTextNeverCallsCommitBuildUpToDate(t *testing.T) {
	for _, tc := range []struct {
		check UpdateCheck
		want  string
	}{
		{UpdateCheck{Latest: "v0.2.0", UpdateAvailable: true, Comparable: true, NextAction: "device-slot upgrade"}, "update available; run `device-slot upgrade`"},
		{UpdateCheck{Latest: "v0.2.0", Comparable: true}, "(up to date)"},
		{UpdateCheck{Latest: "v0.2.0"}, "no release version to compare"},
	} {
		c := tc.check
		got := textVersion(VersionInfo{Name: "device-slot", Version: "x", Check: &c})
		if !strings.Contains(got, tc.want) {
			t.Errorf("text for %+v = %q, want %q", c, got, tc.want)
		}
	}
}
