package p2p

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/tunnel"
)

// quicPair is one mutually pinned loopback QUIC connection (data/7 TLS).
type quicPair struct {
	cli, srv *quic.Conn
	tk       *tunnel.Ticket
}

func newQUICPair(t *testing.T, ctx context.Context) quicPair {
	t.Helper()
	cPub, cPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hPub, hPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	srvTLS, err := lend.DirectServerTLSConfig(hPriv, cPub, now)
	if err != nil {
		t.Fatal(err)
	}
	cliTLS, err := lend.DirectClientTLSConfig(cPriv, hPub, now)
	if err != nil {
		t.Fatal(err)
	}
	srvUDP, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srvUDP.Close() })
	cliUDP, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cliUDP.Close() })
	srvTr := &quic.Transport{Conn: srvUDP}
	t.Cleanup(func() { _ = srvTr.Close() })
	ln, err := srvTr.Listen(srvTLS, buildQUICConfig(ctx))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	srvCh := make(chan *quic.Conn, 1)
	go func() {
		c, aerr := ln.Accept(ctx)
		if aerr == nil {
			srvCh <- c
		}
	}()
	cliTr := &quic.Transport{Conn: cliUDP}
	t.Cleanup(func() { _ = cliTr.Close() })
	cli, err := cliTr.Dial(ctx, srvUDP.LocalAddr(), cliTLS, buildQUICConfig(ctx))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.CloseWithError(0, "done") })
	srv := <-srvCh
	t.Cleanup(func() { _ = srv.CloseWithError(0, "done") })

	tk := &tunnel.Ticket{LeaseID: "sl-epoch-1", Fence: 7, CallerIDPub: cPub, HostPubKey: hPub}
	return quicPair{cli: cli, srv: srv, tk: tk}
}

func runEpochPair(ctx context.Context, qp quicPair, callerTK, hostTK *tunnel.Ticket, callerAttempt, hostAttempt uint64) (callerErr, hostErr error) {
	hostDone := make(chan error, 1)
	go func() {
		lane, _, err := hostEpochHandshake(ctx, qp.srv, hostTK, hostAttempt, tunnel.FenceGuardConfig{})
		if lane != nil {
			defer lane.Close()
		}
		hostDone <- err
	}()
	lane, err := callerEpochHandshake(ctx, qp.cli, callerTK, callerAttempt, tunnel.PathDirectLAN, tunnel.FenceGuardConfig{})
	if lane != nil {
		defer lane.Close()
	}
	return err, <-hostDone
}

func TestEpochHandshakeBindsTicketFenceAndAttempt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	t.Run("matching", func(t *testing.T) {
		qp := newQUICPair(t, ctx)
		if cerr, herr := runEpochPair(ctx, qp, qp.tk, qp.tk, 1, 1); cerr != nil || herr != nil {
			t.Fatalf("caller=%v host=%v", cerr, herr)
		}
	})
	for _, tc := range []struct {
		name   string
		mutate func(*tunnel.Ticket)
		cAtt   uint64
	}{
		{"other_fence", func(tk *tunnel.Ticket) { tk.Fence++ }, 1},
		{"other_lease", func(tk *tunnel.Ticket) { tk.LeaseID = "sl-epoch-2" }, 1},
		{"other_attempt", func(*tunnel.Ticket) {}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			qp := newQUICPair(t, ctx)
			callerTK := *qp.tk
			tc.mutate(&callerTK)
			_, herr := runEpochPair(ctx, qp, &callerTK, qp.tk, tc.cAtt, 1)
			if envelope.As(herr).Code != envelope.CodeApprovalBindingFailed {
				t.Fatalf("host err = %v, want approval_binding_failed", herr)
			}
		})
	}
}

// A Hello whose MAC was made on another TLS session (a spliced or replayed
// confirmation) never verifies: the exporter differs per connection.
func TestEpochHelloFromAnotherConnectionIsRejected(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a := newQUICPair(t, ctx)
	b := newQUICPair(t, ctx)
	b.tk = a.tk // same ticket on both connections

	bind := newEpochBinding(a.tk, 1, tunnel.PathDirectLAN)
	keyA, err := epochKey(a.cli.ConnectionState().TLS, bind)
	if err != nil {
		t.Fatal(err)
	}
	keyB, err := epochKey(b.cli.ConnectionState().TLS, bind)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(keyA, keyB) {
		t.Fatal("two TLS sessions exported the same binding key")
	}
	srvKeyA, err := epochKey(a.srv.ConnectionState().TLS, bind)
	if err != nil || !bytes.Equal(keyA, srvKeyA) {
		t.Fatalf("both ends of one session must export the same key (err %v)", err)
	}

	hostDone := make(chan error, 1)
	go func() {
		_, _, herr := hostEpochHandshake(ctx, b.srv, b.tk, 1, tunnel.FenceGuardConfig{})
		hostDone <- herr
	}()
	st, err := b.cli.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	lane := tunnel.NewFramedLane(tunnel.NewFenceGuard(newQUICStreamConn(st, b.cli), tunnel.FenceGuardConfig{}))
	if _, err := lane.Guard().Write([]byte{laneTagCtl}); err != nil {
		t.Fatal(err)
	}
	// Connection A's valid Hello, replayed on connection B.
	if err := lane.WriteRecord(encodeEpochMsg(epochMsgHello, epochRoleCaller, bind, epochMAC(keyA, bind, epochRoleCaller))); err != nil {
		t.Fatal(err)
	}
	if herr := <-hostDone; envelope.As(herr).Code != envelope.CodeApprovalBindingFailed {
		t.Fatalf("host err = %v, want approval_binding_failed", herr)
	}
	// The Host role's MAC never verifies as the Caller's (role separation).
	if bytes.Equal(epochMAC(keyA, bind, epochRoleCaller), epochMAC(keyA, bind, epochRoleHost)) {
		t.Fatal("caller and host confirmations are equal")
	}
}

// The first stream must be the ctl lane: a data stream first is refused.
func TestEpochHandshakeRefusesDataStreamFirst(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	qp := newQUICPair(t, ctx)
	hostDone := make(chan error, 1)
	go func() {
		_, _, herr := hostEpochHandshake(ctx, qp.srv, qp.tk, 1, tunnel.FenceGuardConfig{})
		hostDone <- herr
	}()
	st, err := qp.cli.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Write([]byte{laneTagStream, 0, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	if herr := <-hostDone; envelope.As(herr).Code != envelope.CodeApprovalBindingFailed {
		t.Fatalf("host err = %v, want approval_binding_failed", herr)
	}
}

// FenceGuard (v0.9.0 spec §6.2): a revocation between a blocking Read's
// start and its return delivers nothing, and every later Write is refused.
func TestFenceGuardClearsBytesReadAcrossARevocation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	qp := newQUICPair(t, ctx)
	var revoked atomic.Bool
	fence := func(string, uint64) error {
		if revoked.Load() {
			return envelope.New(envelope.CodeFenceMismatch, "revoked")
		}
		return nil
	}
	cfg := tunnel.FenceGuardConfig{LeaseID: qp.tk.LeaseID, Fence: qp.tk.Fence, CheckFence: fence}
	hostMux := newQUICDataMux(qp.srv, cfg, false)
	defer hostMux.Close()
	callerMux := newQUICDataMux(qp.cli, tunnel.FenceGuardConfig{}, true)
	defer callerMux.Close()

	cst, err := callerMux.OpenStream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	hst, err := hostMux.AcceptStream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The read blocks; the revocation lands while it waits; then bytes come.
	got := make(chan []byte, 1)
	errCh := make(chan error, 1)
	go func() {
		buf := bytes.Repeat([]byte{0xAA}, 64)
		n, rerr := hst.Read(buf)
		got <- buf[:max(n, len("secret"))]
		errCh <- rerr
	}()
	time.Sleep(50 * time.Millisecond)
	revoked.Store(true)
	if _, err := cst.Write([]byte("secret")); err != nil {
		t.Fatal(err)
	}
	b := <-got
	rerr := <-errCh
	if envelope.As(rerr).Code != envelope.CodeFenceMismatch {
		t.Fatalf("read err = %v, want fence_mismatch", rerr)
	}
	if bytes.Contains(b, []byte("secret")) {
		t.Fatalf("revoked read left payload in the buffer: %q", b)
	}
	if _, err := hst.Write([]byte("x")); err == nil {
		t.Fatal("write after revocation succeeded")
	}
	// The guard closed the stream: the Caller sees it end.
	_ = cst.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadAll(cst); err != nil && !errors.Is(err, io.EOF) {
		var se *quic.StreamError
		if !errors.As(err, &se) {
			t.Logf("caller read after host guard close: %v", err)
		}
	}
}

// S3-2: a Host that rejects the epoch binding closes with the closed
// binding code, and the Caller classifies that close as
// approval_binding_failed, never as a reachability fallback.
func TestEpochBindingRejectionReachesCallerAsBindingFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	qp := newQUICPair(t, ctx)
	callerTK := *qp.tk
	callerTK.Fence++
	hostDone := make(chan error, 1)
	go func() {
		lane, _, err := hostEpochHandshake(ctx, qp.srv, qp.tk, 1, tunnel.FenceGuardConfig{})
		if lane != nil {
			_ = lane.Close()
		}
		if err != nil {
			closeLaneHandshake(qp.srv, err)
		}
		hostDone <- err
	}()
	lane, cerr := callerEpochHandshake(ctx, qp.cli, &callerTK, 1, tunnel.PathDirectLAN, tunnel.FenceGuardConfig{})
	if lane != nil {
		_ = lane.Close()
	}
	if herr := <-hostDone; envelope.As(herr).Code != envelope.CodeApprovalBindingFailed {
		t.Fatalf("host err = %v, want approval_binding_failed", herr)
	}
	if cerr == nil {
		t.Fatal("caller completed a handshake the host rejected")
	}
	cause := laneCloseCause(ctx, qp.cli, cerr)
	got := classifyLaneHandshakeError(ctx, ctx, &icePacketConn{}, cause, nil, cerr, newAttemptRecorder())
	if _, fb := lend.AsDirectFallbackError(got); fb || envelope.As(got).Code != envelope.CodeApprovalBindingFailed {
		t.Fatalf("caller classified the host's binding rejection as %v (fallback=%v, caller err %T %v, cause %T %v), want approval_binding_failed", got, fb, cerr, cerr, cause, cause)
	}
}

// S3-6: closing a direct screen generation unregisters its streams on both
// ends, so the mux does not retain one entry per generation for the lease.
func TestClosedScreenGenerationsLeaveTheMux(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	qp := newQUICPair(t, ctx)
	hostMux := newQUICDataMux(qp.srv, tunnel.FenceGuardConfig{}, false)
	defer hostMux.Close()
	callerMux := newQUICDataMux(qp.cli, tunnel.FenceGuardConfig{}, true)
	defer callerMux.Close()
	go func() { _, _ = hostMux.AcceptStream(ctx) }() // drives the screen accepts

	for gen := uint32(1); gen <= 3; gen++ {
		wait, cancelPrep := hostMux.PrepareScreenAccept(gen)
		cv, cin, err := callerMux.OpenScreenStreams(ctx, gen)
		if err != nil {
			t.Fatal(err)
		}
		hv, hin, err := wait(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []tunnel.ScreenConn{cv, cin, hv, hin} {
			_ = c.Close()
		}
		cancelPrep()
	}
	for name, m := range map[string]*quicDataMux{"host": hostMux, "caller": callerMux} {
		m.mu.Lock()
		n := len(m.live)
		m.mu.Unlock()
		if n != 0 {
			t.Errorf("%s mux still holds %d streams after three closed screen generations", name, n)
		}
	}
}

// S3-2 follow-up: the Host's binding close may arrive late (or never); the
// Caller still fails closed on the Host ending the epoch stream without an
// Ack, while a silent Host stays a reachability failure.
func TestEpochStreamEndedWithoutAckFailsClosedEvenIfTheCloseIsLate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	t.Run("rejected_close_delayed", func(t *testing.T) {
		qp := newQUICPair(t, ctx)
		callerTK := *qp.tk
		callerTK.Fence++
		go func() {
			lane, _, err := hostEpochHandshake(ctx, qp.srv, qp.tk, 1, tunnel.FenceGuardConfig{})
			if lane != nil {
				_ = lane.Close()
			}
			if err != nil {
				time.Sleep(laneCloseGrace + 100*time.Millisecond) // the close arrives after the grace
				closeLaneHandshake(qp.srv, err)
			}
		}()
		lane, cerr := callerEpochHandshake(ctx, qp.cli, &callerTK, 1, tunnel.PathDirectLAN, tunnel.FenceGuardConfig{})
		if lane != nil {
			_ = lane.Close()
		}
		got := classifyLaneHandshakeError(ctx, ctx, &icePacketConn{}, laneCloseCause(ctx, qp.cli, cerr), nil, cerr, newAttemptRecorder())
		if _, fb := lend.AsDirectFallbackError(got); fb || envelope.As(got).Code != envelope.CodeApprovalBindingFailed {
			t.Fatalf("late binding close classified as %v (fallback=%v, caller err %v)", got, fb, cerr)
		}
	})
	t.Run("silent_host_stays_reachability", func(t *testing.T) {
		qp := newQUICPair(t, ctx)
		go func() { _, _ = qp.srv.AcceptStream(ctx) }() // takes the stream, never answers
		hsCtx, hsCancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer hsCancel()
		lane, cerr := callerEpochHandshake(hsCtx, qp.cli, qp.tk, 1, tunnel.PathDirectLAN, tunnel.FenceGuardConfig{})
		if lane != nil {
			_ = lane.Close()
		}
		if cerr == nil {
			t.Fatal("handshake completed against a silent host")
		}
		got := classifyLaneHandshakeError(ctx, hsCtx, &icePacketConn{}, laneCloseCause(hsCtx, qp.cli, cerr), nil, cerr, newAttemptRecorder())
		if _, fb := lend.AsDirectFallbackError(got); !fb {
			t.Fatalf("silent host classified as %v, want a reachability fallback", got)
		}
	})
}

// A Write blocked on flow control returns once its stream is closed and the
// connection is gone (a screen pump on a lost direct carrier must not
// outlive it).
func TestQUICStreamCloseUnblocksAFlowControlledWrite(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	qp := newQUICPair(t, ctx)
	st, err := qp.cli.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	conn := newQUICStreamConn(st, qp.cli)
	// The peer accepts the stream but never reads it.
	go func() { _, _ = qp.srv.AcceptStream(ctx) }()
	written := make(chan error, 1)
	go func() {
		buf := make([]byte, 64*1024)
		for {
			if _, err := conn.Write(buf); err != nil {
				written <- err
				return
			}
		}
	}()
	time.Sleep(500 * time.Millisecond) // the window fills; Write blocks
	_ = conn.Close()
	_ = qp.cli.CloseWithError(0, "carrier lost")
	select {
	case err := <-written:
		t.Logf("blocked write returned: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("a Write blocked on flow control outlived Close and the connection")
	}
}
