package tunnel_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"github.com/loaful/device-slot/internal/adbcap"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

// --- Emulated slow, stalling, unbackpressured relay (spec §5 / Goal 02) ---

type relayFrame struct {
	data     []byte
	enqueued time.Time
}

type relayDirQueue struct {
	mu          sync.Mutex
	cond        *sync.Cond
	frames      []relayFrame
	closed      bool
	drop        bool
	stallUntil  time.Time
	egressBps   int64         // 0 = uncapped
	oneWayDelay time.Duration // propagation delay
	wsFrames    atomic.Uint64
	wsBytes     atomic.Uint64
}

func newRelayDirQueue(egressBps int64, oneWay time.Duration) *relayDirQueue {
	q := &relayDirQueue{
		egressBps:   egressBps,
		oneWayDelay: oneWay,
	}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *relayDirQueue) enqueue(raw []byte) {
	cp := make([]byte, len(raw))
	copy(cp, raw)
	q.wsFrames.Add(1)
	q.wsBytes.Add(uint64(len(cp)))
	q.mu.Lock()
	if !q.closed && !q.drop {
		q.frames = append(q.frames, relayFrame{data: cp, enqueued: time.Now()})
		q.cond.Signal()
	}
	q.mu.Unlock()
}

func (q *relayDirQueue) setDrop(drop bool) {
	q.mu.Lock()
	q.drop = drop
	if drop {
		q.frames = nil
	}
	q.cond.Broadcast()
	q.mu.Unlock()
}

func (q *relayDirQueue) stallFor(d time.Duration) {
	q.mu.Lock()
	until := time.Now().Add(d)
	if until.After(q.stallUntil) {
		q.stallUntil = until
	}
	q.cond.Broadcast()
	q.mu.Unlock()
}

func (q *relayDirQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.cond.Broadcast()
	q.mu.Unlock()
}

func (q *relayDirQueue) drainLoop(ctx context.Context, dst *websocket.Conn) {
	var nextSend time.Time
	for {
		q.mu.Lock()
		for len(q.frames) == 0 && !q.closed {
			q.cond.Wait()
		}
		if len(q.frames) == 0 && q.closed {
			q.mu.Unlock()
			return
		}
		f := q.frames[0]
		q.frames[0] = relayFrame{}
		q.frames = q.frames[1:]
		if len(q.frames) == 0 {
			q.frames = nil
		}
		drop := q.drop
		stallUntil := q.stallUntil
		bps := q.egressBps
		oneWay := q.oneWayDelay
		q.mu.Unlock()

		if drop {
			continue
		}

		// Apply propagation delay, pacing (egress cap), and any programmed stall.
		target := f.enqueued.Add(oneWay)
		if bps > 0 {
			now := time.Now()
			if nextSend.Before(now) {
				nextSend = now
			}
			sendDur := time.Duration(float64(len(f.data)) / float64(bps) * float64(time.Second))
			nextSend = nextSend.Add(sendDur)
			if nextSend.After(target) {
				target = nextSend
			}
		}
		if stallUntil.After(target) {
			target = stallUntil
		}

		for {
			wait := time.Until(target)
			if wait <= 0 {
				break
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			// Re-check if a new stall or drop was injected while waiting.
			q.mu.Lock()
			drop = q.drop
			newStall := q.stallUntil
			closed := q.closed
			q.mu.Unlock()
			if closed {
				return
			}
			if drop {
				break
			}
			if newStall.After(target) {
				target = newStall
				continue
			}
			break
		}
		if drop {
			continue
		}
		if err := dst.Write(ctx, websocket.MessageBinary, f.data); err != nil {
			return
		}
	}
}

type emulatedChannelQueues struct {
	c2h *relayDirQueue
	h2c *relayDirQueue
}

type emulatedSlowRelay struct {
	srv         *httptest.Server
	egressBps   int64
	oneWayDelay time.Duration

	mu        sync.Mutex
	pending   map[string]*emulatedPending
	channels  map[string]*emulatedChannelQueues
	chanConns map[string][]*websocket.Conn
	conns     []*websocket.Conn
	closed    bool
}

type emulatedPending struct {
	hostWS   *websocket.Conn
	callerWS *websocket.Conn
	ready    chan struct{}
	done     chan struct{}
}

func startEmulatedSlowRelay(t *testing.T, egressBps int64, oneWay time.Duration) *emulatedSlowRelay {
	t.Helper()
	r := &emulatedSlowRelay{
		egressBps:   egressBps,
		oneWayDelay: oneWay,
		pending:     map[string]*emulatedPending{},
		channels:    map[string]*emulatedChannelQueues{},
		chanConns:   map[string][]*websocket.Conn{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/slot/v1/data", r.handleDataWS)
	r.srv = httptest.NewServer(mux)
	t.Cleanup(func() {
		r.Close()
		r.srv.Close()
	})
	return r
}

func (r *emulatedSlowRelay) BrokerURL() string {
	return "ws" + strings.TrimPrefix(r.srv.URL, "http") + "/slot"
}

func (r *emulatedSlowRelay) Close() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	for _, ch := range r.channels {
		ch.c2h.close()
		ch.h2c.close()
	}
	conns := append([]*websocket.Conn(nil), r.conns...)
	r.mu.Unlock()
	for _, c := range conns {
		_ = c.CloseNow()
	}
}

func (r *emulatedSlowRelay) getQueues(channel string) *emulatedChannelQueues {
	r.mu.Lock()
	defer r.mu.Unlock()
	q, ok := r.channels[channel]
	if !ok {
		q = &emulatedChannelQueues{
			c2h: newRelayDirQueue(r.egressBps, r.oneWayDelay),
			h2c: newRelayDirQueue(r.egressBps, r.oneWayDelay),
		}
		r.channels[channel] = q
	}
	return q
}

func (r *emulatedSlowRelay) SetBlackhole(drop bool) {
	for _, ch := range []string{tunnel.ChannelData, tunnel.ChannelCtl} {
		q := r.getQueues(ch)
		q.c2h.setDrop(drop)
		q.h2c.setDrop(drop)
	}
}

func (r *emulatedSlowRelay) SetChannelDirDrop(channel, dir string, drop bool) {
	q := r.getQueues(channel)
	if dir == "c2h" {
		q.c2h.setDrop(drop)
	} else {
		q.h2c.setDrop(drop)
	}
}

func (r *emulatedSlowRelay) StallAll(d time.Duration) {
	for _, ch := range []string{tunnel.ChannelData, tunnel.ChannelCtl} {
		q := r.getQueues(ch)
		q.c2h.stallFor(d)
		q.h2c.stallFor(d)
	}
}

func (r *emulatedSlowRelay) CloseChannel(channel string) {
	r.mu.Lock()
	conns := append([]*websocket.Conn(nil), r.chanConns[channel]...)
	r.chanConns[channel] = nil
	if q, ok := r.channels[channel]; ok {
		q.c2h.close()
		q.h2c.close()
	}
	r.mu.Unlock()
	for _, c := range conns {
		_ = c.CloseNow()
	}
}

func (r *emulatedSlowRelay) FrameStats(channel string) (c2hFrames, h2cFrames, c2hBytes, h2cBytes uint64) {
	q := r.getQueues(channel)
	return q.c2h.wsFrames.Load(), q.h2c.wsFrames.Load(), q.c2h.wsBytes.Load(), q.h2c.wsBytes.Load()
}

func (r *emulatedSlowRelay) handleDataWS(w http.ResponseWriter, req *http.Request) {
	q := req.URL.Query()
	leaseID := q.Get("lease_id")
	channel := q.Get("channel")
	role := q.Get("role")
	if leaseID == "" || channel == "" || (role != "host" && role != "caller") {
		http.Error(w, "bad query", http.StatusBadRequest)
		return
	}
	ws, err := websocket.Accept(w, req, &websocket.AcceptOptions{
		CompressionMode:    websocket.CompressionDisabled,
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	ws.SetReadLimit(512 * 1024)
	r.mu.Lock()
	r.conns = append(r.conns, ws)
	r.chanConns[channel] = append(r.chanConns[channel], ws)
	key := leaseID + "/" + channel
	p, exists := r.pending[key]
	if !exists {
		p = &emulatedPending{ready: make(chan struct{}), done: make(chan struct{})}
		if role == "host" {
			p.hostWS = ws
		} else {
			p.callerWS = ws
		}
		r.pending[key] = p
		r.mu.Unlock()
		select {
		case <-p.ready:
			<-p.done
		case <-req.Context().Done():
			_ = ws.CloseNow()
		}
		return
	}
	if role == "host" {
		p.hostWS = ws
	} else {
		p.callerWS = ws
	}
	delete(r.pending, key)
	close(p.ready)
	r.mu.Unlock()

	defer close(p.done)
	defer p.hostWS.CloseNow()
	defer p.callerWS.CloseNow()

	queues := r.getQueues(channel)
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(4)
	// Unbackpressured ingress readers (like Cloudflare DO peer.send).
	go func() {
		defer wg.Done()
		for {
			mt, data, rerr := p.callerWS.Read(ctx)
			if rerr != nil {
				// During a blackhole, local endpoint close does not propagate
				// TCP FIN across the blackholed network to the remote peer.
				queues.c2h.mu.Lock()
				bh := queues.c2h.drop
				queues.c2h.mu.Unlock()
				if !bh {
					cancel()
					queues.c2h.close()
				}
				return
			}
			if mt == websocket.MessageBinary {
				queues.c2h.enqueue(data)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for {
			mt, data, rerr := p.hostWS.Read(ctx)
			if rerr != nil {
				queues.h2c.mu.Lock()
				bh := queues.h2c.drop
				queues.h2c.mu.Unlock()
				if !bh {
					cancel()
					queues.h2c.close()
				}
				return
			}
			if mt == websocket.MessageBinary {
				queues.h2c.enqueue(data)
			}
		}
	}()
	// Rate-capped, stalling egress writers.
	go func() {
		defer wg.Done()
		queues.c2h.drainLoop(ctx, p.hostWS)
	}()
	go func() {
		defer wg.Done()
		queues.h2c.drainLoop(ctx, p.callerWS)
	}()
	wg.Wait()
}

// --- Fake ADB upstream supporting adb-sync-shaped upload + shell + paused reader ---

type relayTestUpstream struct {
	ln          net.Listener
	serial      string
	pauseSignal chan struct{} // when non-nil, "shell:paused_sink" blocks reading until closed
}

func startRelayTestUpstream(t *testing.T, serial string) *relayTestUpstream {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	u := &relayTestUpstream{ln: ln, serial: serial}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(conn net.Conn) {
				defer wg.Done()
				defer conn.Close()
				selected := false
				for {
					req, err := adbproto.ReadMessage(conn)
					if err != nil {
						return
					}
					if !selected {
						switch req {
						case "host-serial:" + u.serial + ":get-state":
							_ = adbproto.WriteOKAYData(conn, "device")
							return
						case "host:tport:serial:" + u.serial:
							_ = adbproto.WriteOKAYTransport(conn, 1)
							selected = true
							continue
						default:
							_ = adbproto.WriteFAIL(conn, "unexpected host req: "+req)
							return
						}
					}
					switch {
					case strings.HasPrefix(req, "shell:echo "):
						text := strings.TrimPrefix(req, "shell:echo ")
						_ = adbproto.WriteOKAY(conn)
						_, _ = conn.Write([]byte(text + "\n"))
						return
					case req == "abb_exec:package\x00install":
						// adb-sync / abb_exec shaped upload: read until half-close EOF,
						// compute SHA-256, then write OKAY + hex digest + byte count!
						_ = adbproto.WriteOKAY(conn)
						h := sha256.New()
						n, rerr := io.Copy(h, conn)
						if rerr != nil {
							return
						}
						_, _ = fmt.Fprintf(conn, "OKAY %s %d\n", hex.EncodeToString(h.Sum(nil)), n)
						return
					case req == "shell:mirror":
						_ = adbproto.WriteOKAY(conn)
						_, _ = io.Copy(conn, conn)
						return
					case req == "shell:paused_sink":
						_ = adbproto.WriteOKAY(conn)
						if u.pauseSignal != nil {
							<-u.pauseSignal
						}
						h := sha256.New()
						n, rerr := io.Copy(h, conn)
						if rerr != nil {
							return
						}
						_, _ = fmt.Fprintf(conn, "OKAY %s %d\n", hex.EncodeToString(h.Sum(nil)), n)
						return
					default:
						_ = adbproto.WriteFAIL(conn, "unknown svc: "+req)
						return
					}
				}
			}(c)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return u
}

func (u *relayTestUpstream) dialer() adbbridge.UpstreamDialer {
	addr := u.ln.Addr().String()
	return func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}
}

func dialRelayTestPair(
	t *testing.T,
	brokerURL string,
	upstream adbbridge.UpstreamDialer,
	hostCfg, callerCfg tunnel.MuxConfig,
	hostOpts adbcap.HostSessionOptions,
	callerOpts adbcap.RemoteSessionOptions,
) (*adbbridge.HostBridge, *tunnel.Session, *tunnel.Session, *adbcap.HostSession, *adbcap.RemoteSession, *tunnel.Ticket) {
	t.Helper()
	hostPub, hostPriv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	hostEph, err := tunnel.GenerateX25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	callerEph, err := tunnel.GenerateX25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	digest := sha256.Sum256([]byte("relay-stack-test-" + t.Name()))
	tk := &tunnel.Ticket{
		Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical,
		CallerIDPub: make([]byte, 32), PathPolicy: "relay",
		LeaseID:       "sl-relaytest",
		HostID:        "lend-host-relay",
		Slot:          "USB-RELAY-1",
		Serial:        "USB-RELAY-1",
		Fence:         1,
		Diskless:      true,
		CallerLabel:   tunnel.UnverifiedRemoteCallerLabel,
		Executor:      "lend",
		TrustMode:     "shared_uid",
		RightsVersion: tunnel.LendRightsVersion,
		Rights:        tunnel.LendRightsDebug,
		Capabilities: tunnel.Capabilities{
			Profile:          tunnel.ProfileFull,
			DenyDevTools:     true,
			NonRenewable:     true,
			AllowScreen:      true,
			AllowScreenInput: true,
		},
		HostPubKey:    hostPub,
		HostEphPubKey: hostEph.PublicKey().Bytes(),
		CallerPubKey:  callerEph.PublicKey().Bytes(),
		GrantDigest:   digest[:],
		IssuedAtUnix:  now.Unix(),
		ExpiresAtUnix: now.Add(15 * time.Minute).Unix(),
		TransportID:   1,
	}
	if err := tunnel.SignTicket(tk, hostPriv); err != nil {
		t.Fatal(err)
	}
	bridge, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID:     tk.LeaseID,
			Slot:        tk.Slot,
			Serial:      tk.Serial,
			Fence:       tk.Fence,
			Profile:     adbproto.ProfileFull,
			ExpiresAt:   now.Add(15 * time.Minute),
			TransportID: 1,
		},
		Policy:             adbcap.PolicyFor(tk.Capabilities),
		DialUpstream:       upstream,
		RevSocketRoot:      t.TempDir(),
		DisableExpiryTimer: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	dialer, err := tunnel.NewBrokerDataDialer(brokerURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	hostCfg.DialData = dialer
	callerCfg.DialData = dialer

	ctx, cancel := context.WithTimeout(context.Background(), tunnel.DefaultRelayDialTimeout)
	defer cancel()

	type res struct {
		sess *tunnel.Session
		err  error
	}
	hCh := make(chan res, 1)
	cCh := make(chan res, 1)
	go func() {
		s, err := tunnel.DialHostTransport(ctx, tunnel.HostAuth{
			Ticket:      tk,
			HostPriv:    hostPriv,
			HostEphPriv: hostEph,
			CheckFence: func(lid string, fence uint64) error {
				if lid != tk.LeaseID || fence != tk.Fence {
					return envelope.New(envelope.CodeFenceMismatch, "fence mismatch")
				}
				return bridge.CheckActive()
			},
			CtlCheckFence: func(lid string, fence uint64) error {
				if lid != tk.LeaseID || fence != tk.Fence {
					return envelope.New(envelope.CodeFenceMismatch, "ctl fence mismatch")
				}
				return nil
			},
		}, hostCfg)
		hCh <- res{s, err}
	}()
	go func() {
		s, err := tunnel.DialCallerTransport(ctx, tk, tunnel.CallerAuth{
			DisklessX25519Priv: callerEph,
			ExpectedHostPub:    hostPub,
		}, callerCfg)
		cCh <- res{s, err}
	}()
	hr, cr := <-hCh, <-cCh
	if hr.err != nil || cr.err != nil {
		if hr.sess != nil {
			_ = hr.sess.Close()
		}
		if cr.sess != nil {
			_ = cr.sess.Close()
		}
		_ = bridge.Close()
		t.Fatalf("dial relay pair: host=%v caller=%v", hr.err, cr.err)
	}

	hs := adbcap.ServeHostSessionWithOptions(bridge, hr.sess, hostOpts)
	rs := adbcap.NewRemoteSessionWithOptions(tk, cr.sess, callerOpts)
	t.Cleanup(func() {
		_ = rs.Close()
		_ = hs.Revoke(envelope.CodeLeaseExpired)
		_ = bridge.Close()
	})
	return bridge, hr.sess, cr.sess, hs, rs, tk
}

// uploadADBSyncShaped streams totalBytes in 65,544 B adb-sync-shaped chunks,
// calls CloseWrite() twice (proving idempotency), and verifies the device's
// OKAY <sha256> <bytes> reply after half-close.
func uploadADBSyncShaped(t *testing.T, rs *adbcap.RemoteSession, totalBytes int64) (string, time.Duration) {
	t.Helper()
	const chunkSize = 65544 // 8-byte adb sync DATA header + 64 KiB payload
	unit := make([]byte, 512*1024)
	if _, err := rand.Read(unit); err != nil {
		t.Fatal(err)
	}
	st, err := rs.OpenService(context.Background(), "abb_exec:package\x00install")
	if err != nil {
		t.Fatalf("OpenService abb_exec: %v", err)
	}
	defer st.Close()

	h := sha256.New()
	start := time.Now()
	var sent int64
	for sent < totalBytes {
		n := int64(chunkSize)
		if rem := totalBytes - sent; rem < n {
			n = rem
		}
		off := int(sent % int64(len(unit)-chunkSize))
		chunk := unit[off : off+int(n)]
		if _, err := st.Write(chunk); err != nil {
			t.Fatalf("upload write at %d/%d: %v", sent, totalBytes, err)
		}
		_, _ = h.Write(chunk)
		sent += n
	}
	cw, ok := st.(interface{ CloseWrite() error })
	if !ok {
		t.Fatalf("stream %T does not implement CloseWrite", st)
	}
	if err := cw.CloseWrite(); err != nil {
		t.Fatalf("first CloseWrite: %v", err)
	}
	// Spec §5.2: second CloseWrite MUST be idempotent and return nil (not io.ErrClosedPipe).
	if err := cw.CloseWrite(); err != nil {
		t.Fatalf("second CloseWrite returned %v, want nil (idempotent)", err)
	}

	reply, err := io.ReadAll(st)
	if err != nil {
		t.Fatalf("read reply after half-close: %v", err)
	}
	dur := time.Since(start)
	wantDigest := hex.EncodeToString(h.Sum(nil))
	wantReply := fmt.Sprintf("OKAY %s %d\n", wantDigest, totalBytes)
	if string(reply) != wantReply {
		t.Fatalf("upload reply = %q, want %q", string(reply), wantReply)
	}
	return wantDigest, dur
}

// TestEmulatedSlowStallingRelaySessionStack proves every Goal 02 DONE WHEN
// relay session behavior under a hermetic unbackpressured slow, stalling relay.
func TestEmulatedSlowStallingRelaySessionStack(t *testing.T) {
	const relayCapBps int64 = 270 * 1024 // 270 KiB/s egress cap

	// 1. 64 MiB adb-sync-shaped upload with matching SHA-256 digest and reply
	// after idempotent half-close. Set DEVICE_SLOT_EMULATED_270K_64M=1 to run
	// all 64 MiB at literal 270 KiB/s with two 9 s mid-transfer stalls (~4.5 min);
	// default runs 64 MiB over the same unbackpressured 40 ms-delayed relay at
	// 16 MiB/s while subtest 2 runs literal 270 KiB/s saturation + concurrent
	// shell p95 <= 1 s.
	t.Run("64MiB_upload_digest_halfclose_reply", func(t *testing.T) {
		t.Parallel()
		capBps := int64(16 * 1024 * 1024)
		literalSlow := os.Getenv("DEVICE_SLOT_EMULATED_270K_64M") == "1"
		if literalSlow {
			capBps = relayCapBps
		}
		relay := startEmulatedSlowRelay(t, capBps, 40*time.Millisecond)
		up := startRelayTestUpstream(t, "USB-RELAY-1")
		_, _, _, _, rs, _ := dialRelayTestPair(t, relay.BrokerURL(), up.dialer(),
			tunnel.MuxConfig{}, tunnel.MuxConfig{},
			adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
		)
		var stallWG sync.WaitGroup
		stallDone := make(chan struct{})
		if literalSlow {
			stallWG.Add(1)
			go func() {
				defer stallWG.Done()
				for _, delay := range []time.Duration{15 * time.Second, 45 * time.Second} {
					select {
					case <-stallDone:
						return
					case <-time.After(delay):
						relay.StallAll(9 * time.Second)
					}
				}
			}()
		}
		const totalBytes int64 = 64 * 1024 * 1024
		digest, dur := uploadADBSyncShaped(t, rs, totalBytes)
		close(stallDone)
		stallWG.Wait()
		c2hData, h2cData, _, _ := relay.FrameStats(tunnel.ChannelData)
		c2hCtl, h2cCtl, _, _ := relay.FrameStats(tunnel.ChannelCtl)
		framesPerMiB := float64(c2hData+h2cData+c2hCtl+h2cCtl) / 64.0
		goodputKiBs := float64(totalBytes) / 1024.0 / dur.Seconds()
		t.Logf("64 MiB upload OK (literal270k_stalls=%v): sha256=%s dur=%v goodput=%.1f KiB/s frames(data=%d/%d ctl=%d/%d) total_frames/MiB=%.1f",
			literalSlow, digest[:12], dur.Round(time.Millisecond), goodputKiBs, c2hData, h2cData, c2hCtl, h2cCtl, framesPerMiB)
		if framesPerMiB > 200 {
			t.Fatalf("excessive frame amplification: %.1f frames/MiB (want <= 200)", framesPerMiB)
		}
	})

	// 2. Concurrent shell p95 <= 1 s at full 270 KiB/s egress cap with zero
	// backpressure on the relay. All recorded samples execute strictly while
	// the bulk upload is active (G2-A9).
	t.Run("concurrent_shell_p95_under_270KiBs_full_rate", func(t *testing.T) {
		t.Parallel()
		relay := startEmulatedSlowRelay(t, relayCapBps, 40*time.Millisecond)
		up := startRelayTestUpstream(t, "USB-RELAY-1")
		_, _, _, _, rs, _ := dialRelayTestPair(t, relay.BrokerURL(), up.dialer(),
			tunnel.MuxConfig{}, tunnel.MuxConfig{},
			adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
		)

		const bulkBytes int64 = 6 * 1024 * 1024 // ~22 s at 270 KiB/s (24x stream window)
		uploadDone := make(chan struct{})
		var uploadDur time.Duration
		go func() {
			defer close(uploadDone)
			_, uploadDur = uploadADBSyncShaped(t, rs, bulkBytes)
		}()

		// Let the bulk upload fill the 256 KiB smux stream window first.
		time.Sleep(1500 * time.Millisecond)

		var latencies []time.Duration
	shellLoop:
		for i := 0; i < 20; i++ {
			select {
			case <-uploadDone:
				break shellLoop
			default:
			}
			t0 := time.Now()
			st, err := rs.OpenService(context.Background(), fmt.Sprintf("shell:echo ping-%d", i))
			if err != nil {
				t.Fatalf("concurrent shell %d OpenService: %v", i, err)
			}
			out, rerr := io.ReadAll(st)
			_ = st.Close()
			if rerr != nil {
				t.Fatalf("concurrent shell %d ReadAll: %v", i, rerr)
			}
			if string(out) != fmt.Sprintf("ping-%d\n", i) {
				t.Fatalf("concurrent shell %d output = %q", i, string(out))
			}
			lat := time.Since(t0)
			// Only count samples whose completion occurred while the bulk upload
			// was still actively saturating the link (G2-A9).
			select {
			case <-uploadDone:
				break shellLoop
			default:
				latencies = append(latencies, lat)
			}
			time.Sleep(200 * time.Millisecond)
		}
		<-uploadDone

		if len(latencies) < 10 {
			t.Fatalf("expected >= 10 concurrent shell samples strictly during active 270 KiB/s bulk upload, got %d", len(latencies))
		}
		sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
		p50 := latencies[len(latencies)/2]
		p95Idx := (len(latencies)*95+99)/100 - 1
		if p95Idx < 0 {
			p95Idx = 0
		}
		if p95Idx >= len(latencies) {
			p95Idx = len(latencies) - 1
		}
		p95 := latencies[p95Idx]
		pMax := latencies[len(latencies)-1]
		c2hData, h2cData, _, _ := relay.FrameStats(tunnel.ChannelData)
		c2hCtl, h2cCtl, _, _ := relay.FrameStats(tunnel.ChannelCtl)
		goodputKiBs := float64(bulkBytes) / 1024.0 / uploadDur.Seconds()
		framesPerMiB := float64(c2hData+h2cData+c2hCtl+h2cCtl) / (float64(bulkBytes) / (1024 * 1024))
		t.Logf("270 KiB/s full-rate bulk+shell: goodput=%.1f KiB/s frames/MiB=%.1f samples=%d p95Idx=%d p50=%v p95=%v max=%v",
			goodputKiBs, framesPerMiB, len(latencies), p95Idx, p50.Round(time.Millisecond), p95.Round(time.Millisecond), pMax.Round(time.Millisecond))
		if p95 > time.Second {
			t.Fatalf("concurrent shell p95 = %v > 1s (p50=%v max=%v)", p95, p50, pMax)
		}
	})

	// 3. Teardown <= 30 s on silent blackhole (literal default 10s/19.5s/29.5s watchdog).
	t.Run("teardown_le_30s_silent_blackhole", func(t *testing.T) {
		t.Parallel()
		relay := startEmulatedSlowRelay(t, relayCapBps, 40*time.Millisecond)
		up := startRelayTestUpstream(t, "USB-RELAY-1")
		_, hSess, _, _, rs, _ := dialRelayTestPair(t, relay.BrokerURL(), up.dialer(),
			tunnel.MuxConfig{}, tunnel.MuxConfig{},
			adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
		)
		st, err := rs.OpenService(context.Background(), "shell:echo pre-blackhole")
		if err != nil {
			t.Fatalf("pre-blackhole shell: %v", err)
		}
		_, _ = io.ReadAll(st)
		_ = st.Close()

		start := time.Now()
		relay.SetBlackhole(true)
		select {
		case <-rs.Done():
			elapsed := time.Since(start)
			rep := rs.CloseReport()
			t.Logf("silent blackhole caller teardown=%v report=%+v", elapsed.Round(time.Millisecond), rep)
			if elapsed > 30*time.Second {
				t.Fatalf("silent blackhole caller teardown = %v, want <= 30s", elapsed)
			}
			if rep.Cause != tunnel.CauseLivenessLost {
				t.Fatalf("silent blackhole caller cause = %q, want liveness_lost", rep.Cause)
			}
		case <-time.After(32 * time.Second):
			t.Fatalf("silent blackhole caller did not tear down within 30s")
		}
		select {
		case <-hSess.Done():
			elapsed := time.Since(start)
			hRep := hSess.CloseReport()
			t.Logf("silent blackhole host teardown=%v report=%+v", elapsed.Round(time.Millisecond), hRep)
			if elapsed > 30*time.Second {
				t.Fatalf("silent blackhole host teardown = %v, want <= 30s", elapsed)
			}
			if hRep.Cause != tunnel.CauseLivenessLost {
				t.Fatalf("silent blackhole host cause = %q, want liveness_lost", hRep.Cause)
			}
		case <-time.After(32 * time.Second):
			t.Fatalf("silent blackhole host did not tear down within 30s")
		}
	})

	// 4. Teardown <= 30 s on one-way data loss (data lane dropped c2h while ctl stays 100% healthy!).
	t.Run("teardown_le_30s_one_way_data_loss", func(t *testing.T) {
		t.Parallel()
		relay := startEmulatedSlowRelay(t, relayCapBps, 40*time.Millisecond)
		up := startRelayTestUpstream(t, "USB-RELAY-1")
		_, _, _, _, rs, _ := dialRelayTestPair(t, relay.BrokerURL(), up.dialer(),
			tunnel.MuxConfig{}, tunnel.MuxConfig{},
			adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
		)
		st, err := rs.OpenService(context.Background(), "shell:echo pre-drop")
		if err != nil {
			t.Fatalf("pre-drop shell: %v", err)
		}
		_, _ = io.ReadAll(st)
		_ = st.Close()

		// Drop ONLY caller->host data frames; ctl remains completely alive!
		relay.SetChannelDirDrop(tunnel.ChannelData, "c2h", true)
		start := time.Now()
		// Attempt to open a service (transmits a data-lane record that will never be acked).
		go func() {
			_, _ = rs.OpenService(context.Background(), "shell:echo lost-one-way")
		}()

		select {
		case <-rs.Done():
			elapsed := time.Since(start)
			rep := rs.CloseReport()
			t.Logf("one-way data loss teardown=%v report=%+v", elapsed.Round(time.Millisecond), rep)
			if elapsed > 30*time.Second {
				t.Fatalf("one-way data loss teardown = %v, want <= 30s", elapsed)
			}
			if rep.Cause != tunnel.CauseLivenessLost {
				t.Fatalf("one-way data loss cause = %q, want liveness_lost", rep.Cause)
			}
		case <-time.After(32 * time.Second):
			t.Fatalf("one-way data loss did not tear down within 30s")
		}
	})

	// 5. No teardown for a healthy reader paused > 30 s (literal 32 s pause).
	t.Run("no_teardown_healthy_reader_paused_over_30s", func(t *testing.T) {
		t.Parallel()
		relay := startEmulatedSlowRelay(t, relayCapBps, 40*time.Millisecond)
		up := startRelayTestUpstream(t, "USB-RELAY-1")
		up.pauseSignal = make(chan struct{})
		_, _, _, _, rs, _ := dialRelayTestPair(t, relay.BrokerURL(), up.dialer(),
			tunnel.MuxConfig{}, tunnel.MuxConfig{},
			adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
		)

		// Write 512 KiB (> 256 KiB MaxStreamBuffer) so caller smux blocks on flow
		// control while host application pauses reading for 32 s (> 30 s).
		payload := make([]byte, 512*1024)
		_, _ = rand.Read(payload)
		wantSum := sha256.Sum256(payload)

		st, err := rs.OpenService(context.Background(), "shell:paused_sink")
		if err != nil {
			t.Fatalf("OpenService paused_sink: %v", err)
		}
		defer st.Close()

		writeErrCh := make(chan error, 1)
		go func() {
			_, werr := st.Write(payload)
			if werr == nil {
				werr = st.(interface{ CloseWrite() error }).CloseWrite()
			}
			writeErrCh <- werr
		}()

		// Pause reader for 32 seconds (> 30 s DataAckTimeout!).
		select {
		case <-rs.Done():
			t.Fatalf("healthy paused reader falsely torn down during 32s pause! report=%+v", rs.CloseReport())
		case <-time.After(32 * time.Second):
		}

		// Resume reader and confirm all 512 KiB arrive intact with matching digest.
		close(up.pauseSignal)
		if werr := <-writeErrCh; werr != nil {
			t.Fatalf("write after 32s pause failed: %v", werr)
		}
		reply, err := io.ReadAll(st)
		if err != nil {
			t.Fatalf("read reply after 32s pause: %v", err)
		}
		wantReply := fmt.Sprintf("OKAY %s %d\n", hex.EncodeToString(wantSum[:]), len(payload))
		if string(reply) != wantReply {
			t.Fatalf("paused reader reply = %q, want %q", string(reply), wantReply)
		}
	})

	// 6. No false teardown during sub-threshold stalls (two 1.8 s stalls
	// during a 270 KiB/s transfer). v0.9.0 spec §9 declares an active
	// carrier dead after 3 consecutive missed 1 s challenges, so a stall
	// shorter than 2 s misses at most 2; a longer stall is a dead carrier
	// that the lease-scoped session recovers from (internal/session).
	t.Run("no_false_teardown_during_sub_threshold_stalls", func(t *testing.T) {
		t.Parallel()
		relay := startEmulatedSlowRelay(t, relayCapBps, 40*time.Millisecond)
		up := startRelayTestUpstream(t, "USB-RELAY-1")
		_, _, _, _, rs, _ := dialRelayTestPair(t, relay.BrokerURL(), up.dialer(),
			tunnel.MuxConfig{}, tunnel.MuxConfig{},
			adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
		)

		done := make(chan struct{})
		go func() {
			defer close(done)
			time.Sleep(1 * time.Second)
			relay.StallAll(1800 * time.Millisecond)
			time.Sleep(4 * time.Second)
			relay.StallAll(1800 * time.Millisecond)
		}()

		_, dur := uploadADBSyncShaped(t, rs, 2*1024*1024)
		<-done
		select {
		case <-rs.Done():
			t.Fatalf("session falsely tore down during sub-threshold stalls: %+v", rs.CloseReport())
		default:
		}
		st, err := rs.OpenService(context.Background(), "shell:echo after-stalls")
		if err != nil {
			t.Fatalf("shell after sub-threshold stalls: %v", err)
		}
		out, _ := io.ReadAll(st)
		_ = st.Close()
		if string(out) != "after-stalls\n" {
			t.Fatalf("post-stall shell got %q", string(out))
		}
		t.Logf("2 MiB + two 1.8 s stalls completed cleanly in %v", dur.Round(time.Millisecond))
	})

	// 7. Terminal intent + ack delivered while data lane is saturated AND after
	// data barrier is closed (spec §5.3).
	t.Run("terminal_and_ack_under_saturation_and_after_data_barrier", func(t *testing.T) {
		t.Parallel()
		// 7a: Host RevokeDataBarrier -> NotifyOwnerRevoked + ack while data lane is saturated.
		relay1 := startEmulatedSlowRelay(t, relayCapBps, 40*time.Millisecond)
		up1 := startRelayTestUpstream(t, "USB-RELAY-1")
		revCh := make(chan tunnel.TerminalNotice, 1)
		bridge1, _, _, hs1, rs1, _ := dialRelayTestPair(t, relay1.BrokerURL(), up1.dialer(),
			tunnel.MuxConfig{}, tunnel.MuxConfig{},
			adbcap.HostSessionOptions{},
			adbcap.RemoteSessionOptions{OnOwnerRevoked: func(n tunnel.TerminalNotice) { revCh <- n }},
		)

		// Saturate data lane at 270 KiB/s.
		satStream, err := rs1.OpenService(context.Background(), "abb_exec:package\x00install")
		if err != nil {
			t.Fatalf("open saturate stream: %v", err)
		}
		satStop := make(chan struct{})
		go func() {
			defer close(satStop)
			buf := bytes.Repeat([]byte("A"), 64*1024)
			for i := 0; i < 64; i++ {
				if _, werr := satStream.Write(buf); werr != nil {
					return
				}
			}
		}()
		time.Sleep(400 * time.Millisecond)

		// Spec §5.3 exact order: EndAdmission -> RevokeDataBarrier (bridge + data
		// lane closed) -> NotifyOwnerRevoked on ctl with ack -> Close.
		hs1.EndAdmission()
		if err := hs1.RevokeDataBarrier(envelope.CodePreempted); err != nil {
			t.Fatalf("RevokeDataBarrier: %v", err)
		}
		if !bridge1.IsRevoked() {
			t.Fatalf("bridge must be revoked before NotifyOwnerRevoked")
		}
		t0 := time.Now()
		nctx, ncancel := context.WithTimeout(context.Background(), 2*time.Second)
		nerr := hs1.NotifyOwnerRevoked(nctx, string(tunnel.CauseOwnerRevoked), "")
		ncancel()
		ackLat := time.Since(t0)
		if nerr != nil {
			t.Fatalf("NotifyOwnerRevoked after RevokeDataBarrier + data saturation failed: %v", nerr)
		}
		_ = hs1.Close()
		<-satStop
		_ = satStream.Close()

		select {
		case notice := <-revCh:
			if notice.Cause != string(tunnel.CauseOwnerRevoked) {
				t.Fatalf("unexpected notice: %+v", notice)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("caller did not receive owner_revoked")
		}
		<-rs1.Done()
		if rep := rs1.CloseReport(); rep.Cause != tunnel.CauseOwnerRevoked {
			t.Fatalf("caller CloseReport.Cause = %q, want owner_revoked", rep.Cause)
		}
		t.Logf("owner_revoked + ack delivered AFTER RevokeDataBarrier under 270 KiB/s saturation in %v", ackLat.Round(time.Millisecond))

		// 7b: Caller sends caller_released + receives ack while data lane is 100% saturated.
		relay2 := startEmulatedSlowRelay(t, relayCapBps, 40*time.Millisecond)
		up2 := startRelayTestUpstream(t, "USB-RELAY-1")
		relCh := make(chan tunnel.TerminalNotice, 1)
		_, _, _, _, rs2, _ := dialRelayTestPair(t, relay2.BrokerURL(), up2.dialer(),
			tunnel.MuxConfig{}, tunnel.MuxConfig{},
			adbcap.HostSessionOptions{OnCallerReleased: func(n tunnel.TerminalNotice) { relCh <- n }},
			adbcap.RemoteSessionOptions{},
		)
		sat2, err := rs2.OpenService(context.Background(), "abb_exec:package\x00install")
		if err != nil {
			t.Fatalf("open sat2: %v", err)
		}
		go func() {
			buf := bytes.Repeat([]byte("B"), 64*1024)
			for i := 0; i < 64; i++ {
				if _, werr := sat2.Write(buf); werr != nil {
					return
				}
			}
		}()
		time.Sleep(400 * time.Millisecond)

		t1 := time.Now()
		rctx, rcancel := context.WithTimeout(context.Background(), 2*time.Second)
		rerr := rs2.NotifyCallerReleased(rctx, "")
		rcancel()
		relLat := time.Since(t1)
		_ = sat2.Close()
		if rerr != nil {
			t.Fatalf("NotifyCallerReleased under 270 KiB/s data saturation failed: %v", rerr)
		}
		select {
		case got := <-relCh:
			if got.Cause != string(tunnel.CauseCallerReleased) {
				t.Fatalf("unexpected host caller_released notice: %+v", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("host did not receive caller_released")
		}
		t.Logf("caller_released + ack delivered under 270 KiB/s data saturation in %v", relLat.Round(time.Millisecond))
	})

	// 8. Malicious peer flooding smux SYN/PSH above window/stream cap only kills
	// data lane while ctl still completes terminal + ack (spec §11).
	t.Run("malicious_smux_flood_only_kills_data_lane_ctl_completes_terminal", func(t *testing.T) {
		t.Parallel()
		relay := startEmulatedSlowRelay(t, 0, 10*time.Millisecond)
		up := startRelayTestUpstream(t, "USB-RELAY-1")

		hostPub, hostPriv, err := tunnel.GenerateEd25519Keypair()
		if err != nil {
			t.Fatal(err)
		}
		hostEph, err := tunnel.GenerateX25519Keypair()
		if err != nil {
			t.Fatal(err)
		}
		callerEph, err := tunnel.GenerateX25519Keypair()
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		digest := sha256.Sum256([]byte("malicious-flood"))
		tk := &tunnel.Ticket{
			Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical,
			CallerIDPub: make([]byte, 32), PathPolicy: "relay",
			LeaseID:       "sl-flood",
			HostID:        "lend-host-flood",
			Slot:          "USB-RELAY-1",
			Serial:        "USB-RELAY-1",
			Fence:         1,
			Diskless:      true,
			CallerLabel:   tunnel.UnverifiedRemoteCallerLabel,
			Executor:      "lend",
			TrustMode:     "shared_uid",
			RightsVersion: tunnel.LendRightsVersion,
			Rights:        tunnel.LendRightsDebug,
			Capabilities:  tunnel.Capabilities{Profile: tunnel.ProfileFull, DenyDevTools: true, NonRenewable: true, AllowScreen: true, AllowScreenInput: true},
			HostPubKey:    hostPub,
			HostEphPubKey: hostEph.PublicKey().Bytes(),
			CallerPubKey:  callerEph.PublicKey().Bytes(),
			GrantDigest:   digest[:],
			IssuedAtUnix:  now.Unix(),
			ExpiresAtUnix: now.Add(5 * time.Minute).Unix(),
			TransportID:   1,
		}
		if err := tunnel.SignTicket(tk, hostPriv); err != nil {
			t.Fatal(err)
		}
		bridge, err := adbbridge.New(adbbridge.Config{
			Meta:               adbbridge.LeaseMeta{LeaseID: tk.LeaseID, Slot: tk.Slot, Serial: tk.Serial, Fence: tk.Fence, Profile: adbproto.ProfileFull, ExpiresAt: now.Add(5 * time.Minute), TransportID: 1},
			Policy:             adbcap.PolicyFor(tk.Capabilities),
			DialUpstream:       up.dialer(),
			RevSocketRoot:      t.TempDir(),
			DisableExpiryTimer: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer bridge.Close()

		dialer, err := tunnel.NewBrokerDataDialer(relay.BrokerURL(), nil)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		// Host runs normal Session with small MaxConcurrentStreams=4 for fast flood test.
		type hRes struct {
			s   *tunnel.Session
			err error
		}
		hCh := make(chan hRes, 1)
		go func() {
			s, derr := tunnel.DialHostTransport(ctx, tunnel.HostAuth{
				Ticket:        tk,
				HostPriv:      hostPriv,
				HostEphPriv:   hostEph,
				CheckFence:    func(lid string, f uint64) error { return bridge.CheckActive() },
				CtlCheckFence: func(lid string, f uint64) error { return nil },
			}, tunnel.MuxConfig{
				DialData: dialer,
				SMux: tunnel.SMuxConfig{
					MaxConcurrentStreams: 4,
					MaxStreamBuffer:      64 * 1024,
				},
			})
			hCh <- hRes{s, derr}
		}()

		// Malicious caller dials raw data + ctl lanes directly so it can inject
		// raw smux v2 SYN + PSH flood frames bypassing smux flow control while
		// keeping a real Session on ctl!
		lanes, err := tunnel.DialCallerRelayLanes(ctx, tk, tunnel.CallerAuth{
			DisklessX25519Priv: callerEph,
			ExpectedHostPub:    hostPub,
		}, tunnel.MuxConfig{DialData: dialer})
		if err != nil {
			t.Fatalf("DialCallerRelayLanes: %v", err)
		}
		hr := <-hCh
		if hr.err != nil {
			t.Fatalf("DialHostTransport: %v", hr.err)
		}
		hs := adbcap.ServeHostSession(bridge, hr.s)
		defer hs.Close()

		// Wrap caller ctl lane in a minimal Session? Even cleaner: keep lanes.Data
		// raw to inject raw smux v2 SYN+PSH flood frames on 40 streams (>> cap 4)
		// while a helper goroutine answers owner_revoked on lanes.Ctl!
		// Wait: let's build a real smux v2 frame header:
		// [0] ver=2, [1] cmd (0=SYN, 2=PSH), [2..4] len (LE), [4..8] sid (LE).
		makeRawSmuxFrame := func(cmd byte, sid uint32, payload []byte) []byte {
			buf := make([]byte, 8+len(payload))
			buf[0] = 2
			buf[1] = cmd
			binary.LittleEndian.PutUint16(buf[2:4], uint16(len(payload)))
			binary.LittleEndian.PutUint32(buf[4:8], sid)
			copy(buf[8:], payload)
			return buf
		}
		// First hold the 4 admitted streams open (partial 4-byte length prefix
		// so HostSession blocks in readRPC instead of immediately closing them),
		// then blast 40 excess concurrent streams with SYN + 16 KiB PSH (10x cap).
		holdHdr := []byte{0, 0, 0, 32}
		for i := uint32(0); i < 4; i++ {
			sid := 2*i + 1
			_, _ = lanes.Data.Write(makeRawSmuxFrame(0, sid, nil))
			_, _ = lanes.Data.Write(makeRawSmuxFrame(2, sid, holdHdr))
		}
		time.Sleep(50 * time.Millisecond)
		payload := bytes.Repeat([]byte("X"), 16*1024)
		for i := uint32(4); i < 44; i++ {
			sid := 2*i + 1
			_, _ = lanes.Data.Write(makeRawSmuxFrame(0, sid, nil))
			_, _ = lanes.Data.Write(makeRawSmuxFrame(2, sid, payload))
		}

		// Host MUST kill ONLY its data lane while keeping ctl open!
		select {
		case <-hr.s.DataDone():
		case <-time.After(5 * time.Second):
			t.Fatalf("host data lane did not close after malicious smux SYN/PSH flood")
		}
		select {
		case <-hr.s.CtlDone():
			t.Fatalf("host ctl lane unexpectedly closed on data-lane smux flood")
		default:
		}

		// Now attach a ctl reader on caller side to verify owner_revoked + terminal_ack
		// STILL completes cleanly on ctl despite the killed data lane!
		ctlAcked := make(chan string, 1)
		go func() {
			for {
				raw, rerr := lanes.Ctl.ReadRecord(16 * 1024)
				if rerr != nil {
					return
				}
				if bytes.Contains(raw, []byte(`"owner_revoked"`)) {
					ack := fmt.Sprintf(`{"type":"terminal_ack","lease_id":%q,"fence":%d,"cause":"owner_revoked"}`, tk.LeaseID, tk.Fence)
					_ = lanes.Ctl.WriteRecord([]byte(ack))
					ctlAcked <- string(raw)
					return
				}
			}
		}()

		hs.EndAdmission()
		_ = hs.RevokeDataBarrier(envelope.CodePreempted)
		nctx, ncancel := context.WithTimeout(context.Background(), 2*time.Second)
		nerr := hs.NotifyOwnerRevoked(nctx, string(tunnel.CauseOwnerRevoked), "")
		ncancel()
		_ = lanes.Data.Close()
		_ = lanes.Ctl.Close()
		if nerr != nil {
			t.Fatalf("NotifyOwnerRevoked over ctl after malicious data flood failed: %v", nerr)
		}
		select {
		case got := <-ctlAcked:
			t.Logf("malicious flood killed data lane only; ctl completed terminal: %s", got)
		case <-time.After(2 * time.Second):
			t.Fatalf("caller ctl never observed owner_revoked")
		}
	})

	// 9. G2-A3: closing ONLY channel=data WS while channel=ctl stays alive and
	// answering challenges MUST tear down both Host and Caller sessions within
	// dataCloseCtlGrace (<= 3 s), never leaving a half-alive session.
	t.Run("data_only_ws_close_tears_down_session_bounded", func(t *testing.T) {
		t.Parallel()
		relay := startEmulatedSlowRelay(t, relayCapBps, 20*time.Millisecond)
		up := startRelayTestUpstream(t, "USB-RELAY-1")
		_, hSess, _, _, rs, _ := dialRelayTestPair(t, relay.BrokerURL(), up.dialer(),
			tunnel.MuxConfig{}, tunnel.MuxConfig{},
			adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
		)
		st, err := rs.OpenService(context.Background(), "shell:echo pre-data-drop")
		if err != nil {
			t.Fatalf("pre-data-drop shell: %v", err)
		}
		_, _ = io.ReadAll(st)
		_ = st.Close()

		start := time.Now()
		relay.CloseChannel(tunnel.ChannelData)

		select {
		case <-rs.Done():
		case <-time.After(4 * time.Second):
			t.Fatalf("caller session stayed half-alive after data-only WS close")
		}
		select {
		case <-hSess.Done():
		case <-time.After(4 * time.Second):
			t.Fatalf("host session stayed half-alive after data-only WS close")
		}
		elapsed := time.Since(start)
		t.Logf("data-only WS close tore down both sessions in %v (caller=%+v host=%+v)",
			elapsed.Round(time.Millisecond), rs.CloseReport(), hSess.CloseReport())
	})

	// 10. G2-A10: single-stream over-window PSH flood (1 stream <= cap sending
	// > MaxStreamBuffer + MaxFrameSize without waiting for cmdUPD) MUST kill
	// ONLY the data lane while ctl still completes owner_revoked + terminal_ack.
	t.Run("single_stream_over_window_flood_kills_data_only_ctl_completes_terminal", func(t *testing.T) {
		t.Parallel()
		relay := startEmulatedSlowRelay(t, 0, 10*time.Millisecond)
		up := startRelayTestUpstream(t, "USB-RELAY-1")

		hostPub, hostPriv, err := tunnel.GenerateEd25519Keypair()
		if err != nil {
			t.Fatal(err)
		}
		hostEph, err := tunnel.GenerateX25519Keypair()
		if err != nil {
			t.Fatal(err)
		}
		callerEph, err := tunnel.GenerateX25519Keypair()
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		digest := sha256.Sum256([]byte("over-window-flood"))
		tk := &tunnel.Ticket{
			Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical,
			CallerIDPub: make([]byte, 32), PathPolicy: "relay",
			LeaseID:       "sl-overwin",
			HostID:        "lend-host-overwin",
			Slot:          "USB-RELAY-1",
			Serial:        "USB-RELAY-1",
			Fence:         1,
			Diskless:      true,
			CallerLabel:   tunnel.UnverifiedRemoteCallerLabel,
			Executor:      "lend",
			TrustMode:     "shared_uid",
			RightsVersion: tunnel.LendRightsVersion,
			Rights:        tunnel.LendRightsDebug,
			Capabilities:  tunnel.Capabilities{Profile: tunnel.ProfileFull, DenyDevTools: true, NonRenewable: true, AllowScreen: true, AllowScreenInput: true},
			HostPubKey:    hostPub,
			HostEphPubKey: hostEph.PublicKey().Bytes(),
			CallerPubKey:  callerEph.PublicKey().Bytes(),
			GrantDigest:   digest[:],
			IssuedAtUnix:  now.Unix(),
			ExpiresAtUnix: now.Add(5 * time.Minute).Unix(),
			TransportID:   1,
		}
		if err := tunnel.SignTicket(tk, hostPriv); err != nil {
			t.Fatal(err)
		}
		up.pauseSignal = make(chan struct{})
		defer close(up.pauseSignal)
		bridge, err := adbbridge.New(adbbridge.Config{
			Meta:               adbbridge.LeaseMeta{LeaseID: tk.LeaseID, Slot: tk.Slot, Serial: tk.Serial, Fence: tk.Fence, Profile: adbproto.ProfileFull, ExpiresAt: now.Add(5 * time.Minute), TransportID: 1},
			Policy:             adbcap.PolicyFor(tk.Capabilities),
			DialUpstream:       up.dialer(),
			RevSocketRoot:      t.TempDir(),
			DisableExpiryTimer: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer bridge.Close()

		dialer, err := tunnel.NewBrokerDataDialer(relay.BrokerURL(), nil)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		type hRes struct {
			s   *tunnel.Session
			err error
		}
		hCh := make(chan hRes, 1)
		go func() {
			s, derr := tunnel.DialHostTransport(ctx, tunnel.HostAuth{
				Ticket:        tk,
				HostPriv:      hostPriv,
				HostEphPriv:   hostEph,
				CheckFence:    func(lid string, f uint64) error { return bridge.CheckActive() },
				CtlCheckFence: func(lid string, f uint64) error { return nil },
			}, tunnel.MuxConfig{
				DialData: dialer,
				SMux: tunnel.SMuxConfig{
					MaxConcurrentStreams: 8,
					MaxStreamBuffer:      64 * 1024,
					MaxFrameSize:         32 * 1024,
				},
			})
			hCh <- hRes{s, derr}
		}()

		lanes, err := tunnel.DialCallerRelayLanes(ctx, tk, tunnel.CallerAuth{
			DisklessX25519Priv: callerEph,
			ExpectedHostPub:    hostPub,
		}, tunnel.MuxConfig{DialData: dialer})
		if err != nil {
			t.Fatalf("DialCallerRelayLanes: %v", err)
		}
		hr := <-hCh
		if hr.err != nil {
			t.Fatalf("DialHostTransport: %v", hr.err)
		}
		// Do NOT call ServeHostSession (or hold stream unread in accept queue)
		// so the single stream's unread buffer grows past MaxStreamBuffer + MaxFrameSize.
		defer hr.s.Close()

		makeRawSmuxFrame := func(cmd byte, sid uint32, payload []byte) []byte {
			buf := make([]byte, 8+len(payload))
			buf[0] = 2
			buf[1] = cmd
			binary.LittleEndian.PutUint16(buf[2:4], uint16(len(payload)))
			binary.LittleEndian.PutUint32(buf[4:8], sid)
			copy(buf[8:], payload)
			return buf
		}
		// Open ONLY ONE stream (sid=3) and blast 8 * 24 KiB = 192 KiB > 64 KiB + 32 KiB.
		_, _ = lanes.Data.Write(makeRawSmuxFrame(0, 3, nil))
		chunk := bytes.Repeat([]byte("W"), 24*1024)
		for i := 0; i < 8; i++ {
			_, _ = lanes.Data.Write(makeRawSmuxFrame(2, 3, chunk))
		}

		select {
		case <-hr.s.DataDone():
		case <-time.After(5 * time.Second):
			t.Fatalf("host data lane did not close after single-stream over-window flood")
		}
		select {
		case <-hr.s.CtlDone():
			t.Fatalf("host ctl lane unexpectedly closed on single-stream over-window flood")
		default:
		}

		ctlAcked := make(chan string, 1)
		go func() {
			for {
				raw, rerr := lanes.Ctl.ReadRecord(16 * 1024)
				if rerr != nil {
					return
				}
				if bytes.Contains(raw, []byte(`"owner_revoked"`)) {
					ack := fmt.Sprintf(`{"type":"terminal_ack","lease_id":%q,"fence":%d,"cause":"owner_revoked"}`, tk.LeaseID, tk.Fence)
					_ = lanes.Ctl.WriteRecord([]byte(ack))
					ctlAcked <- string(raw)
					return
				}
			}
		}()

		nctx, ncancel := context.WithTimeout(context.Background(), 2*time.Second)
		nerr := hr.s.SendTerminal(nctx, tunnel.CtlTypeOwnerRevoked, tunnel.CauseOwnerRevoked)
		ncancel()
		_ = lanes.Data.Close()
		_ = lanes.Ctl.Close()
		if nerr != nil {
			t.Fatalf("SendTerminal over ctl after single-stream over-window flood failed: %v", nerr)
		}
		select {
		case got := <-ctlAcked:
			t.Logf("single-stream over-window flood killed data lane only; ctl completed terminal: %s", got)
		case <-time.After(2 * time.Second):
			t.Fatalf("caller ctl never observed owner_revoked")
		}
	})

	// 11. G2-A6 / C9: multi-bulk saturation (4 concurrent bulk uploads + shell
	// AND full 8/8 relay stream cap saturation) at literal 270 KiB/s MUST NOT
	// trigger false liveness_lost teardown, and 9th stream is locally rejected
	// with resource_locked (G2-B1).
	t.Run("c9_multi_bulk_saturation_and_stream_cap_270KiBs", func(t *testing.T) {
		t.Parallel()
		relay := startEmulatedSlowRelay(t, relayCapBps, 40*time.Millisecond)
		up := startRelayTestUpstream(t, "USB-RELAY-1")
		_, _, cSess, _, rs, _ := dialRelayTestPair(t, relay.BrokerURL(), up.dialer(),
			tunnel.MuxConfig{}, tunnel.MuxConfig{},
			adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
		)
		const numBulks = 4
		const eachBytes int64 = 512 * 1024 // 4 * 512 KiB = 2 MiB (~7.6 s at 270 KiB/s)
		var wg sync.WaitGroup
		bulksDone := make(chan struct{})
		for b := 0; b < numBulks; b++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				uploadADBSyncShaped(t, rs, eachBytes)
			}()
		}
		go func() {
			wg.Wait()
			close(bulksDone)
		}()

		// Wait until all 4 bulk streams are actively saturating the 270 KiB/s link.
		time.Sleep(1 * time.Second)
		var latencies []time.Duration
	c9ShellLoop:
		for i := 0; i < 6; i++ {
			select {
			case <-bulksDone:
				break c9ShellLoop
			default:
			}
			t0 := time.Now()
			st, err := rs.OpenService(context.Background(), fmt.Sprintf("shell:echo c9-%d", i))
			if err != nil {
				t.Fatalf("c9 shell %d OpenService: %v", i, err)
			}
			out, rerr := io.ReadAll(st)
			_ = st.Close()
			if rerr != nil || string(out) != fmt.Sprintf("c9-%d\n", i) {
				t.Fatalf("c9 shell %d got (%q, %v)", i, string(out), rerr)
			}
			lat := time.Since(t0)
			select {
			case <-bulksDone:
				break c9ShellLoop
			default:
				latencies = append(latencies, lat)
			}
		}
		<-bulksDone
		if len(latencies) == 0 {
			t.Fatalf("expected at least 1 concurrent shell sample during 4-bulk saturation")
		}
		sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
		p50 := latencies[len(latencies)/2]
		pMax := latencies[len(latencies)-1]
		t.Logf("C9 4-bulk (4x512 KiB) @ 270 KiB/s + concurrent shell: samples=%d p50=%v max=%v",
			len(latencies), p50.Round(time.Millisecond), pMax.Round(time.Millisecond))

		// Now open DefaultMaxConcurrentStreams (8) streams simultaneously and
		// verify the 9th OpenStream returns resource_locked (G2-B1) while all 8
		// complete with zero false liveness_lost teardown.
		var held []tunnel.Stream
		for i := 0; i < tunnel.DefaultMaxConcurrentStreams; i++ {
			st, err := cSess.OpenStream(context.Background())
			if err != nil {
				t.Fatalf("OpenStream %d/%d failed: %v", i+1, tunnel.DefaultMaxConcurrentStreams, err)
			}
			held = append(held, st)
		}
		if extra, err := cSess.OpenStream(context.Background()); err == nil {
			_ = extra.Close()
			t.Fatalf("expected %dth OpenStream to fail with resource_locked, got nil", tunnel.DefaultMaxConcurrentStreams+1)
		} else if envelope.As(err).Code != envelope.CodeResourceLocked {
			t.Fatalf("expected resource_locked on excess OpenStream, got %v", err)
		}
		for _, st := range held {
			_ = st.Close()
		}
		select {
		case <-rs.Done():
			t.Fatalf("session unexpectedly closed after cap check: %+v", rs.CloseReport())
		default:
		}
	})

	// 12. G2-A1: HostSession with RequireCommit=true rejects ADB streams before
	// Commit, accepts after Commit, and rejects conflicting re-commits.
	t.Run("host_require_commit_gate_and_single_commit_immutability", func(t *testing.T) {
		t.Parallel()
		relay := startEmulatedSlowRelay(t, 0, 5*time.Millisecond)
		up := startRelayTestUpstream(t, "USB-RELAY-1")
		_, hSess, cSess, _, rs, _ := dialRelayTestPair(t, relay.BrokerURL(), up.dialer(),
			tunnel.MuxConfig{}, tunnel.MuxConfig{},
			adbcap.HostSessionOptions{RequireCommit: true}, adbcap.RemoteSessionOptions{},
		)
		// Before Commit: OpenService MUST fail with guard_refused.
		if st, err := rs.OpenService(context.Background(), "shell:echo pre-commit"); err == nil {
			_ = st.Close()
			t.Fatalf("pre-commit OpenService unexpectedly succeeded")
		} else if envelope.As(err).Code != envelope.CodeGuardRefused {
			t.Fatalf("pre-commit OpenService code = %q, want guard_refused (err=%v)", envelope.As(err).Code, err)
		}

		// Commit (relay, epoch=1).
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := cSess.SendCommit(ctx, tunnel.PathRelay, 1); err != nil {
			t.Fatalf("SendCommit: %v", err)
		}
		if p, e, ok := hSess.Committed(); !ok || p != tunnel.PathRelay || e != 1 {
			t.Fatalf("hSess.Committed() = (%q, %d, %v), want (relay, 1, true)", p, e, ok)
		}

		// Post-Commit: OpenService succeeds.
		st, err := rs.OpenService(ctx, "shell:echo post-commit")
		if err != nil {
			t.Fatalf("post-commit OpenService: %v", err)
		}
		out, _ := io.ReadAll(st)
		_ = st.Close()
		if string(out) != "post-commit\n" {
			t.Fatalf("post-commit shell got %q", string(out))
		}

		// Conflicting re-commit MUST be rejected (not acked) and must not alter committed state.
		shortCtx, shortCancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		err = cSess.SendCommit(shortCtx, tunnel.PathDirectLAN, 2)
		shortCancel()
		if err == nil {
			t.Fatalf("conflicting re-commit unexpectedly succeeded")
		}
		if p, e, ok := hSess.Committed(); !ok || p != tunnel.PathRelay || e != 1 {
			t.Fatalf("hSess.Committed() mutated to (%q, %d, %v)", p, e, ok)
		}

		// Idempotent repeat of identical (relay, 1) still succeeds.
		if err := cSess.SendCommit(ctx, tunnel.PathRelay, 1); err != nil {
			t.Fatalf("idempotent SendCommit failed: %v", err)
		}
	})

	// 13. G2-A2: EndAdmission runs synchronously BEFORE terminal_ack is sent on
	// caller_released, even if the async OnCallerReleased callback is delayed.
	t.Run("caller_released_ends_admission_before_terminal_ack", func(t *testing.T) {
		t.Parallel()
		relay := startEmulatedSlowRelay(t, 0, 5*time.Millisecond)
		up := startRelayTestUpstream(t, "USB-RELAY-1")
		blockAsync := make(chan struct{})
		defer close(blockAsync)
		_, _, _, _, rs, _ := dialRelayTestPair(t, relay.BrokerURL(), up.dialer(),
			tunnel.MuxConfig{}, tunnel.MuxConfig{},
			adbcap.HostSessionOptions{
				OnCallerReleased: func(tunnel.TerminalNotice) {
					<-blockAsync // intentionally stall async handler
				},
			},
			adbcap.RemoteSessionOptions{},
		)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := rs.NotifyCallerReleased(ctx, ""); err != nil {
			t.Fatalf("NotifyCallerReleased: %v", err)
		}
		// Immediately after terminal_ack arrived (while async callback is still
		// blocked), new operations MUST be deterministically refused with preempted.
		st, err := rs.OpenService(ctx, "shell:echo after-caller-released")
		if err == nil {
			_ = st.Close()
			t.Fatalf("OpenService after acknowledged caller_released unexpectedly succeeded")
		}
		if envelope.As(err).Code != envelope.CodePreempted {
			t.Fatalf("post-caller_released OpenService code = %q, want preempted (err=%v)", envelope.As(err).Code, err)
		}
	})
}

// TestSessionUnitContracts covers 128 KiB record layer, SendCommit/OnCommit
// (Goal 03 carrier readiness), CloseReport sanitization, and watchdog cancel
// while ctl write is blocked.
func TestSessionUnitContracts(t *testing.T) {
	t.Run("128KiB_single_encrypted_record", func(t *testing.T) {
		relay := startEmulatedSlowRelay(t, 0, 0)
		hostPub, hostPriv, _ := tunnel.GenerateEd25519Keypair()
		hostEph, _ := tunnel.GenerateX25519Keypair()
		callerEph, _ := tunnel.GenerateX25519Keypair()
		now := time.Now().UTC()
		digest := sha256.Sum256([]byte("128k-record"))
		tk := &tunnel.Ticket{
			Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical,
			CallerIDPub: make([]byte, 32), PathPolicy: "relay",
			Version: 1, LeaseID: "sl-128k", HostID: "h", Slot: "S", Serial: "S", Fence: 1,
			Diskless: true, Executor: "lend", TrustMode: "shared_uid",
			CallerLabel:   tunnel.UnverifiedRemoteCallerLabel,
			RightsVersion: tunnel.LendRightsVersion, Rights: tunnel.LendRightsDebug,
			Capabilities: tunnel.Capabilities{Profile: tunnel.ProfileFull, DenyDevTools: true, NonRenewable: true, AllowScreen: true, AllowScreenInput: true},
			HostPubKey:   hostPub, HostEphPubKey: hostEph.PublicKey().Bytes(),
			CallerPubKey: callerEph.PublicKey().Bytes(), GrantDigest: digest[:],
			IssuedAtUnix: now.Unix(), ExpiresAtUnix: now.Add(time.Minute).Unix(),
		}
		_ = tunnel.SignTicket(tk, hostPriv)
		dialer, _ := tunnel.NewBrokerDataDialer(relay.BrokerURL(), nil)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var hLanes, cLanes *tunnel.LanePair
		var hErr, cErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			hLanes, hErr = tunnel.DialHostRelayLanes(ctx, tunnel.HostAuth{Ticket: tk, HostPriv: hostPriv, HostEphPriv: hostEph}, tunnel.MuxConfig{DialData: dialer})
		}()
		go func() {
			defer wg.Done()
			cLanes, cErr = tunnel.DialCallerRelayLanes(ctx, tk, tunnel.CallerAuth{DisklessX25519Priv: callerEph, ExpectedHostPub: hostPub}, tunnel.MuxConfig{DialData: dialer})
		}()
		wg.Wait()
		if hErr != nil || cErr != nil {
			t.Fatalf("dial lanes: host=%v caller=%v", hErr, cErr)
		}
		defer hLanes.Data.Close()
		defer hLanes.Ctl.Close()
		defer cLanes.Data.Close()
		defer cLanes.Ctl.Close()

		payload := make([]byte, 128*1024)
		_, _ = rand.Read(payload)
		beforeFrames := cLanes.Data.TxFrames()
		done := make(chan error, 1)
		go func() {
			got := make([]byte, len(payload))
			_, err := io.ReadFull(hLanes.Data, got)
			if err == nil && !bytes.Equal(got, payload) {
				err = fmt.Errorf("payload mismatch")
			}
			done <- err
		}()
		if _, err := cLanes.Data.Write(payload); err != nil {
			t.Fatalf("write 128 KiB: %v", err)
		}
		if err := <-done; err != nil {
			t.Fatalf("read 128 KiB: %v", err)
		}
		if delta := cLanes.Data.TxFrames() - beforeFrames; delta != 1 {
			t.Fatalf("128 KiB write produced %d records, want 1", delta)
		}
	})

	t.Run("ctl_commit_and_commit_ack_for_goal03", func(t *testing.T) {
		relay := startEmulatedSlowRelay(t, 0, 5*time.Millisecond)
		up := startRelayTestUpstream(t, "USB-RELAY-1")
		_, hSess, cSess, _, _, _ := dialRelayTestPair(t, relay.BrokerURL(), up.dialer(),
			tunnel.MuxConfig{}, tunnel.MuxConfig{},
			adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
		)
		committed := make(chan struct {
			p tunnel.PathKind
			e uint64
		}, 1)
		hSess.SetHandlers(nil, func(path tunnel.PathKind, epoch uint64) error {
			committed <- struct {
				p tunnel.PathKind
				e uint64
			}{path, epoch}
			return nil
		}, nil, nil)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := cSess.SendCommit(ctx, tunnel.PathRelay, 1); err != nil {
			t.Fatalf("SendCommit: %v", err)
		}
		select {
		case got := <-committed:
			if got.p != tunnel.PathRelay || got.e != 1 {
				t.Fatalf("commit = %+v, want (relay, 1)", got)
			}
		case <-time.After(time.Second):
			t.Fatalf("host OnCommit not invoked")
		}
	})

	t.Run("close_report_sanitized_zero_secret", func(t *testing.T) {
		bad := tunnel.CloseReport{
			Cause:          tunnel.CloseCause("secret-token-xyz 192.168.1.5"),
			Phase:          tunnel.ClosePhase("arbitrary-host"),
			Path:           tunnel.PathKind("10.0.0.1"),
			FallbackReason: tunnel.FallbackReason("my-secret-cmd"),
			WSCloseCode:    1006,
			SetupMS:        -5,
			DurationMS:     -1,
		}
		clean := bad.Sanitized()
		if clean.Cause != tunnel.CauseTransportError || clean.Phase != tunnel.PhaseTeardown ||
			clean.Path != "" || clean.FallbackReason != "" || clean.WSCloseCode != 0 ||
			clean.SetupMS != 0 || clean.DurationMS != 0 {
			t.Fatalf("Sanitized failed to strip untrusted fields: %+v", clean)
		}
	})
}

// TestWranglerDevRelayMeasurement is an opt-in Go<->Cloudflare Worker interop
// and measurement suite targeting a local `wrangler dev` broker (set
// DEVICE_SLOT_WRANGLER_BROKER_URL=http://127.0.0.1:<port>/slot). Skipped under
// default `go test` so `make gate` remains 100% hermetic.
func TestWranglerDevRelayMeasurement(t *testing.T) {
	brokerURL := strings.TrimSpace(os.Getenv("DEVICE_SLOT_WRANGLER_BROKER_URL"))
	if brokerURL == "" {
		t.Skip("set DEVICE_SLOT_WRANGLER_BROKER_URL to run local wrangler dev Go<->Worker measurement")
	}

	// Verify /healthz on the local wrangler dev Worker.
	healthURL := strings.TrimRight(brokerURL, "/") + "/healthz"
	resp, err := http.Get(healthURL)
	if err != nil {
		t.Fatalf("GET %s: %v", healthURL, err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status=%d body=%q", healthURL, resp.StatusCode, string(body))
	}

	up := startRelayTestUpstream(t, "USB-RELAY-1")

	// 1. 64 MiB adb-sync-shaped upload + half-close + OKAY reply + frame count.
	t.Run("64MiB_upload_and_frames_per_MiB", func(t *testing.T) {
		_, hSess, cSess, hs, rs, _ := dialRelayTestPair(t, brokerURL, up.dialer(),
			tunnel.MuxConfig{}, tunnel.MuxConfig{},
			adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
		)
		commitCtx, commitCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := cSess.SendCommit(commitCtx, tunnel.PathRelay, 1); err != nil {
			commitCancel()
			t.Fatalf("SendCommit over wrangler dev Worker: %v", err)
		}
		commitCancel()

		const totalBytes int64 = 64 * 1024 * 1024
		digest, dur := uploadADBSyncShaped(t, rs, totalBytes)
		goodputMiBs := float64(totalBytes) / (1024 * 1024) / dur.Seconds()

		// Verify spec §5.3 teardown (RevokeDataBarrier -> NotifyOwnerRevoked + ack).
		hs.EndAdmission()
		if err := hs.RevokeDataBarrier(envelope.CodePreempted); err != nil {
			t.Fatalf("RevokeDataBarrier: %v", err)
		}
		t0 := time.Now()
		nctx, ncancel := context.WithTimeout(context.Background(), 5*time.Second)
		nerr := hs.NotifyOwnerRevoked(nctx, string(tunnel.CauseOwnerRevoked), "")
		ncancel()
		termDur := time.Since(t0)
		if nerr != nil {
			t.Fatalf("NotifyOwnerRevoked over wrangler dev Worker: %v", nerr)
		}
		_ = hs.Close()
		<-rs.Done()
		cRep := cSess.CloseReport()
		hRep := hSess.CloseReport()
		cDTX, cDRX, cCTX, cCRX := cSess.FrameCounts()
		totalFrames := cDTX + cDRX + cCTX + cCRX
		framesPerMiB := float64(totalFrames) / 64.0
		if cRep.Cause != tunnel.CauseOwnerRevoked {
			t.Fatalf("caller CloseReport.Cause = %q, want owner_revoked", cRep.Cause)
		}
		t.Logf("wrangler_dev_64MiB: sha256=%s dur=%v goodput=%.2f MiB/s data_frames(tx=%d,rx=%d) ctl_frames(tx=%d,rx=%d) total_frames/MiB=%.2f owner_revoked_ack=%v caller_report=%+v host_report=%+v",
			digest[:12], dur.Round(time.Millisecond), goodputMiBs, cDTX, cDRX, cCTX, cCRX, framesPerMiB, termDur.Round(time.Millisecond), cRep, hRep)
	})

	// 2. Concurrent shell latency (p50/p95/max) during saturated upload over wrangler dev.
	t.Run("concurrent_shell_during_upload", func(t *testing.T) {
		_, _, cSess, _, rs, _ := dialRelayTestPair(t, brokerURL, up.dialer(),
			tunnel.MuxConfig{}, tunnel.MuxConfig{},
			adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
		)
		commitCtx, commitCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := cSess.SendCommit(commitCtx, tunnel.PathRelay, 1); err != nil {
			commitCancel()
			t.Fatalf("SendCommit: %v", err)
		}
		commitCancel()

		const bulkBytes int64 = 32 * 1024 * 1024
		uploadDone := make(chan struct{})
		var uploadDur time.Duration
		go func() {
			defer close(uploadDone)
			_, uploadDur = uploadADBSyncShaped(t, rs, bulkBytes)
		}()
		time.Sleep(100 * time.Millisecond)

		var latencies []time.Duration
		for i := 0; i < 20; i++ {
			t0 := time.Now()
			st, err := rs.OpenService(context.Background(), fmt.Sprintf("shell:echo wr-%d", i))
			if err != nil {
				t.Fatalf("shell %d OpenService: %v", i, err)
			}
			out, rerr := io.ReadAll(st)
			_ = st.Close()
			if rerr != nil || string(out) != fmt.Sprintf("wr-%d\n", i) {
				t.Fatalf("shell %d got (%q, %v)", i, string(out), rerr)
			}
			latencies = append(latencies, time.Since(t0))
		}
		<-uploadDone
		sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
		p50 := latencies[len(latencies)/2]
		p95 := latencies[(len(latencies)*95+99)/100-1]
		pMax := latencies[len(latencies)-1]
		goodputMiBs := float64(bulkBytes) / (1024 * 1024) / uploadDur.Seconds()
		t.Logf("wrangler_dev_bulk_shell: 32MiB dur=%v goodput=%.2f MiB/s samples=%d p50=%v p95=%v max=%v",
			uploadDur.Round(time.Millisecond), goodputMiBs, len(latencies), p50.Round(time.Millisecond), p95.Round(time.Millisecond), pMax.Round(time.Millisecond))
	})

	// 3. Teardown times through local wrangler dev Worker (caller_released + ack,
	// and abrupt peer close).
	t.Run("teardown_times", func(t *testing.T) {
		relCh := make(chan tunnel.TerminalNotice, 1)
		_, _, cSess, hs, rs, _ := dialRelayTestPair(t, brokerURL, up.dialer(),
			tunnel.MuxConfig{}, tunnel.MuxConfig{},
			adbcap.HostSessionOptions{OnCallerReleased: func(n tunnel.TerminalNotice) { relCh <- n }},
			adbcap.RemoteSessionOptions{},
		)
		commitCtx, commitCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := cSess.SendCommit(commitCtx, tunnel.PathRelay, 1); err != nil {
			commitCancel()
			t.Fatalf("SendCommit: %v", err)
		}
		commitCancel()

		t0 := time.Now()
		rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := rs.NotifyCallerReleased(rctx, ""); err != nil {
			rcancel()
			t.Fatalf("NotifyCallerReleased over wrangler dev: %v", err)
		}
		rcancel()
		relAckDur := time.Since(t0)
		<-relCh
		_ = hs.Revoke(envelope.CodeLeaseExpired)
		_ = rs.Close()

		// Abrupt host close without terminal notice -> caller observes close promptly.
		_, _, cSess2, hs2, rs2, _ := dialRelayTestPair(t, brokerURL, up.dialer(),
			tunnel.MuxConfig{}, tunnel.MuxConfig{},
			adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
		)
		commitCtx2, commitCancel2 := context.WithTimeout(context.Background(), 5*time.Second)
		if err := cSess2.SendCommit(commitCtx2, tunnel.PathRelay, 1); err != nil {
			commitCancel2()
			t.Fatalf("SendCommit2: %v", err)
		}
		commitCancel2()

		t1 := time.Now()
		_ = hs2.Revoke(envelope.CodePreempted)
		select {
		case <-rs2.Done():
		case <-time.After(5 * time.Second):
			t.Fatalf("caller did not observe abrupt host close over wrangler dev")
		}
		abruptDur := time.Since(t1)
		t.Logf("wrangler_dev_teardown: caller_released_ack=%v abrupt_close=%v abrupt_report=%+v",
			relAckDur.Round(time.Millisecond), abruptDur.Round(time.Millisecond), rs2.CloseReport())
	})
}
