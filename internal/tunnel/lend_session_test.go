package tunnel_test

import (
	"context"
	"crypto/sha256"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

func TestHandshakeEnforcesSplitDeadlineMidFlight(t *testing.T) {
	hostPub, hostPriv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	callerEph, err := tunnel.GenerateX25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	hostEph, err := tunnel.GenerateX25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	baseWall := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	sum := sha256.Sum256([]byte("handshake-midflight-deadline"))
	tk := &tunnel.Ticket{
		Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical,
		Version:       1,
		LeaseID:       "sl-hs-dl-1",
		Slot:          "USB-LEND-1",
		Serial:        "USB-LEND-1",
		Fence:         1,
		HostID:        "mac-hs",
		Executor:      "lend",
		TrustMode:     "lend",
		HostPubKey:    hostPub,
		HostEphPubKey: hostEph.PublicKey().Bytes(),
		CallerPubKey:  callerEph.PublicKey().Bytes(),
		CallerLabel:   tunnel.UnverifiedDisklessLabel,
		Diskless:      true,
		GrantDigest:   sum[:],
		Capabilities:  tunnel.Capabilities{Profile: tunnel.ProfileFull, AllowForward: true, AllowReverse: true, NonRenewable: true},
		IssuedAtUnix:  baseWall.Unix(),
		ExpiresAtUnix: baseWall.Add(60 * time.Second).Unix(),
	}
	if err := tunnel.SignTicket(tk, hostPriv); err != nil {
		t.Fatal(err)
	}

	// 1. Host clock jumps past deadline while ClientHello arrives.
	t.Run("host_expires_after_client_hello", func(t *testing.T) {
		cConn, hConn := net.Pipe()
		defer cConn.Close()
		defer hConn.Close()

		var (
			clkMu    sync.Mutex
			curWall  = baseWall
			curMono  = time.Duration(0)
			jumped   atomic.Bool
			helloOut = make(chan struct{})
		)
		nowWall := func() time.Time {
			clkMu.Lock()
			defer clkMu.Unlock()
			return curWall
		}
		nowMono := func() time.Duration {
			clkMu.Lock()
			defer clkMu.Unlock()
			return curMono
		}
		hostDL := tunnel.NewDualDeadline(tk.LeaseID, baseWall.Add(60*time.Second), 60*time.Second, nowWall, nowMono)
		wrappedHost := &hookedConn{
			Conn: hConn,
			onFirstRead: func() {
				if jumped.CompareAndSwap(false, true) {
					clkMu.Lock()
					curWall = baseWall.Add(61 * time.Second)
					clkMu.Unlock()
					close(helloOut)
				}
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		var cErr, hErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			cEnc, err := tunnel.HandshakeCallerConn(ctx, cConn, tk, tunnel.CallerAuth{
				ExpectedHostPub:    hostPub,
				DisklessX25519Priv: callerEph,
			}, "mux-0", 0, baseWall)
			cErr = err
			if cEnc != nil {
				_ = cEnc.Close()
			}
			_ = cConn.Close()
		}()
		go func() {
			defer wg.Done()
			hEnc, err := tunnel.HandshakeHostConn(ctx, wrappedHost, tunnel.HostAuth{
				Ticket:        tk,
				HostPriv:      hostPriv,
				HostEphPriv:   hostEph,
				CheckDeadline: hostDL.Check,
			}, "mux-0", 0)
			hErr = err
			if hEnc != nil {
				_ = hEnc.Close()
			}
			_ = hConn.Close()
		}()
		wg.Wait()

		<-helloOut
		if hErr == nil || envelope.As(hErr).Code != envelope.CodeLeaseExpired {
			t.Fatalf("host mid-handshake expiry = %v, want lease_expired", hErr)
		}
		if cErr == nil {
			t.Fatalf("caller handshake unexpectedly succeeded after host expired")
		}
	})

	// 2. Caller monotonic clock advances past TTL while waiting for ServerHello
	// (host stays valid and sends ServerHello; caller MUST refuse it before
	// sending ClientConfirm).
	t.Run("caller_expires_while_waiting_for_server_hello", func(t *testing.T) {
		cConn, hConn := net.Pipe()
		defer cConn.Close()
		defer hConn.Close()

		var (
			clkMu     sync.Mutex
			curWall   = baseWall
			curMono   = time.Duration(0)
			jumped    atomic.Bool
			srvArrivd = make(chan struct{})
		)
		nowWall := func() time.Time {
			clkMu.Lock()
			defer clkMu.Unlock()
			return curWall
		}
		nowMono := func() time.Duration {
			clkMu.Lock()
			defer clkMu.Unlock()
			return curMono
		}
		callerDL := tunnel.NewDualDeadline(tk.LeaseID, baseWall.Add(60*time.Second), 60*time.Second, nowWall, nowMono)
		wrappedCaller := &hookedConn{
			Conn: cConn,
			onFirstRead: func() {
				if jumped.CompareAndSwap(false, true) {
					clkMu.Lock()
					curWall = baseWall.Add(-5 * time.Minute) // wall stepped back!
					curMono = 61 * time.Second               // monotonic crossed TTL!
					clkMu.Unlock()
					close(srvArrivd)
				}
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		var cErr, hErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			cEnc, err := tunnel.HandshakeCallerConn(ctx, wrappedCaller, tk, tunnel.CallerAuth{
				ExpectedHostPub:    hostPub,
				DisklessX25519Priv: callerEph,
				CheckDeadline:      callerDL.Check,
			}, "mux-0", 0, baseWall)
			cErr = err
			if cEnc != nil {
				_ = cEnc.Close()
			}
			_ = cConn.Close()
		}()
		go func() {
			defer wg.Done()
			hEnc, err := tunnel.HandshakeHostConn(ctx, hConn, tunnel.HostAuth{
				Ticket:      tk,
				HostPriv:    hostPriv,
				HostEphPriv: hostEph,
			}, "mux-0", 0)
			hErr = err
			if hEnc != nil {
				_ = hEnc.Close()
			}
			_ = hConn.Close()
		}()
		wg.Wait()

		<-srvArrivd
		if cErr == nil || envelope.As(cErr).Code != envelope.CodeLeaseExpired {
			t.Fatalf("caller mid-handshake monotonic expiry = %v, want lease_expired", cErr)
		}
		if hErr == nil {
			t.Fatalf("host handshake unexpectedly succeeded after caller expired before ClientConfirm")
		}
	})
}

type hookedConn struct {
	net.Conn
	once        sync.Once
	onFirstRead func()
}

func (h *hookedConn) Read(p []byte) (int, error) {
	n, err := h.Conn.Read(p)
	if n > 0 && h.onFirstRead != nil {
		h.once.Do(h.onFirstRead)
	}
	return n, err
}
