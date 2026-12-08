package tunnel

import (
	"context"
	"crypto/sha256"
	"errors"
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

func buildPairedDirectYamux(
	t *testing.T,
	hostOpts HostSessionOptions,
	callerOpts RemoteSessionOptions,
) (*writeHookConn, *writeHookConn, *HostSession, *RemoteSession) {
	t.Helper()
	hostPub, hostPriv, err := GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	hostEph, err := GenerateX25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	callerEph, err := GenerateX25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	sum := sha256.Sum256([]byte("direct-yamux-terminal-test"))
	tk := &Ticket{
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
		CallerLabel:   UnverifiedDisklessLabel,
		Diskless:      true,
		GrantDigest:   sum[:],
		Capabilities:  Capabilities{Profile: adbproto.ProfileFull, AllowForward: true, AllowReverse: true, NonRenewable: true},
		IssuedAtUnix:  now.Unix(),
		ExpiresAtUnix: now.Add(2 * time.Minute).Unix(),
	}
	if err := SignTicket(tk, hostPriv); err != nil {
		t.Fatal(err)
	}

	rawC, rawH := net.Pipe()
	cConn := newWriteHookConn(rawC)
	hConn := newWriteHookConn(rawH)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var (
		cEnc, hEnc *EncryptedConn
		cErr, hErr error
		wg         sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		cEnc, cErr = HandshakeCallerConn(ctx, cConn, tk, CallerAuth{
			ExpectedHostPub:    hostPub,
			DisklessX25519Priv: callerEph,
		}, "mux-0", 0, now)
	}()
	go func() {
		defer wg.Done()
		hEnc, hErr = HandshakeHostConn(ctx, hConn, HostAuth{
			Ticket:      tk,
			HostPriv:    hostPriv,
			HostEphPriv: hostEph,
		}, "mux-0", 0)
	}()
	wg.Wait()
	if cErr != nil || hErr != nil {
		_ = cConn.Close()
		_ = hConn.Close()
		t.Fatalf("handshake failed: caller=%v host=%v", cErr, hErr)
	}

	cTr, err := newYamuxTransport(cEnc, true, DefaultYamuxWindow)
	if err != nil {
		t.Fatal(err)
	}
	hTr, err := newYamuxTransport(hEnc, false, DefaultYamuxWindow)
	if err != nil {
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

	hs := ServeHostSessionWithOptions(bridge, hTr, hostOpts)
	rs := NewRemoteSessionWithOptions(tk, cTr, callerOpts)
	t.Cleanup(func() {
		_ = rs.Close()
		_ = hs.Revoke(envelope.CodeLeaseExpired)
		_ = bridge.Close()
	})
	return cConn, hConn, hs, rs
}

// S2 proof: if the underlying yamux frame write stalls inside waitForSendErr,
// NotifyOwnerRevoked MUST still honor its ctx budget (never hanging 30s) and
// report timeout/cancellation rather than success.
func TestNotifyOwnerRevokedBlockedYamuxWriteHonorsCtx(t *testing.T) {
	_, hConn, hs, _ := buildPairedDirectYamux(t, HostSessionOptions{}, RemoteSessionOptions{})

	var writes atomic.Int32
	// Allow the first yamux frame (OpenStream SYN window update) through, then
	// stall the next encrypted write (the owner_revoked RPC frame) until the
	// underlying connection is closed.
	hConn.SetOnWrite(func(p []byte) (int, error, bool) {
		if writes.Add(1) >= 2 {
			<-hConn.closedCh
			return 0, net.ErrClosed, true
		}
		return 0, nil, false
	})

	hs.EndAdmission()
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	err := hs.NotifyOwnerRevoked(ctx, "owner_revoked", "stopped")
	cancel()
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("NotifyOwnerRevoked returned nil despite stalled write + ctx timeout")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("NotifyOwnerRevoked err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("NotifyOwnerRevoked blocked %v on stalled yamux write (budget 60ms)", elapsed)
	}
}

// S11 proof: if the link silently drops caller_released frames and closes with
// EOF before the host ever sees the release, NotifyCallerReleased MUST report
// an error (release unconfirmed) rather than nil.
func TestNotifyCallerReleasedLostEOFIsUnconfirmed(t *testing.T) {
	var hostCB atomic.Int32
	cConn, _, _, rs := buildPairedDirectYamux(t, HostSessionOptions{
		OnCallerReleased: func(TerminalNotice) { hostCB.Add(1) },
	}, RemoteSessionOptions{})

	var dropped atomic.Int32
	cConn.SetOnWrite(func(p []byte) (int, error, bool) {
		// Accept caller writes locally without forwarding to host, then close
		// after the payload frame so caller observes clean EOF while awaiting ACK.
		if dropped.Add(1) >= 2 {
			go func() {
				time.Sleep(10 * time.Millisecond)
				_ = cConn.Close()
			}()
		}
		return len(p), nil, true
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	err := rs.NotifyCallerReleased(ctx, "done")
	cancel()
	if err == nil {
		t.Fatalf("NotifyCallerReleased returned nil on dropped-frame EOF; must report release unconfirmed")
	}
	if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, net.ErrClosed) {
		// Any non-nil error is acceptable as unconfirmed, log for visibility.
		t.Logf("unconfirmed error: %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	if hostCB.Load() != 0 {
		t.Fatalf("host callback unexpectedly ran %d times despite dropped frames", hostCB.Load())
	}
}

// S3-1 proof: when Host sends owner_revoked and immediately calls Revoke()
// (closing the transport with zero peer-ACK wait), RemoteSession.Done() must
// not close before draining the authenticated notice so callers checking
// TerminalNotice() on <-rs.Done() never misclassify a healthy owner stop as
// disconnected. A raw disconnect without owner_revoked still leaves
// TerminalNotice() unset.
func TestOwnerRevokedVisibleDeterministicallyAtRemoteSessionDone(t *testing.T) {
	t.Run("immediate_revoke_after_notice_50x", func(t *testing.T) {
		for i := 0; i < 50; i++ {
			_, _, hs, rs := buildPairedDirectYamux(t, HostSessionOptions{}, RemoteSessionOptions{})
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			if err := hs.NotifyOwnerRevoked(ctx, "owner_revoked", "owner stopped"); err != nil {
				cancel()
				t.Fatalf("iter %d: NotifyOwnerRevoked: %v", i, err)
			}
			cancel()
			_ = hs.Revoke(envelope.CodePreempted)

			select {
			case <-rs.Done():
			case <-time.After(2 * time.Second):
				t.Fatalf("iter %d: rs.Done() did not close after Revoke", i)
			}
			notice, ok := rs.TerminalNotice()
			if !ok || notice.Cause != "owner_revoked" {
				t.Fatalf("iter %d: TerminalNotice() = (%+v, %v), want cause=owner_revoked", i, notice, ok)
			}
		}
	})

	t.Run("raw_disconnect_without_notice_stays_disconnected", func(t *testing.T) {
		_, _, hs, rs := buildPairedDirectYamux(t, HostSessionOptions{}, RemoteSessionOptions{})
		start := time.Now()
		_ = hs.Revoke(envelope.CodePreempted)

		select {
		case <-rs.Done():
		case <-time.After(2 * time.Second):
			t.Fatalf("rs.Done() did not close after raw Revoke")
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("raw disconnect took %v, expected immediate close", elapsed)
		}
		if notice, ok := rs.TerminalNotice(); ok {
			t.Fatalf("unexpected TerminalNotice %+v on raw disconnect", notice)
		}
	})
}

// S3-1 (R2) proof: when yamux AcceptStreamWithContext has ALREADY started its
// 12-byte incoming-stream WindowUpdate/ACK write BEFORE the receive loop sees
// remote EOF, and the host closes the transport while that ACK write is in
// flight (whether receive or send observes the close first), RemoteSession must
// STILL deliver the already-buffered authenticated owner_revoked notice, while
// ordinary outbound stream write failures still surface cleanly.
func TestOwnerRevokedDeliveredWhenAcceptACKWriteInFlight(t *testing.T) {
	t.Run("ack_write_in_flight_fails_after_revoke", func(t *testing.T) {
		cConn, _, hs, rs := buildPairedDirectYamux(t, HostSessionOptions{}, RemoteSessionOptions{})

		ackEntered := make(chan struct{})
		releaseWrite := make(chan struct{})
		var hooked atomic.Bool
		cConn.SetOnWrite(func(p []byte) (int, error, bool) {
			if hooked.CompareAndSwap(false, true) {
				close(ackEntered)
				<-releaseWrite
			}
			// Delegate to the real underlying net.Pipe (no synthetic error).
			return 0, nil, false
		})

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if err := hs.NotifyOwnerRevoked(ctx, "owner_revoked", "owner stopped"); err != nil {
			cancel()
			t.Fatalf("NotifyOwnerRevoked: %v", err)
		}
		cancel()

		select {
		case <-ackEntered:
		case <-time.After(2 * time.Second):
			t.Fatalf("yamux AcceptStream ACK did not enter caller write path")
		}

		// Host revokes and closes the pipe while the caller's ACK write is paused
		// in flight, then we let the real pipe write fail naturally.
		_ = hs.Revoke(envelope.CodePreempted)
		time.Sleep(15 * time.Millisecond)
		close(releaseWrite)

		select {
		case <-rs.Done():
		case <-time.After(2 * time.Second):
			t.Fatalf("rs.Done() did not close after Revoke with in-flight ACK write")
		}
		notice, ok := rs.TerminalNotice()
		if !ok || notice.Cause != "owner_revoked" {
			t.Fatalf("TerminalNotice() = (%+v, %v), want cause=owner_revoked", notice, ok)
		}
	})

	t.Run("send_observes_close_before_receive_observes_eof", func(t *testing.T) {
		cConn, hConn, hs, rs := buildPairedDirectYamux(t, HostSessionOptions{}, RemoteSessionOptions{})

		ackEntered := make(chan struct{})
		releaseWrite := make(chan struct{})
		var hooked atomic.Bool
		cConn.SetOnWrite(func(p []byte) (int, error, bool) {
			if hooked.CompareAndSwap(false, true) {
				close(ackEntered)
				<-releaseWrite
				// Simulate asymmetric write failure arriving on send loop BEFORE
				// receive loop hits EOF.
				return 0, io.ErrClosedPipe, true
			}
			return 0, nil, false
		})

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if err := hs.NotifyOwnerRevoked(ctx, "owner_revoked", "owner stopped"); err != nil {
			cancel()
			t.Fatalf("NotifyOwnerRevoked: %v", err)
		}
		cancel()

		select {
		case <-ackEntered:
		case <-time.After(2 * time.Second):
			t.Fatalf("yamux AcceptStream ACK did not enter caller write path")
		}

		// Resume send-side write error BEFORE closing host end of pipe.
		close(releaseWrite)

		select {
		case <-rs.Done():
		case <-time.After(2 * time.Second):
			t.Fatalf("rs.Done() did not close when send loop hit write failure first")
		}
		_ = hConn.Close()
		notice, ok := rs.TerminalNotice()
		if !ok || notice.Cause != "owner_revoked" {
			t.Fatalf("TerminalNotice() = (%+v, %v), want cause=owner_revoked", notice, ok)
		}
	})

	t.Run("ordinary_stream_write_failure_still_surfaces", func(t *testing.T) {
		cConn, _, _, rs := buildPairedDirectYamux(t, HostSessionOptions{}, RemoteSessionOptions{})
		cConn.SetOnWrite(func(p []byte) (int, error, bool) {
			return 0, io.ErrClosedPipe, true
		})

		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, err := rs.DeviceInfo(ctx); err == nil {
			t.Fatalf("ordinary DeviceInfo RPC succeeded despite underlying write error")
		}
	})
}
