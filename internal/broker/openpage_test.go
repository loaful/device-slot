package broker

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "rewrite deploy/cf-broker/src/openpage.ts from internal/broker/openpage.html")

const (
	workerOpenPagePath    = "../../deploy/cf-broker/src/openpage.ts"
	sharedTokensCSSPath   = "../../tests/screen-browser/src/ui/tokens.css"
	sharedTokensBeginMark = "/* BEGIN SHARED TOKENS */"
	sharedTokensEndMark   = "/* END SHARED TOKENS */"
)

func openPageTokensDriftError(page string, tokens []byte) string {
	_, rest, ok := strings.Cut(page, sharedTokensBeginMark+"\n")
	if !ok {
		return "openpage.html is missing " + sharedTokensBeginMark + " marker"
	}
	inlined, _, ok2 := strings.Cut(rest, "\n"+sharedTokensEndMark)
	if !ok2 {
		return "openpage.html is missing " + sharedTokensEndMark + " marker"
	}
	want := string(tokens)
	if strings.HasSuffix(want, "\r\n") {
		want = strings.TrimSuffix(want, "\r\n")
	} else {
		want = strings.TrimSuffix(want, "\n")
	}
	if inlined != want {
		return "inlined shared tokens block in openpage.html drifted from tests/screen-browser/src/ui/tokens.css; run `npm --prefix tests/screen-browser run build:embed`"
	}
	return ""
}

func openPageServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv, err := NewServer(Config{BrokerID: "brk-000000000000"})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func TestOpenPageServesStaticFragmentPage(t *testing.T) {
	ts := openPageServer(t)
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		req, _ := http.NewRequest(method, ts.URL+"/slot/open", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s /slot/open = %d", method, resp.StatusCode)
		}
		for k, v := range OpenPageHeaders() {
			if got := resp.Header.Get(k); got != v {
				t.Fatalf("%s header %s = %q, want %q", method, k, got, v)
			}
		}
		if method == http.MethodGet && string(body) != openPageHTML {
			t.Fatalf("GET body is not the embedded page")
		}
	}

	// The CSP admits exactly the page's own inline script and style.
	csp := OpenPageCSP()
	for _, tag := range []string{"script", "style"} {
		re := regexp.MustCompile(`(?s)<` + tag + `>(.*?)</` + tag + `>`)
		m := re.FindAllStringSubmatch(openPageHTML, -1)
		if len(m) != 1 {
			t.Fatalf("page has %d inline <%s> elements, want 1", len(m), tag)
		}
		sum := sha256.Sum256([]byte(m[0][1]))
		want := tag + "-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "';"
		if !strings.Contains(csp, want) {
			t.Fatalf("CSP %q lacks %q", csp, want)
		}
	}
	for _, want := range []string{"default-src 'none'", "base-uri 'none'", "form-action 'none'", "frame-ancestors 'none'"} {
		if !strings.Contains(csp, want) {
			t.Fatalf("CSP %q lacks %q", csp, want)
		}
	}
	// Nothing loads from anywhere: no src or action attribute, URL, or import.
	if regexp.MustCompile(`(?i)(src|action)\s*=|https?:|@import|url\(`).MatchString(openPageHTML) {
		t.Fatalf("page references an external resource")
	}
}

func TestOpenPageIsPassiveAndExplainsRoles(t *testing.T) {
	// Zero network, storage, cookie, meta-refresh, or DOM href-exposure primitives anywhere in the page.
	for _, forbidden := range []string{
		"fetch(", "XMLHttpRequest", "WebSocket", "EventSource", "sendBeacon",
		"localStorage", "sessionStorage", "indexedDB", "document.cookie",
		`http-equiv="refresh"`, "onload=", "<a id=\"open\"", "openEl.href", "href=",
	} {
		if strings.Contains(strings.ToLower(openPageHTML), strings.ToLower(forbidden)) {
			t.Fatalf("openpage.html must not contain %q", forbidden)
		}
	}

	// Both roles, explicit owner button CTA, and direct_url / TTY fallback copy are present.
	for _, required := range []string{
		`<button type="button" id="open" class="btn">`,
		"设备持有人", "发起借用的一方", "Device owner", "Caller",
		"我是设备持有人，打开 device-slot 授权",
		"I am the device owner, open device-slot to approve",
		"device-slot lend setup",
		"device-slot lend accept",
		"direct_url",
		"window.history.replaceState",
	} {
		if !strings.Contains(openPageHTML, required) {
			t.Fatalf("openpage.html missing required passive-page content %q", required)
		}
	}

	// Only a single location navigation sink exists, and triggerLaunch is invoked only by the click handler.
	if n := strings.Count(openPageHTML, "window.location.href ="); n != 1 {
		t.Fatalf("openpage.html has %d window.location.href assignments, want 1", n)
	}
	// Count call sites of triggerLaunch() outside its function definition.
	withoutDef := strings.Replace(openPageHTML, "function triggerLaunch()", "", 1)
	if n := strings.Count(withoutDef, "triggerLaunch()"); n != 1 {
		t.Fatalf("openpage.html calls triggerLaunch() %d times, want exactly 1 (inside #open click handler)", n)
	}
}

func TestOpenPageRefusesQueriesWithoutEcho(t *testing.T) {
	ts := openPageServer(t)
	for _, q := range []string{"code=ABCD-EFGH-JKMN-PQRS", "x=%3Cscript%3Ealert(1)%3C/script%3E", "v=1&host=h&req=apr-0123456789ab", ""} {
		resp, err := http.Get(ts.URL + "/slot/open?" + q)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("?%s = %d, want 400", q, resp.StatusCode)
		}
		want := `{"code":"invalid_input","error":"` + openPageQueryError + `","ok":false}` + "\n"
		if string(body) != want {
			t.Fatalf("?%s body = %q, want %q", q, body, want)
		}
		if resp.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("?%s content type = %q", q, resp.Header.Get("Content-Type"))
		}
	}
}

// Another spelling of the page's path is a fixed 404, never ServeMux's
// clean-path redirect, which would copy the query into Location and the body.
func TestOpenPageAliasesDoNotEchoTheQuery(t *testing.T) {
	ts := openPageServer(t)
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, p := range []string{
		"/slot//open", "/slot/./open", "/slot/x/../open", "//slot/open", "/slot/open/",
		"/slot/a%2Fb/../open", "/slot/a%2fb/../%6fpen", "/slot/%2E/open", "/slot/%2e%2e/slot/open", "/x/../slot/open",
		"/slot/a%2F..%2F/../open", "/slot/./%6Fpen", "/slot//%6fpen",
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			req, _ := http.NewRequest(method, ts.URL+p+"?code=FIXTURE", nil)
			resp, err := noFollow.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound || resp.Header.Get("Location") != "" || strings.Contains(string(body), "FIXTURE") {
				t.Fatalf("%s %s?code=FIXTURE = %d Location=%q body=%q", method, p, resp.StatusCode, resp.Header.Get("Location"), body)
			}
		}
	}
	// The whole class: every spelling built from these segments either reaches
	// the page canonically (a fixed 400 for the query) or is refused, and
	// none is redirected to the page with the query echoed.
	segs := []string{"slot", "open", "%6Fpen", "%6fpen", "op%65n", ".", "..", "%2E", "%2e%2e", "x", "a%2Fb", "a%2F..", ""}
	var paths []string
	var gen func(prefix string, depth int)
	gen = func(prefix string, depth int) {
		if depth == 0 {
			return
		}
		for _, sg := range segs {
			p := prefix + "/" + sg
			paths = append(paths, p)
			gen(p, depth-1)
		}
	}
	gen("", 4)
	for _, p := range paths {
		resp, err := noFollow.Get(ts.URL + p + "?code=FIXTURE")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		loc := resp.Header.Get("Location")
		// Redirects between other routes are ServeMux's own and out of scope.
		target, _ := url.Parse(loc)
		if (target != nil && target.Path == "/slot/open") || (loc == "" && strings.Contains(string(body), "FIXTURE")) {
			t.Fatalf("GET %s?code=FIXTURE = %d Location=%q body=%q", p, resp.StatusCode, loc, body)
		}
	}
	if len(paths) < 1000 {
		t.Fatalf("only %d spellings", len(paths))
	}

	// Other routes keep ServeMux's behaviour.
	resp, err := noFollow.Get(ts.URL + "/slot//healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("GET /slot//healthz = %d, want ServeMux's 307", resp.StatusCode)
	}
}

func TestOpenPageMethodAndPathParity(t *testing.T) {
	ts := openPageServer(t)
	resp, err := http.Post(ts.URL+"/slot/open", "text/plain", strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed || string(body) != `{"error":"method not allowed","ok":false}`+"\n" {
		t.Fatalf("POST = %d %q", resp.StatusCode, body)
	}
	for _, p := range []string{"/slot/open/", "/slot/open.html", "/open"} {
		resp, err := http.Get(ts.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 404", p, resp.StatusCode)
		}
	}
}

// workerOpenPageSource renders the Worker's copy of the page, its headers, and
// its query refusal.
func workerOpenPageSource() string {
	str := func(s string) string {
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(s)
		return strings.TrimSuffix(b.String(), "\n")
	}
	hdr := OpenPageHeaders()
	keys := make([]string, 0, len(hdr))
	for k := range hdr {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var b strings.Builder
	b.WriteString("// Code generated by `go test ./internal/broker -run TestWorkerOpenPageDoesNotDrift -update`. DO NOT EDIT.\n")
	b.WriteString("// Source: internal/broker/openpage.html and internal/broker/openpage.go.\n\n")
	b.WriteString("export const OPEN_PAGE_HTML = " + str(openPageHTML) + ";\n\n")
	b.WriteString("export const OPEN_PAGE_HEADERS: Readonly<Record<string, string>> = {\n")
	for _, k := range keys {
		b.WriteString("  " + str(k) + ": " + str(hdr[k]) + ",\n")
	}
	b.WriteString("};\n\n")
	b.WriteString("export const OPEN_PAGE_QUERY_ERROR = " + str(openPageQueryError) + ";\n")
	return b.String()
}

// TestWorkerOpenPageDoesNotDrift keeps the inlined tokens block in
// openpage.html matching tests/screen-browser/src/ui/tokens.css and keeps the
// Cloudflare Worker serving the same page, headers, and refusal text as the Go broker.
func TestWorkerOpenPageDoesNotDrift(t *testing.T) {
	tokens, err := os.ReadFile(filepath.FromSlash(sharedTokensCSSPath))
	if err != nil {
		t.Fatalf("read %s: %v", sharedTokensCSSPath, err)
	}
	if msg := openPageTokensDriftError(openPageHTML, tokens); msg != "" {
		t.Fatal(msg)
	}

	want := workerOpenPageSource()
	path := filepath.FromSlash(workerOpenPagePath)
	if *update {
		if err := os.WriteFile(path, []byte(want), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if string(got) != want {
		t.Fatalf("%s drifted from internal/broker/openpage.html; run: go test ./internal/broker -run TestWorkerOpenPageDoesNotDrift -update", workerOpenPagePath)
	}
}

func TestOpenPageTokensDriftCheckCatchesPlantedViolation(t *testing.T) {
	tokens, err := os.ReadFile(filepath.FromSlash(sharedTokensCSSPath))
	if err != nil {
		t.Fatalf("read %s: %v", sharedTokensCSSPath, err)
	}
	if msg := openPageTokensDriftError(openPageHTML, tokens); msg != "" {
		t.Fatalf("pristine openpage flagged: %s", msg)
	}
	drifted := append(append([]byte(nil), tokens...), []byte("\n/* drifted */\n")...)
	if msg := openPageTokensDriftError(openPageHTML, drifted); msg == "" {
		t.Fatal("planted tokens.css drift was not caught")
	}
	bareCR := append(bytes.TrimSuffix(tokens, []byte("\n")), '\r')
	if msg := openPageTokensDriftError(openPageHTML, bareCR); msg == "" {
		t.Fatal("planted bare trailing CR in tokens.css was not caught")
	}
}

// TestOpenPageHarness serves the real broker /slot/open handler for Playwright
// viewport/CSP/CLS/a11y checks when DEVICE_SLOT_OPENPAGE_HARNESS=1 is set.
func TestOpenPageHarness(t *testing.T) {
	if os.Getenv("DEVICE_SLOT_OPENPAGE_HARNESS") != "1" {
		t.Skip("set DEVICE_SLOT_OPENPAGE_HARNESS=1 to run the /open Playwright harness")
	}
	ts := openPageServer(t)
	fmt.Printf("DS_OPEN_READY=%s/slot/open\n", ts.URL)
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	select {
	case <-sigCh:
	case <-time.After(60 * time.Second):
	}
}
