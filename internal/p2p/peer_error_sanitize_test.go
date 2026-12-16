package p2p_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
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
// deterministically observes the remote ApplicationError on its QUIC conn,
// aborts with CodeBrokerUnreachable (zero relay fallback), and NEVER leaks the
// peer's QUIC ApplicationError text into returned errors, CloseReport, or
// PathAttribution.
func TestE2EDirectCommitQUICApplicationErrorSanitized(t *testing.T) {
	const peerSentinel = "PEER-ERR-SENTINEL-QUIC-COMMIT-9f3a1c"

	bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, false, false)
	if cerr != nil || herr != nil {
		t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
	}

	var (
		mu         sync.Mutex
		callerQC   *quic.Conn
		hostQC     *quic.Conn
		directSess *tunnel.Session
	)
	lbNet := &loopbackTestNet{}
	cProv := &p2p.Provider{
		AllowLoopbackForTest: true,
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = lbNet
			return p2p.NewFilteredNet(cfg)
		},
		OnQUICConnected: func(role string, qc *quic.Conn) {
			if role == "caller" {
				mu.Lock()
				callerQC = qc
				mu.Unlock()
			}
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

	var observedRemoteAppErr bool
	sess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
		Boot:               bp.callerBoot,
		Secret:             bp.callerSecret,
		DataDialer:         bp.dataDialer,
		Direct:             cProv,
		DirectTimeout:      4 * time.Second,
		LeaseDL:            bp.leaseDL,
		CtlDL:              bp.ctlDL,
		OnBeforeCommit: func(_ tunnel.PathKind, s *tunnel.Session) error {
			mu.Lock()
			directSess = s
			hqc, cqc := hostQC, callerQC
			mu.Unlock()
			if hqc == nil || cqc == nil {
				t.Errorf("expected both QUIC connections before commit, got host=%v caller=%v", hqc != nil, cqc != nil)
				return nil
			}
			_ = hqc.CloseWithError(0x42, peerSentinel)
			select {
			case <-cqc.Context().Done():
			case <-time.After(3 * time.Second):
				t.Errorf("caller QUIC conn did not observe remote ApplicationError in time")
				return nil
			}
			var appErr *quic.ApplicationError
			if errors.As(context.Cause(cqc.Context()), &appErr) &&
				appErr.Remote && appErr.ErrorCode == 0x42 && appErr.ErrorMessage == peerSentinel {
				observedRemoteAppErr = true
			}
			return nil
		},
	})
	if sess != nil {
		_ = sess.Close()
	}
	ho := <-hostCh

	if !observedRemoteAppErr {
		t.Fatal("test setup did not deterministically observe remote QUIC ApplicationError with sentinel on Caller before SendCommit")
	}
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
	if directSess != nil {
		if raw, merr := json.Marshal(directSess.CloseReport()); merr == nil && strings.Contains(string(raw), peerSentinel) {
			t.Fatalf("caller CloseReport leaked peer sentinel: %s", string(raw))
		}
	}
	if ho.err != nil && strings.Contains(ho.err.Error(), peerSentinel) {
		t.Fatalf("host error leaked peer QUIC ApplicationError text: %q", ho.err.Error())
	}
	if raw, merr := json.Marshal(ho.res.OwnerAttribution); merr == nil && strings.Contains(string(raw), peerSentinel) {
		t.Fatalf("host owner attribution leaked peer sentinel: %s", string(raw))
	}
}

// TestE2EDirectLaneHandshakeQUICApplicationErrorSanitized verifies that under
// forced direct transport, when Host alone closes its QUIC connection with a
// sentinel ApplicationError during dual-lane handshake, Caller observes the
// remote ApplicationError over the wire yet neither Caller's returned error
// nor Host's returned DirectFallbackError (including its Unwrap chain) leaks
// the peer sentinel text.
func TestE2EDirectLaneHandshakeQUICApplicationErrorSanitized(t *testing.T) {
	const peerSentinel = "PEER-ERR-SENTINEL-QUIC-LANE-7b2e09"

	bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportDirect, lend.TransportDirect, false, false)
	if cerr != nil || herr != nil {
		t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
	}

	callerQCRdy := make(chan *quic.Conn, 1)
	hostQCRdy := make(chan *quic.Conn, 1)
	lbNet := &loopbackTestNet{}
	cProv := &p2p.Provider{
		AllowLoopbackForTest: true,
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = lbNet
			return p2p.NewFilteredNet(cfg)
		},
		OnQUICConnected: func(role string, qc *quic.Conn) {
			if role == "caller" {
				select {
				case callerQCRdy <- qc:
				default:
				}
			}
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
				// Close ONLY Host's QUIC conn with peerSentinel so Caller genuinely
				// receives a remote ApplicationError over the wire.
				_ = qc.CloseWithError(0x43, peerSentinel)
				select {
				case hostQCRdy <- qc:
				default:
				}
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
		HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
		Boot:               bp.callerBoot,
		Secret:             bp.callerSecret,
		DataDialer:         bp.dataDialer,
		Direct:             cProv,
		DirectTimeout:      4 * time.Second,
		LeaseDL:            bp.leaseDL,
		CtlDL:              bp.ctlDL,
	})
	if sess != nil {
		_ = sess.Close()
	}
	ho := <-hostCh

	select {
	case cqc := <-callerQCRdy:
		select {
		case <-cqc.Context().Done():
		case <-time.After(3 * time.Second):
			t.Fatal("caller QUIC context did not close")
		}
		var appErr *quic.ApplicationError
		if !errors.As(context.Cause(cqc.Context()), &appErr) || !appErr.Remote || appErr.ErrorCode != 0x43 || appErr.ErrorMessage != peerSentinel {
			t.Fatalf("expected caller QUIC context cause to observe remote ApplicationError(0x43, sentinel), got %v", context.Cause(cqc.Context()))
		}
	default:
		t.Fatal("caller did not reach OnQUICConnected")
	}
	select {
	case <-hostQCRdy:
	default:
		t.Fatal("host did not reach OnQUICConnected")
	}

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
		t.Fatal("expected forced-direct Host to fail when QUIC closed during lane handshake")
	}
	if fb, ok := lend.AsDirectFallbackError(ho.err); !ok || fb.Reason != tunnel.FallbackLaneHandshakeFailed {
		t.Fatalf("host forced-direct err = %v, want DirectFallbackError(lane_handshake_failed)", ho.err)
	}
	if strings.Contains(ho.err.Error(), peerSentinel) {
		t.Fatalf("host error leaked peer QUIC ApplicationError sentinel: %q", ho.err.Error())
	}
	if unwrapped := errors.Unwrap(ho.err); unwrapped != nil && strings.Contains(unwrapped.Error(), peerSentinel) {
		t.Fatalf("host DirectFallbackError.Unwrap() leaked peer QUIC ApplicationError sentinel: %q", unwrapped.Error())
	}
	if bp.relayDials.Load() != 0 {
		t.Fatalf("forced direct illegally dialed relay (%d dials)", bp.relayDials.Load())
	}
}
