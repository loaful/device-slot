package adbbridge

// v0.9.0 spec §11: HostBridge.OpenService admits a stream before any byte
// goes upstream, so a Stop or a requester that leaves while the upstream
// dial is in flight produces zero upstream writes (no transport selection,
// no service string), never an abandoned command on the device.

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
)

// writeAttemptConn counts every Write attempt, whether or not the socket is
// already closed, so a racing close cannot hide an attempted upstream write.
type writeAttemptConn struct {
	net.Conn
	attempts *atomic.Int64
}

func (c *writeAttemptConn) Write(p []byte) (int, error) {
	c.attempts.Add(1)
	return c.Conn.Write(p)
}

// heldDialer dials the fake upstream only after release is closed, ignoring
// ctx (a dial that completes after the Stop), and counts upstream writes.
func heldDialer(t *testing.T, up *fakeUpstreamADB, dialing chan<- struct{}, release <-chan struct{}, attempts *atomic.Int64) UpstreamDialer {
	t.Helper()
	inner := up.dialer()
	return func(context.Context) (net.Conn, error) {
		dialing <- struct{}{}
		<-release
		c, err := inner(context.Background())
		if err != nil {
			return nil, err
		}
		return &writeAttemptConn{Conn: c, attempts: attempts}, nil
	}
}

func newAdmissionBridge(t *testing.T, dial UpstreamDialer) *HostBridge {
	t.Helper()
	now := time.Now()
	b, err := New(Config{
		Meta: LeaseMeta{
			LeaseID:   "sl-adm1",
			Slot:      "FAKEADM",
			Serial:    "FAKEADM",
			Fence:     3,
			Profile:   adbproto.ProfileFull,
			ExpiresAt: now.Add(5 * time.Minute),
		},
		Policy:             adbproto.FullPolicy(),
		DialUpstream:       dial,
		RevSocketRoot:      shortTempDir(t),
		DisableExpiryTimer: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

func TestOpenServiceStopMidDialSendsNothingUpstream(t *testing.T) {
	up := startFakeUpstreamADB(t, "FAKEADM")
	var attempts atomic.Int64
	dialing, release := make(chan struct{}, 1), make(chan struct{})
	b := newAdmissionBridge(t, heldDialer(t, up, dialing, release, &attempts))

	openErr := make(chan error, 1)
	go func() {
		s, err := b.OpenService(context.Background(), "shell:echo abandoned")
		if s != nil {
			_ = s.Close()
		}
		openErr <- err
	}()
	<-dialing
	revoked := make(chan error, 1)
	go func() { revoked <- b.Revoke("") }()
	select {
	case <-b.Done(): // Stop sealed the bridge while the dial is in flight
	case <-time.After(2 * time.Second):
		t.Fatal("Revoke never sealed the bridge")
	}
	close(release)

	if err := <-openErr; err == nil {
		t.Fatal("OpenService succeeded after Revoke sealed the bridge mid-dial")
	}
	if err := <-revoked; err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if n := attempts.Load(); n != 0 {
		t.Fatalf("%d upstream write attempts after Revoke landed mid-dial, want 0", n)
	}
	up.mu.Lock()
	defer up.mu.Unlock()
	if len(up.openServices) != 0 {
		t.Fatalf("upstream saw service opens %q after Revoke, want none", up.openServices)
	}
}

func TestOpenServiceRequesterGoneMidDialSendsNothingUpstream(t *testing.T) {
	up := startFakeUpstreamADB(t, "FAKEADM")
	var attempts atomic.Int64
	dialing, release := make(chan struct{}, 1), make(chan struct{})
	b := newAdmissionBridge(t, heldDialer(t, up, dialing, release, &attempts))

	ctx, cancel := context.WithCancel(context.Background())
	openErr := make(chan error, 1)
	go func() {
		s, err := b.OpenService(ctx, "shell:echo abandoned")
		if s != nil {
			_ = s.Close()
		}
		openErr <- err
	}()
	<-dialing
	cancel() // the requesting client disconnected
	close(release)

	if err := <-openErr; err == nil {
		t.Fatal("OpenService succeeded after its requester went away mid-dial")
	}
	if n := attempts.Load(); n != 0 {
		t.Fatalf("%d upstream write attempts after the requester left mid-dial, want 0", n)
	}

	// The bridge itself stays live: the next open goes through.
	go func() { <-dialing }()
	s, err := newAdmissionBridgeOpen(b)
	if err != nil {
		t.Fatalf("next open after an abandoned one: %v", err)
	}
	_ = s.Close()
}

func newAdmissionBridgeOpen(b *HostBridge) (interface{ Close() error }, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return b.OpenService(ctx, "shell:echo ok")
}
