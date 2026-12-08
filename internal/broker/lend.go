package broker

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/relayproto"
)

var (
	lendRIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)
	lendExpRe = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
)

const (
	lendStatePending int32 = iota
	lendStatePaired
	lendStateExpired
)

type pendingLendChannel struct {
	rid            string
	generation     uint64
	deadline       time.Time
	pairedDeadline time.Time

	callerWS *websocket.Conn
	host     atomic.Pointer[websocket.Conn]
	ready    chan struct{}
	expired  chan struct{}
	state    atomic.Int32 // lendStatePending -> lendStatePaired | lendStateExpired
	done     chan struct{}

	readyOnce  sync.Once
	expireOnce sync.Once

	spliceCtx    context.Context
	spliceCancel context.CancelFunc
	closeOnce    sync.Once

	totalBytes  atomic.Int64
	totalFrames atomic.Int64
}

func (pc *pendingLendChannel) signalReady() {
	pc.readyOnce.Do(func() { close(pc.ready) })
}

func (pc *pendingLendChannel) signalExpired() {
	pc.expireOnce.Do(func() { close(pc.expired) })
}

func (pc *pendingLendChannel) closeWith(code websocket.StatusCode, reason string) {
	pc.closeOnce.Do(func() {
		// Close peers with the explicit status code before cancelling spliceCtx
		// so coder/websocket delivers the intended status frame rather than
		// racing with context-cancel teardown.
		caller := pc.callerWS
		host := pc.host.Load()
		var wg sync.WaitGroup
		closeOne := func(ws *websocket.Conn) {
			if ws == nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = ws.Close(code, reason)
				_ = ws.CloseNow()
			}()
		}
		closeOne(caller)
		closeOne(host)
		wg.Wait()
		pc.spliceCancel()
	})
}

func rejectNonWebSocketUpgrade(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet {
		http.Error(w, "WebSocket protocol violation: handshake request method is not GET", http.StatusMethodNotAllowed)
		return true
	}
	conn := r.Header.Get("Connection")
	hasUpgrade := false
	for _, tok := range strings.Split(conn, ",") {
		if strings.EqualFold(strings.TrimSpace(tok), "upgrade") {
			hasUpgrade = true
			break
		}
	}
	if !hasUpgrade {
		w.Header().Set("Connection", "Upgrade")
		w.Header().Set("Upgrade", "websocket")
		http.Error(w, fmt.Sprintf("WebSocket protocol violation: Connection header %q does not contain Upgrade", conn), http.StatusUpgradeRequired)
		return true
	}
	up := r.Header.Get("Upgrade")
	hasWS := false
	for _, tok := range strings.Split(up, ",") {
		if strings.EqualFold(strings.TrimSpace(tok), "websocket") {
			hasWS = true
			break
		}
	}
	if !hasWS {
		w.Header().Set("Connection", "Upgrade")
		w.Header().Set("Upgrade", "websocket")
		http.Error(w, fmt.Sprintf("WebSocket protocol violation: Upgrade header %q does not contain websocket", up), http.StatusUpgradeRequired)
		return true
	}
	return false
}

func parseLendQuery(rawQuery string, now time.Time, maxWait time.Duration) (rid, role string, deadline time.Time, ok bool) {
	if rawQuery == "" || strings.Contains(rawQuery, "%") {
		return "", "", time.Time{}, false
	}
	var expRaw string
	var seenID, seenRole, seenExp bool
	for _, item := range strings.Split(rawQuery, "&") {
		k, v, hasEq := strings.Cut(item, "=")
		if !hasEq || v == "" {
			return "", "", time.Time{}, false
		}
		switch k {
		case "id":
			if seenID {
				return "", "", time.Time{}, false
			}
			seenID = true
			rid = v
		case "role":
			if seenRole {
				return "", "", time.Time{}, false
			}
			seenRole = true
			role = v
		case "exp":
			if seenExp {
				return "", "", time.Time{}, false
			}
			seenExp = true
			expRaw = v
		default:
			return "", "", time.Time{}, false
		}
	}
	if !seenID || !seenRole || !lendRIDRe.MatchString(rid) {
		return "", "", time.Time{}, false
	}
	if role != relayproto.RoleCaller && role != relayproto.RoleHost {
		return "", "", time.Time{}, false
	}
	if seenExp && role != relayproto.RoleCaller {
		return "", "", time.Time{}, false
	}
	maxDeadline := now.Add(maxWait)
	deadline = maxDeadline
	if seenExp {
		if !lendExpRe.MatchString(expRaw) {
			return "", "", time.Time{}, false
		}
		expSec, err := strconv.ParseInt(expRaw, 10, 64)
		if err != nil || expSec <= 0 {
			return "", "", time.Time{}, false
		}
		expTime := time.Unix(expSec, 0).UTC()
		if !expTime.After(now) {
			return "", "", time.Time{}, false
		}
		if expTime.Before(maxDeadline) {
			deadline = expTime
		}
	}
	return rid, role, deadline, true
}

func (s *Server) allowLendRateLocked(now time.Time) bool {
	if s.cfg.LendRatePerMin <= 0 {
		return true
	}
	if s.lendRateWin.IsZero() || now.Sub(s.lendRateWin) >= time.Minute {
		s.lendRateWin = now
		s.lendRateCnt = 1
		return true
	}
	if s.lendRateCnt >= s.cfg.LendRatePerMin {
		return false
	}
	s.lendRateCnt++
	return true
}

// pruneExpiredPendingLendLocked removes expired waiters and signals each
// waiter's own handler goroutine via pc.expired (non-blocking), so unrelated
// requests never wait on another socket's WebSocket close handshake.
func (s *Server) pruneExpiredPendingLendLocked(now time.Time) {
	for id, pc := range s.pendingLend {
		if !now.Before(pc.deadline) {
			delete(s.pendingLend, id)
			pc.signalExpired()
		}
	}
}

func (s *Server) removePendingLend(rid string, pc *pendingLendChannel) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingLend[rid] == pc {
		delete(s.pendingLend, rid)
		return true
	}
	return false
}

// ActiveLendChannels returns the number of currently paired `/v1/lend` channels.
func (s *Server) ActiveLendChannels() int {
	return int(s.activeLendSplic.Load())
}

// handleLendWS serves `<prefix>/v1/lend?id=<rid>&role=caller|host[&exp=<unix>]`
// with the exact same caller-first, immediate-host-refusal, no-frame-before-pairing,
// and independent Free-tier cap semantics as the Cloudflare Worker DataChannel twin.
func (s *Server) handleLendWS(w http.ResponseWriter, r *http.Request) {
	if !s.admitHandler() {
		writeJSONResp(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "code": string(envelope.CodeBrokerUnreachable), "error": "broker is closing"})
		return
	}
	defer s.wg.Done()

	now := s.cfg.Now()
	rid, role, deadline, ok := parseLendQuery(r.URL.RawQuery, now, s.cfg.LendMaxWait)
	if !ok {
		writeJSONResp(w, http.StatusBadRequest, map[string]any{"ok": false, "code": string(envelope.CodeInvalidInput), "error": "invalid lend id, role, or exp"})
		return
	}
	if rejectNonWebSocketUpgrade(w, r) {
		return
	}

	s.mu.Lock()
	s.pruneExpiredPendingLendLocked(now)
	rateOK := s.allowLendRateLocked(now)
	s.mu.Unlock()
	if !rateOK {
		writeJSONResp(w, http.StatusTooManyRequests, map[string]any{"ok": false, "code": string(envelope.CodeResourceLocked), "error": "broker lend rate limit reached"})
		return
	}
	if s.cfg.LendMaxActive > 0 && int(s.activeLendSplic.Load()) >= s.cfg.LendMaxActive {
		writeJSONResp(w, http.StatusTooManyRequests, map[string]any{"ok": false, "code": string(envelope.CodeResourceLocked), "error": "broker active lend channel limit reached"})
		return
	}

	if role == relayproto.RoleHost {
		s.handleLendHost(w, r, rid)
		return
	}
	s.handleLendCaller(w, r, rid, deadline)
}

func (s *Server) handleLendCaller(w http.ResponseWriter, r *http.Request, rid string, deadline time.Time) {
	now := s.cfg.Now()
	s.mu.Lock()
	s.pruneExpiredPendingLendLocked(now)
	if s.pendingLend[rid] != nil || s.activeLend[rid] != nil {
		s.mu.Unlock()
		writeJSONResp(w, http.StatusConflict, map[string]any{"ok": false, "code": string(envelope.CodeResourceLocked), "error": "lend route already occupied"})
		return
	}
	// Reserve pending capacity while holding s.mu so concurrent in-flight
	// upgrades cannot bypass LendMaxPending (S2-3).
	if s.cfg.LendMaxPending > 0 && len(s.pendingLend)+s.pendingLendInFlight >= s.cfg.LendMaxPending {
		s.mu.Unlock()
		writeJSONResp(w, http.StatusTooManyRequests, map[string]any{"ok": false, "code": string(envelope.CodeResourceLocked), "error": "broker pending lend rendezvous limit reached"})
		return
	}

	spliceCtx, spliceCancel := context.WithCancel(context.Background())
	pc := &pendingLendChannel{
		rid:            rid,
		generation:     s.lendGen.Add(1),
		deadline:       deadline,
		pairedDeadline: deadline.Add(s.cfg.LendPairedGrace),
		ready:          make(chan struct{}),
		expired:        make(chan struct{}),
		done:           make(chan struct{}),
		spliceCtx:      spliceCtx,
		spliceCancel:   spliceCancel,
	}
	s.pendingLendInFlight++
	// Hold activeLend during WebSocket upgrade so a racing peer cannot collide.
	s.activeLend[rid] = pc
	s.mu.Unlock()

	releaseInFlight := func() {
		s.mu.Lock()
		s.pendingLendInFlight--
		if s.activeLend[rid] == pc {
			delete(s.activeLend, rid)
		}
		s.mu.Unlock()
	}

	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		CompressionMode:    websocket.CompressionDisabled,
		InsecureSkipVerify: true,
	})
	if err != nil {
		releaseInFlight()
		spliceCancel()
		return
	}
	ws.SetReadLimit(maxDataMessageBytes)
	if !s.trackConn(ws, spliceCancel) {
		releaseInFlight()
		spliceCancel()
		_ = ws.CloseNow()
		return
	}
	defer func() {
		s.untrackConn(ws)
		_ = ws.CloseNow()
	}()

	s.mu.Lock()
	s.pendingLendInFlight--
	delete(s.activeLend, rid)
	if !s.cfg.Now().Before(pc.deadline) {
		s.mu.Unlock()
		spliceCancel()
		_ = ws.Close(websocket.StatusNormalClosure, "lend wait timed out")
		return
	}
	pc.callerWS = ws
	s.pendingLend[rid] = pc
	s.mu.Unlock()

	// Single persistent reader for callerWS: enforces no-frame-before-pairing
	// while waiting, then pumps c2h frames without cancelling ws.Read.
	callerReadDone := make(chan struct{})
	go func() {
		defer close(callerReadDone)
		for {
			msgType, raw, rerr := ws.Read(pc.spliceCtx)
			if rerr != nil {
				if pc.state.Load() == lendStatePaired {
					pc.closeWith(websocket.StatusNormalClosure, "peer closed")
				} else {
					pc.spliceCancel()
				}
				return
			}
			hostWS := pc.host.Load()
			if hostWS == nil {
				pc.closeWith(websocket.StatusPolicyViolation, "no frames allowed before pairing")
				return
			}
			if !s.forwardLendFrame(pc, "c2h", hostWS, msgType, raw) {
				return
			}
		}
	}()

	waitDur := pc.deadline.Sub(s.cfg.Now())
	if waitDur < 0 {
		waitDur = 0
	}
	timer := time.NewTimer(waitDur)
	defer timer.Stop()

	select {
	case <-pc.ready:
	case <-pc.expired:
		pc.closeWith(websocket.StatusNormalClosure, "lend wait timed out")
		<-callerReadDone
		return
	case <-callerReadDone:
		s.removePendingLend(rid, pc)
		pc.spliceCancel()
		return
	case <-timer.C:
		// Atomically arbitrate offer expiry vs host pairing (G3-A11): only
		// abort if this channel has not already transitioned to lendStatePaired.
		if pc.state.CompareAndSwap(lendStatePending, lendStateExpired) {
			s.removePendingLend(rid, pc)
			// Abort even if a host already claimed pc and is mid-upgrade (S2-7):
			// the caller closes promptly at deadline and the late host cleans up
			// without publishing an expired pair.
			pc.signalExpired()
			pc.closeWith(websocket.StatusNormalClosure, "lend wait timed out")
			<-callerReadDone
			return
		}
		// Host won the atomic transition to paired: wait for ready signal and
		// honor the paired post-expiry grace window.
		select {
		case <-pc.ready:
		case <-s.closeCh:
			pc.spliceCancel()
			_ = ws.CloseNow()
			<-callerReadDone
			return
		}
	case <-s.closeCh:
		s.removePendingLend(rid, pc)
		pc.spliceCancel()
		_ = ws.CloseNow()
		<-callerReadDone
		return
	case <-r.Context().Done():
		s.removePendingLend(rid, pc)
		pc.spliceCancel()
		_ = ws.CloseNow()
		<-callerReadDone
		return
	}

	if pc.state.Load() == lendStatePaired {
		rem := pc.pairedDeadline.Sub(s.cfg.Now())
		if rem <= 0 {
			pc.closeWith(websocket.StatusPolicyViolation, "lend channel lifetime reached")
		} else {
			pt := time.AfterFunc(rem, func() {
				pc.closeWith(websocket.StatusPolicyViolation, "lend channel lifetime reached")
			})
			defer pt.Stop()
		}
		select {
		case <-pc.done:
		case <-s.closeCh:
			pc.spliceCancel()
			<-pc.done
		}
	}
	pc.spliceCancel()
	<-callerReadDone
}

func (s *Server) handleLendHost(w http.ResponseWriter, r *http.Request, rid string) {
	now := s.cfg.Now()
	s.mu.Lock()
	s.pruneExpiredPendingLendLocked(now)
	pc := s.pendingLend[rid]
	if pc == nil {
		occupied := s.activeLend[rid] != nil
		s.mu.Unlock()
		if occupied {
			writeJSONResp(w, http.StatusConflict, map[string]any{"ok": false, "code": string(envelope.CodeResourceLocked), "error": "lend route already occupied"})
			return
		}
		writeJSONResp(w, http.StatusNotFound, map[string]any{"ok": false, "code": string(envelope.CodeNotFound), "error": "no caller waiting for lend invitation"})
		return
	}
	if pc.spliceCtx.Err() != nil {
		delete(s.pendingLend, rid)
		pc.signalExpired()
		s.mu.Unlock()
		writeJSONResp(w, http.StatusNotFound, map[string]any{"ok": false, "code": string(envelope.CodeNotFound), "error": "no caller waiting for lend invitation"})
		return
	}
	if s.cfg.LendMaxActive > 0 && int(s.activeLendSplic.Add(1)) > s.cfg.LendMaxActive {
		s.activeLendSplic.Add(-1)
		s.mu.Unlock()
		writeJSONResp(w, http.StatusTooManyRequests, map[string]any{"ok": false, "code": string(envelope.CodeResourceLocked), "error": "broker active lend channel limit reached"})
		return
	}
	if s.cfg.LendMaxActive == 0 {
		s.activeLendSplic.Add(1)
	}
	delete(s.pendingLend, rid)
	s.activeLend[rid] = pc
	s.mu.Unlock()

	cleanupActive := func() {
		s.mu.Lock()
		if s.activeLend[rid] == pc {
			delete(s.activeLend, rid)
		}
		s.mu.Unlock()
		s.activeLendSplic.Add(-1)
		close(pc.done)
	}

	hostWS, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		CompressionMode:    websocket.CompressionDisabled,
		InsecureSkipVerify: true,
	})
	if err != nil {
		pc.signalReady()
		cleanupActive()
		pc.closeWith(websocket.StatusNormalClosure, "peer closed")
		return
	}
	hostWS.SetReadLimit(maxDataMessageBytes)
	if !s.trackConn(hostWS, pc.spliceCancel) {
		pc.signalReady()
		cleanupActive()
		pc.closeWith(websocket.StatusNormalClosure, "broker is closing")
		_ = hostWS.CloseNow()
		return
	}
	defer func() {
		s.untrackConn(hostWS)
		_ = hostWS.CloseNow()
	}()

	// Recheck expiry/abort after Accept and atomically claim paired state so
	// offer expiry and pairing can never race (S2-7, G3-A11).
	if pc.spliceCtx.Err() != nil || !s.cfg.Now().Before(pc.deadline) || !pc.state.CompareAndSwap(lendStatePending, lendStatePaired) {
		pc.signalReady()
		cleanupActive()
		_ = hostWS.Close(websocket.StatusNormalClosure, "lend wait timed out")
		pc.closeWith(websocket.StatusNormalClosure, "lend wait timed out")
		return
	}

	pc.host.Store(hostWS)
	pc.signalReady()
	defer cleanupActive()

	for {
		msgType, raw, rerr := hostWS.Read(pc.spliceCtx)
		if rerr != nil {
			pc.closeWith(websocket.StatusNormalClosure, "peer closed")
			return
		}
		if !s.forwardLendFrame(pc, "h2c", pc.callerWS, msgType, raw) {
			return
		}
	}
}

func (s *Server) forwardLendFrame(pc *pendingLendChannel, dir string, dst *websocket.Conn, msgType websocket.MessageType, raw []byte) bool {
	if !s.cfg.Now().Before(pc.pairedDeadline) {
		pc.closeWith(websocket.StatusPolicyViolation, "lend channel lifetime reached")
		return false
	}
	if s.cfg.LendMaxBytes > 0 && pc.totalBytes.Add(int64(len(raw))) > s.cfg.LendMaxBytes {
		pc.closeWith(websocket.StatusPolicyViolation, "lend channel byte cap reached")
		return false
	}
	if s.cfg.LendMaxFrames > 0 && pc.totalFrames.Add(1) > s.cfg.LendMaxFrames {
		pc.closeWith(websocket.StatusPolicyViolation, "lend channel frame cap reached")
		return false
	}
	if s.partitioned.Load() {
		return true
	}
	payload := raw
	if s.cfg.Observer != nil {
		out, drop := s.cfg.Observer.OnDataFrame("lend", pc.rid, dir, raw)
		if drop {
			return true
		}
		if out != nil {
			payload = out
		}
	}
	if err := dst.Write(pc.spliceCtx, msgType, payload); err != nil {
		pc.closeWith(websocket.StatusNormalClosure, "peer closed")
		return false
	}
	return true
}
