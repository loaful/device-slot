package lendui

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
)

// assetManifest mirrors internal/lendui/assets/sources.json written by
// tests/screen-browser/scripts/build-embed.mjs.
type assetManifest struct {
	Generator string            `json:"generator"`
	Inputs    map[string]string `json:"inputs"`
	Outputs   map[string]string `json:"outputs"`
}

var requiredManifestInputs = []string{
	"tests/screen-browser/src/lang.ts",
	"tests/screen-browser/src/lend/api.ts",
	"tests/screen-browser/src/lend/app.ts",
	"tests/screen-browser/src/lend/copy.ts",
	"tests/screen-browser/src/lend/format.ts",
	"tests/screen-browser/src/lend/types.ts",
	"tests/screen-browser/src/lend/index.html",
	"tests/screen-browser/src/lend/app.css",
	"tests/screen-browser/src/ui/tokens.css",
	"tests/screen-browser/package.json",
	"tests/screen-browser/package-lock.json",
	"tests/screen-browser/scripts/build-embed.mjs",
}

var embeddedByOutput = map[string][]byte{
	"internal/lendui/assets/app.js":     embeddedAppJS,
	"internal/lendui/assets/index.html": embeddedIndexHTML,
	"internal/lendui/assets/app.css":    embeddedAppCSS,
	"internal/lendui/assets/tokens.css": embeddedTokensCSS,
}

func assetSHA256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func manifestDriftViolations(repoRoot string, embedded map[string][]byte) []string {
	var bad []string
	raw, err := os.ReadFile(filepath.Join(repoRoot, "internal", "lendui", "assets", "sources.json"))
	if err != nil {
		return []string{"read sources.json: " + err.Error()}
	}
	var m assetManifest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return []string{"decode sources.json: " + err.Error()}
	}
	for _, want := range requiredManifestInputs {
		if _, ok := m.Inputs[want]; !ok {
			bad = append(bad, "sources.json is missing required input "+want)
		}
	}
	check := func(kind, rel, want string) {
		b, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(rel)))
		if err != nil {
			bad = append(bad, kind+" "+rel+": "+err.Error())
			return
		}
		if got := assetSHA256Hex(b); got != want {
			bad = append(bad, kind+" "+rel+" drifted (sha256 "+got+", manifest "+want+")")
		}
	}
	for rel, want := range m.Inputs {
		check("input", rel, want)
	}
	for rel, want := range m.Outputs {
		check("output", rel, want)
	}
	for rel, b := range embedded {
		want, ok := m.Outputs[rel]
		if !ok {
			bad = append(bad, "sources.json is missing output "+rel)
			continue
		}
		if got := assetSHA256Hex(b); got != want {
			bad = append(bad, "embedded "+rel+" drifted (sha256 "+got+", manifest "+want+")")
		}
	}
	sort.Strings(bad)
	return bad
}

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("module root not found at %s: %v", root, err)
	}
	return root
}

func TestEmbeddedAssetsMatchSources(t *testing.T) {
	if bad := manifestDriftViolations(repoRoot(t), embeddedByOutput); len(bad) > 0 {
		t.Fatalf("embedded lend UI assets drifted from tests/screen-browser sources; run `cd tests/screen-browser && npm run build` and commit internal/lendui/assets:\n%s", strings.Join(bad, "\n"))
	}

	// Also verify HTTP static routes serve the exact embedded bytes.
	srv, err := Start(Config{
		Prompt: lend.ConsentPrompt{
			RID:               "0123456789abcdef0123456789abcdef",
			Broker:            "https://broker.example/slot",
			CallerFingerprint: "0123456789abcdef",
			CallerLabel:       "[UNVERIFIED REMOTE CALLER]",
			RequestedRights:   lend.RightsView,
			RequestedTTL:      5 * time.Minute,
			MaxGrantTTL:       5 * time.Minute,
			OfferExpiresAt:    time.Date(2026, 12, 8, 12, 5, 0, 0, time.UTC),
		},
		Now: func() time.Time { return time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	client := &http.Client{Timeout: 3 * time.Second}
	for urlPath, want := range map[string][]byte{
		"/":           embeddedIndexHTML,
		"/app.js":     embeddedAppJS,
		"/app.css":    embeddedAppCSS,
		"/tokens.css": embeddedTokensCSS,
	} {
		resp, err := client.Get(srv.Origin() + urlPath)
		if err != nil {
			t.Fatalf("GET %s: %v", urlPath, err)
		}
		got, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("read %s: %v", urlPath, err)
		}
		if resp.StatusCode != http.StatusOK || !bytes.Equal(got, want) {
			t.Fatalf("GET %s status=%d len=%d want len=%d", urlPath, resp.StatusCode, len(got), len(want))
		}
	}
}

func TestEmbeddedAssetsDriftCheckCatchesPlantedViolations(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "internal", "lendui", "assets", "sources.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m assetManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	plant := t.TempDir()
	copyRel := func(rel string) {
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(plant, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	copyRel("internal/lendui/assets/sources.json")
	for rel := range m.Inputs {
		copyRel(rel)
	}
	for rel := range m.Outputs {
		copyRel(rel)
	}
	if bad := manifestDriftViolations(plant, embeddedByOutput); len(bad) > 0 {
		t.Fatalf("pristine copy flagged:\n%s", strings.Join(bad, "\n"))
	}

	appendTo := func(rel, extra string) {
		p := filepath.Join(plant, filepath.FromSlash(rel))
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, append(b, extra...), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	appendTo("tests/screen-browser/src/lend/app.ts", "\n// edited without rebuilding\n")
	appendTo("tests/screen-browser/src/ui/tokens.css", "\n/* drifted token */\n")
	appendTo("internal/lendui/assets/index.html", "<!-- hand edit -->")
	stale := map[string][]byte{}
	for k, v := range embeddedByOutput {
		stale[k] = v
	}
	stale["internal/lendui/assets/tokens.css"] = []byte("/* stale */")

	bad := manifestDriftViolations(plant, stale)
	for _, want := range []string{
		"input tests/screen-browser/src/lend/app.ts drifted",
		"input tests/screen-browser/src/ui/tokens.css drifted",
		"output internal/lendui/assets/index.html drifted",
		"embedded internal/lendui/assets/tokens.css drifted",
	} {
		found := false
		for _, line := range bad {
			if strings.HasPrefix(line, want) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("planted drift %q not caught; got:\n%s", want, strings.Join(bad, "\n"))
		}
	}
}
