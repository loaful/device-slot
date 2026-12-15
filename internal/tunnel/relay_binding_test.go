package tunnel

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

// relayBindingFixture is one signed lend ticket and both ends' keys.
type relayBindingFixture struct {
	tk        *Ticket
	hostPriv  ed25519.PrivateKey
	hostEph   *ecdh.PrivateKey
	callerEph *ecdh.PrivateKey
	now       time.Time
}

func newRelayBindingFixture(t *testing.T) relayBindingFixture {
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
	sum := sha256.Sum256([]byte("relay-binding"))
	tk := &Ticket{
		Platform: PlatformAndroid, DeviceKind: DeviceKindPhysical,
		LeaseID: "sl-bind-1", Slot: "USB-BIND-1", Serial: "USB-BIND-1", Fence: 9,
		HostID: "mac-bind", Executor: "lend", TrustMode: "lend",
		HostPubKey: hostPub, HostEphPubKey: hostEph.PublicKey().Bytes(), CallerPubKey: callerEph.PublicKey().Bytes(),
		CallerLabel: UnverifiedDisklessLabel, Diskless: true, GrantDigest: sum[:],
		Capabilities: Capabilities{Profile: ProfileFull, NonRenewable: true},
		IssuedAtUnix: now.Unix(), ExpiresAtUnix: now.Add(2 * time.Minute).Unix(),
	}
	if err := SignTicket(tk, hostPriv); err != nil {
		t.Fatal(err)
	}
	return relayBindingFixture{tk: tk, hostPriv: hostPriv, hostEph: hostEph, callerEph: callerEph, now: now}
}

type relaySide struct {
	tk      *Ticket
	route   string
	channel string
}

// handshakeRelay runs both relay handshake ends over one pipe.
func handshakeRelay(t *testing.T, f relayBindingFixture, caller, host relaySide) (callerErr, hostErr error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, h := net.Pipe()
	defer c.Close()
	defer h.Close()
	hostDone := make(chan error, 1)
	go func() {
		enc, err := HandshakeHostConn(ctx, h, HostAuth{Ticket: host.tk, HostPriv: f.hostPriv, HostEphPriv: f.hostEph, Route: host.route}, host.channel, 0)
		if enc != nil {
			_ = enc.Close()
		}
		if err != nil {
			_ = h.Close()
		}
		hostDone <- err
	}()
	enc, err := HandshakeCallerConn(ctx, c, caller.tk, CallerAuth{ExpectedHostPub: f.tk.HostPubKey, DisklessX25519Priv: f.callerEph, Route: caller.route}, caller.channel, 0, f.now)
	if enc != nil {
		_ = enc.Close()
	}
	if err != nil {
		_ = c.Close()
	}
	return err, <-hostDone
}

// v0.9.0 spec §5 / S1: the relay transcript binds the ticket, route, lane,
// attempt and generation; any mismatch fails closed on both ends.
func TestRelayHandshakeBindsTicketRouteLaneAndAttempt(t *testing.T) {
	f := newRelayBindingFixture(t)
	base := relaySide{tk: f.tk, route: "route-a", channel: ChannelData}
	if cerr, herr := handshakeRelay(t, f, base, base); cerr != nil || herr != nil {
		t.Fatalf("matching handshake: caller=%v host=%v", cerr, herr)
	}

	// A validly signed ticket for the same lease that differs from the one
	// the Host serves: only the transcript's ticket digest tells them apart.
	tampered := *f.tk
	tampered.Capabilities.AllowForward = true
	if err := SignTicket(&tampered, f.hostPriv); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name         string
		caller, host relaySide
	}{
		{"other_route", relaySide{f.tk, "route-b", ChannelData}, base},
		{"other_lane", relaySide{f.tk, "route-a", ChannelCtl}, base},
		{"other_attempt", relaySide{f.tk, "route-a", "d2"}, base},
		{"other_screen_generation", relaySide{f.tk, "route-a", RelayScreenChannelName(2)}, relaySide{f.tk, "route-a", RelayScreenChannelName(1)}},
		{"tampered_ticket", relaySide{&tampered, "route-a", ChannelData}, base},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cerr, herr := handshakeRelay(t, f, tc.caller, tc.host)
			if cerr == nil || herr == nil {
				t.Fatalf("mismatched handshake completed: caller=%v host=%v", cerr, herr)
			}
			if !isBindingCode(cerr) && !isBindingCode(herr) {
				t.Fatalf("no end reported a binding failure: caller=%v host=%v", cerr, herr)
			}
		})
	}
}

func isBindingCode(err error) bool {
	switch envelope.As(err).Code {
	case envelope.CodeApprovalBindingFailed, envelope.CodeTicketInvalid, envelope.CodeFenceMismatch:
		return true
	}
	return false
}

// A recorded Caller handshake replayed to a fresh Host never completes: the
// Host's new ephemeral key changes the transcript the replayed confirmation
// would have to match.
func TestRelayHandshakeReplayFailsClosed(t *testing.T) {
	f := newRelayBindingFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// Session 1, recorded at the frame layer.
	c1, mid1 := net.Pipe()
	mid2, h1 := net.Pipe()
	var recorded [][]byte
	go func() {
		fc, fh := newNetFrameConn(mid1), newNetFrameConn(mid2)
		go func() {
			for {
				m, err := fh.ReadMessage(ctx)
				if err != nil {
					return
				}
				_ = fc.WriteMessage(ctx, m)
			}
		}()
		for {
			m, err := fc.ReadMessage(ctx)
			if err != nil {
				return
			}
			recorded = append(recorded, append([]byte(nil), m...))
			_ = fh.WriteMessage(ctx, m)
		}
	}()
	hostDone := make(chan error, 1)
	go func() {
		enc, err := HandshakeHostConn(ctx, h1, HostAuth{Ticket: f.tk, HostPriv: f.hostPriv, HostEphPriv: f.hostEph}, ChannelData, 0)
		if enc != nil {
			_ = enc.Close()
		}
		hostDone <- err
	}()
	enc, err := HandshakeCallerConn(ctx, c1, f.tk, CallerAuth{ExpectedHostPub: f.tk.HostPubKey, DisklessX25519Priv: f.callerEph}, ChannelData, 0, f.now)
	if err != nil {
		t.Fatal(err)
	}
	_ = enc.Close()
	if herr := <-hostDone; herr != nil {
		t.Fatal(herr)
	}
	_ = c1.Close()
	_ = h1.Close()
	if len(recorded) < 2 {
		t.Fatalf("recorded %d caller handshake messages, want hello + confirm", len(recorded))
	}

	// Session 2: the attacker replays the recorded Caller messages.
	a, h2 := net.Pipe()
	defer a.Close()
	defer h2.Close()
	host2 := make(chan error, 1)
	go func() {
		enc, err := HandshakeHostConn(ctx, h2, HostAuth{Ticket: f.tk, HostPriv: f.hostPriv, HostEphPriv: f.hostEph}, ChannelData, 0)
		if enc != nil {
			_ = enc.Close()
		}
		host2 <- err
	}()
	fa := newNetFrameConn(a)
	if err := fa.WriteMessage(ctx, recorded[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := fa.ReadMessage(ctx); err != nil { // the fresh server hello
		t.Fatal(err)
	}
	_ = fa.WriteMessage(ctx, recorded[1])
	if herr := <-host2; !isBindingCode(herr) {
		t.Fatalf("host accepted a replayed handshake: %v", herr)
	}
}

// A peer speaking the previous frame version is refused before any key is
// derived (mixed protocol versions, S1).
func TestRelayHandshakeRefusesPreviousFrameVersion(t *testing.T) {
	f := newRelayBindingFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	a, h := net.Pipe()
	defer a.Close()
	defer h.Close()
	hostDone := make(chan error, 1)
	go func() {
		_, err := HandshakeHostConn(ctx, h, HostAuth{Ticket: f.tk, HostPriv: f.hostPriv, HostEphPriv: f.hostEph}, ChannelData, 0)
		hostDone <- err
	}()
	eph, _ := GenerateX25519Keypair()
	hello, _ := json.Marshal(wsClientHello{
		Version: FrameVersion - 1, LeaseID: f.tk.LeaseID, Fence: f.tk.Fence, Channel: ChannelData,
		CallerEphPub: eph.PublicKey().Bytes(), CallerNonce: make([]byte, 32), ClientProof: make([]byte, 32),
	})
	if err := newNetFrameConn(a).WriteMessage(ctx, hello); err != nil {
		t.Fatal(err)
	}
	if herr := <-hostDone; herr == nil {
		t.Fatal("host accepted a previous-version client hello")
	}
}
