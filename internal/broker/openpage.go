package broker

import (
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"net/http"
	"strings"

	"github.com/loaful/device-slot/internal/envelope"
)

// openPageHTML is the approval page served at <prefix>/open. It reads the
// approval request only from its URL fragment, which a browser never sends,
// so the broker sees no code and serves the same bytes to every visitor. The
// Cloudflare Worker serves a generated copy (deploy/cf-broker/src/openpage.ts,
// checked by TestWorkerOpenPageDoesNotDrift).
//
//go:embed openpage.html
var openPageHTML string

// OpenPageHTML returns the approval page body.
func OpenPageHTML() string { return openPageHTML }

// OpenPageCSP returns the page's Content-Security-Policy: no source at all
// except the page's own inline script and style, pinned by hash.
func OpenPageCSP() string { return openPageCSP }

var openPageCSP = buildOpenPageCSP(openPageHTML)

func buildOpenPageCSP(page string) string {
	return "default-src 'none'; script-src " + inlineHash(page, "script") + "; style-src " + inlineHash(page, "style") +
		"; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
}

// inlineHash is the CSP source for the single inline <tag> element of page.
// It panics when the element is missing, which TestOpenPage catches.
func inlineHash(page, tag string) string {
	_, rest, ok := strings.Cut(page, "<"+tag+">")
	body, _, ok2 := strings.Cut(rest, "</"+tag+">")
	if !ok || !ok2 {
		panic("broker: openpage.html has no inline <" + tag + ">")
	}
	sum := sha256.Sum256([]byte(body))
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}

// OpenPageHeaders are the response headers of a served approval page.
func OpenPageHeaders() map[string]string {
	return map[string]string{
		"Content-Type":            "text/html; charset=utf-8",
		"Content-Security-Policy": openPageCSP,
		"Cache-Control":           "no-store",
		"Referrer-Policy":         "no-referrer",
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
	}
}

// handleOpen serves the static approval page. It touches no broker state and
// refuses any query string, so a code put in a query never reaches the page
// and nothing the request carries is echoed back.
func (s *Server) handleOpen(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSONResp(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		writeJSONResp(w, http.StatusBadRequest, map[string]any{"ok": false, "code": string(envelope.CodeInvalidInput), "error": openPageQueryError})
		return
	}
	for k, v := range OpenPageHeaders() {
		w.Header().Set(k, v)
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(openPageHTML))
}

// openAliasGuard answers every other spelling of the approval page's path
// with a fixed 404. It asks the mux itself which pattern a request reaches,
// so any path the mux would clean and redirect to <prefix>/open (a repeated
// slash, a dot segment, an encoded slash before "..") is caught by the same
// rule the mux routes with. The redirect would copy the query into Location
// and the body, echoing a code put in the query.
func openAliasGuard(openPath string, mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pattern := mux.Handler(r); pattern == openPath && r.URL.Path != openPath {
			http.NotFound(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// openPageQueryError is the fixed refusal for a query on <prefix>/open.
const openPageQueryError = "the approval page takes no query; the approval link carries its fields after '#'"
