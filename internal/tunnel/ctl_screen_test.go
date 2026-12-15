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

	"github.com/loaful/device-slot/internal/envelope"
)

// ctlScreenPair is a relay session pair whose Host data lane carries a
// fence check the test revokes (the Owner Stop access barrier's effect on
// the data plane).
type ctlScreenPair struct {
	caller, host *Session
	revoked      atomic.Bool
	hostCtl      *writeHookConn // the Host's ctl carrier, for write holds
}

func newCtlScreenPair(t *testing.T) *ctlScreenPair {
	t.Helper()
	hostPub, hostPriv, err := GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	hostEph, _ := GenerateX25519Keypair()
	callerEph, _ := GenerateX25519Keypair()
	now := time.Now().UTC()
	sum := sha256.Sum256([]byte("ctl-screen"))
	tk := &Ticket{
		Platform: PlatformAndroid, DeviceKind: DeviceKindPhysical,
		LeaseID: "sl-ctlscr-1", Slot: "USB-CS-1", Serial: "USB-CS-1", Fence: 3,
		HostID: "mac-cs", Executor: "lend", TrustMode: "lend",
		HostPubKey: hostPub, HostEphPubKey: hostEph.PublicKey().Bytes(), CallerPubKey: callerEph.PublicKey().Bytes(),
		CallerLabel: UnverifiedDisklessLabel, Diskless: true, GrantDigest: sum[:],
		Capabilities: Capabilities{Profile: ProfileFull, NonRenewable: true},
		IssuedAtUnix: now.Unix(), ExpiresAtUnix: now.Add(2 * time.Minute).Unix(),
	}
	if err := SignTicket(tk, hostPriv); err != nil {
		t.Fatal(err)
	}
	p := &ctlScreenPair{}
	dataFence := func(string, uint64) error {
		if p.revoked.Load() {
			return envelope.New(envelope.CodeSuperseded, "access revoked")
		}
		return nil
	}
	cD, hD := net.Pipe()
	cC, rawHC := net.Pipe()
	hC := newWriteHookConn(rawHC)
	p.hostCtl = hC
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	callerAuth := CallerAuth{ExpectedHostPub: hostPub, DisklessX25519Priv: callerEph}
	hostData := HostAuth{Ticket: tk, HostPriv: hostPriv, HostEphPriv: hostEph, CheckFence: dataFence}
	hostCtl := HostAuth{Ticket: tk, HostPriv: hostPriv, HostEphPriv: hostEph, CheckFence: defaultGenerationFenceCheck(tk.LeaseID, tk.Fence)}
	var (
		encs [4]*EncryptedConn
		errs [4]error
		wg   sync.WaitGroup
	)
	wg.Add(4)
	go func() {
		defer wg.Done()
		encs[0], errs[0] = HandshakeCallerConn(ctx, cD, tk, callerAuth, ChannelData, 0, now)
	}()
	go func() { defer wg.Done(); encs[1], errs[1] = HandshakeHostConn(ctx, hD, hostData, ChannelData, 0) }()
	go func() {
		defer wg.Done()
		encs[2], errs[2] = HandshakeCallerConn(ctx, cC, tk, callerAuth, ChannelCtl, 1, now)
	}()
	go func() { defer wg.Done(); encs[3], errs[3] = HandshakeHostConn(ctx, hC, hostCtl, ChannelCtl, 1) }()
	wg.Wait()
	if err := errors.Join(errs[:]...); err != nil {
		t.Fatal(err)
	}
	cfg := SessionConfig{Watchdog: WatchdogConfig{Disabled: true}}
	if p.caller, err = NewSession(&LanePair{Data: encs[0], Ctl: encs[2], Path: PathRelay, IsClient: true}, cfg); err != nil {
		t.Fatal(err)
	}
	if p.host, err = NewSession(&LanePair{Data: encs[1], Ctl: encs[3], Path: PathRelay}, cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.caller.Close(); _ = p.host.Close() })
	return p
}

func openCtlScreens(t *testing.T, p *ctlScreenPair, gen uint32) (caller, host ScreenConn) {
	t.Helper()
	h, err := p.host.OpenCtlScreenConn(gen)
	if err != nil {
		t.Fatal(err)
	}
	c, err := p.caller.OpenCtlScreenConn(gen)
	if err != nil {
		t.Fatal(err)
	}
	return c, h
}

// waitBuffered waits until the Host lane has received n records.
func waitBuffered(t *testing.T, c ScreenConn, n uint64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for c.RxFrames() < n {
		if time.Now().After(deadline) {
			t.Fatalf("host received %d screen records, want %d", c.RxFrames(), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestCtlScreenRoundTripsBothWays(t *testing.T) {
	p := newCtlScreenPair(t)
	c, h := openCtlScreens(t, p, 1)
	if _, err := c.Write([]byte("input-1")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, err := h.Read(buf)
	if err != nil || string(buf[:n]) != "input-1" {
		t.Fatalf("host read %q, %v", buf[:n], err)
	}
	if _, err := h.Write([]byte("ack-1")); err != nil {
		t.Fatal(err)
	}
	n, err = c.Read(buf)
	if err != nil || string(buf[:n]) != "ack-1" {
		t.Fatalf("caller read %q, %v", buf[:n], err)
	}
	if f, wb := h.WireCostForPayload(5); f != 1 || wb == 0 || h.RxWireBytes() == 0 {
		t.Fatalf("wire accounting: frames=%d wire=%d rxWire=%d", f, wb, h.RxWireBytes())
	}
}

// G1: records the Host received before the data barrier are never returned
// after it.
func TestCtlScreenBufferedInputNotDeliveredAfterDataBarrier(t *testing.T) {
	p := newCtlScreenPair(t)
	c, h := openCtlScreens(t, p, 1)
	for i := 0; i < 5; i++ {
		if _, err := c.Write([]byte("tap")); err != nil {
			t.Fatal(err)
		}
	}
	waitBuffered(t, h, 5)
	_ = p.host.CloseDataLane()
	n, err := h.Read(make([]byte, 64))
	if n != 0 || err == nil {
		t.Fatalf("read after the data barrier returned %d bytes, err=%v", n, err)
	}
}

// G2: a revoked fence stops buffered records at the pre-delivery check, and
// a record arriving after revocation is not queued.
func TestCtlScreenBufferedInputNotDeliveredAfterFenceRevoked(t *testing.T) {
	p := newCtlScreenPair(t)
	c, h := openCtlScreens(t, p, 1)
	for i := 0; i < 3; i++ {
		if _, err := c.Write([]byte("tap")); err != nil {
			t.Fatal(err)
		}
	}
	waitBuffered(t, h, 3)
	p.revoked.Store(true)
	n, err := h.Read(make([]byte, 64))
	if n != 0 || envelope.As(err).Code != envelope.CodeSuperseded {
		t.Fatalf("read after revocation returned %d bytes, err=%v", n, err)
	}
	// A late record is dropped at receipt rather than queued.
	h2, err := p.host.OpenCtlScreenConn(2)
	if err == nil {
		t.Fatalf("opened a screen input lane after revocation: %v", h2)
	}
}

// G3: the Host writes nothing on this class once its fence is revoked,
// including records it queued before.
func TestCtlScreenNoHostWriteAfterFenceRevoked(t *testing.T) {
	p := newCtlScreenPair(t)
	c, h := openCtlScreens(t, p, 1)
	p.revoked.Store(true)
	if _, err := h.Write([]byte("ack")); err == nil {
		t.Fatal("host wrote a screen ack after revocation")
	}

	// A record queued while access held and written after it was revoked
	// is dropped by the writer. The data lane's own revocation is one-way,
	// so this half revokes the lane's guard alone.
	p2 := newCtlScreenPair(t)
	c2, h2 := openCtlScreens(t, p2, 1)
	hc := h2.(*ctlScreenConn)
	var blocked atomic.Bool
	hc.guard = func() error {
		if blocked.Load() {
			return envelope.New(envelope.CodeSuperseded, "access revoked")
		}
		return nil
	}
	blocked.Store(true)
	p2.host.screenSendCh <- ctlScreenOut{conn: hc, msg: CtlMessage{Type: CtlTypeScreen, Gen: 1, Screen: []byte("late")}}
	for len(p2.host.screenSendCh) > 0 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // let the writer finish the record it took
	// The ctl lane is ordered: the first record the Caller sees once the
	// guard passes again must be the sentinel, not the late record.
	blocked.Store(false)
	if _, err := h2.Write([]byte("sentinel")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, err := c2.Read(buf)
	if err != nil || string(buf[:n]) != "sentinel" {
		t.Fatalf("caller first read %q (%v): a record queued before revocation was written after it", buf[:n], err)
	}
	_ = c
}

// A lease may move at most maxCtlScreenFrames screen records over ctl.
func TestCtlScreenFrameCapEndsScreenNotLease(t *testing.T) {
	p := newCtlScreenPair(t)
	c, _ := openCtlScreens(t, p, 1)
	p.caller.screenFrames.Store(maxCtlScreenFrames)
	_, err := c.Write([]byte("tap"))
	if envelope.As(err).Code != envelope.CodeScreenBudgetExhausted {
		t.Fatalf("write past the cap = %v, want screen_budget_exhausted", err)
	}
	if p.caller.localDataClosed.Load() {
		t.Fatal("cap closed the data lane")
	}
}

// holdNextHostCtlWrite holds the Host's next ctl carrier write until release
// is closed (or the carrier closes), recording when it finished and whether
// it reached the wire.
func holdNextHostCtlWrite(p *ctlScreenPair, release <-chan struct{}) (held <-chan struct{}, done <-chan ctlHeldWrite) {
	heldCh := make(chan struct{})
	doneCh := make(chan ctlHeldWrite, 1)
	var once sync.Once
	p.hostCtl.SetOnWrite(func(b []byte) (int, error, bool) {
		first := false
		once.Do(func() { first = true })
		if !first {
			return 0, nil, false
		}
		close(heldCh)
		select {
		case <-release:
			n, err := p.hostCtl.Conn.Write(b)
			doneCh <- ctlHeldWrite{at: time.Now(), wrote: err == nil}
			return n, err, true
		case <-p.hostCtl.closedCh:
			doneCh <- ctlHeldWrite{at: time.Now()}
			return 0, net.ErrClosed, true
		}
	})
	return heldCh, doneCh
}

type ctlHeldWrite struct {
	at    time.Time
	wrote bool
}

// S3-1: a screen record the ctl writer already took either completes
// before the data barrier returns or never reaches the wire.
func TestCtlScreenInFlightWriteJoinsTheDataBarrier(t *testing.T) {
	t.Run("released", func(t *testing.T) {
		p := newCtlScreenPair(t)
		_, h := openCtlScreens(t, p, 1)
		release := make(chan struct{})
		held, done := holdNextHostCtlWrite(p, release)
		if _, err := h.Write([]byte("ack")); err != nil {
			t.Fatal(err)
		}
		<-held
		go func() { time.Sleep(30 * time.Millisecond); close(release) }()
		_ = p.host.CloseDataLane()
		returned := time.Now()
		w := <-done
		if w.wrote && w.at.After(returned) {
			t.Fatalf("screen record reached the ctl carrier %v after the data barrier returned", w.at.Sub(returned))
		}
	})
	t.Run("stuck_peer", func(t *testing.T) {
		p := newCtlScreenPair(t)
		_, h := openCtlScreens(t, p, 1)
		release := make(chan struct{}) // never released
		held, done := holdNextHostCtlWrite(p, release)
		if _, err := h.Write([]byte("ack")); err != nil {
			t.Fatal(err)
		}
		<-held
		start := time.Now()
		_ = p.host.CloseDataLane()
		if d := time.Since(start); d > 400*time.Millisecond {
			t.Fatalf("data barrier waited %v on a stuck ctl write", d)
		}
		close(release) // a late release must find the carrier closed
		if w := <-done; w.wrote {
			t.Fatal("held screen record reached the wire after the barrier")
		}
	})
}

// A full pipelined input window (the screen proxy's 256 in-flight inputs
// plus credits) buffers on a lagging receiver instead of closing it.
func TestCtlScreenLaggingReceiverHoldsAPipelinedWindow(t *testing.T) {
	p := newCtlScreenPair(t)
	_, h := openCtlScreens(t, p, 1)
	const n = 300
	for i := 0; i < n; i++ {
		p.host.deliverCtlScreen(1, []byte{byte(i)}, 64)
	}
	buf := make([]byte, 1)
	for i := 0; i < n; i++ {
		if _, err := io.ReadFull(h, buf); err != nil || buf[0] != byte(i) {
			t.Fatalf("record %d: %v %v (receiver closed on a pipelined window)", i, buf, err)
		}
	}
}
