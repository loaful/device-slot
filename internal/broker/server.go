// Package broker implements the routing-only rendezvous and ciphertext relay
// server (spec §1, §2, H6).
//
// Security invariants:
//   - Routing-only: relays control requests and opaque WebSocket binary frames;
//     can never mint, extend, or authorize a lease.
//   - TLS terminates at the front reverse proxy on shared port 443, so control
//     plane authentication happens inside the WebSocket via Ed25519 challenge-
//     response (or explicitly unverified diskless admission).
//   - WebSocket compression (permessage-deflate) is always disabled (spec §7, H12).
//   - os/exec and process-start APIs are transitively unreachable (internal/archtest).
package broker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/relayproto"
	"github.com/loaful/device-slot/internal/sanitize"
)

const (
	defaultPathPrefix        = "/slot"
	defaultRendezvousTimeout = 15 * time.Second
	maxControlMessageBytes   = 512 * 1024
	maxDataMessageBytes      = 512 * 1024
	defaultMaxPendingRend    = 1024
	defaultMaxControlConns   = 512
	defaultMaxActiveChannels = 512
	defaultMaxHostOwners     = 1024
	defaultHostOwnerTTL      = 1 * time.Hour
	defaultLendMaxWait       = 10 * time.Minute
	hardMaxLendWait          = 10 * time.Minute
	defaultLendMaxPending    = 512
	defaultLendMaxActive     = 256
	defaultLendMaxBytes      = 256 * 1024
	defaultLendMaxFrames     = 256
	defaultLendRatePerMin    = 120
)

// Observer provides optional read-only inspection or adversarial fault-injection
// hooks for security tests (TestBrokerUntrusted, TestTunnelBarrier, TestDeviceCode).
// Production servers leave Observer nil.
type Observer interface {
	// OnDataFrame is invoked on every raw WebSocket binary frame spliced across
	// a data channel. direction is "c2h" or "h2c". Returning drop=true drops
	// the frame; returning a non-nil slice replaces the forwarded bytes.
	OnDataFrame(leaseID, channel, direction string, raw []byte) (out []byte, drop bool)
	// OnControlRoute is invoked when routing a request/response between caller
	// and host. It may inspect or tamper with msg in adversarial tests.
	OnControlRoute(direction string, msg *relayproto.ControlMessage)
}

// Config configures a routing-only broker Server.
type Config struct {
	BrokerID          string
	PathPrefix        string
	StateDir          string
	RequireCallerAuth bool // when true, named callers must present a valid auth login token; diskless callers remain permitted for §2.1
	RendezvousTimeout time.Duration
	MaxControlConns   int
	MaxActiveChannels int
	MaxPendingRend    int
	MaxAuthSessions   int
	MaxHostOwners     int
	HostOwnerTTL      time.Duration
	LendMaxWait       time.Duration // default 10m, hard-capped at 10m
	LendMaxPending    int           // default 512; independent from MaxPendingRend (/v1/data); <0 disables
	LendMaxActive     int           // default 256; independent from MaxActiveChannels (/v1/data); <0 disables
	LendMaxBytes      int64         // default 256 KiB; <0 disables
	LendMaxFrames     int64         // default 256; <0 disables
	LendRatePerMin    int           // default 120; <0 disables
	Now               func() time.Time
	Observer          Observer
}

// Status describes the broker's live runtime state (`broker status`).
type Status struct {
	BrokerID       string                   `json:"broker_id"`
	PathPrefix     string                   `json:"path_prefix"`
	ConnectedHosts int                      `json:"connected_hosts"`
	ActiveChannels int                      `json:"active_channels"`
	ActiveAuths    int                      `json:"active_auth_sessions"`
	Hosts          []relayproto.HostSummary `json:"hosts"`
}

// Server is the routing-only HTTP/WebSocket rendezvous and ciphertext relay.
// It is the sole network listener in the device-slot relay architecture and
// mounts cleanly under PathPrefix (default /slot) behind a shared-443 reverse
// proxy (spec §2).
type Server struct {
	cfg    Config
	prefix string
	auth   *AuthStore
	mux    *http.ServeMux
	// handler is mux behind openAliasGuard; Handler and Serve use it.
	handler http.Handler

	// lifeMu serializes handler admission, pre-upgrade control capacity
	// reservation, WebSocket tracking (including pre-auth sockets), standalone
	// listener/server publication, and Close() shutdown (S1-05, S1-07).
	lifeMu       sync.Mutex
	closing      bool
	controlSlots int
	liveConns    map[*websocket.Conn]context.CancelFunc
	httpServer   *http.Server
	ln           net.Listener

	mu                  sync.RWMutex
	hosts               map[string]*hostConn
	hostOwners          map[string]hostOwnerRecord // hostID -> owning Ed25519 pubB64 + lastSeen (bounded, S1-07)
	callers             map[*callerConn]struct{}
	pendingData         map[string]*pendingChannel
	pendingLend         map[string]*pendingLendChannel
	pendingLendInFlight int
	activeLend          map[string]*pendingLendChannel
	activeLendSplic     atomic.Int64
	lendRateWin         time.Time
	lendRateCnt         int
	lendGen             atomic.Uint64
	activeSplic         atomic.Int64
	corrSeq             atomic.Uint64
	partitioned         atomic.Bool

	closeCh   chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

type hostOwnerRecord struct {
	pubB64   string
	lastSeen time.Time
}

type hostConn struct {
	hostID    string
	pubB64    string
	ws        *websocket.Conn
	writeMu   sync.Mutex
	mu        sync.RWMutex
	slots     []relayproto.AnnouncedSlot
	updatedAt time.Time
	pending   map[string]chan relayproto.ControlMessage
}

type callerConn struct {
	role      string
	principal string
	tokenHash string
	hasToken  bool
	ws        *websocket.Conn
	writeMu   sync.Mutex
}

type pendingChannel struct {
	hostWS   *websocket.Conn
	callerWS *websocket.Conn
	ready    chan struct{}
	done     chan struct{}
}

// NewServer constructs a routing-only broker ready to serve via Handler() or
// ListenAndServe().
func NewServer(cfg Config) (*Server, error) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.BrokerID == "" {
		var b [6]byte
		_, _ = rand.Read(b[:])
		cfg.BrokerID = "brk-" + hex.EncodeToString(b[:])
	}
	prefix := strings.TrimSpace(cfg.PathPrefix)
	if prefix == "" {
		prefix = defaultPathPrefix
	}
	if !strings.HasPrefix(prefix, "/") {
		prefix = "/" + prefix
	}
	prefix = strings.TrimRight(prefix, "/")
	if cfg.RendezvousTimeout <= 0 {
		cfg.RendezvousTimeout = defaultRendezvousTimeout
	}
	if cfg.MaxControlConns <= 0 {
		cfg.MaxControlConns = defaultMaxControlConns
	}
	if cfg.MaxActiveChannels <= 0 {
		cfg.MaxActiveChannels = defaultMaxActiveChannels
	}
	if cfg.MaxPendingRend <= 0 {
		cfg.MaxPendingRend = defaultMaxPendingRend
	}
	if cfg.MaxAuthSessions <= 0 {
		cfg.MaxAuthSessions = defaultMaxAuthSessions
	}
	if cfg.MaxHostOwners <= 0 {
		cfg.MaxHostOwners = defaultMaxHostOwners
	}
	if cfg.HostOwnerTTL <= 0 {
		cfg.HostOwnerTTL = defaultHostOwnerTTL
	}
	if cfg.LendMaxWait <= 0 || cfg.LendMaxWait > hardMaxLendWait {
		cfg.LendMaxWait = defaultLendMaxWait
	}
	if cfg.LendMaxPending == 0 {
		cfg.LendMaxPending = defaultLendMaxPending
	} else if cfg.LendMaxPending < 0 {
		cfg.LendMaxPending = 0
	}
	if cfg.LendMaxActive == 0 {
		cfg.LendMaxActive = defaultLendMaxActive
	} else if cfg.LendMaxActive < 0 {
		cfg.LendMaxActive = 0
	}
	if cfg.LendMaxBytes == 0 {
		cfg.LendMaxBytes = defaultLendMaxBytes
	} else if cfg.LendMaxBytes < 0 {
		cfg.LendMaxBytes = 0
	}
	if cfg.LendMaxFrames == 0 {
		cfg.LendMaxFrames = defaultLendMaxFrames
	} else if cfg.LendMaxFrames < 0 {
		cfg.LendMaxFrames = 0
	}
	if cfg.LendRatePerMin == 0 {
		cfg.LendRatePerMin = defaultLendRatePerMin
	} else if cfg.LendRatePerMin < 0 {
		cfg.LendRatePerMin = 0
	}

	authStore, err := NewAuthStoreWithLimit(cfg.StateDir, cfg.Now, cfg.MaxAuthSessions)
	if err != nil {
		return nil, err
	}

	s := &Server{
		cfg:         cfg,
		prefix:      prefix,
		auth:        authStore,
		liveConns:   map[*websocket.Conn]context.CancelFunc{},
		hosts:       map[string]*hostConn{},
		hostOwners:  map[string]hostOwnerRecord{},
		callers:     map[*callerConn]struct{}{},
		pendingData: map[string]*pendingChannel{},
		pendingLend: map[string]*pendingLendChannel{},
		activeLend:  map[string]*pendingLendChannel{},
		closeCh:     make(chan struct{}),
	}

	mux := http.NewServeMux()
	mux.HandleFunc(prefix+"/healthz", s.handleHealthz)
	mux.HandleFunc(prefix+"/open", s.handleOpen)
	mux.HandleFunc(prefix+"/v1/status", s.handleStatus)
	mux.HandleFunc(prefix+"/v1/auth/login", s.handleAuthLogin)
	mux.HandleFunc(prefix+"/v1/auth/logout", s.handleAuthLogout)
	mux.HandleFunc(prefix+"/v1/auth/status", s.handleAuthStatus)
	mux.HandleFunc(prefix+"/v1/control", s.handleControlWS)
	mux.HandleFunc(prefix+"/v1/data", s.handleDataWS)
	mux.HandleFunc(prefix+"/v1/lend", s.handleLendWS)
	s.mux = mux
	s.handler = openAliasGuard(prefix+"/open", mux)
	return s, nil
}

// PathPrefix returns the normalized HTTP path prefix (e.g. "/slot").
func (s *Server) PathPrefix() string { return s.prefix }

// BrokerID returns this broker instance's identifier.
func (s *Server) BrokerID() string { return s.cfg.BrokerID }

// Auth returns the broker's revocable auth session store.
func (s *Server) Auth() *AuthStore { return s.auth }

// Handler returns the http.Handler serving all broker endpoints under PathPrefix.
func (s *Server) Handler() http.Handler { return s.handler }

// admitHandler atomically checks !closing and increments s.wg under lifeMu so
// Close() can never race with new handlers joining WaitGroup (S1-05).
func (s *Server) admitHandler() bool {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if s.closing {
		return false
	}
	s.wg.Add(1)
	return true
}

func (s *Server) trackConn(ws *websocket.Conn, cancel context.CancelFunc) bool {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if s.closing {
		return false
	}
	s.liveConns[ws] = cancel
	return true
}

func (s *Server) untrackConn(ws *websocket.Conn) {
	s.lifeMu.Lock()
	delete(s.liveConns, ws)
	s.lifeMu.Unlock()
}

// ListenAndServe binds addr and serves HTTP/WebSocket requests until Close.
func (s *Server) ListenAndServe(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return envelope.New(envelope.CodeInternal, "broker listen %s: %v", addr, err)
	}
	return s.Serve(ln)
}

// admitControlHandler atomically checks !closing, reserves one control
// capacity slot BEFORE WebSocket upgrade (holding it through challenge,
// handshake, and teardown), and increments s.wg (S1-05, S1-07).
func (s *Server) admitControlHandler() (closing bool, capReached bool) {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if s.closing {
		return true, false
	}
	if s.controlSlots >= s.cfg.MaxControlConns {
		return false, true
	}
	s.controlSlots++
	s.wg.Add(1)
	return false, false
}

func (s *Server) releaseControlHandler() {
	s.lifeMu.Lock()
	s.controlSlots--
	s.lifeMu.Unlock()
	s.wg.Done()
}

// Serve serves HTTP/WebSocket requests on ln until Close.
func (s *Server) Serve(ln net.Listener) error {
	srv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	// Publish ln and httpServer in the same critical section as the closing
	// check so Close() can never miss a concurrently starting Serve() (S1-05).
	s.lifeMu.Lock()
	if s.closing {
		s.lifeMu.Unlock()
		_ = ln.Close()
		return nil
	}
	s.ln = ln
	s.httpServer = srv
	s.lifeMu.Unlock()

	err := srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Addr returns the bound listener address when started via Serve/ListenAndServe.
func (s *Server) Addr() string {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

// SetPartition simulates a network partition on the broker for barrier tests:
// when partitioned=true, spliced data frames are dropped and routed control
// traffic fails with broker_unreachable until cleared.
func (s *Server) SetPartition(partitioned bool) {
	s.partitioned.Store(partitioned)
}

// DisconnectAll drops every active host, caller, pre-auth, and data WebSocket
// (simulating a broker crash/restart for host re-announce tests).
func (s *Server) DisconnectAll() {
	s.lifeMu.Lock()
	conns := make([]*websocket.Conn, 0, len(s.liveConns))
	cancels := make([]context.CancelFunc, 0, len(s.liveConns))
	for ws, cancel := range s.liveConns {
		conns = append(conns, ws)
		if cancel != nil {
			cancels = append(cancels, cancel)
		}
	}
	s.lifeMu.Unlock()

	for _, c := range cancels {
		c()
	}
	for _, ws := range conns {
		_ = ws.CloseNow()
	}
}

// Close rejects new WebSocket admissions immediately, cancels and closes every
// active WebSocket (including pre-auth control sockets), shuts down any bound
// HTTP server, and waits for active handlers bounded by ctx (S1-05).
func (s *Server) Close(ctx context.Context) error {
	s.lifeMu.Lock()
	s.closing = true
	s.closeOnce.Do(func() { close(s.closeCh) })
	srv := s.httpServer
	ln := s.ln
	conns := make([]*websocket.Conn, 0, len(s.liveConns))
	cancels := make([]context.CancelFunc, 0, len(s.liveConns))
	for ws, cancel := range s.liveConns {
		conns = append(conns, ws)
		if cancel != nil {
			cancels = append(cancels, cancel)
		}
	}
	s.lifeMu.Unlock()

	for _, c := range cancels {
		c()
	}
	for _, ws := range conns {
		_ = ws.CloseNow()
	}

	var srvErr error
	if srv != nil {
		srvErr = srv.Shutdown(ctx)
	} else if ln != nil {
		srvErr = ln.Close()
	}

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return srvErr
	case <-ctx.Done():
		if srvErr != nil {
			return srvErr
		}
		return ctx.Err()
	}
}

// StatusSnapshot returns the current live broker status.
func (s *Server) StatusSnapshot() Status {
	s.mu.RLock()
	hosts := make([]relayproto.HostSummary, 0, len(s.hosts))
	for _, h := range s.hosts {
		h.mu.RLock()
		slots := append([]relayproto.AnnouncedSlot(nil), h.slots...)
		upd := h.updatedAt.UTC().Format(time.RFC3339)
		h.mu.RUnlock()
		hosts = append(hosts, relayproto.HostSummary{
			HostID:    h.hostID,
			HostPub:   h.pubB64,
			Slots:     slots,
			UpdatedAt: upd,
		})
	}
	s.mu.RUnlock()
	sort.Slice(hosts, func(i, j int) bool { return hosts[i].HostID < hosts[j].HostID })
	return Status{
		BrokerID:       s.cfg.BrokerID,
		PathPrefix:     s.prefix,
		ConnectedHosts: len(hosts),
		ActiveChannels: int(s.activeSplic.Load()),
		ActiveAuths:    s.auth.ActiveCount(),
		Hosts:          hosts,
	}
}

func writeJSONResp(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONResp(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": true, "broker_id": s.cfg.BrokerID})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONResp(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": true, "data": s.StatusSnapshot()})
}

type authLoginReq struct {
	Principal string `json:"principal"`
	PubKey    string `json:"pub_key"`
	Sig       string `json:"sig"`
	Nonce     string `json:"nonce"`
	Timestamp int64  `json:"timestamp"`
	TTLSec    int    `json:"ttl_sec,omitempty"`
}

func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONResp(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "code": string(envelope.CodeUsageError), "error": "method not allowed"})
		return
	}
	var req authLoginReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&req); err != nil {
		writeJSONResp(w, http.StatusBadRequest, map[string]any{"ok": false, "code": string(envelope.CodeInvalidInput), "error": "invalid login json"})
		return
	}
	ttl := time.Duration(req.TTLSec) * time.Second
	token, sess, err := s.auth.Issue(req.Principal, req.PubKey, req.Sig, req.Nonce, req.Timestamp, ttl)
	if err != nil {
		ae := envelope.As(err)
		status := http.StatusUnauthorized
		if ae.Code == envelope.CodeResourceLocked {
			status = http.StatusTooManyRequests
		}
		writeJSONResp(w, status, map[string]any{"ok": false, "code": string(ae.Code), "error": ae.Message})
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{
		"ok":         true,
		"token":      token,
		"principal":  sess.Principal,
		"pub_key":    sess.PubKey,
		"issued_at":  sess.IssuedAt,
		"expires_at": sess.ExpiresAt,
		"broker_id":  s.cfg.BrokerID,
	})
}

type authTokenReq struct {
	Token     string `json:"token"`
	Principal string `json:"principal,omitempty"`
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONResp(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "code": string(envelope.CodeUsageError), "error": "method not allowed"})
		return
	}
	var req authTokenReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&req); err != nil {
		writeJSONResp(w, http.StatusBadRequest, map[string]any{"ok": false, "code": string(envelope.CodeInvalidInput), "error": "invalid logout json"})
		return
	}
	revoked, err := s.auth.Revoke(req.Token)
	if err != nil {
		ae := envelope.As(err)
		writeJSONResp(w, http.StatusInternalServerError, map[string]any{"ok": false, "code": string(ae.Code), "error": ae.Message})
		return
	}
	if revoked && req.Token != "" {
		th := hashToken(req.Token)
		s.mu.RLock()
		for c := range s.callers {
			if c.tokenHash == th {
				_ = c.ws.CloseNow()
			}
		}
		s.mu.RUnlock()
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": true, "revoked": revoked})
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONResp(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "code": string(envelope.CodeUsageError), "error": "method not allowed"})
		return
	}
	var req authTokenReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&req); err != nil {
		writeJSONResp(w, http.StatusBadRequest, map[string]any{"ok": false, "code": string(envelope.CodeInvalidInput), "error": "invalid auth status json"})
		return
	}
	sess, active := s.auth.Validate(req.Token, req.Principal, nil)
	if !active {
		writeJSONResp(w, http.StatusOK, map[string]any{"ok": true, "active": false})
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{
		"ok":         true,
		"active":     true,
		"principal":  sess.Principal,
		"pub_key":    sess.PubKey,
		"expires_at": sess.ExpiresAt,
	})
}

// --- Control WebSocket (<prefix>/v1/control) ---

func (s *Server) handleControlWS(w http.ResponseWriter, r *http.Request) {
	isClosing, capReached := s.admitControlHandler()
	if isClosing {
		writeJSONResp(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "code": string(envelope.CodeBrokerUnreachable), "error": "broker is closing"})
		return
	}
	if capReached {
		writeJSONResp(w, http.StatusTooManyRequests, map[string]any{"ok": false, "code": string(envelope.CodeResourceLocked), "error": "broker control connection limit reached"})
		return
	}
	defer s.releaseControlHandler()

	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		CompressionMode:    websocket.CompressionDisabled,
		InsecureSkipVerify: true, // Auth occurs strictly inside the WS (spec §2).
	})
	if err != nil {
		return
	}
	ws.SetReadLimit(maxControlMessageBytes)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	if !s.trackConn(ws, cancel) {
		_ = ws.CloseNow()
		return
	}
	defer func() {
		s.untrackConn(ws)
		_ = ws.CloseNow()
	}()

	var nonceBytes [32]byte
	if _, err := rand.Read(nonceBytes[:]); err != nil {
		return
	}
	nonce := hex.EncodeToString(nonceBytes[:])
	if err := writeWSJSON(ctx, ws, relayproto.ControlMessage{
		Type:     relayproto.TypeChallenge,
		BrokerID: s.cfg.BrokerID,
		Nonce:    nonce,
	}); err != nil {
		return
	}

	authCtx, authCancel := context.WithTimeout(ctx, 10*time.Second)
	var hello relayproto.ControlMessage
	err = readWSJSON(authCtx, ws, &hello)
	authCancel()
	if err != nil || hello.Type != relayproto.TypeHello {
		_ = writeWSJSON(ctx, ws, relayproto.ControlMessage{Type: relayproto.TypeWelcome, OK: false, Code: string(envelope.CodeTicketInvalid), Error: "expected hello"})
		return
	}

	switch hello.Role {
	case relayproto.RoleHost:
		if sanitize.Check(sanitize.ID, hello.ID) != "" {
			_ = writeWSJSON(ctx, ws, relayproto.ControlMessage{Type: relayproto.TypeWelcome, OK: false, Code: string(envelope.CodeInvalidInput), Error: "invalid host id"})
			return
		}
		if _, ok := relayproto.VerifyHello(hello.PubKey, hello.Sig, s.cfg.BrokerID, nonce, relayproto.RoleHost, hello.ID); !ok {
			_ = writeWSJSON(ctx, ws, relayproto.ControlMessage{Type: relayproto.TypeWelcome, OK: false, Code: string(envelope.CodeTicketInvalid), Error: "host challenge signature failed"})
			return
		}
		hc, admitted, errMsg := s.admitHostConn(hello.ID, hello.PubKey, ws)
		if !admitted {
			_ = writeWSJSON(ctx, ws, relayproto.ControlMessage{Type: relayproto.TypeWelcome, OK: false, Code: string(envelope.CodeHeldByOther), Error: errMsg})
			return
		}
		if err := writeWSJSON(ctx, ws, relayproto.ControlMessage{Type: relayproto.TypeWelcome, OK: true, BrokerID: s.cfg.BrokerID}); err != nil {
			s.removeHostConn(hc)
			return
		}
		s.serveHostControl(ctx, hc)

	case relayproto.RoleCaller:
		if sanitize.Check(sanitize.ID, hello.ID) != "" {
			_ = writeWSJSON(ctx, ws, relayproto.ControlMessage{Type: relayproto.TypeWelcome, OK: false, Code: string(envelope.CodeInvalidInput), Error: "invalid caller principal"})
			return
		}
		pub, ok := relayproto.VerifyHello(hello.PubKey, hello.Sig, s.cfg.BrokerID, nonce, relayproto.RoleCaller, hello.ID)
		if !ok {
			_ = writeWSJSON(ctx, ws, relayproto.ControlMessage{Type: relayproto.TypeWelcome, OK: false, Code: string(envelope.CodeTicketInvalid), Error: "caller challenge signature failed"})
			return
		}
		var tokHash string
		hasToken := s.cfg.RequireCallerAuth || hello.Token != ""
		if hasToken {
			if _, valid := s.auth.Validate(hello.Token, hello.ID, pub); !valid {
				_ = writeWSJSON(ctx, ws, relayproto.ControlMessage{Type: relayproto.TypeWelcome, OK: false, Code: string(envelope.CodeTicketInvalid), Error: "broker auth session invalid or revoked"})
				return
			}
			tokHash = hashToken(hello.Token)
		}
		cc := &callerConn{
			role:      relayproto.RoleCaller,
			principal: hello.ID,
			tokenHash: tokHash,
			hasToken:  hasToken,
			ws:        ws,
		}
		// Register caller BEFORE re-validating token so concurrent logout cannot
		// miss this connection (S1-04).
		s.mu.Lock()
		s.callers[cc] = struct{}{}
		s.mu.Unlock()
		if hasToken {
			if _, valid := s.auth.ValidateHash(tokHash, hello.ID, pub); !valid {
				s.removeCallerConn(cc)
				_ = writeWSJSON(ctx, ws, relayproto.ControlMessage{Type: relayproto.TypeWelcome, OK: false, Code: string(envelope.CodeTicketInvalid), Error: "broker auth session revoked"})
				return
			}
		}
		if err := writeWSJSON(ctx, ws, relayproto.ControlMessage{Type: relayproto.TypeWelcome, OK: true, BrokerID: s.cfg.BrokerID}); err != nil {
			s.removeCallerConn(cc)
			return
		}
		s.serveCallerControl(ctx, cc)

	case relayproto.RoleDisklessCaller:
		// Diskless callers present NO principal and NO stored token (spec §2.1).
		if hello.ID != "" || hello.Token != "" {
			_ = writeWSJSON(ctx, ws, relayproto.ControlMessage{Type: relayproto.TypeWelcome, OK: false, Code: string(envelope.CodeInvalidInput), Error: "diskless caller must not present principal or token"})
			return
		}
		cc := &callerConn{
			role: relayproto.RoleDisklessCaller,
			ws:   ws,
		}
		s.mu.Lock()
		s.callers[cc] = struct{}{}
		s.mu.Unlock()
		if err := writeWSJSON(ctx, ws, relayproto.ControlMessage{Type: relayproto.TypeWelcome, OK: true, BrokerID: s.cfg.BrokerID}); err != nil {
			s.removeCallerConn(cc)
			return
		}
		s.serveCallerControl(ctx, cc)

	default:
		_ = writeWSJSON(ctx, ws, relayproto.ControlMessage{Type: relayproto.TypeWelcome, OK: false, Code: string(envelope.CodeInvalidInput), Error: "unknown control role"})
	}
}

// admitHostConn enforces host-route key ownership with bounded disconnected
// retention (S1-07): while hostID is connected or within HostOwnerTTL, another
// key cannot hijack or replace that route; expired or excess disconnected
// entries are pruned/evicted so retained route identities stay bounded.
func (s *Server) admitHostConn(hostID, pubB64 string, ws *websocket.Conn) (*hostConn, bool, string) {
	now := s.cfg.Now()
	hc := &hostConn{
		hostID:    hostID,
		pubB64:    pubB64,
		ws:        ws,
		updatedAt: now,
		pending:   map[string]chan relayproto.ControlMessage{},
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	s.pruneHostOwnersLocked(now)
	if rec, owned := s.hostOwners[hostID]; owned && rec.pubB64 != pubB64 {
		return nil, false, "host route " + hostID + " is owned by another key"
	}
	if _, exists := s.hostOwners[hostID]; !exists && len(s.hostOwners) >= s.cfg.MaxHostOwners {
		if !s.evictOldestDisconnectedHostOwnerLocked() {
			return nil, false, "broker host route capacity reached"
		}
	}
	s.hostOwners[hostID] = hostOwnerRecord{pubB64: pubB64, lastSeen: now}
	if old, exists := s.hosts[hostID]; exists {
		_ = old.ws.CloseNow()
	}
	s.hosts[hostID] = hc
	return hc, true, ""
}

func (s *Server) pruneHostOwnersLocked(now time.Time) {
	for id, rec := range s.hostOwners {
		if _, live := s.hosts[id]; live {
			continue
		}
		if now.Sub(rec.lastSeen) >= s.cfg.HostOwnerTTL {
			delete(s.hostOwners, id)
		}
	}
}

func (s *Server) evictOldestDisconnectedHostOwnerLocked() bool {
	var oldestID string
	var oldestTime time.Time
	found := false
	for id, rec := range s.hostOwners {
		if _, live := s.hosts[id]; live {
			continue
		}
		if !found || rec.lastSeen.Before(oldestTime) {
			oldestID = id
			oldestTime = rec.lastSeen
			found = true
		}
	}
	if found {
		delete(s.hostOwners, oldestID)
	}
	return found
}

// HostOwnerCount returns the number of retained host route ownership entries.
func (s *Server) HostOwnerCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.hostOwners)
}

func (s *Server) removeHostConn(hc *hostConn) {
	s.mu.Lock()
	if s.hosts[hc.hostID] == hc {
		delete(s.hosts, hc.hostID)
		if rec, ok := s.hostOwners[hc.hostID]; ok && rec.pubB64 == hc.pubB64 {
			rec.lastSeen = s.cfg.Now()
			s.hostOwners[hc.hostID] = rec
		}
	}
	s.mu.Unlock()
	hc.mu.Lock()
	for reqID, ch := range hc.pending {
		delete(hc.pending, reqID)
		close(ch)
	}
	hc.mu.Unlock()
}

func (s *Server) removeCallerConn(cc *callerConn) {
	s.mu.Lock()
	delete(s.callers, cc)
	s.mu.Unlock()
}

func (s *Server) serveHostControl(ctx context.Context, hc *hostConn) {
	defer s.removeHostConn(hc)

	for {
		var msg relayproto.ControlMessage
		if err := readWSJSON(ctx, hc.ws, &msg); err != nil {
			return
		}
		switch msg.Type {
		case relayproto.TypeHostAnnounce:
			slots := make([]relayproto.AnnouncedSlot, len(msg.Slots))
			copy(slots, msg.Slots)
			for i := range slots {
				slots[i].HostID = hc.hostID
			}
			hc.mu.Lock()
			hc.slots = slots
			hc.updatedAt = s.cfg.Now()
			hc.mu.Unlock()

		case relayproto.TypeRouteResp:
			if s.cfg.Observer != nil {
				s.cfg.Observer.OnControlRoute("h2c", &msg)
			}
			hc.mu.Lock()
			ch := hc.pending[msg.RequestID]
			delete(hc.pending, msg.RequestID)
			hc.mu.Unlock()
			if ch != nil {
				select {
				case ch <- msg:
				default:
				}
			}

		case relayproto.TypePreemptNotice:
			if s.partitioned.Load() {
				continue
			}
			s.broadcastPreempt(ctx, msg)
		}
	}
}

func (s *Server) broadcastPreempt(ctx context.Context, notice relayproto.ControlMessage) {
	s.mu.RLock()
	callers := make([]*callerConn, 0, len(s.callers))
	for c := range s.callers {
		callers = append(callers, c)
	}
	s.mu.RUnlock()
	for _, c := range callers {
		c.writeMu.Lock()
		wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_ = writeWSJSON(wctx, c.ws, notice)
		cancel()
		c.writeMu.Unlock()
	}
}

func (s *Server) callerSessionValid(cc *callerConn) bool {
	if !cc.hasToken {
		return true
	}
	_, ok := s.auth.ValidateHash(cc.tokenHash, cc.principal, nil)
	return ok
}

func (s *Server) serveCallerControl(ctx context.Context, cc *callerConn) {
	defer s.removeCallerConn(cc)

	for {
		var msg relayproto.ControlMessage
		if err := readWSJSON(ctx, cc.ws, &msg); err != nil {
			return
		}
		// Enforce token lifetime & server-side revocation on every request over
		// already-open control WebSockets (S1-04).
		if !s.callerSessionValid(cc) {
			respType := relayproto.TypeRouteResp
			if msg.Type == relayproto.TypeListSlotsReq {
				respType = relayproto.TypeListSlotsResp
			}
			cc.writeMu.Lock()
			_ = writeWSJSON(ctx, cc.ws, relayproto.ControlMessage{
				Type:      respType,
				RequestID: msg.RequestID,
				OK:        false,
				Code:      string(envelope.CodeTicketInvalid),
				Error:     "broker auth session expired or revoked",
			})
			cc.writeMu.Unlock()
			return
		}

		switch msg.Type {
		case relayproto.TypeListSlotsReq:
			snap := s.StatusSnapshot()
			var allSlots []relayproto.AnnouncedSlot
			for _, h := range snap.Hosts {
				allSlots = append(allSlots, h.Slots...)
			}
			cc.writeMu.Lock()
			_ = writeWSJSON(ctx, cc.ws, relayproto.ControlMessage{
				Type:      relayproto.TypeListSlotsResp,
				RequestID: msg.RequestID,
				OK:        true,
				Hosts:     snap.Hosts,
				Slots:     allSlots,
			})
			cc.writeMu.Unlock()

		case relayproto.TypeRouteReq:
			resp := s.routeToHost(ctx, cc, msg)
			cc.writeMu.Lock()
			_ = writeWSJSON(ctx, cc.ws, resp)
			cc.writeMu.Unlock()
		}
	}
}

func (s *Server) routeToHost(ctx context.Context, cc *callerConn, req relayproto.ControlMessage) relayproto.ControlMessage {
	origReqID := req.RequestID
	if s.partitioned.Load() {
		return relayproto.ControlMessage{
			Type:      relayproto.TypeRouteResp,
			RequestID: origReqID,
			OK:        false,
			Code:      string(envelope.CodeBrokerUnreachable),
			Error:     "broker is partitioned from host",
		}
	}
	hc, errResp := s.resolveHost(req.TargetHost, origReqID)
	if errResp != nil {
		return *errResp
	}

	// Use a broker-generated correlation ID so caller-chosen RequestIDs can
	// never collide across concurrent callers or misroute responses (S1-07).
	corrID := fmt.Sprintf("bcorr-%d", s.corrSeq.Add(1))
	fwd := req
	fwd.RequestID = corrID
	fwd.SenderRole = cc.role
	fwd.SenderID = cc.principal
	if s.cfg.Observer != nil {
		s.cfg.Observer.OnControlRoute("c2h", &fwd)
	}

	respCh := make(chan relayproto.ControlMessage, 1)
	hc.mu.Lock()
	hc.pending[corrID] = respCh
	hc.mu.Unlock()

	hc.writeMu.Lock()
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err := writeWSJSON(wctx, hc.ws, fwd)
	cancel()
	hc.writeMu.Unlock()
	if err != nil {
		hc.mu.Lock()
		delete(hc.pending, corrID)
		hc.mu.Unlock()
		return relayproto.ControlMessage{
			Type:      relayproto.TypeRouteResp,
			RequestID: origReqID,
			OK:        false,
			Code:      string(envelope.CodeBrokerUnreachable),
			Error:     "failed to forward request to host",
		}
	}

	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	select {
	case resp, ok := <-respCh:
		if !ok {
			return relayproto.ControlMessage{
				Type:      relayproto.TypeRouteResp,
				RequestID: origReqID,
				OK:        false,
				Code:      string(envelope.CodeBrokerUnreachable),
				Error:     "host disconnected before replying",
			}
		}
		resp.RequestID = origReqID
		return resp
	case <-timer.C:
		hc.mu.Lock()
		delete(hc.pending, corrID)
		hc.mu.Unlock()
		return relayproto.ControlMessage{
			Type:      relayproto.TypeRouteResp,
			RequestID: origReqID,
			OK:        false,
			Code:      string(envelope.CodeBrokerUnreachable),
			Error:     "timed out waiting for host response",
		}
	case <-s.closeCh:
		hc.mu.Lock()
		delete(hc.pending, corrID)
		hc.mu.Unlock()
		return relayproto.ControlMessage{
			Type:      relayproto.TypeRouteResp,
			RequestID: origReqID,
			OK:        false,
			Code:      string(envelope.CodeBrokerUnreachable),
			Error:     "broker shutting down",
		}
	case <-ctx.Done():
		hc.mu.Lock()
		delete(hc.pending, corrID)
		hc.mu.Unlock()
		return relayproto.ControlMessage{
			Type:      relayproto.TypeRouteResp,
			RequestID: origReqID,
			OK:        false,
			Code:      string(envelope.CodeBrokerUnreachable),
			Error:     "caller disconnected",
		}
	}
}

func (s *Server) resolveHost(targetHost, reqID string) (*hostConn, *relayproto.ControlMessage) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if targetHost != "" {
		if hc, ok := s.hosts[targetHost]; ok {
			return hc, nil
		}
		return nil, &relayproto.ControlMessage{
			Type:      relayproto.TypeRouteResp,
			RequestID: reqID,
			OK:        false,
			Code:      string(envelope.CodeNotFound),
			Error:     "target host " + targetHost + " is not connected",
		}
	}
	if len(s.hosts) == 0 {
		return nil, &relayproto.ControlMessage{
			Type:      relayproto.TypeRouteResp,
			RequestID: reqID,
			OK:        false,
			Code:      string(envelope.CodeSlotOffline),
			Error:     "no device host is connected to broker",
		}
	}
	if len(s.hosts) > 1 {
		return nil, &relayproto.ControlMessage{
			Type:      relayproto.TypeRouteResp,
			RequestID: reqID,
			OK:        false,
			Code:      string(envelope.CodeAmbiguousSlot),
			Error:     "multiple hosts connected; specify --host",
		}
	}
	for _, hc := range s.hosts {
		return hc, nil
	}
	return nil, nil
}

// --- Data WebSocket rendezvous & opaque ciphertext splicing (<prefix>/v1/data) ---

func (s *Server) handleDataWS(w http.ResponseWriter, r *http.Request) {
	if !s.admitHandler() {
		writeJSONResp(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "code": string(envelope.CodeBrokerUnreachable), "error": "broker is closing"})
		return
	}
	defer s.wg.Done()

	q := r.URL.Query()
	leaseID := q.Get("lease_id")
	channel := q.Get("channel")
	role := q.Get("role")
	if sanitize.Check(sanitize.ID, leaseID) != "" || sanitize.Check(sanitize.ID, channel) != "" || (role != relayproto.RoleHost && role != relayproto.RoleCaller) {
		writeJSONResp(w, http.StatusBadRequest, map[string]any{"ok": false, "code": string(envelope.CodeInvalidInput), "error": "invalid lease_id, channel, or role"})
		return
	}
	if int(s.activeSplic.Load()) >= s.cfg.MaxActiveChannels {
		writeJSONResp(w, http.StatusTooManyRequests, map[string]any{"ok": false, "code": string(envelope.CodeResourceLocked), "error": "broker active data channel limit reached"})
		return
	}

	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		CompressionMode:    websocket.CompressionDisabled,
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	ws.SetReadLimit(maxDataMessageBytes)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	if !s.trackConn(ws, cancel) {
		_ = ws.CloseNow()
		return
	}
	defer func() {
		s.untrackConn(ws)
		_ = ws.CloseNow()
	}()

	key := leaseID + "/" + channel

	s.mu.Lock()
	pc, exists := s.pendingData[key]
	if !exists {
		if len(s.pendingData) >= s.cfg.MaxPendingRend {
			s.mu.Unlock()
			return
		}
		pc = &pendingChannel{
			ready: make(chan struct{}),
			done:  make(chan struct{}),
		}
		if role == relayproto.RoleHost {
			pc.hostWS = ws
		} else {
			pc.callerWS = ws
		}
		s.pendingData[key] = pc
		s.mu.Unlock()

		// First peer waits for its partner to arrive, bounded by RendezvousTimeout.
		timer := time.NewTimer(s.cfg.RendezvousTimeout)
		select {
		case <-pc.ready:
			timer.Stop()
		case <-timer.C:
			s.mu.Lock()
			if s.pendingData[key] == pc {
				delete(s.pendingData, key)
			}
			s.mu.Unlock()
			return
		case <-s.closeCh:
			timer.Stop()
			s.mu.Lock()
			if s.pendingData[key] == pc {
				delete(s.pendingData, key)
			}
			s.mu.Unlock()
			return
		case <-ctx.Done():
			timer.Stop()
			s.mu.Lock()
			if s.pendingData[key] == pc {
				delete(s.pendingData, key)
			}
			s.mu.Unlock()
			return
		}
		select {
		case <-pc.done:
		case <-s.closeCh:
		case <-ctx.Done():
		}
		return
	}

	// Second peer arrives: verify complementary role and active channel bound.
	var peerWS *websocket.Conn
	if role == relayproto.RoleHost {
		if pc.hostWS != nil || pc.callerWS == nil {
			s.mu.Unlock()
			return
		}
		pc.hostWS = ws
		peerWS = pc.callerWS
	} else {
		if pc.callerWS != nil || pc.hostWS == nil {
			s.mu.Unlock()
			return
		}
		pc.callerWS = ws
		peerWS = pc.hostWS
	}
	delete(s.pendingData, key)
	if int(s.activeSplic.Add(1)) > s.cfg.MaxActiveChannels {
		s.activeSplic.Add(-1)
		close(pc.done)
		close(pc.ready)
		s.mu.Unlock()
		return
	}
	close(pc.ready)
	s.mu.Unlock()

	defer s.activeSplic.Add(-1)
	defer close(pc.done)

	var hostWS, callerWS *websocket.Conn
	if role == relayproto.RoleHost {
		hostWS, callerWS = ws, peerWS
	} else {
		callerWS, hostWS = ws, peerWS
	}
	s.spliceDataPair(leaseID, channel, hostWS, callerWS)
}

func (s *Server) spliceDataPair(leaseID, channel string, hostWS, callerWS *websocket.Conn) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-s.closeCh:
			cancel()
		case <-ctx.Done():
		}
	}()

	var wg sync.WaitGroup
	pump := func(dir string, dst, src *websocket.Conn) {
		defer wg.Done()
		defer cancel()
		for {
			msgType, raw, err := src.Read(ctx)
			if err != nil {
				return
			}
			if s.partitioned.Load() {
				continue
			}
			payload := raw
			if s.cfg.Observer != nil {
				out, drop := s.cfg.Observer.OnDataFrame(leaseID, channel, dir, raw)
				if drop {
					continue
				}
				if out != nil {
					payload = out
				}
			}
			if err := dst.Write(ctx, msgType, payload); err != nil {
				return
			}
		}
	}

	wg.Add(2)
	go pump("c2h", hostWS, callerWS)
	go pump("h2c", callerWS, hostWS)

	<-ctx.Done()
	_ = hostWS.CloseNow()
	_ = callerWS.CloseNow()
	wg.Wait()
}

func writeWSJSON(ctx context.Context, ws *websocket.Conn, msg relayproto.ControlMessage) error {
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return ws.Write(ctx, websocket.MessageText, raw)
}

func readWSJSON(ctx context.Context, ws *websocket.Conn, dst *relayproto.ControlMessage) error {
	_, raw, err := ws.Read(ctx)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}
