// Package leasetest joins both sides of one lease in a test: over a wire in
// memory, over the lease's room at a broker, or over both.
package leasetest

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	mathrand "math/rand/v2"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/leaseconn"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/relayproto"
	"github.com/loaful/device-slot/internal/roomroute"
	"github.com/loaful/device-slot/internal/route"
	"github.com/loaful/device-slot/internal/tunnel"
)

// Lease is what both sides hold after a Grant.
type Lease struct {
	Ticket             *tunnel.Ticket
	HostKey, CallerKey ed25519.PrivateKey
	Secret             []byte
}

// NewLease makes a signed lease of an Android phone with debug rights. edit
// changes the ticket before it is signed.
func NewLease(t testing.TB, edit func(*tunnel.Ticket)) *Lease {
	t.Helper()
	_, hostKey, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	callerPub, callerKey, err := tunnel.GenerateEd25519Keypair()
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
	digest := sha256.Sum256([]byte("leasetest"))
	now := time.Now()
	tk := &tunnel.Ticket{
		Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical,
		LeaseID: "sl-lease-test", HostID: "host-test", Slot: "USB-LEND-1", Serial: "USB-LEND-1", Fence: 9,
		Diskless: true, CallerLabel: tunnel.UnverifiedRemoteCallerLabel, Executor: "lend", TrustMode: "shared_uid",
		RightsVersion: tunnel.LendRightsVersion, Rights: tunnel.LendRightsDebug, PathPolicy: "auto",
		Capabilities: tunnel.Capabilities{Profile: tunnel.ProfileFull, DenyDevTools: true, NonRenewable: true, AllowScreen: true, AllowScreenInput: true},
		CallerIDPub:  callerPub, CallerPubKey: callerEph.PublicKey().Bytes(), HostEphPubKey: hostEph.PublicKey().Bytes(),
		GrantDigest: digest[:], IssuedAtUnix: now.Unix() - 1, ExpiresAtUnix: now.Add(10 * time.Minute).Unix(), TransportID: 1,
	}
	if edit != nil {
		edit(tk)
	}
	if err := tunnel.SignTicket(tk, hostKey); err != nil {
		t.Fatal(err)
	}
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	return &Lease{Ticket: tk, HostKey: hostKey, CallerKey: callerKey, Secret: secret}
}

// Open is a lend.LeaseOpener with the production wiring of internal/cli: UDP
// routes and the lease's room at cfg.Broker.
func Open(cfg lend.LeaseConfig) (lend.Lease, error) {
	room, err := roomroute.New(cfg.Broker, relayproto.NewRoomTransport(nil, nil), cfg.Secret, cfg.Caller)
	if err != nil {
		return nil, err
	}
	c, err := leaseconn.New(leaseconn.Config{LeaseConfig: cfg, Room: room})
	if err != nil {
		return nil, err
	}
	return c, nil
}

// Options say what carries the lease: a wire in memory without a broker.
type Options struct {
	Wire   *Wire
	Broker string
	Relay  *Relay                  // the broker of Relay instead, each side over its own link
	Edit   func(*leaseconn.Config) // each side, before it starts
}

// Connect joins both sides of l and closes them when the test ends.
func (l *Lease) Connect(t testing.TB, o Options) (caller, host *leaseconn.Conn) {
	t.Helper()
	mode := lend.TransportAuto
	switch {
	case o.Broker == "" && o.Relay == nil:
		mode = lend.TransportDirect
		if o.Wire == nil {
			o.Wire = NewWire(tunnel.PathDirectLAN)
		}
	case o.Wire == nil:
		mode = lend.TransportRelay
	}
	side := func(isCaller bool, key ed25519.PrivateKey) *leaseconn.Conn {
		cfg := leaseconn.Config{Room: noRoom{}, LeaseConfig: lend.LeaseConfig{
			Caller: isCaller, Transport: mode, Key: key, Secret: l.Secret, LeaseTerms: lend.LeaseTerms{Ticket: l.Ticket},
		}}
		if o.Relay != nil {
			link := &o.Relay.Host
			if isCaller {
				link = &o.Relay.Caller
			}
			cfg.Room = link.Room(t, l.Secret, isCaller)
		} else if o.Broker != "" {
			room, err := roomroute.New(o.Broker, relayproto.NewRoomTransport(nil, nil), l.Secret, isCaller)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Room = room
		}
		if o.Edit != nil {
			o.Edit(&cfg)
		}
		c, err := leaseconn.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	caller, host = side(true, l.CallerKey), side(false, l.HostKey)
	for i, c := range []*leaseconn.Conn{caller, host} {
		if o.Wire != nil {
			if err := c.AddRoute(o.Wire.ends[i]); err != nil {
				t.Fatal(err)
			}
		} else {
			c.UseRoom()
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- host.Handshake(ctx) }()
	callerErr := caller.Handshake(ctx)
	if hostErr := <-done; callerErr != nil || hostErr != nil {
		t.Fatalf("handshake: caller %v, host %v", callerErr, hostErr)
	}
	return caller, host
}

type noRoom struct{}

func (noRoom) Dial(*route.Selector, route.Class, uint64, func(route.Class, []byte)) route.Dialing {
	return route.Dialing{Cancel: func() {}}
}

// Wire is a UDP path between the two sides. Its limits may change at any time.
type Wire struct {
	Delay atomic.Int64 // one way
	Loss  atomic.Int64 // percent
	Rate  atomic.Int64 // bytes a second each way, 0 unlimited
	Cut   atomic.Bool  // loses everything, silently

	path tunnel.PathKind
	ends [2]*wireEnd
}

type wireEnd struct {
	w    *Wire
	peer *wireEnd
	in   chan []byte
	done chan struct{}
	once sync.Once

	mu   sync.Mutex
	free time.Time // when the bytes sent so far have left
}

// maxQueue is what a wire with a rate buffers before it drops.
const maxQueue = 200 * time.Millisecond

func NewWire(path tunnel.PathKind) *Wire {
	w := &Wire{path: path}
	w.Delay.Store(int64(time.Millisecond))
	for i := range w.ends {
		w.ends[i] = &wireEnd{w: w, in: make(chan []byte, 8192), done: make(chan struct{})}
	}
	w.ends[0].peer, w.ends[1].peer = w.ends[1], w.ends[0]
	return w
}

func (e *wireEnd) Path() tunnel.PathKind { return e.w.path }

func (e *wireEnd) Send(b []byte) error {
	if e.w.Cut.Load() || mathrand.Int64N(100) < e.w.Loss.Load() {
		return nil
	}
	wait := time.Duration(e.w.Delay.Load())
	if rate := e.w.Rate.Load(); rate > 0 {
		e.mu.Lock()
		now := time.Now()
		if e.free.Before(now) {
			e.free = now
		}
		if e.free.Sub(now) > maxQueue {
			e.mu.Unlock()
			return nil
		}
		e.free = e.free.Add(time.Duration(len(b)) * time.Second / time.Duration(rate))
		wait += e.free.Sub(now)
		e.mu.Unlock()
	}
	b = bytes.Clone(b)
	time.AfterFunc(wait, func() {
		select {
		case e.peer.in <- b:
		default:
		}
	})
	return nil
}

// The wire has one way, which neither side can leave.
func (e *wireEnd) Ask(b []byte) error                 { return e.Send(b) }
func (e *wireEnd) Answer(_ route.Way, b []byte) error { return e.Send(b) }
func (e *wireEnd) Settle(route.Way) bool              { return true }
func (e *wireEnd) Seek()                              {}
func (e *wireEnd) Rebind() bool                       { return false }
func (e *wireEnd) Adopt(lend.UDPRoute) bool           { return false }

func (e *wireEnd) Read(b []byte) (int, route.Way, error) {
	select {
	case p := <-e.in:
		return copy(b, p), nil, nil
	case <-e.done:
		return 0, nil, net.ErrClosed
	}
}

func (e *wireEnd) Close() error {
	e.once.Do(func() { close(e.done) })
	return nil
}
