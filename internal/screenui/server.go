// Package screenui serves the ephemeral loopback screen WebUI for `screen ui`:
// the embedded browser consumer (built from tests/screen-browser/src by
// esbuild) plus a WebSocket bridge to one AF_UNIX screen.sock.
//
// It is imported exclusively by internal/cli (enforced by internal/archtest),
// binds only literal tcp4 127.0.0.1:0, never imports ADB, tunnel, or screen
// session packages (it speaks only the device-slot-screen/2 record framing),
// never sets cookies or CORS headers, enforces exact Host on every request,
// exchanges a single-use 256-bit #boot= fragment for a session token kept in
// tab-scoped sessionStorage for same-tab reload recovery (POST-only JSON with
// exact Origin + Sec-Fetch-Site: same-origin),
// requires that session token and exact Origin on every WebSocket upgrade, and
// refuses input records whenever the host advertised view-only rights.
package screenui

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
)

//go:embed assets/index.html
var embeddedIndexHTML []byte

//go:embed assets/app.js
var embeddedAppJS []byte

//go:embed assets/app.css
var embeddedAppCSS []byte

//go:embed assets/tokens.css
var embeddedTokensCSS []byte

const (
	// WSSubprotocol is the only WebSocket subprotocol the bridge negotiates.
	WSSubprotocol = "device-slot-screen.v2"
	// wsAuthPrefix prefixes the session token offered as a second subprotocol,
	// since browsers cannot set headers on a WebSocket upgrade.
	wsAuthPrefix = "auth."

	maxJSONBodyBytes       = 4096
	maxPendingBoots        = 16
	maxActiveSessions      = 32
	maxActiveStreams       = 4
	maxPendingClientFrames = 16
	tokenRandomBytes       = 32 // 256-bit random tokens

	// device-slot-screen/2 framing (v1.0.0 spec §6).
	recordHello   byte = 0x01
	recordInput   byte = 0x03
	recordAck     byte = 0x04
	recordControl byte = 0x05

	maxHostRecordBytes   = 8*1024*1024 + 64 // h2c cap (length field value)
	maxClientRecordBytes = 64 * 1024        // c2h JSON body cap
	dialTimeout          = 5 * time.Second
	jsonHandlerDeadline  = 10 * time.Second
	// releaseTimeout bounds one Config.Release call (a local lease release or
	// a borrow --hold teardown).
	releaseTimeout = 30 * time.Second
)

// HeaderSessionToken carries the session token on JSON API requests.
const HeaderSessionToken = "X-Device-Slot-Token"

// Lease describes the lease that serves the bridged screen.sock, when known.
type Lease struct {
	LeaseID string
	Serial  string
	// ExpiresAt is the lease deadline; zero when unknown.
	ExpiresAt time.Time
	// Note explains to the user why release is not offered, when it is not.
	Note string
	// Link is the lease's zero-secret link telemetry (nil: not a remote
	// lease, or unknown).
	Link *LinkView
}

// LinkView is the zero-secret link telemetry of a remote lease on GET
// /api/state (v0.9.0 spec §11): closed enums and counters only.
type LinkView struct {
	State      string `json:"state"`
	Path       string `json:"path,omitempty"`
	Epoch      uint64 `json:"epoch,omitempty"`
	RTTMs      uint32 `json:"rtt_ms,omitempty"`
	Reconnects int    `json:"reconnects"`
	Switches   int    `json:"switches"`
}

// sanitized keeps only the closed vocabularies; ok is false when the
// state is unknown (nothing is shown).
func (v LinkView) sanitized() (LinkView, bool) {
	switch v.State {
	case "live", "reconnecting", "ended":
	default:
		return LinkView{}, false
	}
	switch v.Path {
	case "", "direct_lan", "direct_p2p", "turn_udp", "relay":
	default:
		v.Path = ""
	}
	v.Reconnects, v.Switches = max(v.Reconnects, 0), max(v.Switches, 0)
	v.RTTMs = min(v.RTTMs, 60_000) // one minute
	return v, true
}

// Socket deadlines (variables so tests can shorten them).
var (
	// httpReadTimeout and httpWriteTimeout bound every plain HTTP request,
	// authenticated or not. net/http clears both deadlines when a handler
	// hijacks the connection, so they never cut an upgraded WebSocket.
	httpReadTimeout  = 10 * time.Second
	httpWriteTimeout = 15 * time.Second
	// hostWriteTimeout bounds one browser-to-screen.sock record write; a host
	// that stops reading for longer loses this viewer, which frees its
	// stream slot even if the tab is already gone.
	hostWriteTimeout = 10 * time.Second
)

// PendingView describes a pre-Grant waiting state when `borrow --ui` opens the
// loopback preview page before the phone owner accepts and grants the lease.
type PendingView struct {
	Stage             string `json:"stage"`
	CallerFingerprint string `json:"caller_fingerprint,omitempty"`
	Rights            string `json:"rights,omitempty"`
	OfferExpiresUnix  int64  `json:"offer_expires_unix,omitempty"`
	// LendWebURL is the single-use Provider handoff URL held strictly in memory
	// while waiting so the Caller can copy it in one click from the waiting UI.
	// Cleared as soon as the lease activates or ends.
	LendWebURL string `json:"lend_web_url,omitempty"`
}

// Config configures one loopback screen UI server.
type Config struct {
	// SocketPath is the absolute AF_UNIX screen.sock path every WebSocket
	// stream is bridged to. Either SocketPath or ResolveSocket is required.
	SocketPath string
	// ResolveSocket, when non-nil, dynamically resolves or waits for the
	// AF_UNIX screen.sock path upon an authenticated /ws upgrade (for example
	// while `borrow --ui` waits for the phone owner to click Grant).
	ResolveSocket func(ctx context.Context) (string, error)
	// Pending, when non-nil, reports pre-Grant waiting metadata on GET /api/state.
	Pending func() *PendingView
	// Lease, when non-nil, reports the current lease bound to SocketPath (it
	// is called on every state read so renewals show up). A nil Lease or a
	// false second result means no lease is known: no countdown.
	Lease func() (Lease, bool)
	// Release, when non-nil, releases that lease; the page offers release
	// only when both Lease and Release are set.
	Release func(ctx context.Context) error
	Now     func() time.Time
}

// LeaseView is the lease part of GET /api/state.
type LeaseView struct {
	LeaseID     string    `json:"lease_id"`
	Serial      string    `json:"serial"`
	ExpiresUnix int64     `json:"expires_unix,omitempty"`
	Release     bool      `json:"release"`
	Note        string    `json:"note,omitempty"`
	Link        *LinkView `json:"link,omitempty"`
}

// EndView reports why a session ended before a screen.sock stream delivered
// its own wire End frame (for example a failed `borrow claim --gui` or
// `borrow --ui` connection/negotiation).
type EndView struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
}

// StateView is the JSON body of GET /api/state and POST /api/release.
type StateView struct {
	NowUnix  int64        `json:"now_unix"`
	Released bool         `json:"released"`
	Pending  *PendingView `json:"pending,omitempty"`
	Lease    *LeaseView   `json:"lease,omitempty"`
	End      *EndView     `json:"end,omitempty"`
}

type tokenEntry struct {
	token     string
	createdAt time.Time
}

// Server serves the loopback screen UI for one screen.sock.
type Server struct {
	ln            net.Listener
	httpSrv       *http.Server
	host          string // literal "127.0.0.1:<port>"
	origin        string // literal "http://127.0.0.1:<port>"
	csp           string
	sockPath      string
	resolveSocket func(ctx context.Context) (string, error)
	pendingFn     func() *PendingView
	nowFn         func() time.Time
	leaseFn       func() (Lease, bool)
	release       func(ctx context.Context) error
	closeCh       chan struct{}

	mu        sync.Mutex
	closed    bool
	released  bool
	releasing bool
	ended     *EndView
	// endedObserved tracks whether an authenticated GET /api/state has served
	// the terminal ended state so WaitEndedDelivered can unblock cleanly.
	endedObserved   bool
	endedObservedCh chan struct{}
	// releaseWG tracks an in-flight /api/release: the release ends the
	// screen session, which makes the caller Close this server, and Close
	// must still let that request answer.
	releaseWG    sync.WaitGroup
	pendingBoots []tokenEntry
	sessions     []tokenEntry
	streams      map[*bridgeStream]struct{}

	streamWG  sync.WaitGroup
	serveDone chan struct{}
}

// Start binds literal tcp4 127.0.0.1:0 and starts serving the screen UI.
func Start(cfg Config) (*Server, error) {
	resolveSock := cfg.ResolveSocket
	if cfg.SocketPath != "" {
		if !strings.HasPrefix(cfg.SocketPath, "/") {
			return nil, envelope.New(envelope.CodeInvalidInput, "screen ui requires an absolute screen.sock path")
		}
		fixed := cfg.SocketPath
		if resolveSock == nil {
			resolveSock = func(context.Context) (string, error) { return fixed, nil }
		}
	} else if resolveSock == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "screen ui requires an absolute screen.sock path")
	}
	// Literal tcp4 127.0.0.1:0 only (enforced by internal/archtest).
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "bind loopback screen ui listener: %v", err)
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || tcpAddr.Port <= 0 {
		_ = ln.Close()
		return nil, envelope.New(envelope.CodeInternal, "unexpected loopback listener address %v", ln.Addr())
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	host := fmt.Sprintf("127.0.0.1:%d", tcpAddr.Port)
	s := &Server{
		ln:              ln,
		host:            host,
		origin:          "http://" + host,
		csp:             "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self' ws://" + host + "; frame-ancestors 'none'; base-uri 'none'; form-action 'none'",
		sockPath:        cfg.SocketPath,
		resolveSocket:   resolveSock,
		pendingFn:       cfg.Pending,
		nowFn:           nowFn,
		leaseFn:         cfg.Lease,
		release:         cfg.Release,
		closeCh:         make(chan struct{}),
		endedObservedCh: make(chan struct{}),
		streams:         map[*bridgeStream]struct{}{},

		serveDone: make(chan struct{}),
	}
	s.httpSrv = &http.Server{
		Handler:           http.HandlerFunc(s.serveHTTP),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       httpReadTimeout,
		WriteTimeout:      httpWriteTimeout,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
	go func() {
		defer close(s.serveDone)
		_ = s.httpSrv.Serve(ln)
	}()
	return s, nil
}

// Host returns the exact bound host:port ("127.0.0.1:<port>").
func (s *Server) Host() string { return s.host }

// Origin returns the exact bound origin ("http://127.0.0.1:<port>").
func (s *Server) Origin() string { return s.origin }

// MintLaunchURL mints a fresh single-use 256-bit #boot= URL strictly in memory.
func (s *Server) MintLaunchURL() (string, error) {
	tok, err := randomToken256()
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", envelope.New(envelope.CodeLeaseExpired, "screen ui listener is closed")
	}
	s.pendingBoots = appendBounded(s.pendingBoots, tokenEntry{token: tok, createdAt: s.nowFn().UTC()}, maxPendingBoots)
	return fmt.Sprintf("http://%s/#boot=%s", s.host, tok), nil
}

// SetEnded records a terminal failure state on GET /api/state (idempotent,
// first call wins) so an already-opened or still-launching browser tab can
// render the real reason instead of a generic disconnect when Close runs.
func (s *Server) SetEnded(code, message string) {
	code = strings.Join(strings.Fields(sanitize.Strip(code)), " ")
	if code == "" {
		code = string(envelope.CodeInternal)
	}
	msg := strings.Join(strings.Fields(sanitize.Strip(message)), " ")
	s.mu.Lock()
	if !s.closed && s.ended == nil {
		s.ended = &EndView{Code: code, Message: msg}
	}
	s.mu.Unlock()
}

// HasActiveSessions reports whether at least one browser tab holds a live
// session token on this server.
func (s *Server) HasActiveSessions() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed && len(s.sessions) > 0
}

// WaitEndedDelivered waits up to grace for an active browser session (or an
// opening browser tab with a minted #boot= token) to observe the ended state
// via GET /api/state before Close shuts down the loopback listener.
func (s *Server) WaitEndedDelivered(ctx context.Context, grace time.Duration) {
	if grace <= 0 {
		return
	}
	s.mu.Lock()
	needWait := !s.closed && !s.endedObserved && s.ended != nil && (len(s.sessions) > 0 || len(s.pendingBoots) > 0)
	s.mu.Unlock()
	if !needWait {
		return
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-s.endedObservedCh:
	case <-s.closeCh:
	case <-ctx.Done():
	case <-timer.C:
	}
}

func (s *Server) markEndedObserved() {
	s.mu.Lock()
	if s.ended != nil && !s.endedObserved {
		s.endedObserved = true
		close(s.endedObservedCh)
	}
	s.mu.Unlock()
}

// Close closes the listener, invalidates every boot and session token, tears
// down every bridged stream, and waits for the serve loop and streams to end.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		<-s.serveDone
		s.streamWG.Wait()
		return nil
	}
	s.closed = true
	close(s.closeCh)
	s.pendingBoots = nil
	s.sessions = nil
	streams := make([]*bridgeStream, 0, len(s.streams))
	for st := range s.streams {
		streams = append(streams, st)
	}
	s.mu.Unlock()

	for _, st := range streams {
		st.abort()
	}
	s.releaseWG.Wait()
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	err := s.httpSrv.Shutdown(shutCtx)
	shutCancel()
	if err != nil {
		err = s.httpSrv.Close()
	}
	<-s.serveDone
	s.streamWG.Wait()
	return err
}

func appendBounded(list []tokenEntry, e tokenEntry, limit int) []tokenEntry {
	if len(list) >= limit {
		list = list[1:]
	}
	return append(list, e)
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	s.applySecurityHeaders(w)

	// Exact Host match on every request (blocks DNS rebinding; no hostname
	// aliases and no proxy-header trust).
	if r.Host != s.host {
		writeJSONError(w, http.StatusForbidden, "forbidden host")
		return
	}
	if r.Method == http.MethodOptions {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	switch r.URL.Path {
	case "/":
		serveStatic(w, r, "text/html; charset=utf-8", embeddedIndexHTML)
	case "/app.js":
		serveStatic(w, r, "application/javascript; charset=utf-8", embeddedAppJS)
	case "/app.css":
		serveStatic(w, r, "text/css; charset=utf-8", embeddedAppCSS)
	case "/tokens.css":
		serveStatic(w, r, "text/css; charset=utf-8", embeddedTokensCSS)
	case "/api/session":
		s.handleSession(w, r)
	case "/api/state":
		s.handleState(w, r)
	case "/api/release":
		s.handleRelease(w, r)
	case "/ws":
		s.handleWS(w, r)
	default:
		writeJSONError(w, http.StatusNotFound, "not found")
	}
}

func (s *Server) applySecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", s.csp)
	h.Set("Cache-Control", "no-store")
	h.Set("Pragma", "no-cache")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
}

func serveStatic(w http.ResponseWriter, r *http.Request, contentType string, body []byte) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(body)
	}
}

func (s *Server) requireMutationHeaders(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeJSONError(w, http.StatusMethodNotAllowed, "POST required")
		return false
	}
	if r.Header.Get("Origin") != s.origin {
		writeJSONError(w, http.StatusForbidden, "origin mismatch")
		return false
	}
	if r.Header.Get("Sec-Fetch-Site") != "same-origin" {
		writeJSONError(w, http.StatusForbidden, "same-origin fetch required")
		return false
	}
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		writeJSONError(w, http.StatusUnsupportedMediaType, "application/json required")
		return false
	}
	return true
}

func matchToken(list []tokenEntry, tok string) int {
	idx := -1
	if tok == "" {
		return idx
	}
	tb := []byte(tok)
	for i, e := range list {
		if subtle.ConstantTimeCompare([]byte(e.token), tb) == 1 {
			idx = i
		}
	}
	return idx
}

func (s *Server) validSession(tok string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed && matchToken(s.sessions, tok) >= 0
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	if !s.requireMutationHeaders(w, r) {
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(s.nowFn().Add(jsonHandlerDeadline))
	var req struct {
		Boot string `json:"boot"`
	}
	if err := decodeStrictBody(r.Body, &req); err != nil || req.Boot == "" {
		writeJSONError(w, http.StatusBadRequest, "invalid boot exchange request")
		return
	}
	sessionTok, err := randomToken256()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "token generation failed")
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		writeJSONError(w, http.StatusUnauthorized, "session closed")
		return
	}
	idx := matchToken(s.pendingBoots, req.Boot)
	if idx < 0 {
		s.mu.Unlock()
		writeJSONError(w, http.StatusUnauthorized, "invalid or already used boot token")
		return
	}
	// Single-use: consume the boot token immediately.
	s.pendingBoots = append(s.pendingBoots[:idx], s.pendingBoots[idx+1:]...)
	s.sessions = appendBounded(s.sessions, tokenEntry{token: sessionTok, createdAt: s.nowFn().UTC()}, maxActiveSessions)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]string{"token": sessionTok, "subprotocol": WSSubprotocol})
}

func (s *Server) requireSession(w http.ResponseWriter, r *http.Request) bool {
	if !s.validSession(r.Header.Get(HeaderSessionToken)) {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return false
	}
	return true
}

func (s *Server) snapshot() StateView {
	s.mu.Lock()
	released := s.released
	var ended *EndView
	if s.ended != nil {
		cp := *s.ended
		ended = &cp
	}
	s.mu.Unlock()
	st := StateView{NowUnix: s.nowFn().Unix(), Released: released, End: ended}
	if !released && ended == nil && s.pendingFn != nil {
		st.Pending = s.pendingFn()
	}
	if s.leaseFn != nil {
		if l, ok := s.leaseFn(); ok {
			v := &LeaseView{LeaseID: l.LeaseID, Serial: l.Serial, Release: s.release != nil && !released, Note: l.Note}
			if !l.ExpiresAt.IsZero() {
				v.ExpiresUnix = l.ExpiresAt.Unix()
			}
			if l.Link != nil {
				if lv, ok := l.Link.sanitized(); ok {
					v.Link = &lv
				}
			}
			st.Lease = v
		}
	}
	return st
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeJSONError(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" && origin != s.origin {
		writeJSONError(w, http.StatusForbidden, "origin mismatch")
		return
	}
	if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" && sfs != "same-origin" {
		writeJSONError(w, http.StatusForbidden, "same-origin fetch required")
		return
	}
	if len(r.URL.RawQuery) > 0 {
		writeJSONError(w, http.StatusBadRequest, "unsupported query parameter")
		return
	}
	if !s.requireSession(w, r) {
		return
	}
	snap := s.snapshot()
	writeJSON(w, http.StatusOK, snap)
	if snap.End != nil {
		s.markEndedObserved()
	}
}

// handleRelease releases the bound lease once. The screen session then ends,
// its screen.sock disappears, and every bridged stream closes.
func (s *Server) handleRelease(w http.ResponseWriter, r *http.Request) {
	if !s.requireMutationHeaders(w, r) || !s.requireSession(w, r) {
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(s.nowFn().Add(jsonHandlerDeadline))
	// Exactly `{}`: a pointer so JSON null (and other shapes) are refused.
	var empty *struct{}
	if err := decodeStrictBody(r.Body, &empty); err != nil || empty == nil {
		writeJSONError(w, http.StatusBadRequest, "invalid release request")
		return
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	// The release may outlast the plain-request WriteTimeout.
	_ = rc.SetWriteDeadline(time.Now().Add(releaseTimeout + 5*time.Second))
	// Read the live binding outside the lock (it may touch the filesystem),
	// then decide under it: a completed or running release wins over a
	// lookup that raced with it, since the release itself removes the lease.
	bound := false
	if s.release != nil && s.leaseFn != nil {
		_, bound = s.leaseFn()
	}
	s.mu.Lock()
	if s.released {
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, s.snapshot())
		return
	}
	if s.releasing {
		s.mu.Unlock()
		writeJSONError(w, http.StatusConflict, "release already in progress")
		return
	}
	if !bound {
		s.mu.Unlock()
		writeJSONError(w, http.StatusConflict, "no releasable lease is bound to this screen")
		return
	}
	if s.closed {
		s.mu.Unlock()
		writeJSONError(w, http.StatusServiceUnavailable, "screen ui is shutting down")
		return
	}
	s.releasing = true
	s.releaseWG.Add(1)
	defer s.releaseWG.Done() // after the response below is written
	s.mu.Unlock()

	// A closed tab must not cancel a half-done release.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), releaseTimeout)
	err := s.release(ctx)
	cancel()

	s.mu.Lock()
	s.releasing = false
	if err == nil {
		s.released = true
	}
	s.mu.Unlock()
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "release failed: "+sanitize.Strip(envelope.As(err).Message))
		return
	}
	writeJSON(w, http.StatusOK, s.snapshot())
}

// wsOfferedProtocols returns the client's offered WebSocket subprotocols.
func wsOfferedProtocols(r *http.Request) []string {
	var out []string
	for _, v := range r.Header.Values("Sec-WebSocket-Protocol") {
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeJSONError(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	// Exact Origin before Accept (cross-site WebSocket hijacking guard).
	if r.Header.Get("Origin") != s.origin {
		writeJSONError(w, http.StatusForbidden, "origin mismatch")
		return
	}
	if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" && sfs != "same-origin" {
		writeJSONError(w, http.StatusForbidden, "same-origin fetch required")
		return
	}
	if len(r.URL.RawQuery) > 0 {
		writeJSONError(w, http.StatusBadRequest, "unsupported query parameter")
		return
	}
	var (
		tok        string
		offeredSub bool
	)
	for _, p := range wsOfferedProtocols(r) {
		switch {
		case p == WSSubprotocol:
			offeredSub = true
		case strings.HasPrefix(p, wsAuthPrefix):
			tok = strings.TrimPrefix(p, wsAuthPrefix)
		}
	}
	if !s.validSession(tok) {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !offeredSub {
		writeJSONError(w, http.StatusBadRequest, "subprotocol "+WSSubprotocol+" required")
		return
	}

	st := &bridgeStream{done: make(chan struct{})}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		writeJSONError(w, http.StatusUnauthorized, "session closed")
		return
	}
	if len(s.streams) >= maxActiveStreams {
		s.mu.Unlock()
		writeJSONError(w, http.StatusTooManyRequests, "too many screen streams")
		return
	}
	s.streams[st] = struct{}{}
	s.streamWG.Add(1)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.streams, st)
		s.mu.Unlock()
		s.streamWG.Done()
	}()

	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols:    []string{WSSubprotocol},
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		return
	}
	ws.SetReadLimit(5 + maxClientRecordBytes)
	if ws.Subprotocol() != WSSubprotocol {
		_ = ws.Close(websocket.StatusPolicyViolation, "subprotocol required")
		return
	}
	st.mu.Lock()
	if st.aborted {
		st.mu.Unlock()
		_ = ws.CloseNow()
		return
	}
	st.ws = ws
	st.mu.Unlock()

	// resolveCtx bounds ResolveSocket and unix dial; it cancels on server close
	// or client WebSocket disconnect (detected immediately by browserToHost).
	resolveCtx, resolveCancel := context.WithCancel(r.Context())
	defer resolveCancel()
	go func() {
		select {
		case <-s.closeCh:
			resolveCancel()
		case <-resolveCtx.Done():
		}
	}()

	// Single persistent WebSocket reader for the entire connection lifetime:
	// coder/websocket permanently closes a connection if a Read context is
	// cancelled, so readCtx is cancelled only on teardown. Starting Read
	// immediately after Accept detects client disconnects while ResolveSocket
	// blocks (e.g. tab reloads during borrow --ui pre-Grant wait).
	readCtx, readCancel := context.WithCancel(context.Background())
	defer readCancel()
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		defer resolveCancel()
		st.browserToHost(readCtx)
	}()

	sockPath, err := s.resolveSocket(resolveCtx)
	if err != nil || !strings.HasPrefix(sockPath, "/") {
		st.finish(websocket.StatusInternalError, "screen.sock unavailable")
		readCancel()
		<-readDone
		return
	}
	d := net.Dialer{Timeout: dialTimeout}
	uc, err := d.DialContext(resolveCtx, "unix", sockPath)
	resolveCancel()
	if err != nil {
		st.finish(websocket.StatusInternalError, "screen.sock unavailable")
		readCancel()
		<-readDone
		return
	}
	if !st.attach(uc) {
		_ = uc.Close()
		readCancel()
		<-readDone
		return
	}
	hostDone := make(chan struct{})
	go func() {
		defer close(hostDone)
		st.hostToBrowser(readCtx, uc)
	}()
	<-st.done
	readCancel()
	<-readDone
	<-hostDone
}

// bridgeStream relays one browser WebSocket to one screen.sock connection.
type bridgeStream struct {
	ws          *websocket.Conn
	uc          net.Conn
	mu          sync.Mutex
	aborted     bool
	closed      bool
	earlyFrames [][]byte
	done        chan struct{}
	finished    atomic.Bool
	// allowInput is set only after a host hello advertises interact or debug
	// rights; before any hello, and for view, every input record is refused.
	allowInput atomic.Bool
}

func (st *bridgeStream) abort() {
	st.mu.Lock()
	st.aborted = true
	ws, uc := st.ws, st.uc
	st.mu.Unlock()
	if ws != nil {
		_ = ws.CloseNow()
	}
	if uc != nil {
		_ = uc.Close()
	}
}

// finish tears the stream down once; later callers return at once so the
// pump still blocked in Read is never stuck behind the close handshake.
func (st *bridgeStream) finish(code websocket.StatusCode, reason string) {
	if !st.finished.CompareAndSwap(false, true) {
		return
	}
	st.mu.Lock()
	st.closed = true
	uc := st.uc
	ws := st.ws
	st.mu.Unlock()
	if uc != nil {
		_ = uc.Close()
	}
	if ws != nil {
		_ = ws.Close(code, reason)
	}
	close(st.done)
}

// attach flushes any validated early c2h frames buffered while ResolveSocket
// was pending and publishes uc to browserToHost without reordering or
// concurrent writes. Returns false if the stream already closed or failed.
func (st *bridgeStream) attach(uc net.Conn) bool {
	for {
		st.mu.Lock()
		if st.aborted || st.closed {
			st.mu.Unlock()
			return false
		}
		if len(st.earlyFrames) == 0 {
			st.uc = uc
			st.mu.Unlock()
			return true
		}
		batch := st.earlyFrames
		st.earlyFrames = nil
		st.mu.Unlock()
		for _, msg := range batch {
			_ = uc.SetWriteDeadline(time.Now().Add(hostWriteTimeout))
			if _, err := uc.Write(msg); err != nil {
				st.finish(websocket.StatusGoingAway, "screen.sock write failed")
				return false
			}
		}
	}
}

// hostToBrowser forwards every framed h2c record as one binary WS message.
func (st *bridgeStream) hostToBrowser(ctx context.Context, uc net.Conn) {
	var hdr [4]byte
	for {
		if _, err := io.ReadFull(uc, hdr[:]); err != nil {
			st.finish(websocket.StatusNormalClosure, "screen.sock closed")
			return
		}
		n := binary.BigEndian.Uint32(hdr[:])
		if n < 1 || n > maxHostRecordBytes {
			st.finish(websocket.StatusProtocolError, "screen.sock framing error")
			return
		}
		msg := make([]byte, 4+int(n))
		copy(msg, hdr[:])
		if _, err := io.ReadFull(uc, msg[4:]); err != nil {
			st.finish(websocket.StatusNormalClosure, "screen.sock closed")
			return
		}
		if msg[4] == recordHello {
			var hello struct {
				Protocol string `json:"protocol"`
				Rights   string `json:"rights"`
			}
			allow := false
			if json.Unmarshal(msg[5:], &hello) == nil && hello.Protocol == "device-slot-screen/2" {
				allow = hello.Rights == "interact" || hello.Rights == "debug"
			}
			st.allowInput.Store(allow)
		}
		if err := st.ws.Write(ctx, websocket.MessageBinary, msg); err != nil {
			st.finish(websocket.StatusGoingAway, "browser write failed")
			return
		}
	}
}

// browserToHost validates that every WS message is exactly one c2h record and
// forwards it, refusing input while the host advertised view-only rights or
// before the initial host hello. Before screen.sock is dialed, valid control
// and ack frames are buffered (bounded) so ws.Read stays live to detect
// client disconnects immediately.
func (st *bridgeStream) browserToHost(ctx context.Context) {
	var cachedUC net.Conn
	for {
		typ, msg, err := st.ws.Read(ctx)
		if err != nil {
			st.finish(websocket.StatusNormalClosure, "browser closed")
			return
		}
		if typ != websocket.MessageBinary {
			st.finish(websocket.StatusUnsupportedData, "binary frames only")
			return
		}
		if len(msg) < 5 || int(binary.BigEndian.Uint32(msg[:4])) != len(msg)-4 {
			st.finish(websocket.StatusProtocolError, "one framed record per message required")
			return
		}
		switch msg[4] {
		case recordInput:
			if !st.allowInput.Load() {
				if err := st.refuseInput(ctx, msg[5:]); err != nil {
					st.finish(websocket.StatusGoingAway, "browser write failed")
					return
				}
				continue
			}
		case recordAck, recordControl:
		default:
			st.finish(websocket.StatusPolicyViolation, "record type not allowed from browser")
			return
		}
		uc := cachedUC
		if uc == nil {
			st.mu.Lock()
			if st.uc == nil {
				if len(st.earlyFrames) >= maxPendingClientFrames {
					st.mu.Unlock()
					st.finish(websocket.StatusPolicyViolation, "too many frames before stream ready")
					return
				}
				st.earlyFrames = append(st.earlyFrames, msg)
				st.mu.Unlock()
				continue
			}
			uc = st.uc
			st.mu.Unlock()
			cachedUC = uc
		}
		_ = uc.SetWriteDeadline(time.Now().Add(hostWriteTimeout))
		if _, err := uc.Write(msg); err != nil {
			st.finish(websocket.StatusGoingAway, "screen.sock write failed")
			return
		}
	}
}

// refuseInput answers a refused input record with the same RecordAck the host
// returns for view rights (service_not_allowed), without forwarding it.
func (st *bridgeStream) refuseInput(ctx context.Context, body []byte) error {
	var in struct {
		ID uint64 `json:"id"`
	}
	_ = json.Unmarshal(body, &in)
	ack := map[string]any{
		"ok":      false,
		"code":    string(envelope.CodeServiceNotAllowed),
		"message": "screen rights do not allow input injection",
	}
	if in.ID > 0 {
		ack["id"] = in.ID
	}
	raw, err := json.Marshal(ack)
	if err != nil {
		return err
	}
	rec := make([]byte, 5+len(raw))
	binary.BigEndian.PutUint32(rec[:4], uint32(1+len(raw)))
	rec[4] = recordAck
	copy(rec[5:], raw)
	return st.ws.Write(ctx, websocket.MessageBinary, rec)
}

func decodeStrictBody(r io.Reader, dst any) error {
	if r == nil {
		return errors.New("missing body")
	}
	raw, err := io.ReadAll(io.LimitReader(r, maxJSONBodyBytes+1))
	if err != nil {
		return err
	}
	if len(raw) == 0 || len(raw) > maxJSONBodyBytes {
		return errors.New("body size out of bounds")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing data")
	}
	return nil
}

func randomToken256() (string, error) {
	var buf [tokenRandomBytes]byte
	if _, err := io.ReadFull(rand.Reader, buf[:]); err != nil {
		return "", envelope.New(envelope.CodeInternal, "generate screen ui token: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(true)
	_ = enc.Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
