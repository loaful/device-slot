package tunnel

// A pure Layer 2 session pair for tunnel-internal tests: two handshaked relay
// lanes (data + ctl) over in-memory pipes wrapped in Sessions, with no ADB
// driver above them (the ADB driver lives in internal/adbcap, v0.9.0 §4).

import (
	"context"
	"crypto/sha256"
	"net"
	"sync"
	"testing"
	"time"
)

type pairedEnd struct{ session *Session }

func (e *pairedEnd) Close() error             { return e.session.Close() }
func (e *pairedEnd) CloseReport() CloseReport { return e.session.CloseReport() }

// NotifyCallerReleased sends the Caller's generation-bound terminal notice,
// as the ADB driver's RemoteSession does.
func (e *pairedEnd) NotifyCallerReleased(ctx context.Context, _ string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return e.session.SendTerminal(ctx, CtlTypeCallerReleased, CauseCallerReleased)
}

type pairedSessions struct {
	cData, hData, cCtl, hCtl *writeHookConn
	hs, rs                   *pairedEnd
}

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

// pairOpts mirrors the driver options the original tests passed; only
// RequireCommit matters to a bare session pair and is honoured by the tests
// themselves (they drive SendCommit/WaitCommit explicitly).
type pairOpts struct{ RequireCommit bool }

func buildPairedDirectSession(t *testing.T, _ pairOpts, _ pairOpts) pairedSessions {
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
	sum := sha256.Sum256([]byte("direct-smux-terminal-test"))
	tk := &Ticket{
		Platform: PlatformAndroid, DeviceKind: DeviceKindPhysical,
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
		Capabilities:  Capabilities{Profile: ProfileFull, AllowForward: true, AllowReverse: true, NonRenewable: true},
		IssuedAtUnix:  now.Unix(),
		ExpiresAtUnix: now.Add(2 * time.Minute).Unix(),
	}
	if err := SignTicket(tk, hostPriv); err != nil {
		t.Fatal(err)
	}
	rawCD, rawHD := net.Pipe()
	rawCC, rawHC := net.Pipe()
	cData, hData := newWriteHookConn(rawCD), newWriteHookConn(rawHD)
	cCtl, hCtl := newWriteHookConn(rawCC), newWriteHookConn(rawHC)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var (
		cDataEnc, hDataEnc *EncryptedConn
		cCtlEnc, hCtlEnc   *EncryptedConn
		errs               [4]error
		wg                 sync.WaitGroup
	)
	callerAuth := CallerAuth{ExpectedHostPub: hostPub, DisklessX25519Priv: callerEph}
	hostAuth := HostAuth{Ticket: tk, HostPriv: hostPriv, HostEphPriv: hostEph, CheckFence: defaultGenerationFenceCheck(tk.LeaseID, tk.Fence)}
	wg.Add(4)
	go func() {
		defer wg.Done()
		cDataEnc, errs[0] = HandshakeCallerConn(ctx, cData, tk, callerAuth, ChannelData, 0, now)
	}()
	go func() { defer wg.Done(); hDataEnc, errs[1] = HandshakeHostConn(ctx, hData, hostAuth, ChannelData, 0) }()
	go func() {
		defer wg.Done()
		cCtlEnc, errs[2] = HandshakeCallerConn(ctx, cCtl, tk, callerAuth, ChannelCtl, 1, now)
	}()
	go func() { defer wg.Done(); hCtlEnc, errs[3] = HandshakeHostConn(ctx, hCtl, hostAuth, ChannelCtl, 1) }()
	wg.Wait()
	for _, e := range errs {
		if e != nil {
			t.Fatalf("handshake failed: %v", errs)
		}
	}
	cSess, err := NewSession(&LanePair{Data: cDataEnc, Ctl: cCtlEnc, Path: PathRelay, IsClient: true}, SessionConfig{Watchdog: WatchdogConfig{Disabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	hSess, err := NewSession(&LanePair{Data: hDataEnc, Ctl: hCtlEnc, Path: PathRelay, IsClient: false}, SessionConfig{Watchdog: WatchdogConfig{Disabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	p := pairedSessions{cData: cData, hData: hData, cCtl: cCtl, hCtl: hCtl, hs: &pairedEnd{session: hSess}, rs: &pairedEnd{session: cSess}}
	t.Cleanup(func() {
		_ = cSess.Close()
		_ = hSess.Close()
	})
	return p
}
