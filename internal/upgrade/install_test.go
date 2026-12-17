package upgrade_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/upgrade"
	"github.com/loaful/device-slot/internal/upgrade/upgradetest"
)

const (
	tag    = "v0.2.0"
	goos   = "linux"
	goarch = "arm64"
)

var pkg = strings.TrimSuffix(upgrade.AssetName(tag, goos, goarch), ".tar.gz")

func wantCode(t *testing.T, err error, code envelope.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("want %s, got success", code)
	}
	if got := envelope.As(err).Code; got != code {
		t.Fatalf("want %s, got %s: %v", code, got, err)
	}
}

// onlyWorkDirFiles fails when workDir's parent holds anything besides workDir.
func assertNothingOutside(t *testing.T, root, workDir string) {
	t.Helper()
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if p == root || p == workDir || strings.HasPrefix(p, workDir+string(os.PathSeparator)) {
			return nil
		}
		t.Errorf("file written outside the work dir: %s", p)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestDownloadVerifiesChecksumAndExtractsOnlyTheBinary(t *testing.T) {
	bin := upgradetest.ScriptReporting(tag)
	srv := upgradetest.Serve(t, upgradetest.Release{Tag: tag, GOOS: goos, GOARCH: goarch, Binary: bin})
	root := t.TempDir()
	work := filepath.Join(root, "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := srv.Source().Download(context.Background(), tag, goos, goarch, work)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(got)
	if err != nil || string(b) != bin {
		t.Fatalf("extracted %q (%v), want the tarball's device-slot", b, err)
	}
	if fi, _ := os.Stat(got); fi.Mode().Perm() != 0o755 {
		t.Fatalf("extracted mode %v, want 0755", fi.Mode().Perm())
	}
	if _, err := os.Lstat(filepath.Join(work, "README.md")); !os.IsNotExist(err) {
		t.Fatal("only the device-slot binary may be extracted")
	}
	assertNothingOutside(t, root, work)
}

func TestDownloadSkipsNonBinarySymlinkEntries(t *testing.T) {
	bin := upgradetest.ScriptReporting(tag)
	entries := append(upgradetest.DistEntries(tag, goos, goarch, bin), upgradetest.Entry{
		Name: pkg + "/extra-link",
		Link: "device-slot",
	})
	srv := upgradetest.Serve(t, upgradetest.Release{Tag: tag, GOOS: goos, GOARCH: goarch, Entries: entries})
	root := t.TempDir()
	work := filepath.Join(root, "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := srv.Source().Download(context.Background(), tag, goos, goarch, work)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(got)
	if err != nil || string(b) != bin {
		t.Fatalf("extracted %q (%v), want the tarball's device-slot", b, err)
	}
	if _, err := os.Lstat(filepath.Join(work, "extra-link")); !os.IsNotExist(err) {
		t.Fatal("synthetic symlink entry must not be extracted")
	}
	assertNothingOutside(t, root, work)
}

func TestDownloadRefusesTamperedOrIncompleteReleases(t *testing.T) {
	bin := upgradetest.ScriptReporting(tag)
	wrong := strings.Repeat("0", 64) + "  " + upgrade.AssetName(tag, goos, goarch) + "\n"
	otherPlatform := strings.Repeat("a", 64) + "  " + upgrade.AssetName(tag, "darwin", "amd64") + "\n"
	malformed := "xyz  " + upgrade.AssetName(tag, goos, goarch) + "\n"
	for name, tc := range map[string]struct {
		rel  upgradetest.Release
		code envelope.Code
	}{
		"checksum mismatch":     {upgradetest.Release{Sums: &wrong}, envelope.CodeReleaseVerificationFailed},
		"no entry for platform": {upgradetest.Release{Sums: &otherPlatform}, envelope.CodeReleaseVerificationFailed},
		"malformed digest":      {upgradetest.Release{Sums: &malformed}, envelope.CodeReleaseVerificationFailed},
		"parent traversal": {upgradetest.Release{Entries: []upgradetest.Entry{
			{Name: pkg + "/device-slot", Body: bin}, {Name: pkg + "/../../evil", Body: "x"},
		}}, envelope.CodeReleaseVerificationFailed},
		"absolute entry": {upgradetest.Release{Entries: []upgradetest.Entry{
			{Name: "/tmp/evil", Body: "x"}, {Name: pkg + "/device-slot", Body: bin},
		}}, envelope.CodeReleaseVerificationFailed},
		"foreign top-level dir": {upgradetest.Release{Entries: []upgradetest.Entry{
			{Name: "other/device-slot", Body: bin},
		}}, envelope.CodeReleaseVerificationFailed},
		"binary is a symlink": {upgradetest.Release{Entries: []upgradetest.Entry{
			{Name: pkg + "/device-slot", Link: "/bin/sh"},
		}}, envelope.CodeReleaseVerificationFailed},
		"binary missing": {upgradetest.Release{Entries: []upgradetest.Entry{
			{Name: pkg + "/README.md", Body: "x"},
		}}, envelope.CodeReleaseVerificationFailed},
		"binary twice": {upgradetest.Release{Entries: []upgradetest.Entry{
			{Name: pkg + "/device-slot", Body: bin}, {Name: pkg + "/./device-slot", Body: "evil"},
		}}, envelope.CodeReleaseVerificationFailed},
	} {
		t.Run(name, func(t *testing.T) {
			rel := tc.rel
			rel.Tag, rel.GOOS, rel.GOARCH, rel.Binary = tag, goos, goarch, bin
			srv := upgradetest.Serve(t, rel)
			root := t.TempDir()
			work := filepath.Join(root, "work")
			if err := os.Mkdir(work, 0o700); err != nil {
				t.Fatal(err)
			}
			_, err := srv.Source().Download(context.Background(), tag, goos, goarch, work)
			wantCode(t, err, tc.code)
			if _, err := os.Stat(filepath.Join(work, "device-slot.new")); !os.IsNotExist(err) {
				t.Fatalf("a refused release left an extracted binary behind")
			}
			assertNothingOutside(t, root, work)
		})
	}
}

func TestDownloadRejectsUnexpectedTagAndMissingAssets(t *testing.T) {
	srv := upgradetest.Serve(t, upgradetest.Release{Tag: tag, GOOS: goos, GOARCH: goarch, Binary: "x"})
	work := t.TempDir()
	_, err := srv.Source().Download(context.Background(), "v0.2.0/../x", goos, goarch, work)
	wantCode(t, err, envelope.CodeReleaseVerificationFailed)
	_, err = srv.Source().Download(context.Background(), "v0.3.0", goos, goarch, work)
	wantCode(t, err, envelope.CodeReleaseUnreachable)
}

func writeFile(t *testing.T, p, body string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func TestReplaceSwapsAtomicallyAndRollsBackOnFailedCheck(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "device-slot")
	writeFile(t, target, "old", 0o750)

	work := filepath.Join(dir, "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatal(err)
	}
	newBin := filepath.Join(work, "device-slot.new")
	writeFile(t, newBin, "new", 0o755)
	keep, err := upgrade.Replace(target, newBin, work, func(p string) error {
		b, _ := os.ReadFile(p)
		if string(b) != "new" {
			t.Fatalf("verify saw %q", b)
		}
		return nil
	})
	if err != nil || keep {
		t.Fatalf("Replace = %v, %v", keep, err)
	}
	if b, _ := os.ReadFile(target); string(b) != "new" {
		t.Fatalf("target holds %q after replace", b)
	}
	if fi, _ := os.Stat(target); fi.Mode().Perm() != 0o750 {
		t.Fatalf("target mode %v, want the previous 0750", fi.Mode().Perm())
	}

	// A failed post-swap check restores the previous binary.
	work2 := filepath.Join(dir, "work2")
	if err := os.Mkdir(work2, 0o700); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(work2, "device-slot.new")
	writeFile(t, bad, "broken", 0o755)
	keep, err = upgrade.Replace(target, bad, work2, func(string) error { return os.ErrInvalid })
	wantCode(t, err, envelope.CodeUpgradeFailed)
	if keep || !strings.Contains(err.Error(), "restored") {
		t.Fatalf("Replace = %v, %v; want a restored rollback", keep, err)
	}
	if b, _ := os.ReadFile(target); string(b) != "new" {
		t.Fatalf("rollback left %q in place, want the previous binary", b)
	}
}

func TestReplaceRefusesNonRegularTarget(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	writeFile(t, real, "old", 0o755)
	link := filepath.Join(dir, "device-slot")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	newBin := filepath.Join(dir, "new")
	writeFile(t, newBin, "new", 0o755)
	_, err := upgrade.Replace(link, newBin, dir, nil)
	wantCode(t, err, envelope.CodeUpgradeFailed)
	if b, _ := os.ReadFile(real); string(b) != "old" {
		t.Fatal("a refused replace changed the target")
	}
}

// TestDownloadRefusesHTTPSDowngradeRedirect: GitHub redirects release
// downloads to its object store; a redirect from https to http is refused.
func TestDownloadRefusesHTTPSDowngradeRedirect(t *testing.T) {
	plain := upgradetest.Serve(t, upgradetest.Release{Tag: tag, GOOS: goos, GOARCH: goarch, Binary: "x"})
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+r.URL.Path, http.StatusFound)
	}))
	defer tlsSrv.Close()
	src := upgrade.DefaultSource("device-slot/test")
	src.Base = tlsSrv.URL
	src.Client = tlsSrv.Client()
	_, err := src.Download(context.Background(), tag, goos, goarch, t.TempDir())
	wantCode(t, err, envelope.CodeReleaseUnreachable)
	if !strings.Contains(err.Error(), "refusing redirect") || plain.Downloads() != 0 {
		t.Fatalf("https->http redirect must be refused before any plain-http fetch: %v (plain hits %d)", err, plain.Downloads())
	}
}
