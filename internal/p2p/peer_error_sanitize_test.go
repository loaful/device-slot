package p2p_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/p2p"
	"github.com/loaful/device-slot/internal/tunnel"
)

// TestE2EDirectCommitQUICApplicationErrorSanitized is the regression test for
// Codex-F7: when Host terminates the direct QUIC connection with a peer-supplied
// ApplicationError reason string right as Caller executes SendCommit, Caller
// aborts with CodeBrokerUnreachable (zero relay fallback) and NEVER leaks the
// peer's QUIC ApplicationError text into returned errors, CloseReport, or
// PathAttribution.
func TestE2EDirectCommitQUICApplicationErrorSanitized(t *testing.T) {
	const peerSentinel = "PEER-ERR-SENTINEL-QUIC-COMMIT-9f3a1c"

	bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, false, false)
	if cerr != nil || herr != nil {
		t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
	}

	var (
		mu     sync.Mutex
		hostQC *quic.Conn
	)
	lbNet := &loopbackTestNet{}
	cProv := &p2p.Provider{
		AllowLoopbackForTest: true,
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = lbNet
			return p2p.NewFilteredNet(cfg)
		},
	}
	hProv := &p2p.Provider{
		AllowLoopbackForTest: true,
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = lbNet
			return p2p.NewFilteredNet(cfg)
		},
		OnQUICConnected: func(role string, qc *quic.Conn) {
			if role == "host" {
				mu.Lock()
				hostQC = qc
				mu.Unlock()
			}
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	type hostOut struct {
		res lend.HostNegotiateResult
		err error
	}
	hostCh := make(chan hostOut, 1)
	go func() {
		res, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
			Boot:              bp.hostBoot,
			HostPriv:          bp.hostPriv,
			HostEphPriv:       bp.hostEphPriv,
			ExpectedCallerPub: bp.callerSecret.CallerPub,
			DataDialer:        bp.dataDialer,
			Direct:            hProv,
			DirectWaitCap:     5 * time.Second,
			LeaseDL:           bp.leaseDL,
			CtlDL:             bp.ctlDL,
		})
		if res.Session != nil {
			_ = res.Session.Close()
		}
		hostCh <- hostOut{res: res, err: err}
	}()

	sess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		Boot:          bp.callerBoot,
		Secret:        bp.callerSecret,
		DataDialer:    bp.dataDialer,
		Direct:        cProv,
		DirectTimeout: 4 * time.Second,
		LeaseDL:       bp.leaseDL,
		CtlDL:         bp.ctlDL,
		OnBeforeCommit: func(_ tunnel.PathKind, _ *tunnel.Session) error {
			mu.Lock()
			qc := hostQC
			mu.Unlock()
			if qc != nil {
				_ = qc.CloseWithError(0x42, peerSentinel)
			}
			// Give the CONNECTION_CLOSE frame a moment to reach Caller before SendCommit.
			time.Sleep(25 * time.Millisecond)
			return nil
		},
	})
	if sess != nil {
		_ = sess.Close()
	}
	ho := <-hostCh

	if err == nil {
		t.Fatal("expected Caller direct SendCommit to fail after peer QUIC close")
	}
	if got := envelope.As(err).Code; got != envelope.CodeBrokerUnreachable {
		t.Fatalf("caller error code = %q (%v), want %q", got, err, envelope.CodeBrokerUnreachable)
	}
	if bp.relayDials.Load() != 0 {
		t.Fatalf("lost direct Commit illegally dialed relay (%d dials)", bp.relayDials.Load())
	}
	if strings.Contains(err.Error(), peerSentinel) || strings.Contains(envelope.As(err).Message, peerSentinel) {
		t.Fatalf("caller commit error leaked peer QUIC ApplicationError text: %q", err.Error())
	}
	if ho.err != nil && strings.Contains(ho.err.Error(), peerSentinel) {
		t.Fatalf("host error leaked peer QUIC ApplicationError text: %q", ho.err.Error())
	}
	if raw, merr := json.Marshal(ho.res.OwnerAttribution); merr == nil && strings.Contains(string(raw), peerSentinel) {
		t.Fatalf("host owner attribution leaked peer sentinel: %s", string(raw))
	}
}

// TestE2EDirectLaneHandshakeQUICApplicationErrorSanitized verifies that under
// forced direct transport, a peer QUIC ApplicationError carrying untrusted
// sentinel text during dual-lane handshake never leaks into Caller or Host
// returned errors or DirectFallbackError.Error().
func TestE2EDirectLaneHandshakeQUICApplicationErrorSanitized(t *testing.T) {
	const peerSentinel = "PEER-ERR-SENTINEL-QUIC-LANE-7b2e09"

	bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportDirect, lend.TransportDirect, false, false)
	if cerr != nil || herr != nil {
		t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
	}

	var (
		mu       sync.Mutex
		hostQC   *quic.Conn
		callerQC *quic.Conn
		both     atomic.Int32
	)
	lbNet := &loopbackTestNet{}
	onQUIC := func(role string, qc *quic.Conn) {
		mu.Lock()
		if role == "host" {
			hostQC = qc
		} else {
			callerQC = qc
		}
		mu.Unlock()
		if both.Add(1) == 2 {
			mu.Lock()
			h, c := hostQC, callerQC
			mu.Unlock()
			if h != nil {
				_ = h.CloseWithError(0x43, peerSentinel)
			}
			if c != nil {
				_ = c.CloseWithError(0x43, peerSentinel)
			}
		}
	}
	cProv := &p2p.Provider{
		AllowLoopbackForTest: true,
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = lbNet
			return p2p.NewFilteredNet(cfg)
		},
		OnQUICConnected: onQUIC,
	}
	hProv := &p2p.Provider{
		AllowLoopbackForTest: true,
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = lbNet
			return p2p.NewFilteredNet(cfg)
		},
		OnQUICConnected: onQUIC,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	type hostOut struct {
		res lend.HostNegotiateResult
		err error
	}
	hostCh := make(chan hostOut, 1)
	go func() {
		res, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
			Boot:              bp.hostBoot,
			HostPriv:          bp.hostPriv,
			HostEphPriv:       bp.hostEphPriv,
			ExpectedCallerPub: bp.callerSecret.CallerPub,
			DataDialer:        bp.dataDialer,
			Direct:            hProv,
			DirectWaitCap:     5 * time.Second,
			LeaseDL:           bp.leaseDL,
			CtlDL:             bp.ctlDL,
		})
		if res.Session != nil {
			_ = res.Session.Close()
		}
		hostCh <- hostOut{res: res, err: err}
	}()

	sess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		Boot:          bp.callerBoot,
		Secret:        bp.callerSecret,
		DataDialer:    bp.dataDialer,
		Direct:        cProv,
		DirectTimeout: 4 * time.Second,
		LeaseDL:       bp.leaseDL,
		CtlDL:         bp.ctlDL,
	})
	if sess != nil {
		_ = sess.Close()
	}
	ho := <-hostCh

	if err == nil {
		t.Fatal("expected forced-direct Caller to fail when peer closed QUIC during lane handshake")
	}
	if got := envelope.As(err).Code; got != envelope.CodeBrokerUnreachable {
		t.Fatalf("caller error code = %q (%v), want %q", got, err, envelope.CodeBrokerUnreachable)
	}
	if strings.Contains(err.Error(), peerSentinel) {
		t.Fatalf("caller error leaked peer QUIC ApplicationError sentinel: %q", err.Error())
	}
	if ho.err == nil {
		t.Fatal("expected forced-direct Host to fail when peer closed QUIC during lane handshake")
	}
	if got := envelope.As(ho.err).Code; got != envelope.CodeBrokerUnreachable {
		t.Fatalf("host error code = %q (%v), want %q", got, ho.err, envelope.CodeBrokerUnreachable)
	}
	if strings.Contains(ho.err.Error(), peerSentinel) {
		t.Fatalf("host error leaked peer QUIC ApplicationError sentinel: %q", ho.err.Error())
	}
	if bp.relayDials.Load() != 0 {
		t.Fatalf("forced direct illegally dialed relay (%d dials)", bp.relayDials.Load())
	}
}
