package tunnel_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

func TestRelayRecoveryDefaultConnectBoundSurvivesOneSecondRTO(t *testing.T) {
	if tunnel.DefaultRecoveryConnectBound != 4*time.Second {
		t.Fatalf("DefaultRecoveryConnectBound = %v, want 4s", tunnel.DefaultRecoveryConnectBound)
	}

	f := newLadderFixture(t)
	var callerRvDials atomic.Int32
	slowOnceDial := func(dctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
		if channel == tunnel.LadderChannel(1, 0) {
			n := callerRvDials.Add(1)
			if n == 1 {
				// Simulate a 1.0s initial TCP SYN RTO + TLS + WS upgrade (1.35s total):
				// previously cut off by the old 1.0s recoveryConnectBound, now succeeds
				// cleanly on attempt 1 under the 4.0s default connect bound.
				timer := time.NewTimer(1350 * time.Millisecond)
				select {
				case <-timer.C:
				case <-dctx.Done():
					timer.Stop()
					return nil, dctx.Err()
				}
			}
		}
		return f.dial(dctx, leaseID, channel, role)
	}

	caller := tunnel.RelayRecovery{
		Ticket: f.tk,
		Caller: &tunnel.CallerAuth{ExpectedHostPub: f.tk.HostPubKey, DisklessX25519Priv: f.callerEph, Route: f.route},
		Mux:    tunnel.MuxConfig{DialData: slowOnceDial},
	}
	host := tunnel.RelayRecovery{
		Ticket: f.tk,
		Host:   &tunnel.HostAuth{Ticket: f.tk, HostPriv: f.hostPriv, HostEphPriv: f.hostEph, Route: f.route},
		Mux:    tunnel.MuxConfig{DialData: f.dial},
		Guard:  func(tunnel.PathKind, uint64, uint64) error { return nil },
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	type dialOut struct {
		sess *tunnel.Session
		err  error
	}
	hostCh := make(chan dialOut, 1)
	go func() {
		s, err := host.Dial(ctx, []uint64{1})
		hostCh <- dialOut{sess: s, err: err}
	}()

	cSess, err := caller.Dial(ctx, []uint64{1})
	if err != nil {
		t.Fatalf("caller RelayRecovery.Dial: %v", err)
	}
	defer cSess.Close()
	if err := cSess.SendCommit(ctx, tunnel.PathRelay, 2); err != nil {
		t.Fatalf("SendCommit: %v", err)
	}
	ho := <-hostCh
	if ho.err != nil {
		t.Fatalf("host RelayRecovery.Dial: %v", ho.err)
	}
	defer ho.sess.Close()

	if got := callerRvDials.Load(); got != 1 {
		t.Fatalf("caller rv-1-0 dial count = %d, want 1 (1.35s RTO dial should not time out under 4s default bound)", got)
	}
}

func TestRelayRecoveryCarrierRetriesDataLaneWithoutClosingPairedCtl(t *testing.T) {
	f := newLadderFixture(t)

	var (
		callerCtlDials  atomic.Int32
		hostCtlDials    atomic.Int32
		callerDataDials atomic.Int32
		mu              sync.Mutex
		dataAttemptAt   []time.Time
	)

	callerDial := func(dctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
		if strings.HasPrefix(channel, "rv-") {
			callerCtlDials.Add(1)
			return f.dial(dctx, leaseID, channel, role)
		}
		if strings.HasPrefix(channel, "rd-") {
			n := callerDataDials.Add(1)
			mu.Lock()
			dataAttemptAt = append(dataAttemptAt, time.Now())
			mu.Unlock()
			// Fail the first 3 rd-1-0 attempts transiently while paired rv-1-0 stays open!
			if n <= 3 {
				return nil, envelope.New(envelope.CodeBrokerUnreachable, "simulated transient rd dial reset #%d", n)
			}
		}
		return f.dial(dctx, leaseID, channel, role)
	}
	hostDial := func(dctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
		if channel == tunnel.LadderChannel(1, 0) {
			hostCtlDials.Add(1)
		}
		return f.dial(dctx, leaseID, channel, role)
	}

	caller := tunnel.RelayRecovery{
		Ticket: f.tk,
		Caller: &tunnel.CallerAuth{ExpectedHostPub: f.tk.HostPubKey, DisklessX25519Priv: f.callerEph, Route: f.route},
		Mux:    tunnel.MuxConfig{DialData: callerDial},
	}
	host := tunnel.RelayRecovery{
		Ticket: f.tk,
		Host:   &tunnel.HostAuth{Ticket: f.tk, HostPriv: f.hostPriv, HostEphPriv: f.hostEph, Route: f.route},
		Mux:    tunnel.MuxConfig{DialData: hostDial},
		Guard:  func(tunnel.PathKind, uint64, uint64) error { return nil },
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	type dialOut struct {
		sess *tunnel.Session
		err  error
	}
	hostCh := make(chan dialOut, 1)
	go func() {
		s, err := host.Dial(ctx, []uint64{1})
		hostCh <- dialOut{sess: s, err: err}
	}()

	cSess, err := caller.Dial(ctx, []uint64{1})
	if err != nil {
		t.Fatalf("caller RelayRecovery.Dial failed across transient rd errors: %v", err)
	}
	defer cSess.Close()

	if err := cSess.SendCommit(ctx, tunnel.PathRelay, 2); err != nil {
		t.Fatalf("SendCommit on preserved paired ctl failed: %v", err)
	}
	ho := <-hostCh
	if ho.err != nil {
		t.Fatalf("host RelayRecovery.Dial: %v", ho.err)
	}
	defer ho.sess.Close()

	if got := callerCtlDials.Load(); got != 1 {
		t.Fatalf("caller ctl (rv-*) dials = %d, want 1 (paired ctl must stay open during rd retries)", got)
	}
	if got := hostCtlDials.Load(); got != 1 {
		t.Fatalf("host rv-1-0 dials = %d, want 1 (paired slot-0 ctl must never close or redial)", got)
	}
	if got := callerDataDials.Load(); got != 4 {
		t.Fatalf("caller data (rd-*) dials = %d, want 4 (3 failures + 1 success)", got)
	}

	mu.Lock()
	times := append([]time.Time(nil), dataAttemptAt...)
	mu.Unlock()
	if len(times) == 4 {
		// Backoff schedule: 0, 100ms, 250ms, 500ms => total backoff before attempt 4 is ~850ms.
		totalSpan := times[3].Sub(times[0])
		if totalSpan < 750*time.Millisecond || totalSpan > 2500*time.Millisecond {
			t.Fatalf("rd retry backoff span = %v, want ~850ms (100+250+500ms)", totalSpan)
		}
	}

	// Verify data lane works end-to-end over the recovered Session.
	want := []byte("recovered-rd-after-3-transient-failures")
	echoCh := make(chan error, 1)
	go func() {
		st, aerr := ho.sess.AcceptStream(ctx)
		if aerr != nil {
			echoCh <- aerr
			return
		}
		defer st.Close()
		buf := make([]byte, len(want))
		if _, rerr := io.ReadFull(st, buf); rerr != nil {
			echoCh <- rerr
			return
		}
		_, werr := st.Write(buf)
		echoCh <- werr
	}()

	cst, err := cSess.OpenStream(ctx)
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	defer cst.Close()
	if _, err := cst.Write(want); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got := make([]byte, len(want))
	if _, err := io.ReadFull(cst, got); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("ReadFull = (%q, %v), want %q", got, err, want)
	}
	if err := <-echoCh; err != nil {
		t.Fatalf("host stream echo: %v", err)
	}
}

func TestRelayRecoveryCarrierAbortsEarlyOnNonGhost1008AndHonorsGhostAndWindowBounds(t *testing.T) {
	// Helper HTTP server that accepts a WebSocket and immediately closes 1008.
	refuse1008Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		_ = ws.Close(websocket.StatusPolicyViolation, "duplicate_role")
	}))
	defer refuse1008Srv.Close()
	dial1008, err := tunnel.NewBrokerDataDialer(refuse1008Srv.URL+"/slot", nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("non_ghost_1008_aborts_immediately_and_closes_ctl", func(t *testing.T) {
		f := newLadderFixture(t)
		var rdAttempts atomic.Int32

		callerDial := func(dctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
			if strings.HasPrefix(channel, "rd-") {
				rdAttempts.Add(1)
				return dial1008(dctx, leaseID, channel, role)
			}
			return f.dial(dctx, leaseID, channel, role)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()

		// Pair Host on rv-1-0 directly so we can observe Caller closing ctl on abort.
		hostCtlCh := make(chan *tunnel.EncryptedConn, 1)
		go func() {
			res, herr := tunnel.DialLadder(ctx, tunnel.LadderConfig{
				RGens: []uint64{1},
				Try:   f.try("host", nil),
			})
			if herr == nil {
				hostCtlCh <- res.Conn
			}
		}()

		caller := tunnel.RelayRecovery{
			Ticket: f.tk,
			Caller: &tunnel.CallerAuth{ExpectedHostPub: f.tk.HostPubKey, DisklessX25519Priv: f.callerEph, Route: f.route},
			Mux:    tunnel.MuxConfig{DialData: callerDial},
		}
		start := time.Now()
		sess, derr := caller.Dial(ctx, []uint64{1})
		elapsed := time.Since(start)
		if derr == nil {
			_ = sess.Close()
			t.Fatal("expected non-ghost 1008 on rd-1-0 to fail")
		}
		if got := rdAttempts.Load(); got != 1 {
			t.Fatalf("non-ghost 1008 rd attempts = %d, want 1 (must abort early without backoff retries)", got)
		}
		if elapsed > 1500*time.Millisecond {
			t.Fatalf("non-ghost 1008 took %v, want immediate abort << 5s window", elapsed)
		}

		select {
		case hCtl := <-hostCtlCh:
			defer hCtl.Close()
			readErrCh := make(chan error, 1)
			go func() {
				_, rerr := hCtl.ReadRecord(1024)
				readErrCh <- rerr
			}()
			select {
			case rerr := <-readErrCh:
				if rerr == nil {
					t.Fatal("expected paired ctl connection to be closed when rd aborts")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("paired ctl connection remained open after rd abort")
			}
		case <-time.After(time.Second):
			t.Fatal("host rv-1-0 never paired")
		}
	})

	t.Run("suspect_ghost_1008_retries_and_recovers", func(t *testing.T) {
		f := newLadderFixture(t)
		var rdAttempts atomic.Int32

		callerDial := func(dctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
			if strings.HasPrefix(channel, "rd-") {
				switch rdAttempts.Add(1) {
				case 1:
					// Attempt 1 runs out ConnectBound (120ms), leaving a suspect ghost.
					<-dctx.Done()
					return nil, dctx.Err()
				case 2:
					// Attempt 2 hits 1008 from that suspect ghost; must retry!
					return dial1008(dctx, leaseID, channel, role)
				}
			}
			return f.dial(dctx, leaseID, channel, role)
		}

		caller := tunnel.RelayRecovery{
			Ticket:       f.tk,
			ConnectBound: 120 * time.Millisecond,
			Caller:       &tunnel.CallerAuth{ExpectedHostPub: f.tk.HostPubKey, DisklessX25519Priv: f.callerEph, Route: f.route},
			Mux:          tunnel.MuxConfig{DialData: callerDial},
		}
		host := tunnel.RelayRecovery{
			Ticket: f.tk,
			Host:   &tunnel.HostAuth{Ticket: f.tk, HostPriv: f.hostPriv, HostEphPriv: f.hostEph, Route: f.route},
			Mux:    tunnel.MuxConfig{DialData: f.dial},
			Guard:  func(tunnel.PathKind, uint64, uint64) error { return nil },
		}

		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()

		type hostOut struct {
			sess *tunnel.Session
			err  error
		}
		hostCh := make(chan hostOut, 1)
		go func() {
			hs, herr := host.Dial(ctx, []uint64{1})
			hostCh <- hostOut{sess: hs, err: herr}
		}()

		cs, derr := caller.Dial(ctx, []uint64{1})
		if derr != nil {
			t.Fatalf("caller failed to retry suspect ghost 1008 on rd: %v", derr)
		}
		defer cs.Close()
		if err := cs.SendCommit(ctx, tunnel.PathRelay, 2); err != nil {
			t.Fatalf("SendCommit: %v", err)
		}
		ho := <-hostCh
		if ho.err != nil {
			t.Fatalf("host Dial: %v", ho.err)
		}
		defer ho.sess.Close()
		if got := rdAttempts.Load(); got != 3 {
			t.Fatalf("rd attempts = %d, want 3 (timeout -> ghost 1008 -> success)", got)
		}
	})

	t.Run("window_exhaustion_and_ctx_cancel_close_ctl_boundedly", func(t *testing.T) {
		f := newLadderFixture(t)
		var rdAttempts atomic.Int32

		callerDial := func(dctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
			if strings.HasPrefix(channel, "rd-") {
				rdAttempts.Add(1)
				return nil, errors.New("persistent rd outage")
			}
			return f.dial(dctx, leaseID, channel, role)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		go func() {
			res, herr := tunnel.DialLadder(ctx, tunnel.LadderConfig{
				RGens: []uint64{1},
				Try:   f.try("host", nil),
			})
			if herr == nil {
				defer res.Conn.Close()
				<-ctx.Done()
			}
		}()

		caller := tunnel.RelayRecovery{
			Ticket:          f.tk,
			DataRetryWindow: 300 * time.Millisecond,
			Caller:          &tunnel.CallerAuth{ExpectedHostPub: f.tk.HostPubKey, DisklessX25519Priv: f.callerEph, Route: f.route},
			Mux:             tunnel.MuxConfig{DialData: callerDial},
		}
		start := time.Now()
		_, derr := caller.Dial(ctx, []uint64{1})
		elapsed := time.Since(start)
		if derr == nil {
			t.Fatal("expected persistent rd outage to fail after DataRetryWindow")
		}
		if rdAttempts.Load() < 2 {
			t.Fatalf("rd attempts = %d, want >= 2 within 300ms window", rdAttempts.Load())
		}
		if elapsed > 1200*time.Millisecond {
			t.Fatalf("DataRetryWindow(300ms) took %v, want bounded teardown", elapsed)
		}
	})
}

// Both lanes of a paired relay carrier are named by the pair, so they are
// dialed together: on a slow broker the carrier costs one lane setup, not two.
func TestDialPairedDialsBothLanesTogether(t *testing.T) {
	f := newLadderFixture(t)
	const setup = 600 * time.Millisecond
	slow := func(ctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
		select {
		case <-time.After(setup):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return f.dial(ctx, leaseID, channel, role)
	}
	caller, host := f.recoveryPair(slow)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	type out struct {
		s   *tunnel.Session
		err error
	}
	hostCh := make(chan out, 1)
	start := time.Now()
	go func() {
		s, err := host.DialPaired(ctx, 1, 0)
		hostCh <- out{s, err}
	}()
	cs, err := caller.DialPaired(ctx, 1, 0)
	if err != nil {
		t.Fatalf("caller: %v", err)
	}
	defer cs.Close()
	ho := <-hostCh
	if ho.err != nil {
		t.Fatalf("host: %v", ho.err)
	}
	defer ho.s.Close()
	if took := time.Since(start); took >= 2*setup {
		t.Fatalf("carrier took %v with %v per lane: the lanes were dialed one after the other", took, setup)
	}
	if err := cs.SendCommit(ctx, tunnel.PathRelay, 2); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

// A Host that waits for a late Caller keeps its data lane coming too, and a
// Caller whose ctl lane fails leaves no data lane behind.
func TestDialPairedHostOutwaitsALateCaller(t *testing.T) {
	f := newLadderFixture(t)
	caller, host := f.recoveryPair(f.dial)
	host.DataRetryWindow = 300 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	hostCh := make(chan error, 1)
	go func() {
		s, err := host.DialPaired(ctx, 1, 0)
		if s != nil {
			defer s.Close()
			_, _, err = s.WaitCommit(ctx)
		}
		hostCh <- err
	}()
	time.Sleep(time.Second) // longer than the Host's data window
	cs, err := caller.DialPaired(ctx, 1, 0)
	if err != nil {
		t.Fatalf("caller: %v", err)
	}
	defer cs.Close()
	if err := cs.SendCommit(ctx, tunnel.PathRelay, 2); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if err := <-hostCh; err != nil {
		t.Fatalf("host: %v", err)
	}
}

// On a network whose round trips outlast the first bound, the next attempts
// wait longer instead of failing the same way until the lease is lost.
func TestRelayRecoveryBoundsGrowWithEachAttempt(t *testing.T) {
	f := newLadderFixture(t)
	slow := func(ctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
		select {
		case <-time.After(350 * time.Millisecond):
		case <-ctx.Done():
			return nil, envelope.New(envelope.CodeBrokerUnreachable, "dial timed out")
		}
		return f.dial(ctx, leaseID, channel, role)
	}
	caller, host := f.recoveryPair(slow)
	caller.ConnectBound, host.ConnectBound = 200*time.Millisecond, 200*time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	go func() {
		if s, err := host.Dial(ctx, []uint64{1}); err == nil {
			defer s.Close()
			<-ctx.Done()
		}
	}()
	cs, err := caller.Dial(ctx, []uint64{1})
	if err != nil {
		t.Fatalf("a setup slower than the first bound never recovered: %v", err)
	}
	_ = cs.Close()
}

func (f *ladderFixture) recoveryPair(dial tunnel.DataChannelDialer) (caller, host tunnel.RelayRecovery) {
	return tunnel.RelayRecovery{
		Ticket: f.tk,
		Caller: &tunnel.CallerAuth{ExpectedHostPub: f.tk.HostPubKey, DisklessX25519Priv: f.callerEph, Route: f.route},
		Mux:    tunnel.MuxConfig{DialData: dial},
	}, tunnel.RelayRecovery{
		Ticket: f.tk,
		Host:   &tunnel.HostAuth{Ticket: f.tk, HostPriv: f.hostPriv, HostEphPriv: f.hostEph, Route: f.route},
		Mux:    tunnel.MuxConfig{DialData: dial},
		Guard:  func(tunnel.PathKind, uint64, uint64) error { return nil },
	}
}
