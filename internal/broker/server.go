// Package broker implements the routing-only rendezvous and ciphertext relay
// server for click-to-lend (`/v1/lend`, `/v1/room`, `/open`, `/v1/status`,
// `/healthz`).
//
// Security invariants:
//   - Routing-only: relays opaque WebSocket binary frames; can never mint,
//     extend, or authorize a lease.
//   - WebSocket compression (permessage-deflate) is always disabled (spec §7, H12).
//   - os/exec and process-start APIs are transitively unreachable (internal/archtest).
package broker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/envelope"
)

const (
	defaultPathPrefix        = "/slot"
	maxDataMessageBytes      = 512 * 1024
	defaultMaxActiveChannels = 512
	defaultLendMaxWait       = 10 * time.Minute
	hardMaxLendWait          = 10 * time.Minute
	defaultLendPairedGrace   = 35 * time.Second
	defaultLendMaxPending    = 512
	defaultLendMaxActive     = 256
	defaultLendMaxBytes      = 256 * 1024
	defaultLendMaxFrames     = 256
	defaultLendRatePerMin    = 120
)

// Observer provides optional read-only inspection or adversarial fault-injection
// hooks for security tests. Production servers leave Observer nil.
type Observer interface {
	// OnDataFrame is invoked on every raw WebSocket binary frame spliced across
	// a lend channel ("lend", its rid) or a lease room ("room", the lane).
	// direction is "c2h" or "h2c". Returning drop=true drops the frame;
	// returning a non-nil slice replaces the forwarded bytes.
	OnDataFrame(kind, channel, direction string, raw []byte) (out []byte, drop bool)
}

// Config configures a routing-only broker Server.
type Config struct {
	BrokerID          string
	PathPrefix        string
	MaxActiveChannels int           // occupied rooms; default 512
	LendMaxWait       time.Duration // default 10m, hard-capped at 10m
	LendPairedGrace   time.Duration // default 35s post-offer-expiry grace for already-paired /v1/lend; <0 disables
	LendMaxPending    int           // default 512; <0 disables
	LendMaxActive     int           // default 256; independent from MaxActiveChannels; <0 disables
	LendMaxBytes      int64         // default 256 KiB; <0 disables
	LendMaxFrames     int64         // default 256; <0 disables
	LendRatePerMin    int           // default 120; <0 disables
	RoomMaxLifetime   time.Duration // per stay of a /v1/room; <=0 means DefaultRoomMaxLifetime
	RoomMaxUnpaired   time.Duration // of a stay only one role ever joined; <=0 means DefaultRoomMaxUnpaired
	RoomMaxMessages   int64         // per stay, both directions; <=0 means DefaultRoomMaxMessages
	RoomMaxBytes      int64         // per stay, both directions; <=0 means DefaultRoomMaxBytes
	Now               func() time.Time
	Observer          Observer
}

// Status describes the broker's live runtime state (`GET /v1/status`).
type Status struct {
	BrokerID           string `json:"broker_id"`
	PathPrefix         string `json:"path_prefix"`
	ActiveChannels     int    `json:"active_channels"`
	ActiveLendChannels int    `json:"active_lend_channels"`
}

// Server is the routing-only HTTP/WebSocket rendezvous and ciphertext relay.
// It mounts cleanly under PathPrefix (default /slot) behind a shared-443
// reverse proxy.
type Server struct {
	cfg    Config
	prefix string
	mux    *http.ServeMux
	// handler is mux behind openAliasGuard; Handler and Serve use it.
	handler http.Handler

	// lifeMu serializes handler admission, WebSocket tracking, standalone
	// listener/server publication, and Close() shutdown.
	lifeMu     sync.Mutex
	closing    bool
	liveConns  map[*websocket.Conn]context.CancelFunc
	httpServer *http.Server
	ln         net.Listener

	mu sync.RWMutex
	// beforeLendReady, when set by in-package tests, runs between an offer
	// waiter's registration and its ready frame write.
	beforeLendReady func()
	// beforeLendSeat runs between a waiter's upgrade and its registration.
	beforeLendSeat      func()
	pendingLend         map[string]*pendingLendChannel
	pendingLendInFlight int
	activeLend          map[string]*pendingLendChannel
	rooms               map[string]*room
	roomWriteBound      time.Duration // shortened by in-package tests
	activeLendSplic     atomic.Int64
	lendRateWin         time.Time
	lendRateCnt         int
	lendGen             atomic.Uint64
	activeSplic         atomic.Int64 // occupied rooms
	partitioned         atomic.Bool

	closeCh   chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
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
	if cfg.MaxActiveChannels <= 0 {
		cfg.MaxActiveChannels = defaultMaxActiveChannels
	}
	if cfg.LendMaxWait <= 0 || cfg.LendMaxWait > hardMaxLendWait {
		cfg.LendMaxWait = defaultLendMaxWait
	}
	if cfg.LendPairedGrace == 0 {
		cfg.LendPairedGrace = defaultLendPairedGrace
	} else if cfg.LendPairedGrace < 0 {
		cfg.LendPairedGrace = 0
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
	if cfg.RoomMaxLifetime <= 0 {
		cfg.RoomMaxLifetime = DefaultRoomMaxLifetime
	}
	if cfg.RoomMaxUnpaired <= 0 {
		cfg.RoomMaxUnpaired = DefaultRoomMaxUnpaired
	}
	if cfg.RoomMaxMessages <= 0 {
		cfg.RoomMaxMessages = DefaultRoomMaxMessages
	}
	if cfg.RoomMaxBytes <= 0 {
		cfg.RoomMaxBytes = DefaultRoomMaxBytes
	}

	s := &Server{
		cfg:         cfg,
		prefix:      prefix,
		liveConns:   map[*websocket.Conn]context.CancelFunc{},
		pendingLend: map[string]*pendingLendChannel{},
		activeLend:  map[string]*pendingLendChannel{},
		rooms:       map[string]*room{},

		roomWriteBound: defaultRoomWriteBound,

		closeCh: make(chan struct{}),
	}

	mux := http.NewServeMux()
	mux.HandleFunc(prefix+"/healthz", s.handleHealthz)
	mux.HandleFunc(prefix+"/open", s.handleOpen)
	mux.HandleFunc(prefix+"/v1/status", s.handleStatus)
	mux.HandleFunc(prefix+"/v1/lend", s.handleLendWS)
	mux.HandleFunc(prefix+"/v1/room", s.handleRoomWS)
	s.mux = mux
	s.handler = openAliasGuard(prefix+"/open", mux)
	return s, nil
}

// PathPrefix returns the normalized HTTP path prefix (e.g. "/slot").
func (s *Server) PathPrefix() string { return s.prefix }

// BrokerID returns this broker instance's identifier.
func (s *Server) BrokerID() string { return s.cfg.BrokerID }

// Handler returns the http.Handler serving all broker endpoints under PathPrefix.
func (s *Server) Handler() http.Handler { return s.handler }

// admitHandler atomically checks !closing and increments s.wg under lifeMu so
// Close() can never race with new handlers joining WaitGroup.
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

// Serve serves HTTP/WebSocket requests on ln until Close.
func (s *Server) Serve(ln net.Listener) error {
	srv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	// Publish ln and httpServer in the same critical section as the closing
	// check so Close() can never miss a concurrently starting Serve().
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
// when partitioned=true, lend and room frames are dropped until cleared.
func (s *Server) SetPartition(partitioned bool) {
	s.partitioned.Store(partitioned)
}

// DisconnectAll drops every active WebSocket connection on the broker.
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
// active WebSocket, shuts down any bound HTTP server, and waits for active
// handlers bounded by ctx.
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
	return Status{
		BrokerID:           s.cfg.BrokerID,
		PathPrefix:         s.prefix,
		ActiveChannels:     int(s.activeSplic.Load()),
		ActiveLendChannels: int(s.activeLendSplic.Load()),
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
