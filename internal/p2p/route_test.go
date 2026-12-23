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
	// Route frames begin with 0x80..0xbf, clear of STUN on the same socket.
	frame := append([]byte{0x80}, bytes.Repeat([]byte{7}, 1400)...)
	buf := make([]byte, 2048)
	for _, dir := range [][2]*p2p.Route{{c.r, h.r}, {h.r, c.r}} {
		if err := dir[0].Send(frame); err != nil {
			t.Fatal(err)
		}
		if n, err := dir[1].Read(buf); err != nil || !bytes.Equal(buf[:n], frame) {
			t.Fatalf("read %d bytes, %v", n, err)
		}
	}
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
