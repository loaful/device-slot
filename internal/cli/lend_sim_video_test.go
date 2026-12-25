package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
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
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/upgrade"
)

func tarGz(t *testing.T, files map[string]string) (archive []byte, digest string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(body))
	}
	_, _ = tw.Close(), gz.Close()
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

// `lend setup --ios` brings the pinned sim-video once: not without --ios, under
// --dry-run or with --wda-project, and nothing of an archive with another digest.
func TestLendSetupBringsSimVideo(t *testing.T) {
	if !strings.Contains(upgrade.PinnedSimVideoURL, "/"+ios.SimVideoVersion+"/") {
		t.Errorf("%s is not of %s", upgrade.PinnedSimVideoURL, ios.SimVideoVersion)
	}
	wda, wdaSum := tarGz(t, map[string]string{"WebDriverAgent-1/WebDriverAgent.xcodeproj/project.pbxproj": "// pbxproj"})
	idb, idbSum := tarGz(t, map[string]string{"./idb_companion": "companion", "./sim-video": "the encoder"})
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/idb.tar.gz" {
			hits.Add(1)
			_, _ = w.Write(idb)
			return
		}
		_, _ = w.Write(wda)
	}))
	defer srv.Close()

	stateDir, binDir := t.TempDir(), t.TempDir()
	xcodebuild := filepath.Join(t.TempDir(), "xcodebuild.log")
	writeFakeXcodebuild(t, binDir, xcodebuild)
	setup := func(digest string, args ...string) (lendSetupIOSWDA, *envelope.Error) {
		t.Helper()
		var out bytes.Buffer
		env := map[string]string{"DEVICE_SLOT_STATE_DIR": stateDir, "PATH": binDir + ":/usr/bin:/bin", "HOME": stateDir}
		Execute(BuildFor(registry.DefaultProgram), Process{
			Argv0: "device-slot", Args: append([]string{"--json", "lend", "setup"}, args...),
			Streams: envelope.Streams{In: strings.NewReader(""), Out: &out, Err: &bytes.Buffer{}},
			Getenv:  func(k string) string { return env[k] },
			Environ: func() []string { return []string{"PATH=" + env["PATH"], "HOME=" + stateDir} },
			Home:    stateDir, Cwd: stateDir, Now: time.Now,
			WDAFetch:      &upgrade.PinnedFetchConfig{URL: srv.URL + "/wda.tar.gz", ExpectedSHA256: wdaSum, Client: srv.Client()},
			SimVideoFetch: &upgrade.PinnedFetchConfig{URL: srv.URL + "/idb.tar.gz", ExpectedSHA256: digest, Client: srv.Client()},
		})
		var doc struct {
			Data  lendSetupOutput `json:"data"`
			Error *envelope.Error `json:"error"`
		}
		if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
			t.Fatalf("%v: %s", err, out.String())
		}
		if doc.Data.IOSWDA == nil {
			return lendSetupIOSWDA{}, doc.Error
		}
		return *doc.Data.IOSWDA, doc.Error
	}
	installed := filepath.Join(ios.SimVideoDir(stateDir), "sim-video")

	if _, err := setup(idbSum, "--broker", "https://relay.example.com/slot"); err != nil {
		t.Fatal(err)
	}
	if r, err := setup(idbSum, "--ios", "--dry-run"); err != nil || !r.SimVideo.WouldFetch || r.SimVideo.Path != "" {
		t.Fatalf("--dry-run: %+v, %v", r, err)
	}
	local := filepath.Join(t.TempDir(), "wda.tar.gz")
	if err := os.WriteFile(local, wda, 0o600); err != nil {
		t.Fatal(err)
	}
	if r, err := setup(idbSum, "--ios", "--wda-project", local); err != nil || r.SimVideo.Path != "" || !r.SimBuilt {
		t.Fatalf("--wda-project: %+v, %v", r, err)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("%d downloads that nobody asked for", n)
	}

	_ = os.Remove(xcodebuild)
	if _, err := setup(strings.Repeat("0", 64), "--ios"); err == nil || err.Code != envelope.CodeReleaseVerificationFailed {
		t.Fatalf("another digest: %v", err)
	}
	left, _ := filepath.Glob(filepath.Join(stateDir, "ios", "sim-video", "*"))
	hidden, _ := filepath.Glob(filepath.Join(stateDir, "ios", "sim-video", ".*"))
	if _, err := os.Stat(xcodebuild); len(left)+len(hidden) != 0 || err == nil {
		t.Fatalf("another digest left %v %v, built: %v", left, hidden, err == nil)
	}

	if r, err := setup(idbSum, "--ios"); err != nil || !r.SimVideo.Fetched || r.SimVideo.Path != installed {
		t.Fatalf("--ios: %+v, %v", r, err)
	}
	if b, err := os.ReadFile(installed); err != nil || string(b) != "the encoder" {
		t.Fatalf("installed %q, %v", b, err)
	}
	n := hits.Load()
	if r, err := setup(idbSum, "--ios"); err != nil || r.SimVideo.Fetched || r.SimVideo.Path != installed || hits.Load() != n {
		t.Fatalf("the second --ios: %+v, %v, %d downloads", r, err, hits.Load()-n)
	}
}
