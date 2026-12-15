package adbcap

import (
	"context"
	"crypto/sha256"
	"errors"
	"github.com/loaful/device-slot/internal/tunnel"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
)

type writeHookConn struct {
	net.Conn
	mu        sync.Mutex
	onWrite   func(p []byte) (int, error, bool) // handled==true skips underlying write
	closedCh  chan struct{}
	closeOnce sync.Once
}

func newWriteHookConn(c net.Conn) *writeHookConn {
	return &writeHookConn{Conn: c, closedCh: make(chan struct{})}
}

func (w *writeHookConn) SetOnWrite(fn func(p []byte) (int, error, bool)) {
	w.mu.Lock()
	w.onWrite = fn
	w.mu.Unlock()
}

func (w *writeHookConn) Write(p []byte) (int, error) {
	w.mu.Lock()
	fn := w.onWrite
	w.mu.Unlock()
	if fn != nil {
		if n, err, handled := fn(p); handled {
			return n, err
		}
	}
	return w.Conn.Write(p)
}

func (w *writeHookConn) Close() error {
	w.closeOnce.Do(func() { close(w.closedCh) })
	return w.Conn.Close()
}

type pairedDirectSession struct {
	cData *writeHookConn
	hData *writeHookConn
	cCtl  *writeHookConn
	hCtl  *writeHookConn
	hs    *HostSession
	rs    *RemoteSession
}

func buildPairedDirectSession(
	t *testing.T,
	hostOpts HostSessionOptions,
	callerOpts RemoteSessionOptions,
) pairedDirectSession {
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
	sum := sha256.Sum256([]byte("direct-smux-terminal-test"))
	tk := &tunnel.Ticket{
		Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical,
		Version:       1,
		LeaseID:       "sl-term-1",
		Slot:          "USB-TERM-1",
		Serial:        "USB-TERM-1",
		Fence:         5,
		HostID:        "mac-term",
		Executor:      "lend",
		TrustMode:     "lend",
		HostPubKey:    hostPub,
		HostEphPubKey: hostEph.PublicKey().Bytes(),
		CallerPubKey:  callerEph.PublicKey().Bytes(),
		CallerLabel:   tunnel.UnverifiedDisklessLabel,
		Diskless:      true,
		GrantDigest:   sum[:],
		Capabilities:  tunnel.Capabilities{Profile: tunnel.ProfileFull, AllowForward: true, AllowReverse: true, NonRenewable: true},
		IssuedAtUnix:  now.Unix(),
		ExpiresAtUnix: now.Add(2 * time.Minute).Unix(),
	}
	if err := tunnel.SignTicket(tk, hostPriv); err != nil {
		t.Fatal(err)
	}

	bridge, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID:   tk.LeaseID,
			Slot:      tk.Slot,
			Serial:    tk.Serial,
			Fence:     tk.Fence,
			Profile:   adbproto.ProfileFull,
			ExpiresAt: now.Add(2 * time.Minute),
		},
		Policy: adbproto.FullPolicy(),
		DialUpstream: func(context.Context) (net.Conn, error) {
			return nil, errors.New("unused upstream")
		},
		RevSocketRoot:      t.TempDir(),
		DisableExpiryTimer: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	rawCD, rawHD := net.Pipe()
	rawCC, rawHC := net.Pipe()
	cData := newWriteHookConn(rawCD)
	hData := newWriteHookConn(rawHD)
	cCtl := newWriteHookConn(rawCC)
	hCtl := newWriteHookConn(rawHC)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var (
		cDataEnc, hDataEnc *tunnel.EncryptedConn
		cCtlEnc, hCtlEnc   *tunnel.EncryptedConn
		cdErr, hdErr       error
		ccErr, hcErr       error
		wg                 sync.WaitGroup
	)
	wg.Add(4)
	go func() {
		defer wg.Done()
		cDataEnc, cdErr = tunnel.HandshakeCallerConn(ctx, cData, tk, tunnel.CallerAuth{
			ExpectedHostPub:    hostPub,
			DisklessX25519Priv: callerEph,
		}, tunnel.ChannelData, 0, now)
	}()
	go func() {
		defer wg.Done()
		hDataEnc, hdErr = tunnel.HandshakeHostConn(ctx, hData, tunnel.HostAuth{
			Ticket:      tk,
			HostPriv:    hostPriv,
			HostEphPriv: hostEph,
			CheckFence: func(lid string, fence uint64) error {
				if lid != tk.LeaseID || fence != tk.Fence {
					return envelope.New(envelope.CodeFenceMismatch, "fence mismatch")
				}
				return bridge.CheckActive()
			},
		}, tunnel.ChannelData, 0)
	}()
	go func() {
		defer wg.Done()
		cCtlEnc, ccErr = tunnel.HandshakeCallerConn(ctx, cCtl, tk, tunnel.CallerAuth{
			ExpectedHostPub:    hostPub,
			DisklessX25519Priv: callerEph,
		}, tunnel.ChannelCtl, 1, now)
	}()
	go func() {
		defer wg.Done()
		hCtlEnc, hcErr = tunnel.HandshakeHostConn(ctx, hCtl, tunnel.HostAuth{
			Ticket:      tk,
			HostPriv:    hostPriv,
			HostEphPriv: hostEph,
			CheckFence:  testGenerationFenceCheck(tk.LeaseID, tk.Fence),
		}, tunnel.ChannelCtl, 1)
	}()
	wg.Wait()
	if cdErr != nil || hdErr != nil || ccErr != nil || hcErr != nil {
		_ = cData.Close()
		_ = hData.Close()
		_ = cCtl.Close()
		_ = hCtl.Close()
		t.Fatalf("handshake failed: data=(%v,%v) ctl=(%v,%v)", cdErr, hdErr, ccErr, hcErr)
	}

	cSess, err := tunnel.NewSession(&tunnel.LanePair{
		Data:     cDataEnc,
		Ctl:      cCtlEnc,
		Path:     tunnel.PathRelay,
		IsClient: true,
	}, tunnel.SessionConfig{Watchdog: tunnel.WatchdogConfig{Disabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	hSess, err := tunnel.NewSession(&tunnel.LanePair{
		Data:     hDataEnc,
		Ctl:      hCtlEnc,
		Path:     tunnel.PathRelay,
		IsClient: false,
	}, tunnel.SessionConfig{Watchdog: tunnel.WatchdogConfig{Disabled: true}})
	if err != nil {
		t.Fatal(err)
	}

	hs := ServeHostSessionWithOptions(bridge, hSess, hostOpts)
	rs := NewRemoteSessionWithOptions(tk, cSess, callerOpts)
	t.Cleanup(func() {
		_ = rs.Close()
		_ = hs.Revoke(envelope.CodeLeaseExpired)
		_ = bridge.Close()
	})
	return pairedDirectSession{
		cData: cData,
		hData: hData,
		cCtl:  cCtl,
		hCtl:  hCtl,
		hs:    hs,
		rs:    rs,
	}
}

// S2 proof: if the underlying ctl write stalls on a half-open link,
// NotifyOwnerRevoked MUST still honor its ctx budget (never hanging) and
// report timeout/cancellation rather than success.
func TestNotifyOwnerRevokedBlockedCtlWriteHonorsCtx(t *testing.T) {
	p := buildPairedDirectSession(t, HostSessionOptions{}, RemoteSessionOptions{})

	p.hCtl.SetOnWrite(func(b []byte) (int, error, bool) {
		<-p.hCtl.closedCh
		return 0, net.ErrClosed, true
	})

	p.hs.EndAdmission()
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	err := p.hs.NotifyOwnerRevoked(ctx, "owner_revoked", "stopped")
	cancel()
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("NotifyOwnerRevoked returned nil despite stalled ctl write + ctx timeout")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("NotifyOwnerRevoked err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("NotifyOwnerRevoked blocked %v on stalled ctl write (budget 60ms)", elapsed)
	}
}

// S11 proof: if the ctl lane silently drops caller_released and closes with EOF
// before the host ever sees the release, NotifyCallerReleased MUST report an
// error (release unconfirmed) rather than nil.
func TestNotifyCallerReleasedLostEOFIsUnconfirmed(t *testing.T) {
	var hostCB atomic.Int32
	p := buildPairedDirectSession(t, HostSessionOptions{
		OnCallerReleased: func(tunnel.TerminalNotice) { hostCB.Add(1) },
	}, RemoteSessionOptions{})

	p.cCtl.SetOnWrite(func(b []byte) (int, error, bool) {
		go func() {
			time.Sleep(10 * time.Millisecond)
			_ = p.cCtl.Close()
		}()
		return len(b), nil, true
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	err := p.rs.NotifyCallerReleased(ctx, "done")
	cancel()
	if err == nil {
		t.Fatalf("NotifyCallerReleased returned nil on dropped-frame EOF; must report release unconfirmed")
	}
	time.Sleep(30 * time.Millisecond)
	if hostCB.Load() != 0 {
		t.Fatalf("host callback unexpectedly ran %d times despite dropped ctl frame", hostCB.Load())
	}
}

// Spec §5.3 proof: Host runs EndAdmission -> RevokeDataBarrier (closing device
// access and data lane completely) -> NotifyOwnerRevoked on the independent ctl
// lane -> waits for ack -> Close. Even AFTER the data barrier is closed,
// owner_revoked and its ack succeed deterministically 50/50 times, and raw
// disconnect without owner_revoked leaves TerminalNotice unset.
func TestOwnerRevokedVisibleDeterministicallyAfterDataBarrier(t *testing.T) {
	t.Run("after_data_barrier_50x", func(t *testing.T) {
		for i := 0; i < 50; i++ {
			p := buildPairedDirectSession(t, HostSessionOptions{}, RemoteSessionOptions{})
			p.hs.EndAdmission()
			if err := p.hs.RevokeDataBarrier(envelope.CodePreempted); err != nil {
				t.Fatalf("iter %d: RevokeDataBarrier: %v", i, err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			if err := p.hs.NotifyOwnerRevoked(ctx, "owner_revoked", "owner stopped"); err != nil {
				cancel()
				t.Fatalf("iter %d: NotifyOwnerRevoked after RevokeDataBarrier: %v", i, err)
			}
			cancel()
			_ = p.hs.Close()

			select {
			case <-p.rs.Done():
			case <-time.After(2 * time.Second):
				t.Fatalf("iter %d: rs.Done() did not close after Revoke", i)
			}
			notice, ok := p.rs.TerminalNotice()
			if !ok || notice.Cause != "owner_revoked" {
				t.Fatalf("iter %d: TerminalNotice() = (%+v, %v), want cause=owner_revoked", i, notice, ok)
			}
			if rep := p.rs.CloseReport(); rep.Cause != tunnel.CauseOwnerRevoked {
				t.Fatalf("iter %d: CloseReport.Cause = %q, want owner_revoked", i, rep.Cause)
			}
		}
	})

	t.Run("raw_disconnect_without_notice_stays_typed_transport_error", func(t *testing.T) {
		p := buildPairedDirectSession(t, HostSessionOptions{}, RemoteSessionOptions{})
		start := time.Now()
		_ = p.hs.Revoke(envelope.CodePreempted)

		select {
		case <-p.rs.Done():
		case <-time.After(2 * time.Second):
			t.Fatalf("rs.Done() did not close after raw Revoke")
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("raw disconnect took %v, expected immediate close", elapsed)
		}
		if notice, ok := p.rs.TerminalNotice(); ok {
			t.Fatalf("unexpected TerminalNotice %+v on raw disconnect", notice)
		}
		if rep := p.rs.CloseReport(); rep.Cause != tunnel.CauseTransportError {
			t.Fatalf("CloseReport.Cause = %q, want transport_error", rep.Cause)
		}
	})

	t.Run("ordinary_stream_write_failure_still_surfaces", func(t *testing.T) {
		p := buildPairedDirectSession(t, HostSessionOptions{}, RemoteSessionOptions{})
		p.cData.SetOnWrite(func(b []byte) (int, error, bool) {
			return 0, io.ErrClosedPipe, true
		})

		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, err := p.rs.DeviceInfo(ctx); err == nil {
			t.Fatalf("ordinary DeviceInfo RPC succeeded despite underlying data write error")
		}
	})
}

// Spec §5.4 proof: the monotonic watchdog MUST remain independently cancellable
// and tear down cleanly even when the ctl lane write is completely blocked on a
// half-open socket.
func TestWatchdogFiresAndCancelsWhileCtlWriteBlocked(t *testing.T) {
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
	sum := sha256.Sum256([]byte("watchdog-blocked-ctl"))
	tk := &tunnel.Ticket{
		Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical,
		CallerIDPub: make([]byte, 32), PathPolicy: "relay",
		Version: 1, LeaseID: "sl-wd-blk", Slot: "S", Serial: "S", Fence: 3,
		HostID: "h", Executor: "lend", TrustMode: "shared_uid",
		RightsVersion: tunnel.LendRightsVersion, Rights: tunnel.LendRightsDebug,
		HostPubKey: hostPub, HostEphPubKey: hostEph.PublicKey().Bytes(),
		CallerPubKey: callerEph.PublicKey().Bytes(), CallerLabel: tunnel.UnverifiedRemoteCallerLabel,
		Diskless: true, GrantDigest: sum[:],
		Capabilities: tunnel.Capabilities{Profile: tunnel.ProfileFull, DenyDevTools: true, NonRenewable: true, AllowScreen: true, AllowScreenInput: true},
		IssuedAtUnix: now.Unix(), ExpiresAtUnix: now.Add(2 * time.Minute).Unix(),
	}
	if err := tunnel.SignTicket(tk, hostPriv); err != nil {
		t.Fatal(err)
	}

	rawCD, rawHD := net.Pipe()
	rawCC, rawHC := net.Pipe()
	cCtl := newWriteHookConn(rawCC)
	defer rawCD.Close()
	defer rawHD.Close()
	defer cCtl.Close()
	defer rawHC.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var cDataEnc, hDataEnc, cCtlEnc, hCtlEnc *tunnel.EncryptedConn
	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		cDataEnc, _ = tunnel.HandshakeCallerConn(ctx, rawCD, tk, tunnel.CallerAuth{ExpectedHostPub: hostPub, DisklessX25519Priv: callerEph}, tunnel.ChannelData, 0, now)
	}()
	go func() {
		defer wg.Done()
		hDataEnc, _ = tunnel.HandshakeHostConn(ctx, rawHD, tunnel.HostAuth{Ticket: tk, HostPriv: hostPriv, HostEphPriv: hostEph}, tunnel.ChannelData, 0)
	}()
	go func() {
		defer wg.Done()
		cCtlEnc, _ = tunnel.HandshakeCallerConn(ctx, cCtl, tk, tunnel.CallerAuth{ExpectedHostPub: hostPub, DisklessX25519Priv: callerEph}, tunnel.ChannelCtl, 1, now)
	}()
	go func() {
		defer wg.Done()
		hCtlEnc, _ = tunnel.HandshakeHostConn(ctx, rawHC, tunnel.HostAuth{Ticket: tk, HostPriv: hostPriv, HostEphPriv: hostEph}, tunnel.ChannelCtl, 1)
	}()
	wg.Wait()

	writeBlocked := make(chan struct{})
	var blockOnce sync.Once
	cCtl.SetOnWrite(func(b []byte) (int, error, bool) {
		blockOnce.Do(func() { close(writeBlocked) })
		<-cCtl.closedCh
		return 0, net.ErrClosed, true
	})

	cSess, err := tunnel.NewSession(&tunnel.LanePair{Data: cDataEnc, Ctl: cCtlEnc, Path: tunnel.PathRelay, IsClient: true}, tunnel.SessionConfig{
		Watchdog: tunnel.WatchdogConfig{
			CtlIdleTimeout: 30 * time.Millisecond,
			CtlAckTimeout:  80 * time.Millisecond,
			DataAckTimeout: 200 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cSess.Close()
	hSess, err := tunnel.NewSession(&tunnel.LanePair{Data: hDataEnc, Ctl: hCtlEnc, Path: tunnel.PathRelay, IsClient: false}, tunnel.SessionConfig{
		Watchdog: tunnel.WatchdogConfig{Disabled: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer hSess.Close()

	select {
	case <-writeBlocked:
	case <-time.After(time.Second):
		t.Fatalf("watchdog did not attempt ctl challenge write")
	}

	// Even though ctlWriteLoop is completely blocked inside cCtl.Write, the
	// independent watchdog MUST tear down the session within CtlAckTimeout.
	select {
	case <-cSess.Done():
	case <-time.After(2 * time.Second):
		t.Fatalf("watchdog failed to tear down session while ctl write was blocked")
	}
	if rep := cSess.CloseReport(); rep.Cause != tunnel.CauseLivenessLost {
		t.Fatalf("CloseReport.Cause = %q, want liveness_lost", rep.Cause)
	}
}

// testGenerationFenceCheck mirrors the ctl lane's generation-only fence check.
func testGenerationFenceCheck(leaseID string, fence uint64) tunnel.FenceCheck {
	return func(gotLeaseID string, gotFence uint64) error {
		if gotLeaseID != leaseID || gotFence != fence {
			return envelope.New(envelope.CodeFenceMismatch, "ctl frame generation mismatch")
		}
		return nil
	}
}
