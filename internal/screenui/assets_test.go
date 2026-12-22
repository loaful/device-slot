package screenui

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// assetManifest mirrors internal/screenui/assets/sources.json written by
// tests/screen-browser/scripts/build-embed.mjs.
type assetManifest struct {
	Generator string            `json:"generator"`
	Inputs    map[string]string `json:"inputs"`
	Outputs   map[string]string `json:"outputs"`
}

// requiredManifestInputs are the single frontend sources the embedded bundle
// must be built from (no parallel implementation).
var requiredManifestInputs = []string{
	"tests/screen-browser/src/consumer.ts",
	"tests/screen-browser/src/decoder.ts",
	"tests/screen-browser/src/mjpeg_decoder.ts",
	"tests/screen-browser/src/wire.ts",
	"tests/screen-browser/src/lang.ts",
	"tests/screen-browser/src/shell.ts",
	"tests/screen-browser/src/ui/main.ts",
	"tests/screen-browser/src/ui/model.ts",
	"tests/screen-browser/src/ui/copy.ts",
	"tests/screen-browser/src/ui/page.ts",
	"tests/screen-browser/src/ui/session.ts",
	"tests/screen-browser/src/ui/index.html",
	"tests/screen-browser/src/ui/app.css",
	"tests/screen-browser/src/ui/tokens.css",
	"tests/screen-browser/package.json",
	"tests/screen-browser/package-lock.json",
	"tests/screen-browser/scripts/build-embed.mjs",
}

var embeddedByOutput = map[string][]byte{
	"internal/screenui/assets/app.js":     embeddedAppJS,
	"internal/screenui/assets/index.html": embeddedIndexHTML,
	"internal/screenui/assets/app.css":    embeddedAppCSS,
	"internal/screenui/assets/tokens.css": embeddedTokensCSS,
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// manifestDriftViolations checks, without Node, that the committed embedded
// assets were built from the current TypeScript/HTML/CSS sources: every
// recorded input and output digest must match the files under repoRoot, and
// every embedded byte slice must match its recorded output digest.
func manifestDriftViolations(repoRoot string, embedded map[string][]byte) []string {
	var bad []string
	raw, err := os.ReadFile(filepath.Join(repoRoot, "internal", "screenui", "assets", "sources.json"))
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
		if got := sha256Hex(b); got != want {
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
		if got := sha256Hex(b); got != want {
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
		t.Fatalf("embedded screen UI assets drifted from tests/screen-browser sources; run `cd tests/screen-browser && npm ci && npm run build` and commit internal/screenui/assets:\n%s", strings.Join(bad, "\n"))
	}
}

// TestEmbeddedAssetsDriftCheckCatchesPlantedViolations proves the drift check
// can fail: a copied tree with one edited source, one edited output, and one
// stale embedded slice must each be reported.
func TestEmbeddedAssetsDriftCheckCatchesPlantedViolations(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "internal", "screenui", "assets", "sources.json"))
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
	copyRel("internal/screenui/assets/sources.json")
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
	appendTo("tests/screen-browser/src/consumer.ts", "\n// edited without rebuilding\n")
	appendTo("internal/screenui/assets/index.html", "<!-- hand edit -->")
	stale := map[string][]byte{}
	for k, v := range embeddedByOutput {
		stale[k] = v
	}
	stale["internal/screenui/assets/app.css"] = []byte("/* stale */")

	bad := manifestDriftViolations(plant, stale)
	for _, want := range []string{
		"input tests/screen-browser/src/consumer.ts drifted",
		"output internal/screenui/assets/index.html drifted",
		"embedded internal/screenui/assets/app.css drifted",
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
