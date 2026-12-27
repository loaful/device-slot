package upgrade

import (
	"cmp"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/loaful/device-slot/internal/envelope"
)

func TestParseVersionAndNewer(t *testing.T) {
	for _, tc := range []struct {
		current, latest  string
		newer, comparble bool
	}{
		{"v0.1.0", "v0.2.0", true, true},
		{"v0.2.0", "v0.2.0", false, true},
		{"0.2.0", "v0.2.0", false, true},
		{"v0.3.0", "v0.2.0", false, true},
		{"v0.1.9", "v0.1.10", true, true},
		// A git-describe build is newer than its tag, older than the next one.
		{"v0.2.0-3-g36dddf0", "v0.2.0", false, true},
		{"v0.2.0-3-g36dddf0", "v0.2.1", true, true},
		// Prereleases sort below their release and above the previous one.
		{"v0.2.0-rc1", "v0.2.0", true, true},
		{"v0.2.0-rc1", "v0.1.0", false, true},
		{"0.1.0-dev", "v0.1.0", true, true},
		{"v0.2.0-rc1-2-gabcdef0", "v0.2.0", true, true},
		// SemVer prerelease labels may contain hyphens.
		{"v0.2.0-beta-1", "v0.1.0", false, true},
		{"v0.2.0-beta-1", "v0.2.0", true, true},
		{"v0.2.0-beta-1-3-gabcdef0", "v0.1.0", false, true},
		// Build metadata is ignored for order.
		{"v0.2.0-beta-1+build.42", "v0.1.0", false, true},
		{"v0.1.0+build.7", "v0.2.0", true, true},
		{"v0.2.0+bad meta", "v0.1.0", false, false},
		// A bare commit hash has no order: never reported as newer.
		{"36dddf0", "v0.1.0", false, false},
		// An unusable latest never suggests an update.
		{"v0.1.0", "latest", false, false},
	} {
		newer, comparable := Newer(tc.current, tc.latest)
		if newer != tc.newer || comparable != tc.comparble {
			t.Errorf("Newer(%q, %q) = %v, %v; want %v, %v", tc.current, tc.latest, newer, comparable, tc.newer, tc.comparble)
		}
	}
}

// TestCompareOrdersPrereleases walks one X.Y.Z from its oldest prerelease to
// the release; every version is older than each one after it.
func TestCompareOrdersPrereleases(t *testing.T) {
	order := []string{
		"v3.0.0-1", "v3.0.0-2", "v3.0.0-10",
		"v3.0.0-alpha", "v3.0.0-alpha.1", "v3.0.0-alpha.beta", "v3.0.0-beta.2",
		"v3.0.0-rc.1", "v3.0.0-rc.2", "v3.0.0-rc.2-3-gabcdef0", "v3.0.0-rc.10",
		"v3.0.0-rc.99999999999999999999", "v3.0.0-rc.100000000000000000000",
		"v3.0.0",
	}
	for i, older := range order {
		for j, newer := range order {
			a, okA := ParseVersion(older)
			b, okB := ParseVersion(newer)
			if !okA || !okB {
				t.Fatalf("ParseVersion(%q), ParseVersion(%q) = %v, %v", older, newer, okA, okB)
			}
			if got, want := cmp.Compare(Compare(a, b), 0), cmp.Compare(i, j); got != want {
				t.Errorf("Compare(%q, %q) = %d, want %d", older, newer, got, want)
			}
		}
	}
}

func TestDetectInstallHomebrewCellarAndStandalone(t *testing.T) {
	root := t.TempDir()
	keg := filepath.Join(root, "Cellar", "device-slot", "0.1.0", "bin")
	if err := os.MkdirAll(keg, 0o755); err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(keg, "device-slot")
	if err := os.WriteFile(real, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "bin", "device-slot")
	if err := os.Symlink(filepath.Join("..", "Cellar", "device-slot", "0.1.0", "bin", "device-slot"), link); err != nil {
		t.Fatal(err)
	}
	inst, err := DetectInstall(link)
	if err != nil {
		t.Fatal(err)
	}
	wantReal, _ := filepath.EvalSymlinks(real)
	if inst.Kind != InstallHomebrew || inst.Path != wantReal {
		t.Fatalf("symlinked Cellar binary: got %+v, want homebrew at %s", inst, wantReal)
	}

	// A case-insensitive volume reaches the same keg as cellar/DEVICE-SLOT.
	folded := filepath.Join(root, "other", "cellar", "DEVICE-SLOT", "0.1.0", "bin", "device-slot")
	if err := os.MkdirAll(filepath.Dir(folded), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(folded, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if inst, err := DetectInstall(folded); err != nil || inst.Kind != InstallHomebrew {
		t.Fatalf("case-folded Cellar path: got %+v, %v; want homebrew", inst, err)
	}

	standalone := filepath.Join(root, "opt", "Cellar-tools", "device-slot")
	if err := os.MkdirAll(filepath.Dir(standalone), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(standalone, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if inst, err := DetectInstall(standalone); err != nil || inst.Kind != InstallStandalone {
		t.Fatalf("standalone binary: got %+v, %v", inst, err)
	}
	if _, err := DetectInstall(filepath.Join(root, "missing")); err == nil {
		t.Fatal("a missing executable must fail")
	}
}

func TestLatestReadsTagFromRedirectAndRejectsBadResponses(t *testing.T) {
	var status int
	var location string
	var gotUA, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA, gotPath = r.Header.Get("User-Agent"), r.URL.Path
		if location != "" {
			w.Header().Set("Location", location)
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	src := &Source{Base: srv.URL, Client: srv.Client(), UserAgent: "device-slot/test"}

	status, location = http.StatusFound, srv.URL+"/"+Repo+"/releases/tag/v0.2.0"
	tag, err := src.Latest(context.Background())
	if err != nil || tag != "v0.2.0" {
		t.Fatalf("Latest = %q, %v", tag, err)
	}
	if gotUA != "device-slot/test" || gotPath != "/"+Repo+"/releases/latest" {
		t.Fatalf("request UA=%q path=%q", gotUA, gotPath)
	}
	// A relative Location (as some proxies send) resolves against the request.
	status, location = http.StatusFound, "/"+Repo+"/releases/tag/v0.3.1"
	if tag, err := src.Latest(context.Background()); err != nil || tag != "v0.3.1" {
		t.Fatalf("relative Location: Latest = %q, %v", tag, err)
	}

	for name, tc := range map[string]struct {
		status   int
		location string
	}{
		"rate limited":         {http.StatusForbidden, ""},
		"not found":            {http.StatusNotFound, ""},
		"no redirect":          {http.StatusOK, ""},
		"no release published": {http.StatusFound, "/" + Repo + "/releases"},
		"other repo":           {http.StatusFound, "/someone/else/releases/tag/v9.9.9"},
		"tag injected":         {http.StatusFound, "/" + Repo + "/releases/tag/v1.0.0%2F..%2F..%2Fevil"},
		"prerelease tag":       {http.StatusFound, "/" + Repo + "/releases/tag/v1.0.0-rc1"},
	} {
		status, location = tc.status, tc.location
		_, err := src.Latest(context.Background())
		if e := envelope.As(err); err == nil || e.Code != envelope.CodeReleaseUnreachable {
			t.Errorf("%s: want release_unreachable, got %v", name, err)
		}
	}
}
