package p2p

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"net"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/tunnel"
)

// TestQUICDataMuxRejectsWrongParityStreamID verifies G3-A1: a remote peer that
// sends a substream header with the local side's stream-ID parity (which would
// collide with locally opened substream IDs and cause AES-GCM key/nonce reuse)
// is rejected fail-closed before deriving any substream keys.
func TestQUICDataMuxRejectsWrongParityStreamID(t *testing.T) {
	cPub, cPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hPub, hPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	srvTLS, err := lend.DirectServerTLSConfig(hPriv, cPub, now)
	if err != nil {
		t.Fatal(err)
	}
	cliTLS, err := lend.DirectClientTLSConfig(cPriv, hPub, now)
	if err != nil {
		t.Fatal(err)
	}

	srvUDP, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer srvUDP.Close()
	cliUDP, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer cliUDP.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	srvTr := &quic.Transport{Conn: srvUDP}
	defer srvTr.Close()
	ln, err := srvTr.Listen(srvTLS, buildQUICConfig(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	srvConnCh := make(chan *quic.Conn, 1)
	go func() {
		c, aerr := ln.Accept(ctx)
		if aerr == nil {
			srvConnCh <- c
		}
	}()

	cliTr := &quic.Transport{Conn: cliUDP}
	defer cliTr.Close()
	cliConn, err := cliTr.Dial(ctx, srvUDP.LocalAddr(), cliTLS, buildQUICConfig(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer cliConn.CloseWithError(0, "done")
	srvConn := <-srvConnCh
	defer srvConn.CloseWithError(0, "done")

	// Construct a minimal dummy handshaked dataEnc via net.Pipe just so
	// newQUICDataMux has a non-nil anchor (AcceptStream rejects wrong parity
	// BEFORE calling dataEnc.DeriveSubstream).
	p1, p2 := net.Pipe()
	defer p1.Close()
	defer p2.Close()
	hEph, err := tunnel.GenerateX25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	cDataPriv, err := tunnel.GenerateX25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	tk := &tunnel.Ticket{
		Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical,
		CallerIDPub: make([]byte, 32), PathPolicy: "relay",
		Version:       tunnel.TicketVersion,
		LeaseID:       "sl-parity-1",
		HostID:        "host-parity-1",
		Slot:          "USB-1",
		Serial:        "USB-1",
		CallerLabel:   tunnel.UnverifiedRemoteCallerLabel,
		Executor:      "lend",
		TrustMode:     "shared_uid",
		Capabilities:  tunnel.Capabilities{Profile: "full", DenyDevTools: true, NonRenewable: true, AllowScreen: true, AllowScreenInput: true},
		Fence:         1,
		CallerPubKey:  cDataPriv.PublicKey().Bytes(),
		HostPubKey:    hPub,
		HostEphPubKey: hEph.PublicKey().Bytes(),
		RightsVersion: lend.RightsVersion,
		Rights:        "debug",
		Diskless:      true,
		GrantDigest:   make([]byte, 32),
		IssuedAtUnix:  now.Unix(),
		ExpiresAtUnix: now.Add(time.Minute).Unix(),
	}
	if err := tunnel.SignTicket(tk, hPriv); err != nil {
		t.Fatal(err)
	}
	hEncCh := make(chan *tunnel.EncryptedConn, 1)
	go func() {
		ec, herr := tunnel.HandshakeHostConn(ctx, p2, tunnel.HostAuth{
			Ticket:      tk,
			HostPriv:    hPriv,
			HostEphPriv: hEph,
		}, "direct-data/1", 0)
		if herr == nil {
			hEncCh <- ec
		}
	}()
	cEnc, err := tunnel.HandshakeCallerConn(ctx, p1, tk, tunnel.CallerAuth{
		ExpectedHostPub:    hPub,
		DisklessX25519Priv: cDataPriv,
	}, "direct-data/1", 0, now)
	if err != nil {
		t.Fatal(err)
	}
	defer cEnc.Close()
	hEnc := <-hEncCh
	defer hEnc.Close()

	hostMux := newQUICDataMux(srvConn, hEnc, false, 0)
	defer hostMux.Close()

	// Caller maliciously opens a stream claiming odd ID=3 (Host's parity!).
	st, err := cliConn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var hdr [5]byte
	hdr[0] = laneTagStream
	binary.BigEndian.PutUint32(hdr[1:5], 3) // odd => forbidden for caller!
	if _, err := st.Write(hdr[:]); err != nil {
		t.Fatal(err)
	}
	_, err = hostMux.AcceptStream(ctx)
	if err == nil || envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
		t.Fatalf("AcceptStream(odd ID from caller) = %v, want approval_binding_failed", err)
	}
}
