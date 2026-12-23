// Package broker implements the routing-only rendezvous and ciphertext relay
// server for click-to-lend (`/v1/lend`, `/v1/data`, `/v1/room`, `/open`,
// `/v1/status`, `/healthz`).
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
	"github.com/loaful/device-slot/internal/relayproto"
	"github.com/loaful/device-slot/internal/sanitize"
)

const (
	defaultPathPrefix        = "/slot"
	defaultRendezvousTimeout = 20 * time.Second
	maxDataMessageBytes      = 512 * 1024
	maxEarlyDataFrames       = 256
	maxEarlyDataBytes        = 4 * 1024 * 1024
	defaultMaxPendingRend    = 1024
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
	// a data or lend channel. direction is "c2h" or "h2c". Returning drop=true
	// drops the frame; returning a non-nil slice replaces the forwarded bytes.
	OnDataFrame(leaseID, channel, direction string, raw []byte) (out []byte, drop bool)
}

// ChannelEvent is one /v1/data channel lifecycle step a ChannelObserver sees.
type ChannelEvent string

const (
	ChannelPending      ChannelEvent = "pending"       // a first peer reserved the channel
	ChannelPendingGone  ChannelEvent = "pending_gone"  // a reserved channel left the pending table (paired, timed out, or its peer left)
	ChannelPaired       ChannelEvent = "paired"        // the second peer completed the splice
	ChannelClosed       ChannelEvent = "closed"        // a paired splice ended
	ChannelRejected429  ChannelEvent = "rejected_429"  // refused before the upgrade (active channel limit)
	ChannelRejected1013 ChannelEvent = "rejected_1013" // closed 1013 (pending or active channel limit)
	ChannelRejected1008 ChannelEvent = "rejected_1008" // closed 1008 (duplicate role or third socket)
)

// ChannelObserver is optionally implemented by an Observer to see the
// /v1/data channel lifecycle (spec §14 meter: pending and paired peaks,
// including stale sockets, and 429/1013/1008 counts). Production servers
// leave Observer nil. Pending, PendingGone and Paired are reported with
// the broker's rendezvous lock held, at the mutation they describe, so the
// observed occupancy is the broker's own; the observer must not block or
// call back into the Server.
type ChannelObserver interface {
	OnDataChannel(leaseID, channel string, ev ChannelEvent)
}

// noteChannel reports ev to the Observer when it is a ChannelObserver.
func (s *Server) noteChannel(leaseID, channel string, ev ChannelEvent) {
	if o, ok := s.cfg.Observer.(ChannelObserver); ok {
		o.OnDataChannel(leaseID, channel, ev)
	}
}

// Config configures a routing-only broker Server.
type Config struct {
	BrokerID          string
	PathPrefix        string
	RendezvousTimeout time.Duration
	MaxActiveChannels int
	MaxPendingRend    int
	LendMaxWait       time.Duration // default 10m, hard-capped at 10m
	LendPairedGrace   time.Duration // default 35s post-offer-expiry grace for already-paired /v1/lend; <0 disables
	LendMaxPending    int           // default 512; independent from MaxPendingRend (/v1/data); <0 disables
	LendMaxActive     int           // default 256; independent from MaxActiveChannels (/v1/data); <0 disables
	LendMaxBytes      int64         // default 256 KiB; <0 disables
	LendMaxFrames     int64         // default 256; <0 disables
	LendRatePerMin    int           // default 120; <0 disables
	RoomMaxLifetime   time.Duration // per stay of a /v1/room; <=0 means DefaultRoomMaxLifetime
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

	mu          sync.RWMutex
	pendingData map[string]*pendingChannel
	// beforeLendReady, when set by in-package tests, runs between an offer
	// waiter's registration and its ready frame write.
	beforeLendReady     func()
	pendingLend         map[string]*pendingLendChannel
	pendingLendInFlight int
	activeLend          map[string]*pendingLendChannel
	rooms               map[string]*room
	roomWriteBound      time.Duration // shortened by in-package tests
	activeLendSplic     atomic.Int64
	lendRateWin         time.Time
	lendRateCnt         int
	lendGen             atomic.Uint64
	activeSplic         atomic.Int64 // spliced /v1/data channels and occupied rooms
	partitioned         atomic.Bool

	closeCh   chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

type dataFrame struct {
	msgType websocket.MessageType
	raw     []byte
}

type pendingChannel struct {
	hostWS   *websocket.Conn
	callerWS *websocket.Conn
	ready    chan struct{}
	done     chan struct{}

	spliceCtx     context.Context
	spliceCancel  context.CancelFunc
	firstReadDone chan struct{}
	firstDir      string

	// earlyMu serializes pre-pair early-frame buffering with the one-time
	// flush-and-publish handoff when the second peer arrives.
	earlyMu     sync.Mutex
	earlyFrames []dataFrame
	earlyBytes  int
	peerWS      *websocket.Conn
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
	if cfg.MaxActiveChannels <= 0 {
		cfg.MaxActiveChannels = defaultMaxActiveChannels
	}
	if cfg.MaxPendingRend <= 0 {
		cfg.MaxPendingRend = defaultMaxPendingRend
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
		pendingData: map[string]*pendingChannel{},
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
	mux.HandleFunc(prefix+"/v1/data", s.handleDataWS)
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
// when partitioned=true, spliced data/lend frames are dropped until cleared.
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
		s.noteChannel(leaseID, channel, ChannelRejected429)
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
	if exists && pc.spliceCtx.Err() != nil {
		// The first peer already disconnected before its handler evicted the
		// entry; clear it under s.mu and close pc.done (mutually exclusive with
		// pairing) so the retiring handler never blocks waiting on pc.done.
		delete(s.pendingData, key)
		s.noteChannel(leaseID, channel, ChannelPendingGone)
		close(pc.done)
		exists = false
	}
	if !exists {
		if len(s.pendingData) >= s.cfg.MaxPendingRend {
			s.mu.Unlock()
			s.noteChannel(leaseID, channel, ChannelRejected1013)
			_ = ws.Close(websocket.StatusTryAgainLater, "broker pending rendezvous limit reached")
			return
		}
		spliceCtx, spliceCancel := context.WithCancel(ctx)
		firstDir := "c2h"
		if role == relayproto.RoleHost {
			firstDir = "h2c"
		}
		pc = &pendingChannel{
			ready:         make(chan struct{}),
			done:          make(chan struct{}),
			spliceCtx:     spliceCtx,
			spliceCancel:  spliceCancel,
			firstReadDone: make(chan struct{}),
			firstDir:      firstDir,
		}
		if role == relayproto.RoleHost {
			pc.hostWS = ws
		} else {
			pc.callerWS = ws
		}
		s.pendingData[key] = pc
		s.noteChannel(leaseID, channel, ChannelPending)
		s.mu.Unlock()

		// Single persistent reader for the first peer: detects TCP/WS close
		// immediately while waiting in pendingData, buffers bounded early
		// frames (matching deploy/cf-broker/src/data.ts), and seamlessly pumps
		// frames once paired without cancelling ws.Read on a live socket.
		go s.runFirstDataPeerReader(leaseID, channel, pc, ws)

		evictPending := func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.pendingData[key] == pc {
				delete(s.pendingData, key)
				s.noteChannel(leaseID, channel, ChannelPendingGone)
				return true
			}
			return false
		}

		// First peer waits for its partner to arrive, bounded by RendezvousTimeout.
		timer := time.NewTimer(s.cfg.RendezvousTimeout)
		select {
		case <-pc.ready:
			timer.Stop()
		case <-pc.firstReadDone:
			timer.Stop()
			if evictPending() {
				pc.spliceCancel()
				return
			}
		case <-timer.C:
			if evictPending() {
				_ = ws.Close(websocket.StatusNormalClosure, "rendezvous timed out")
				pc.spliceCancel()
				_ = ws.CloseNow()
				<-pc.firstReadDone
				return
			}
		case <-s.closeCh:
			timer.Stop()
			if evictPending() {
				pc.spliceCancel()
				_ = ws.CloseNow()
				<-pc.firstReadDone
				return
			}
		case <-ctx.Done():
			timer.Stop()
			if evictPending() {
				pc.spliceCancel()
				_ = ws.CloseNow()
				<-pc.firstReadDone
				return
			}
		}
		select {
		case <-pc.done:
		case <-s.closeCh:
		case <-ctx.Done():
		}
		pc.spliceCancel()
		_ = ws.CloseNow()
		<-pc.firstReadDone
		return
	}

	// Second peer arrives: verify complementary role and active channel
	// bound. A duplicate role or a third socket is refused with 1008, like
	// the Worker (the rendezvous ladder tells a refusal from a closed
	// pairing by this code, v0.9.0 spec §8).
	var peerWS *websocket.Conn
	if role == relayproto.RoleHost {
		if pc.hostWS != nil || pc.callerWS == nil {
			s.mu.Unlock()
			s.noteChannel(leaseID, channel, ChannelRejected1008)
			_ = ws.Close(websocket.StatusPolicyViolation, "data channel already has this peer")
			return
		}
		pc.hostWS = ws
		peerWS = pc.callerWS
	} else {
		if pc.callerWS != nil || pc.hostWS == nil {
			s.mu.Unlock()
			s.noteChannel(leaseID, channel, ChannelRejected1008)
			_ = ws.Close(websocket.StatusPolicyViolation, "data channel already has this peer")
			return
		}
		pc.callerWS = ws
		peerWS = pc.hostWS
	}
	delete(s.pendingData, key)
	s.noteChannel(leaseID, channel, ChannelPendingGone)
	if int(s.activeSplic.Add(1)) > s.cfg.MaxActiveChannels {
		s.activeSplic.Add(-1)
		close(pc.done)
		close(pc.ready)
		s.mu.Unlock()
		s.noteChannel(leaseID, channel, ChannelRejected1013)
		_ = ws.Close(websocket.StatusTryAgainLater, "broker active data channel limit reached")
		return
	}
	close(pc.ready)
	s.noteChannel(leaseID, channel, ChannelPaired)
	s.mu.Unlock()
	defer s.noteChannel(leaseID, channel, ChannelClosed)

	defer s.activeSplic.Add(-1)
	defer close(pc.done)

	secondDir := "h2c"
	if role == relayproto.RoleCaller {
		secondDir = "c2h"
	}
	s.spliceDataWithFirstReader(ctx, leaseID, channel, pc, peerWS, ws, secondDir)
}

func (s *Server) forwardDataFrame(ctx context.Context, leaseID, channel, dir string, dst *websocket.Conn, msgType websocket.MessageType, raw []byte) bool {
	if s.partitioned.Load() {
		return true
	}
	payload := raw
	if s.cfg.Observer != nil {
		out, drop := s.cfg.Observer.OnDataFrame(leaseID, channel, dir, raw)
		if drop {
			return true
		}
		if out != nil {
			payload = out
		}
	}
	return dst.Write(ctx, msgType, payload) == nil
}

func (s *Server) runFirstDataPeerReader(leaseID, channel string, pc *pendingChannel, ws *websocket.Conn) {
	defer close(pc.firstReadDone)
	defer pc.spliceCancel()
	var dst *websocket.Conn
	for {
		msgType, raw, err := ws.Read(pc.spliceCtx)
		if err != nil {
			return
		}
		if dst == nil {
			pc.earlyMu.Lock()
			if pc.peerWS == nil {
				if len(pc.earlyFrames) >= maxEarlyDataFrames || pc.earlyBytes+len(raw) > maxEarlyDataBytes {
					pc.earlyMu.Unlock()
					_ = ws.Close(websocket.StatusPolicyViolation, "too much data before the peer connected")
					return
				}
				pc.earlyFrames = append(pc.earlyFrames, dataFrame{msgType: msgType, raw: raw})
				pc.earlyBytes += len(raw)
				pc.earlyMu.Unlock()
				continue
			}
			dst = pc.peerWS
			pc.earlyMu.Unlock()
		}
		if !s.forwardDataFrame(pc.spliceCtx, leaseID, channel, pc.firstDir, dst, msgType, raw) {
			return
		}
	}
}

func (s *Server) spliceDataWithFirstReader(secondCtx context.Context, leaseID, channel string, pc *pendingChannel, firstWS, secondWS *websocket.Conn, secondDir string) {
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-s.closeCh:
			pc.spliceCancel()
		case <-secondCtx.Done():
			pc.spliceCancel()
		case <-pc.spliceCtx.Done():
		}
	}()

	// Flush any early frames buffered before pairing, then publish secondWS so
	// the first peer's persistent reader pumps directly to secondWS in order.
	for pc.spliceCtx.Err() == nil {
		pc.earlyMu.Lock()
		if len(pc.earlyFrames) == 0 {
			pc.peerWS = secondWS
			pc.earlyMu.Unlock()
			break
		}
		batch := pc.earlyFrames
		pc.earlyFrames = nil
		pc.earlyBytes = 0
		pc.earlyMu.Unlock()
		for _, ef := range batch {
			if !s.forwardDataFrame(pc.spliceCtx, leaseID, channel, pc.firstDir, secondWS, ef.msgType, ef.raw) {
				pc.spliceCancel()
				break
			}
		}
	}

	if pc.spliceCtx.Err() == nil {
		for {
			msgType, raw, err := secondWS.Read(pc.spliceCtx)
			if err != nil {
				break
			}
			if !s.forwardDataFrame(pc.spliceCtx, leaseID, channel, secondDir, firstWS, msgType, raw) {
				break
			}
		}
	}

	pc.spliceCancel()
	_ = firstWS.CloseNow()
	_ = secondWS.CloseNow()
	<-pc.firstReadDone
	<-watchDone
}
