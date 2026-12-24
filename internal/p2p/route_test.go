package p2p_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/p2p"
	"github.com/loaful/device-slot/internal/tunnel"
)

type roundOut struct {
	r   *p2p.Route
	err error
}

// runRound runs one ICE round on both sides of a bootstrapped lease, its
// candidates carried by channels.
func runRound(ctx context.Context, bp *bootstrapPair, caller, host *p2p.Provider, edit func(*p2p.RoundParams)) (c, h roundOut) {
	toHost, toCaller := make(chan lend.PathCandidates, 2), make(chan lend.PathCandidates, 2)
	params := func(b *lend.BootstrapResult, out, in chan lend.PathCandidates) p2p.RoundParams {
		p := p2p.RoundParams{
			Token: b.Token, Class: lend.ClassAny, Timeout: 5 * time.Second,
			Send: func(_ context.Context, w lend.PathCandidates) error { out <- w; return nil }, Remote: in,
		}
		if edit != nil {
			edit(&p)
		}
		return p
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan roundOut, 1)
	go func() {
		r, _, err := host.Round(ctx, params(bp.hostBoot, toCaller, toHost))
		done <- roundOut{r, err}
	}()
	r, _, err := caller.Round(ctx, params(bp.callerBoot, toHost, toCaller))
	if err != nil {
		cancel()
	}
	return roundOut{r, err}, <-done
}

func loopbackProvider(n *loopbackTestNet) *p2p.Provider {
	return &p2p.Provider{AllowLoopbackForTest: true, NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
		cfg.BaseNet = n
		return p2p.NewFilteredNet(cfg)
	}}
}

func TestRoundFindsAPinnedRoute(t *testing.T) {
	bp, cerr, herr := runTestBootstrap(t, lend.TransportAuto, lend.TransportAuto, false, false)
	if cerr != nil || herr != nil {
		t.Fatal(cerr, herr)
	}
	c, h := runRound(t.Context(), bp, loopbackProvider(&loopbackTestNet{}), loopbackProvider(&loopbackTestNet{}), nil)
	if c.err != nil || h.err != nil {
		t.Fatalf("round: caller %v, host %v", c.err, h.err)
	}
	if c.r.Path() != tunnel.PathDirectLAN || h.r.Path() != tunnel.PathDirectLAN {
		t.Fatalf("paths = %q, %q", c.r.Path(), h.r.Path())
	}
	// The rounds' context ended with them, as it does on a lease.
	exchange(t, c.r, h.r)
	buf := make([]byte, 2048)
	ended := make(chan error, 1)
	go func() { _, err := h.r.Read(buf); ended <- err }()
	begin := time.Now()
	_, _ = h.r.Close(), c.r.Close()
	if d := time.Since(begin); d > 20*time.Millisecond {
		t.Fatalf("close took %v", d)
	}
	select {
	case err := <-ended:
		if err == nil {
			t.Fatal("a closed route still reads")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("close does not end a blocked read")
	}
}

// exchange passes a frame each way over what a round found. Route frames
// begin with 0x80..0xbf, clear of STUN and TURN on the same socket.
func exchange(t *testing.T, a, b *p2p.Route) {
	t.Helper()
	frame := append([]byte{0x80}, bytes.Repeat([]byte{7}, 1300)...)
	for _, dir := range [][2]*p2p.Route{{a, b}, {b, a}} {
		got := make(chan []byte, 1)
		go func() {
			buf := make([]byte, 2048)
			n, _ := dir[1].Read(buf)
			got <- buf[:n]
		}()
		for i := 0; ; i++ {
			if err := dir[0].Send(frame); err != nil {
				t.Fatal(err)
			}
			select {
			case b := <-got:
				if !bytes.Equal(b, frame) {
					t.Fatalf("a frame arrived as %d bytes", len(b))
				}
			case <-time.After(300 * time.Millisecond):
				if i < 10 {
					continue
				}
				t.Fatal("no frame arrives")
			}
			break
		}
	}
}

func TestRoundThroughTURNKeepsItsRelay(t *testing.T) {
	const turnIP, turnPort, secret = "198.51.100.50", 3478, "a-shared-secret-of-the-owner"
	caller, host := lanWithTURN(t, turnIP, turnPort, secret)
	for range 5 {
		bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, false, false)
		if cerr != nil || herr != nil {
			t.Fatal(cerr, herr)
		}
		c, h := runRound(t.Context(), bp, caller, host, func(p *p2p.RoundParams) {
			p.Class = lend.ClassTURN
			if p.Token.Role() == "host" {
				p.TicketExpiresAtUnix = time.Now().Add(5 * time.Minute).Unix()
				p.TURNURI = "turn:" + turnIP + ":3478?transport=udp"
				p.TURNCredential = func(now time.Time, ttl time.Duration) (lend.TURNCredential, error) {
					return lend.DeriveTURNRESTCredential(secret, now, ttl)
				}
			}
		})
		if c.err != nil || h.err != nil {
			t.Fatalf("round: caller %v, host %v", c.err, h.err)
		}
		if c.r.Path() != tunnel.PathTurnUDP || h.r.Path() != tunnel.PathTurnUDP {
			t.Fatalf("paths = %q, %q", c.r.Path(), h.r.Path())
		}
		exchange(t, c.r, h.r)
		_, _ = c.r.Close(), h.r.Close()
	}
}

func TestRoundNeedsAcceptAndUDPConsent(t *testing.T) {
	net := &loopbackTestNet{}
	prov := loopbackProvider(net)
	p := p2p.RoundParams{
		Send:   func(context.Context, lend.PathCandidates) error { return nil },
		Remote: make(chan lend.PathCandidates), Timeout: time.Second,
	}
	if _, _, err := prov.Round(t.Context(), p); err == nil || envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
		t.Fatalf("without a granted path: %v", err)
	}
	bp, cerr, herr := runTestBootstrap(t, lend.TransportRelay, lend.TransportAuto, false, false)
	if cerr != nil || herr != nil {
		t.Fatal(cerr, herr)
	}
	for _, b := range []*lend.BootstrapResult{bp.callerBoot, bp.hostBoot} {
		p.Token = b.Token
		if _, _, err := prov.Round(t.Context(), p); err == nil || envelope.As(err).Code != envelope.CodeGuardRefused {
			t.Fatalf("under forced relay: %v", err)
		}
	}
	if n := net.socketsOpened.Load(); n != 0 {
		t.Fatalf("%d sockets were opened", n)
	}
}
