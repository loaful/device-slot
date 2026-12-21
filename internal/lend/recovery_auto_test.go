package lend

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/sha256"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/tunnel"
)

type blockingProvider struct{}

func (blockingProvider) EstablishCaller(ctx context.Context, _ DirectAttemptParams) (*DirectResult, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (blockingProvider) EstablishHost(ctx context.Context, _ DirectAttemptParams, _ <-chan PathCandidates) (*DirectResult, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// codex S2-13: an auto recovery holds one windowed ladder per rgen. With
// only the Host on the broker it opens at most 3 waiting sockets for one
// rgen and 6 for the nested rgen-1/rgen case, never one window per path.
func TestAutoRecoveryHoldsOneWindowedLadderPerRGen(t *testing.T) {
	hostPub, hostPriv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	hostEph, _ := tunnel.GenerateX25519Keypair()
	callerEph, _ := tunnel.GenerateX25519Keypair()
	now := time.Now().UTC()
	sum := sha256.Sum256([]byte("auto"))
	tk := &tunnel.Ticket{
		Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical,
		LeaseID: "sl-auto-1", Slot: "USB-AUTO-1", Serial: "USB-AUTO-1", Fence: 7,
		HostID: "mac-auto", Executor: "lend", TrustMode: "lend",
		HostPubKey: hostPub, HostEphPubKey: hostEph.PublicKey().Bytes(), CallerPubKey: callerEph.PublicKey().Bytes(),
		CallerLabel: tunnel.UnverifiedDisklessLabel, Diskless: true, GrantDigest: sum[:],
		Capabilities: tunnel.Capabilities{Profile: tunnel.ProfileFull, NonRenewable: true},
		IssuedAtUnix: now.Unix(), ExpiresAtUnix: now.Add(5 * time.Minute).Unix(),
	}
	if err := tunnel.SignTicket(tk, hostPriv); err != nil {
		t.Fatal(err)
	}
	for _, rgens := range [][]uint64{{4}, {3, 4}} {
		bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot", RendezvousTimeout: 20 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewServer(bs.Handler())
		defer func() {
			_ = bs.Close(context.Background())
			ts.Close()
		}()
		base, err := tunnel.NewBrokerDataDialer("ws"+strings.TrimPrefix(ts.URL, "http")+"/slot", nil)
		if err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		opened := map[string]bool{}
		dial := func(ctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
			c, err := base(ctx, leaseID, channel, role)
			if err == nil {
				mu.Lock()
				opened[channel] = true
				mu.Unlock()
			}
			return c, err
		}
		auth := tunnel.HostAuth{Ticket: tk, HostPriv: ed25519.PrivateKey(hostPriv), HostEphPriv: hostEph, Route: tk.LeaseID}
		ladder := tunnel.RelayRecovery{Ticket: tk, Host: &auth, Mux: tunnel.MuxConfig{DialData: dial}}
		g := &Grant{RID: "rid-auto", Ticket: tk, EffectiveTransport: TransportAuto}
		a := AutoRecovery{
			Direct: DirectRecovery{Ladder: ladder, Provider: blockingProvider{}, Params: DirectAttemptParams{Token: newGrantedPath("host", g, PurposeLend)}},
			Relay:  ladder,
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, _ = a.Dial(ctx, rgens, nil)
		cancel()
		mu.Lock()
		n := len(opened)
		names := make([]string, 0, n)
		for ch := range opened {
			names = append(names, ch)
		}
		mu.Unlock()
		if want := 3 * len(rgens); n > want || n == 0 {
			t.Fatalf("rgens %v: Host opened %d waiting sockets %v, want 1..%d", rgens, n, names, want)
		}
		_ = ecdh.X25519
	}
}
