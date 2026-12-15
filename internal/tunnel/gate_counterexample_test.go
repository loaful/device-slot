package tunnel

// Guard-removal counterexamples for the EncryptedConn live gates (v0.9.0
// spec §5, §13). Each test is the witness for exactly one gate: with that
// gate removed (internal/archtest TestGateMutationsAreKilled, opt-in), the
// test must fail, by delivering a post-revoke byte, admitting a post-revoke
// substream, decrypting post-revoke ciphertext, or blocking on the wire
// after revocation instead of failing closed.
//
// Revocation timing is modelled by the events a real concurrent Stop can
// race with (message arrival, AEAD Open), never by counting gate calls.

import (
	"bytes"
	"context"
	"crypto/cipher"
	"crypto/rand"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

// ceGate is one side's live gate. Revocation arrives either as a fence
// failure (Owner Stop, takeover) or as a deadline failure (lease expiry),
// so each gate site's two checks have their own stimulus.
type ceGate struct {
	revoked     atomic.Bool
	viaDeadline bool
}

func (g *ceGate) fence(string, uint64) error {
	if g.revoked.Load() && !g.viaDeadline {
		return envelope.New(envelope.CodePreempted, "revoked")
	}
	return nil
}

func (g *ceGate) deadline() error {
	if g.revoked.Load() && g.viaDeadline {
		return envelope.New(envelope.CodeLeaseExpired, "expired")
	}
	return nil
}

// ceRevocations runs a counterexample once per revocation kind, as subtests
// "fence" and "deadline" (the mutation table removes each check alone).
func ceRevocations(t *testing.T, body func(t *testing.T, newPair func(*testing.T) *cePair)) {
	for _, kind := range []string{"fence", "deadline"} {
		viaDeadline := kind == "deadline"
		t.Run(kind, func(t *testing.T) {
			body(t, func(t *testing.T) *cePair { return newCEPair(t, viaDeadline) })
		})
	}
}

// ceFrameConn wraps a frameConn and can revoke a gate the moment a message
// arrives (before the receiver's pre-Open check), counting wire reads.
type ceFrameConn struct {
	frameConn
	onArrival func()
	reads     atomic.Int64
}

func (c *ceFrameConn) ReadMessage(ctx context.Context) ([]byte, error) {
	c.reads.Add(1)
	b, err := c.frameConn.ReadMessage(ctx)
	if err == nil && c.onArrival != nil {
		c.onArrival()
	}
	return b, err
}

// ceAEAD wraps the receive AEAD: it counts Open calls and can revoke a gate
// while a record is being decrypted (after pre-Open, before delivery).
type ceAEAD struct {
	cipher.AEAD
	opens  atomic.Int64
	onOpen func()
}

func (a *ceAEAD) Open(dst, nonce, ciphertext, ad []byte) ([]byte, error) {
	a.opens.Add(1)
	out, err := a.AEAD.Open(dst, nonce, ciphertext, ad)
	if a.onOpen != nil {
		a.onOpen()
	}
	return out, err
}

type cePair struct {
	a, b     *EncryptedConn
	ga, gb   *ceGate
	bFC      *ceFrameConn
	bAEAD    *ceAEAD
	aRaw     net.Conn
	bRaw     net.Conn
	closeAll func()
}

// newCEPair builds two EncryptedConns over an in-memory pipe with matched
// keys and independent gates (a = sender, b = receiver).
func newCEPair(t *testing.T, viaDeadline bool) *cePair {
	t.Helper()
	k1, k2 := make([]byte, 32), make([]byte, 32)
	_, _ = rand.Read(k1)
	_, _ = rand.Read(k2)
	aRaw, bRaw := net.Pipe()
	p := &cePair{ga: &ceGate{viaDeadline: viaDeadline}, gb: &ceGate{viaDeadline: viaDeadline}, aRaw: aRaw, bRaw: bRaw}
	var err error
	p.a, err = newEncryptedConn(newNetFrameConn(aRaw), "sl-ce", 1, 0, k1, k2, p.ga.fence, p.ga.deadline)
	if err != nil {
		t.Fatal(err)
	}
	p.bFC = &ceFrameConn{frameConn: newNetFrameConn(bRaw)}
	p.b, err = newEncryptedConn(p.bFC, "sl-ce", 1, 0, k2, k1, p.gb.fence, p.gb.deadline)
	if err != nil {
		t.Fatal(err)
	}
	p.bAEAD = &ceAEAD{AEAD: p.b.rxAEAD}
	p.b.rxAEAD = p.bAEAD
	p.closeAll = func() {
		_ = p.a.Close()
		_ = p.b.Close()
		_ = aRaw.Close()
		_ = bRaw.Close()
	}
	t.Cleanup(p.closeAll)
	return p
}

// readWithin runs fn in a goroutine and reports (n, err, finished).
func ceWithin(d time.Duration, fn func() (int, error)) (int, error, bool) {
	type r struct {
		n   int
		err error
	}
	ch := make(chan r, 1)
	go func() {
		n, err := fn()
		ch <- r{n, err}
	}()
	select {
	case v := <-ch:
		return v.n, v.err, true
	case <-time.After(d):
		return 0, nil, false
	}
}

// G1: writeFrameLocked pre-send gate. A revoked sender must not put a single
// byte on the wire; the receiver's own gate stays live, so without G1 the
// byte would be delivered.
func TestGateCounterexampleSendAfterRevokeDeliversNothing(t *testing.T) {
	ceRevocations(t, func(t *testing.T, newPair func(*testing.T) *cePair) {
		p := newPair(t)
		got := make(chan []byte, 1)
		go func() {
			buf := make([]byte, 16)
			n, _ := p.b.Read(buf)
			got <- append([]byte(nil), buf[:n]...)
		}()
		p.ga.revoked.Store(true)
		_, werr, done := ceWithin(500*time.Millisecond, func() (int, error) { return p.a.Write([]byte("post-revoke")) })
		select {
		case b := <-got:
			if len(b) > 0 {
				t.Fatalf("revoked sender delivered %d bytes (%q) to a live receiver", len(b), b)
			}
		case <-time.After(200 * time.Millisecond):
		}
		if done && werr == nil {
			t.Fatalf("Write on a revoked EncryptedConn succeeded")
		}
	})
}

// G2: readFrameLocked pre-Open gate. Revocation lands as the record arrives:
// the receiver must not decrypt it (no AEAD Open on post-revoke ciphertext)
// and must deliver nothing.
func TestGateCounterexampleNoDecryptAfterRevokeAtArrival(t *testing.T) {
	ceRevocations(t, func(t *testing.T, newPair func(*testing.T) *cePair) {
		p := newPair(t)
		p.bFC.onArrival = func() { p.gb.revoked.Store(true) }
		go func() { _, _ = p.a.Write([]byte("arrives-after-revoke")) }()
		buf := make([]byte, 64)
		n, err, done := ceWithin(2*time.Second, func() (int, error) { return p.b.Read(buf) })
		if !done {
			t.Fatal("Read did not return")
		}
		if n > 0 || err == nil {
			t.Fatalf("delivered %d bytes (%q, err=%v) after revocation at arrival", n, buf[:n], err)
		}
		if o := p.bAEAD.opens.Load(); o != 0 {
			t.Fatalf("AEAD Open ran %d times on ciphertext that arrived after revocation", o)
		}
	})
}

// G3: ReadRecord loop-top gate. A revoked receiver with a silent peer must
// fail closed at once instead of blocking on the wire.
func TestGateCounterexampleReadRecordRevokedFailsWithoutWireRead(t *testing.T) {
	ceRevocations(t, func(t *testing.T, newPair func(*testing.T) *cePair) {
		p := newPair(t)
		p.gb.revoked.Store(true)
		_, err, done := ceWithin(300*time.Millisecond, func() (int, error) {
			_, err := p.b.ReadRecord(1 << 20)
			return 0, err
		})
		if !done {
			t.Fatal("ReadRecord on a revoked conn blocked on the wire instead of failing closed")
		}
		if err == nil {
			t.Fatal("ReadRecord on a revoked conn returned a record")
		}
		if r := p.bFC.reads.Load(); r != 0 {
			t.Fatalf("revoked ReadRecord read %d messages from the wire", r)
		}
	})
}

// G4: ReadRecord post-decrypt gate. Revocation lands during AEAD Open: the
// plaintext must not be returned.
func TestGateCounterexampleReadRecordRevokeDuringDecryptDeliversNothing(t *testing.T) {
	ceRevocations(t, func(t *testing.T, newPair func(*testing.T) *cePair) {
		p := newPair(t)
		p.bAEAD.onOpen = func() { p.gb.revoked.Store(true) }
		go func() { _ = p.a.WriteRecord([]byte("record-revoked-mid-open")) }()
		var rec []byte
		_, err, done := ceWithin(2*time.Second, func() (int, error) {
			var err error
			rec, err = p.b.ReadRecord(1 << 20)
			return len(rec), err
		})
		if !done {
			t.Fatal("ReadRecord did not return")
		}
		if err == nil || len(rec) > 0 {
			t.Fatalf("ReadRecord delivered %q (err=%v) after revocation during decrypt", rec, err)
		}
	})
}

// G5: Read loop-top gate. (a) Already-decrypted bytes buffered in rxBuf must
// not drain after revocation; (b) a revoked receiver with a silent peer must
// fail closed at once instead of blocking on the wire.
func TestGateCounterexampleReadRevokedDrainsNothingAndNeverBlocks(t *testing.T) {
	ceRevocations(t, func(t *testing.T, newPair func(*testing.T) *cePair) {
		t.Run("rxbuf", func(t *testing.T) {
			p := newPair(t)
			go func() { _, _ = p.a.Write([]byte("0123456789")) }()
			one := make([]byte, 1)
			if n, err := p.b.Read(one); n != 1 || err != nil {
				t.Fatalf("first read = (%d, %v)", n, err)
			}
			p.gb.revoked.Store(true)
			rest := make([]byte, 16)
			n, err, done := ceWithin(300*time.Millisecond, func() (int, error) { return p.b.Read(rest) })
			if !done || n > 0 || err == nil {
				t.Fatalf("rxBuf drained %d bytes (%q, err=%v, returned=%t) after revocation", n, rest[:n], err, done)
			}
		})
		t.Run("silent_peer", func(t *testing.T) {
			p := newPair(t)
			p.gb.revoked.Store(true)
			buf := make([]byte, 16)
			_, err, done := ceWithin(300*time.Millisecond, func() (int, error) { return p.b.Read(buf) })
			if !done || err == nil {
				t.Fatalf("revoked Read blocked or succeeded (returned=%t err=%v)", done, err)
			}
		})
	})
}

// G6: Read post-decrypt gate. Revocation lands during AEAD Open: no plaintext
// byte may reach the caller.
func TestGateCounterexampleReadRevokeDuringDecryptDeliversNothing(t *testing.T) {
	ceRevocations(t, func(t *testing.T, newPair func(*testing.T) *cePair) {
		p := newPair(t)
		p.bAEAD.onOpen = func() { p.gb.revoked.Store(true) }
		go func() { _, _ = p.a.Write([]byte("bytes-revoked-mid-open")) }()
		buf := make([]byte, 64)
		n, err, done := ceWithin(2*time.Second, func() (int, error) { return p.b.Read(buf) })
		if !done {
			t.Fatal("Read did not return")
		}
		if n > 0 || err == nil {
			t.Fatalf("delivered %d bytes (%q, err=%v) after revocation during decrypt", n, buf[:n], err)
		}
	})
}

// G7: DeriveSubstream pre-derive gate. A revoked parent must not admit a new
// substream.
func TestGateCounterexampleNoSubstreamAdmittedAfterRevoke(t *testing.T) {
	ceRevocations(t, func(t *testing.T, newPair func(*testing.T) *cePair) {
		p := newPair(t)
		p.a.substreamMaster = bytes.Repeat([]byte{7}, 32)
		p.ga.revoked.Store(true)
		x, y := net.Pipe()
		defer x.Close()
		defer y.Close()
		sub, err := p.a.DeriveNamedSubstream(x, 2, "ce-domain")
		if sub != nil {
			_ = sub.Close()
		}
		if err == nil {
			t.Fatal("DeriveSubstream admitted a new substream after revocation")
		}
	})
}
