package tunnel

import (
	"bytes"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

type pipeRaw struct {
	net.Conn
	reads *atomic.Int32
}

func (p pipeRaw) Read(b []byte) (int, error) {
	p.reads.Add(1)
	return p.Conn.Read(b)
}

func (p pipeRaw) CloseWrite() error { return p.Conn.Close() }

// fenceGuardRevocations runs body once with the fence revoked and once with
// the deadline expired, so each of the guard's two checks has its witness.
func fenceGuardRevocations(t *testing.T, body func(t *testing.T, g *FenceGuard, peer net.Conn, revoke func())) {
	for _, check := range []string{"deadline", "fence"} {
		t.Run(check, func(t *testing.T) {
			var revoked atomic.Bool
			cfg := FenceGuardConfig{LeaseID: "sl-fg", Fence: 3}
			if check == "fence" {
				cfg.CheckFence = func(string, uint64) error {
					if revoked.Load() {
						return envelope.New(envelope.CodeFenceMismatch, "revoked")
					}
					return nil
				}
			} else {
				cfg.CheckDeadline = func() error {
					if revoked.Load() {
						return envelope.New(envelope.CodeLeaseExpired, "expired")
					}
					return nil
				}
			}
			a, b := net.Pipe()
			t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
			body(t, NewFenceGuard(pipeRaw{a, new(atomic.Int32)}, cfg), b, func() { revoked.Store(true) })
		})
	}
}

// F1: a Read that starts revoked never touches the stream.
func TestFenceGuardRevokedReadLeavesTheStreamUnread(t *testing.T) {
	fenceGuardRevocations(t, func(t *testing.T, g *FenceGuard, peer net.Conn, revoke func()) {
		revoke()
		go func() { _, _ = peer.Write([]byte("queued")) }()
		time.Sleep(20 * time.Millisecond)
		done := make(chan struct{})
		var n int
		var err error
		go func() { n, err = g.Read(make([]byte, 16)); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("revoked Read blocked on the stream")
		}
		if n != 0 || err == nil {
			t.Fatalf("revoked Read = %d, %v", n, err)
		}
		if r := g.raw.(pipeRaw).reads.Load(); r != 0 {
			t.Fatalf("revoked Read read the stream %d time(s)", r)
		}
		if g.RxBytes() != 0 {
			t.Fatalf("guard counted %d received bytes", g.RxBytes())
		}
	})
}

// F2: a revocation that lands while a Read is blocked delivers nothing and
// clears what the stream returned.
func TestFenceGuardRevokeDuringReadDeliversNothing(t *testing.T) {
	fenceGuardRevocations(t, func(t *testing.T, g *FenceGuard, peer net.Conn, revoke func()) {
		buf := make([]byte, 16)
		type res struct {
			n   int
			err error
		}
		out := make(chan res, 1)
		go func() {
			n, err := g.Read(buf)
			out <- res{n, err}
		}()
		time.Sleep(20 * time.Millisecond)
		revoke()
		if _, err := peer.Write([]byte("secret")); err != nil {
			t.Fatal(err)
		}
		r := <-out
		if r.n != 0 || r.err == nil {
			t.Fatalf("Read across revocation = %d, %v", r.n, r.err)
		}
		if bytes.Contains(buf, []byte("secret")) {
			t.Fatalf("buffer kept post-revocation bytes: %q", buf)
		}
	})
}

// F3: a Write after revocation sends nothing.
func TestFenceGuardRevokedWriteSendsNothing(t *testing.T) {
	fenceGuardRevocations(t, func(t *testing.T, g *FenceGuard, peer net.Conn, revoke func()) {
		revoke()
		got := make(chan int, 1)
		go func() {
			_ = peer.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
			n, _ := peer.Read(make([]byte, 16))
			got <- n
		}()
		if n, err := g.Write([]byte("leak")); n != 0 || err == nil {
			t.Fatalf("revoked Write = %d, %v", n, err)
		}
		if n := <-got; n != 0 {
			t.Fatalf("peer received %d bytes after revocation", n)
		}
	})
}
