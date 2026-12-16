package lend_test

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/json"
	"errors"
	"github.com/loaful/device-slot/internal/adbcap"
	"github.com/loaful/device-slot/internal/androidhost"
	"net"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/tunnel"
)

func TestComputeDirectBudgetsClamping(t *testing.T) {
	if lend.DefaultDirectTimeout != 5*time.Second {
		t.Fatalf("DefaultDirectTimeout = %s, want 5s", lend.DefaultDirectTimeout)
	}
	if lend.DefaultDirectHandshakeTimeout != 3*time.Second {
		t.Fatalf("DefaultDirectHandshakeTimeout = %s, want 3s", lend.DefaultDirectHandshakeTimeout)
	}

	cases := []struct {
		name              string
		ice, hs           time.Duration
		leaseRem          time.Duration
		ownerWaitCap      time.Duration
		brokerPairedGrace time.Duration
		postAcceptCap     time.Duration
		wantICE           time.Duration
		wantHS            time.Duration
		wantTotal         time.Duration
		wantPostAccept    time.Duration
	}{
		{
			name:           "defaults_fit_inside_35s_paired_grace",
			leaseRem:       15 * time.Minute,
			wantICE:        5 * time.Second,
			wantHS:         3 * time.Second,
			wantTotal:      8 * time.Second,
			wantPostAccept: 35 * time.Second,
		},
		{
			name:           "max_direct_timeout_plus_handshake_fits_inside_35s",
			ice:            lend.MaxDirectTimeout,
			leaseRem:       15 * time.Minute,
			wantICE:        30 * time.Second,
			wantHS:         3 * time.Second,
			wantTotal:      33 * time.Second,
			wantPostAccept: 35 * time.Second,
		},
		{
			name:           "clamped_by_short_lease_deadline",
			leaseRem:       6 * time.Second,
			wantICE:        5 * time.Second,
			wantHS:         3 * time.Second,
			wantTotal:      6 * time.Second,
			wantPostAccept: 6 * time.Second,
		},
		{
			name:           "clamped_by_very_short_lease",
			leaseRem:       2 * time.Second,
			wantICE:        2 * time.Second,
			wantHS:         2 * time.Second,
			wantTotal:      2 * time.Second,
			wantPostAccept: 2 * time.Second,
		},
		{
			name:           "clamped_by_owner_wait_cap",
			leaseRem:       10 * time.Minute,
			ownerWaitCap:   4 * time.Second,
			wantICE:        4 * time.Second,
			wantHS:         3 * time.Second,
			wantTotal:      4 * time.Second,
			wantPostAccept: 4 * time.Second,
		},
		{
			name:              "clamped_by_broker_paired_grace",
			leaseRem:          10 * time.Minute,
			brokerPairedGrace: 7 * time.Second,
			wantICE:           5 * time.Second,
			wantHS:            3 * time.Second,
			wantTotal:         7 * time.Second,
			wantPostAccept:    7 * time.Second,
		},
		{
			name:           "clamped_by_post_accept_total_cap",
			leaseRem:       10 * time.Minute,
			postAcceptCap:  6500 * time.Millisecond,
			wantICE:        5 * time.Second,
			wantHS:         3 * time.Second,
			wantTotal:      6500 * time.Millisecond,
			wantPostAccept: 6500 * time.Millisecond,
		},
		{
			name:     "negative_lease_returns_zero",
			leaseRem: -1 * time.Second,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := lend.ComputeDirectBudgets(tc.ice, tc.hs, tc.leaseRem, tc.ownerWaitCap, tc.brokerPairedGrace, tc.postAcceptCap)
			if got.ICETimeout != tc.wantICE ||
				got.HandshakeTimeout != tc.wantHS ||
				got.DirectTotal != tc.wantTotal ||
				got.PostAcceptCap != tc.wantPostAccept {
				t.Fatalf("ComputeDirectBudgets = %+v, want {ICE:%s HS:%s Total:%s PostAccept:%s}",
					got, tc.wantICE, tc.wantHS, tc.wantTotal, tc.wantPostAccept)
			}
			if got.DirectTotal > got.PostAcceptCap {
				t.Fatalf("DirectTotal (%s) exceeded PostAcceptCap (%s)", got.DirectTotal, got.PostAcceptCap)
			}
		})
	}
}

// pipeDirectProvider establishes an in-memory encrypted direct tunnel.Session
// pair over net.Pipe, allowing deterministic simulation of ICE selection near
// the ICE deadline, split handshake budgets, forced fallback reasons, and
// abort-only security errors without touching real UDP/QUIC or internal/p2p.
type pipeDirectProvider struct {
	mu sync.Mutex

	callerCalls atomic.Int32
	hostCalls   atomic.Int32

	gotCallerICE        time.Duration
	gotCallerHandshake  time.Duration
	gotCallerCtxBudget  time.Duration
	gotHostHandshake    time.Duration
	callerDelayBeforeOK time.Duration // simulates ICE completing near ICE budget + QUIC/lane inside handshake budget
	hostDelayAfterSess  time.Duration // optional delay after NewSession on Host before EstablishHost returns
	hostDelayBeforeErr  time.Duration // optional delay before EstablishHost returns hostErr
	onHostSessReady     func(*tunnel.Session)
	dropHostCtlWrites   atomic.Bool

	callerErr                error
	hostErr                  error
	callerAttr               *tunnel.PathAttribution
	hostAttr                 *tunnel.PathAttribution
	directPath               tunnel.PathKind
	pairReadyCh              chan struct{}
	pairOnce                 sync.Once
	cData, hData, cCtl, hCtl net.Conn
}

type dropWriteConn struct {
	net.Conn
	drop *atomic.Bool
}

func (d *dropWriteConn) Write(p []byte) (int, error) {
	if d.drop != nil && d.drop.Load() {
		return len(p), nil
	}
	return d.Conn.Write(p)
}

func newPipeDirectProvider() *pipeDirectProvider {
	return &pipeDirectProvider{
		directPath:  tunnel.PathDirectP2P,
		pairReadyCh: make(chan struct{}),
	}
}

func (p *pipeDirectProvider) ensurePipes() {
	p.pairOnce.Do(func() {
		p.cData, p.hData = net.Pipe()
		cCtl, hCtl := net.Pipe()
		p.cCtl = cCtl
		p.hCtl = &dropWriteConn{Conn: hCtl, drop: &p.dropHostCtlWrites}
		close(p.pairReadyCh)
	})
}

func (p *pipeDirectProvider) EstablishCaller(ctx context.Context, params lend.DirectAttemptParams) (*lend.DirectResult, error) {
	p.callerCalls.Add(1)
	var ctxRem time.Duration
	if dl, ok := ctx.Deadline(); ok {
		ctxRem = time.Until(dl)
	}
	p.mu.Lock()
	p.gotCallerICE = params.DirectTimeout
	p.gotCallerHandshake = params.DirectHandshakeTimeout
	p.gotCallerCtxBudget = ctxRem
	delay := p.callerDelayBeforeOK
	cerr := p.callerErr
	cattr := p.callerAttr
	pathKind := p.directPath
	p.mu.Unlock()

	if delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return &lend.DirectResult{Attribution: cattr}, &lend.DirectFallbackError{
				Reason:      tunnel.FallbackICETimeout,
				Err:         ctx.Err(),
				Attribution: cattr,
			}
		}
	}
	if cerr != nil {
		return &lend.DirectResult{Attribution: cattr}, cerr
	}

	p.ensurePipes()
	now := time.Now()
	if params.Now != nil {
		now = params.Now()
	}
	start := time.Now()
	cAuth := tunnel.CallerAuth{
		ExpectedHostPub:    params.ExpectedHostPub,
		DisklessX25519Priv: params.CallerDataPriv,
		CheckDeadline:      params.CheckDeadline,
		CtlCheckDeadline:   params.CtlCheckDeadline,
	}
	var (
		dEnc, cEnc *tunnel.EncryptedConn
		dErr, cErr error
		wg         sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		dEnc, dErr = tunnel.HandshakeCallerConn(ctx, p.cData, params.Ticket, cAuth, "direct-data/1", 0, now)
	}()
	go func() {
		defer wg.Done()
		cEnc, cErr = tunnel.HandshakeCallerConn(ctx, p.cCtl, params.Ticket, cAuth, "direct-ctl/1", 1, now)
	}()
	wg.Wait()
	if dErr != nil || cErr != nil {
		if dEnc != nil {
			_ = dEnc.Close()
		}
		if cEnc != nil {
			_ = cEnc.Close()
		}
		if dErr != nil {
			return nil, dErr
		}
		return nil, cErr
	}
	sess, err := tunnel.NewSession(&tunnel.LanePair{
		Data:          dEnc,
		Ctl:           cEnc,
		Path:          pathKind,
		SetupDuration: time.Since(start),
		IsClient:      true,
	}, tunnel.SessionConfig{
		Watchdog: params.Watchdog,
		Now:      params.Now,
		NowMono:  params.NowMono,
	})
	if err != nil {
		return nil, err
	}
	return &lend.DirectResult{Session: sess, Attribution: cattr}, nil
}

func (p *pipeDirectProvider) EstablishHost(ctx context.Context, params lend.DirectAttemptParams, _ <-chan lend.PathCandidates) (*lend.DirectResult, error) {
	p.hostCalls.Add(1)
	p.mu.Lock()
	p.gotHostHandshake = params.DirectHandshakeTimeout
	herr := p.hostErr
	hattr := p.hostAttr
	pathKind := p.directPath
	errDelay := p.hostDelayBeforeErr
	afterDelay := p.hostDelayAfterSess
	onReady := p.onHostSessReady
	p.mu.Unlock()

	if herr != nil {
		if errDelay == 0 {
			errDelay = 15 * time.Millisecond
		}
		time.Sleep(errDelay)
		return &lend.DirectResult{Attribution: hattr}, herr
	}
	p.ensurePipes()

	start := time.Now()
	dAuth := tunnel.HostAuth{
		Ticket:        params.Ticket,
		HostPriv:      params.HostPriv,
		HostEphPriv:   params.HostEphPriv,
		CheckFence:    params.CheckFence,
		CheckDeadline: params.CheckDeadline,
	}
	cAuth := dAuth
	if params.CtlCheckFence != nil {
		cAuth.CheckFence = params.CtlCheckFence
	}
	if params.CtlCheckDeadline != nil {
		cAuth.CheckDeadline = params.CtlCheckDeadline
	}
	var (
		dEnc, cEnc *tunnel.EncryptedConn
		dErr, cErr error
		wg         sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		dEnc, dErr = tunnel.HandshakeHostConn(ctx, p.hData, dAuth, "direct-data/1", 0)
	}()
	go func() {
		defer wg.Done()
		cEnc, cErr = tunnel.HandshakeHostConn(ctx, p.hCtl, cAuth, "direct-ctl/1", 1)
	}()
	wg.Wait()
	if dErr != nil || cErr != nil {
		if dEnc != nil {
			_ = dEnc.Close()
		}
		if cEnc != nil {
			_ = cEnc.Close()
		}
		if dErr != nil {
			return &lend.DirectResult{Attribution: hattr}, dErr
		}
		return &lend.DirectResult{Attribution: hattr}, cErr
	}
	sess, err := tunnel.NewSession(&tunnel.LanePair{
		Data:          dEnc,
		Ctl:           cEnc,
		Path:          pathKind,
		SetupDuration: time.Since(start),
		IsClient:      false,
	}, tunnel.SessionConfig{
		Watchdog: params.Watchdog,
		Now:      params.Now,
		NowMono:  params.NowMono,
		OnCommit: params.OnCommit,
	})
	if err != nil {
		return nil, err
	}
	if onReady != nil {
		onReady(sess)
	}
	if afterDelay > 0 {
		time.Sleep(afterDelay)
	}
	return &lend.DirectResult{Session: sess, Attribution: hattr}, nil
}

func runLendRoundTrip(
	t *testing.T,
	ctx context.Context,
	brokerURL string,
	stateDir string,
	callerTransport lend.TransportMode,
	ownerTransport lend.TransportMode,
	callerDirectTimeout time.Duration,
	callerHandshakeTimeout time.Duration,
	callerPostAcceptCap time.Duration,
	direct lend.DirectProvider,
	stunURI string,
) (callerRep tunnel.CloseReport, workerRes lend.WorkerResult, hist lend.HistoryEntry) {
	t.Helper()
	upstream := startFakeWorkerUpstream(t, "USB-ATTR-1", map[string]string{"ro.product.model": "Pixel_9"})

	sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
	if err != nil {
		t.Fatalf("NewCallerSecret: %v", err)
	}
	offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "adb shell echo hi", lend.CallerOfferOptions{
		Transport: callerTransport,
	})
	if err != nil {
		t.Fatalf("NewCallerOffer: %v", err)
	}
	waiting := make(chan struct{}, 2)
	offer.OnWaiting = func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}

	type bootOut struct {
		res *lend.BootstrapResult
		err error
	}
	bootCh := make(chan bootOut, 1)
	go func() {
		br, berr := offer.WaitForGrantWithSignaling(ctx, nil)
		bootCh <- bootOut{res: br, err: berr}
	}()
	<-waiting

	inv := sec.Invitation()

	type wOut struct {
		res lend.WorkerResult
		err error
	}
	wCh := make(chan wOut, 1)
	go func() {
		res, err := lend.RunWorker(ctx, inv, lend.WorkerConfig{
			HostDriver:             androidhost.Driver{},
			StateDir:               stateDir,
			ConfiguredBrokers:      []string{brokerURL},
			MaxTTL:                 10 * time.Minute,
			Transport:              ownerTransport,
			STUNURI:                stunURI,
			Direct:                 direct,
			DirectHandshakeTimeout: callerHandshakeTimeout,
			DiscoverDevices: func(context.Context) ([]lend.DeviceOption, error) {
				return []lend.DeviceOption{{Serial: "USB-ATTR-1", State: "device", Model: "Pixel_9", TransportID: 7}}, nil
			},
			DialUpstream: upstream.dialer(),
			StartControl: startTestControl,
			Presenter: lend.PresenterFunc(func(_ context.Context, _ lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{
					Action: lend.ActionGrant,
					Serial: "USB-ATTR-1",
					Rights: lend.RightsDebug,
					TTL:    2 * time.Minute,
				}, nil
			}),
			Watchdog: tunnel.WatchdogConfig{
				CtlIdleTimeout: 500 * time.Millisecond,
				CtlAckTimeout:  1 * time.Second,
				DataAckTimeout: 2 * time.Second,
			},
		})
		wCh <- wOut{res: res, err: err}
	}()

	bo := <-bootCh
	if bo.err != nil {
		t.Fatalf("WaitForGrantWithSignaling: %v", bo.err)
	}
	bootRes := bo.res
	defer bootRes.Signaling.Close()

	dataDialer, err := lend.NewLendDataDialer(brokerURL, bootRes.Grant.DataRouteID, nil)
	if err != nil {
		t.Fatalf("NewLendDataDialer: %v", err)
	}
	tk := bootRes.Grant.Ticket
	expWall := time.Unix(tk.ExpiresAtUnix, 0).UTC()
	ttl := expWall.Sub(time.Unix(tk.IssuedAtUnix, 0).UTC())
	leaseDL := tunnel.NewDualDeadline(tk.LeaseID, expWall, ttl, time.Now, nil)
	ctlDL := leaseDL.WithGrace(tunnel.DefaultCtlTerminalGrace)

	callerSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		Boot:                   bootRes,
		Secret:                 sec,
		DataDialer:             dataDialer,
		Direct:                 direct,
		STUNURI:                stunURI,
		DirectTimeout:          callerDirectTimeout,
		DirectHandshakeTimeout: callerHandshakeTimeout,
		PostAcceptCap:          callerPostAcceptCap,
		LeaseDL:                leaseDL,
		CtlDL:                  ctlDL,
		Watchdog: tunnel.WatchdogConfig{
			CtlIdleTimeout: 500 * time.Millisecond,
			CtlAckTimeout:  1 * time.Second,
			DataAckTimeout: 2 * time.Second,
		},
	})
	if err != nil {
		t.Fatalf("NegotiateCallerSession: %v", err)
	}

	rs := adbcap.NewRemoteSessionWithOptions(tk, callerSess, adbcap.RemoteSessionOptions{})
	if err := rs.NotifyCallerReleased(ctx, "done"); err != nil {
		t.Fatalf("NotifyCallerReleased: %v", err)
	}
	_ = rs.Close()
	_ = callerSess.Close()
	callerRep = callerSess.CloseReport()

	wo := <-wCh
	if wo.err != nil {
		t.Fatalf("RunWorker: %v", wo.err)
	}
	workerRes = wo.res

	entries, err := lend.ReadRecentHistory(stateDir, 10)
	if err != nil {
		t.Fatalf("ReadRecentHistory: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("history.jsonl has zero entries")
	}
	hist = entries[0]
	return callerRep, workerRes, hist
}

func TestNegotiateSplitBudgetsNearICEExpiryCompletesHandshake(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, brokerURL := startTestLendBroker(t)
	stateDir := shortWorkerDir(t, "ds-split-")

	direct := newPipeDirectProvider()
	// ICE selects near the end of the 150 ms ICE budget (140 ms) and then QUIC
	// + dual-lane handshakes take another 90 ms (total 230 ms > 150 ms ICE
	// budget, well within 150 ms + 400 ms handshake budget).
	direct.callerDelayBeforeOK = 230 * time.Millisecond
	direct.callerAttr = &tunnel.PathAttribution{
		Phases: tunnel.PhaseMilestones{
			GatherMS:          12,
			FirstRemoteWaveMS: 28,
			ICESelectedMS:     140,
			QUICMS:            55,
			LaneAuthMS:        35,
		},
		Candidates: tunnel.CandidateCounts{
			Collected: tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 2, Srflx: 1}},
			Sent:      tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 2, Srflx: 1}},
			Accepted:  tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 2, Srflx: 1}},
		},
		SelectedPair: tunnel.SelectedPairAttribution{
			LocalType:  tunnel.CandidateTypeSrflx,
			RemoteType: tunnel.CandidateTypeHost,
			Family:     tunnel.AddrFamilyIPv4,
		},
	}
	direct.hostAttr = &tunnel.PathAttribution{
		Phases: tunnel.PhaseMilestones{
			GatherMS:          9,
			FirstRemoteWaveMS: 21,
			ICESelectedMS:     138,
			QUICMS:            52,
			LaneAuthMS:        31,
		},
		Candidates: tunnel.CandidateCounts{
			Collected: tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 2, Srflx: 1}},
			Sent:      tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 2, Srflx: 1}},
			Accepted:  tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 2, Srflx: 1}},
		},
		SelectedPair: tunnel.SelectedPairAttribution{
			LocalType:  tunnel.CandidateTypeHost,
			RemoteType: tunnel.CandidateTypeSrflx,
			Family:     tunnel.AddrFamilyIPv4,
		},
	}

	callerRep, workerRes, hist := runLendRoundTrip(
		t, ctx, brokerURL, stateDir,
		lend.TransportAuto, lend.TransportAuto,
		150*time.Millisecond, 400*time.Millisecond, 5*time.Second,
		direct, "",
	)

	if direct.gotCallerICE != 150*time.Millisecond {
		t.Fatalf("EstablishCaller DirectTimeout = %s, want 150ms", direct.gotCallerICE)
	}
	if direct.gotCallerHandshake != 400*time.Millisecond {
		t.Fatalf("EstablishCaller DirectHandshakeTimeout = %s, want 400ms", direct.gotCallerHandshake)
	}
	if direct.gotCallerCtxBudget <= 550*time.Millisecond || direct.gotCallerCtxBudget > 5*time.Second+50*time.Millisecond {
		t.Fatalf("EstablishCaller ctx remaining = %s, want bounded by PostAcceptCap (5s) and > 550ms", direct.gotCallerCtxBudget)
	}
	if direct.gotHostHandshake != 400*time.Millisecond {
		t.Fatalf("EstablishHost DirectHandshakeTimeout = %s, want 400ms", direct.gotHostHandshake)
	}
	if callerRep.Path != tunnel.PathDirectP2P || workerRes.Path != string(tunnel.PathDirectP2P) {
		t.Fatalf("path mismatch: caller=%q owner=%q, want direct_p2p", callerRep.Path, workerRes.Path)
	}
	if callerRep.NegotiateMS < 200 || callerRep.DirectAttemptMS < 200 {
		t.Fatalf("expected caller negotiate_ms/direct_attempt_ms >= 200ms, got %+v", callerRep)
	}
	if hist.OwnerAttribution == nil || hist.CallerAttribution == nil {
		t.Fatalf("history missing separate attributions: owner=%+v caller=%+v", hist.OwnerAttribution, hist.CallerAttribution)
	}
	if hist.OwnerAttribution.Phases.ICESelectedMS != 138 || hist.CallerAttribution.Phases.ICESelectedMS != 140 {
		t.Fatalf("owner/caller ice_selected_ms mixed up: owner=%d caller=%d",
			hist.OwnerAttribution.Phases.ICESelectedMS, hist.CallerAttribution.Phases.ICESelectedMS)
	}
	if hist.OwnerAttribution.Phases.CommitMS <= 0 || hist.CallerAttribution.Phases.CommitMS <= 0 {
		t.Fatalf("expected nonzero commit_ms on both sides: owner=%+v caller=%+v",
			hist.OwnerAttribution.Phases, hist.CallerAttribution.Phases)
	}
	if hist.OwnerAttribution.SelectedPair.LocalType != tunnel.CandidateTypeHost ||
		hist.CallerAttribution.SelectedPair.LocalType != tunnel.CandidateTypeSrflx {
		t.Fatalf("selected pair attribution mismatch: owner=%+v caller=%+v",
			hist.OwnerAttribution.SelectedPair, hist.CallerAttribution.SelectedPair)
	}
}

func TestNegotiateAllFallbackReasonsAndTwoSidedHistory(t *testing.T) {
	allReasons := []struct {
		reason          tunnel.FallbackReason
		callerTransport lend.TransportMode
		ownerTransport  lend.TransportMode
		expectDirect    bool
		phases          tunnel.PhaseMilestones
		selectedPair    tunnel.SelectedPairAttribution
	}{
		{
			reason:          tunnel.FallbackForcedRelay,
			callerTransport: lend.TransportRelay,
			ownerTransport:  lend.TransportAuto,
			expectDirect:    false,
			selectedPair:    tunnel.UnknownSelectedPair(),
		},
		{
			reason:          tunnel.FallbackNoCandidates,
			callerTransport: lend.TransportAuto,
			ownerTransport:  lend.TransportAuto,
			expectDirect:    true,
			phases:          tunnel.PhaseMilestones{GatherMS: 11},
			selectedPair:    tunnel.UnknownSelectedPair(),
		},
		{
			reason:          tunnel.FallbackSTUNUnreachable,
			callerTransport: lend.TransportAuto,
			ownerTransport:  lend.TransportAuto,
			expectDirect:    true,
			phases:          tunnel.PhaseMilestones{GatherMS: 95},
			selectedPair:    tunnel.UnknownSelectedPair(),
		},
		{
			reason:          tunnel.FallbackICETimeout,
			callerTransport: lend.TransportAuto,
			ownerTransport:  lend.TransportAuto,
			expectDirect:    true,
			phases:          tunnel.PhaseMilestones{GatherMS: 18, FirstRemoteWaveMS: 33},
			selectedPair:    tunnel.UnknownSelectedPair(),
		},
		{
			reason:          tunnel.FallbackICEPairAborted,
			callerTransport: lend.TransportAuto,
			ownerTransport:  lend.TransportAuto,
			expectDirect:    true,
			phases:          tunnel.PhaseMilestones{GatherMS: 14, FirstRemoteWaveMS: 25, ICESelectedMS: 80},
			selectedPair:    tunnel.SelectedPairAttribution{LocalType: tunnel.CandidateTypeHost, RemoteType: tunnel.CandidateTypePrflx, Family: tunnel.AddrFamilyIPv4},
		},
		{
			reason:          tunnel.FallbackQUICHandshakeTimeout,
			callerTransport: lend.TransportAuto,
			ownerTransport:  lend.TransportAuto,
			expectDirect:    true,
			phases:          tunnel.PhaseMilestones{GatherMS: 12, FirstRemoteWaveMS: 22, ICESelectedMS: 70, QUICMS: 300},
			selectedPair:    tunnel.SelectedPairAttribution{LocalType: tunnel.CandidateTypeHost, RemoteType: tunnel.CandidateTypeSrflx, Family: tunnel.AddrFamilyIPv4},
		},
		{
			reason:          tunnel.FallbackQUICFailed,
			callerTransport: lend.TransportAuto,
			ownerTransport:  lend.TransportAuto,
			expectDirect:    true,
			phases:          tunnel.PhaseMilestones{GatherMS: 13, FirstRemoteWaveMS: 24, ICESelectedMS: 65, QUICMS: 45},
			selectedPair:    tunnel.SelectedPairAttribution{LocalType: tunnel.CandidateTypeHost, RemoteType: tunnel.CandidateTypeSrflx, Family: tunnel.AddrFamilyIPv4},
		},
		{
			reason:          tunnel.FallbackLaneHandshakeFailed,
			callerTransport: lend.TransportAuto,
			ownerTransport:  lend.TransportAuto,
			expectDirect:    true,
			phases:          tunnel.PhaseMilestones{GatherMS: 15, FirstRemoteWaveMS: 27, ICESelectedMS: 60, QUICMS: 40, LaneAuthMS: 35},
			selectedPair:    tunnel.SelectedPairAttribution{LocalType: tunnel.CandidateTypeHost, RemoteType: tunnel.CandidateTypeSrflx, Family: tunnel.AddrFamilyIPv4},
		},
		{
			reason:          tunnel.FallbackUDPBlocked,
			callerTransport: lend.TransportAuto,
			ownerTransport:  lend.TransportAuto,
			expectDirect:    true,
			phases:          tunnel.PhaseMilestones{GatherMS: 5},
			selectedPair:    tunnel.UnknownSelectedPair(),
		},
	}

	_, brokerURL := startTestLendBroker(t)

	for _, tc := range allReasons {
		t.Run(string(tc.reason), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			stateDir := shortWorkerDir(t, "ds-fb-")
			direct := newPipeDirectProvider()
			if tc.expectDirect {
				cAttr := tunnel.PathAttribution{
					Phases: tc.phases,
					Candidates: tunnel.CandidateCounts{
						Collected: tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 2, Srflx: 1}},
						Sent:      tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 2, Srflx: 1}},
						Accepted:  tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 1}},
					},
					SelectedPair: tc.selectedPair,
				}
				hAttr := tunnel.PathAttribution{
					Phases: tunnel.PhaseMilestones{
						GatherMS:          tc.phases.GatherMS + 3,
						FirstRemoteWaveMS: tc.phases.FirstRemoteWaveMS,
						ICESelectedMS:     tc.phases.ICESelectedMS,
						QUICMS:            tc.phases.QUICMS,
						LaneAuthMS:        tc.phases.LaneAuthMS,
					},
					Candidates: tunnel.CandidateCounts{
						Collected: tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 1}},
						Sent:      tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 1}},
						Accepted:  tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 2, Srflx: 1}},
					},
					SelectedPair: tc.selectedPair,
				}
				direct.callerDelayBeforeOK = 20 * time.Millisecond
				direct.callerAttr = &cAttr
				direct.hostAttr = &hAttr
				direct.callerErr = &lend.DirectFallbackError{
					Reason:      tc.reason,
					Err:         errors.New("forced reachability failure for " + string(tc.reason)),
					Attribution: &cAttr,
				}
				direct.hostErr = &lend.DirectFallbackError{
					Reason:      tc.reason,
					Err:         errors.New("host forced reachability failure for " + string(tc.reason)),
					Attribution: &hAttr,
				}
			}

			callerRep, workerRes, hist := runLendRoundTrip(
				t, ctx, brokerURL, stateDir,
				tc.callerTransport, tc.ownerTransport,
				1*time.Second, 1*time.Second, 10*time.Second,
				direct, "",
			)

			if callerRep.Path != tunnel.PathRelay || workerRes.Path != string(tunnel.PathRelay) {
				t.Fatalf("path = (%q,%q), want relay", callerRep.Path, workerRes.Path)
			}
			if callerRep.FallbackReason != tc.reason {
				t.Fatalf("caller FallbackReason = %q, want %q", callerRep.FallbackReason, tc.reason)
			}
			if workerRes.CloseReport == nil || workerRes.CloseReport.FallbackReason != tc.reason {
				t.Fatalf("owner FallbackReason = %+v, want %q", workerRes.CloseReport, tc.reason)
			}
			if callerRep.SetupMS <= 0 || callerRep.NegotiateMS <= 0 {
				t.Fatalf("caller expected nonzero setup_ms & negotiate_ms: %+v", callerRep)
			}
			if workerRes.CloseReport.SetupMS <= 0 || workerRes.CloseReport.NegotiateMS <= 0 {
				t.Fatalf("owner expected nonzero setup_ms & negotiate_ms: %+v", workerRes.CloseReport)
			}
			if tc.expectDirect {
				if callerRep.DirectAttemptMS <= 0 || workerRes.CloseReport.DirectAttemptMS <= 0 {
					t.Fatalf("expected nonzero direct_attempt_ms on both sides: caller=%d owner=%d",
						callerRep.DirectAttemptMS, workerRes.CloseReport.DirectAttemptMS)
				}
				// Verify setup_ms stayed strictly carrier WS setup (not inflated by failed direct attempt).
				if callerRep.NegotiateMS < callerRep.DirectAttemptMS {
					t.Fatalf("caller negotiate_ms (%d) < direct_attempt_ms (%d)", callerRep.NegotiateMS, callerRep.DirectAttemptMS)
				}
			} else {
				if direct.callerCalls.Load() != 0 || direct.hostCalls.Load() != 0 {
					t.Fatalf("forced_relay invoked DirectProvider: caller=%d host=%d", direct.callerCalls.Load(), direct.hostCalls.Load())
				}
				if callerRep.DirectAttemptMS != 0 || workerRes.CloseReport.DirectAttemptMS != 0 {
					t.Fatalf("forced_relay should have direct_attempt_ms=0, got caller=%d owner=%d",
						callerRep.DirectAttemptMS, workerRes.CloseReport.DirectAttemptMS)
				}
			}

			if hist.OwnerAttribution == nil || hist.CallerAttribution == nil {
				t.Fatalf("history missing separate owner/caller attribution: %+v", hist)
			}
			if hist.OwnerAttribution.FallbackReason != tc.reason || hist.CallerAttribution.FallbackReason != tc.reason {
				t.Fatalf("history fallback_reason mismatch: owner=%q caller=%q want=%q",
					hist.OwnerAttribution.FallbackReason, hist.CallerAttribution.FallbackReason, tc.reason)
			}
			if hist.OwnerAttribution.Phases.WSSetupMS <= 0 || hist.OwnerAttribution.Phases.CommitMS <= 0 {
				t.Fatalf("owner history missing ws_setup_ms/commit_ms: %+v", hist.OwnerAttribution.Phases)
			}
			if hist.CallerAttribution.Phases.WSSetupMS <= 0 || hist.CallerAttribution.Phases.CommitMS <= 0 {
				t.Fatalf("caller history missing ws_setup_ms/commit_ms: %+v", hist.CallerAttribution.Phases)
			}
			if tc.expectDirect {
				if hist.OwnerAttribution.Phases.GatherMS != tc.phases.GatherMS+3 ||
					hist.CallerAttribution.Phases.GatherMS != tc.phases.GatherMS {
					t.Fatalf("owner/caller gather_ms not kept separate: owner=%d caller=%d",
						hist.OwnerAttribution.Phases.GatherMS, hist.CallerAttribution.Phases.GatherMS)
				}
				if hist.OwnerAttribution.SelectedPair != tc.selectedPair || hist.CallerAttribution.SelectedPair != tc.selectedPair {
					t.Fatalf("selected_pair mismatch: owner=%+v caller=%+v want=%+v",
						hist.OwnerAttribution.SelectedPair, hist.CallerAttribution.SelectedPair, tc.selectedPair)
				}
			}
		})
	}
}

func TestNegotiateAbortFailuresNeverFallBack(t *testing.T) {
	abortCases := []struct {
		name string
		err  error
	}{
		{name: "approval_binding_failed", err: envelope.New(envelope.CodeApprovalBindingFailed, "tls pin mismatch")},
		{name: "ticket_invalid", err: envelope.New(envelope.CodeTicketInvalid, "bad ticket signature")},
		{name: "fence_mismatch", err: envelope.New(envelope.CodeFenceMismatch, "stale fence")},
		{name: "lease_expired", err: envelope.New(envelope.CodeLeaseExpired, "lease deadline crossed")},
		{name: "capability_unsupported", err: envelope.New(envelope.CodeCapabilityUnsupported, "unsupported policy")},
		{name: "guard_refused", err: envelope.New(envelope.CodeGuardRefused, "guard refused")},
		{name: "plain_signaling_error", err: errors.New("unexpected signaling EOF")},
	}

	_, brokerURL := startTestLendBroker(t)

	for _, tc := range abortCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			stateDir := shortWorkerDir(t, "ds-abort-")
			upstream := startFakeWorkerUpstream(t, "USB-ABORT-1", map[string]string{"ro.product.model": "Pixel_9"})

			sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
			if err != nil {
				t.Fatalf("NewCallerSecret: %v", err)
			}
			offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "adb shell echo hi", lend.CallerOfferOptions{
				Transport: lend.TransportAuto,
			})
			if err != nil {
				t.Fatalf("NewCallerOffer: %v", err)
			}
			waiting := make(chan struct{}, 2)
			offer.OnWaiting = func() {
				select {
				case waiting <- struct{}{}:
				default:
				}
			}
			type bootOut struct {
				res *lend.BootstrapResult
				err error
			}
			bootCh := make(chan bootOut, 1)
			go func() {
				br, berr := offer.WaitForGrantWithSignaling(ctx, nil)
				bootCh <- bootOut{res: br, err: berr}
			}()
			<-waiting

			inv := sec.Invitation()

			direct := newPipeDirectProvider()
			direct.callerErr = tc.err
			direct.hostErr = tc.err

			wDone := make(chan lend.WorkerResult, 1)
			go func() {
				res, _ := lend.RunWorker(ctx, inv, lend.WorkerConfig{
					HostDriver:        androidhost.Driver{},
					StateDir:          stateDir,
					ConfiguredBrokers: []string{brokerURL},
					MaxTTL:            10 * time.Minute,
					Transport:         lend.TransportAuto,
					Direct:            direct,
					DiscoverDevices: func(context.Context) ([]lend.DeviceOption, error) {
						return []lend.DeviceOption{{Serial: "USB-ABORT-1", State: "device", TransportID: 1}}, nil
					},
					DialUpstream: upstream.dialer(),
					StartControl: startTestControl,
					Presenter: lend.PresenterFunc(func(_ context.Context, _ lend.ConsentPrompt) (lend.ConsentSelection, error) {
						return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-ABORT-1", Rights: lend.RightsDebug, TTL: 2 * time.Minute}, nil
					}),
				})
				wDone <- res
			}()

			bo := <-bootCh
			if bo.err != nil {
				t.Fatalf("WaitForGrantWithSignaling: %v", bo.err)
			}
			bootRes := bo.res
			defer bootRes.Signaling.Close()

			var relayDials atomic.Int32
			baseDialer, err := lend.NewLendDataDialer(brokerURL, bootRes.Grant.DataRouteID, nil)
			if err != nil {
				t.Fatalf("NewLendDataDialer: %v", err)
			}
			countingDialer := tunnel.DataChannelDialer(func(dctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
				relayDials.Add(1)
				return baseDialer(dctx, leaseID, channel, role)
			})

			tk := bootRes.Grant.Ticket
			expWall := time.Unix(tk.ExpiresAtUnix, 0).UTC()
			ttl := expWall.Sub(time.Unix(tk.IssuedAtUnix, 0).UTC())
			leaseDL := tunnel.NewDualDeadline(tk.LeaseID, expWall, ttl, time.Now, nil)

			sess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
				Boot:       bootRes,
				Secret:     sec,
				DataDialer: countingDialer,
				Direct:     direct,
				LeaseDL:    leaseDL,
			})
			if err == nil {
				_ = sess.Close()
				t.Fatalf("expected abort for %s, got active session on %s", tc.name, sess.Path())
			}
			if relayDials.Load() != 0 {
				t.Fatalf("abort failure %s illegally dialed relay (%d dials)", tc.name, relayDials.Load())
			}
			_ = bootRes.Signaling.Close()

			wRes := <-wDone
			if wRes.CloseReport == nil {
				t.Fatal("worker missing CloseReport on pre-active abort")
			}
			if wRes.CloseReport.SetupMS != 0 {
				t.Fatalf("pre-active abort should preserve setup_ms=0 (no carrier setup), got %d", wRes.CloseReport.SetupMS)
			}
			if wRes.CloseReport.NegotiateMS <= 0 {
				t.Fatalf("pre-active abort should record nonzero negotiate_ms, got %+v", wRes.CloseReport)
			}
		})
	}
}

func TestNegotiateZeroSecretSentinelRegex(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, brokerURL := startTestLendBroker(t)
	stateDir := shortWorkerDir(t, "ds-sentinel-")

	const (
		sentinelIPv4 = "198.51.100.77"
		sentinelIPv6 = "2001:db8:cafe::42"
		sentinelPort = "54321"
		sentinelUser = "sentineluser"
		sentinelURL  = "https://sentineluser:secret@secret.example.invalid:54321/tok"
		sentinelSTUN = "stun:198.51.100.77:54321"
	)

	direct := newPipeDirectProvider()
	direct.callerDelayBeforeOK = 15 * time.Millisecond
	taintedCaller := &tunnel.PathAttribution{
		Phases: tunnel.PhaseMilestones{GatherMS: 12, FirstRemoteWaveMS: 20, ICESelectedMS: 45, QUICMS: 30},
		Candidates: tunnel.CandidateCounts{
			Collected: tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 2, Srflx: 1}},
		},
		SelectedPair: tunnel.SelectedPairAttribution{
			LocalType:  tunnel.CandidateType(sentinelIPv4),
			RemoteType: tunnel.CandidateType(sentinelURL),
			Family:     tunnel.AddressFamily(sentinelIPv6),
		},
	}
	taintedHost := &tunnel.PathAttribution{
		Phases: tunnel.PhaseMilestones{GatherMS: 10, FirstRemoteWaveMS: 19, ICESelectedMS: 44, QUICMS: 28},
		SelectedPair: tunnel.SelectedPairAttribution{
			LocalType:  tunnel.CandidateType(sentinelUser),
			RemoteType: tunnel.CandidateType(sentinelSTUN),
			Family:     tunnel.AddressFamily(sentinelIPv4 + ":" + sentinelPort),
		},
	}
	direct.callerAttr = taintedCaller
	direct.hostAttr = taintedHost
	direct.callerErr = &lend.DirectFallbackError{
		Reason:      tunnel.FallbackQUICFailed,
		Err:         errors.New("dial udp " + sentinelIPv4 + ":" + sentinelPort + " [" + sentinelIPv6 + "]:" + sentinelPort + " " + sentinelURL + " user=" + sentinelUser),
		Attribution: taintedCaller,
	}
	direct.hostErr = &lend.DirectFallbackError{
		Reason:      tunnel.FallbackQUICFailed,
		Err:         errors.New("accept udp " + sentinelIPv4 + ":" + sentinelPort + " " + sentinelSTUN + " user=" + sentinelUser),
		Attribution: taintedHost,
	}

	callerRep, workerRes, hist := runLendRoundTrip(
		t, ctx, brokerURL, stateDir,
		lend.TransportAuto, lend.TransportAuto,
		1*time.Second, 1*time.Second, 10*time.Second,
		direct, sentinelSTUN,
	)

	// Serialize Caller CloseReport, Owner CloseReport, OwnerAttribution,
	// CallerAttribution, and raw history.jsonl line.
	callerJSON, err := json.Marshal(callerRep)
	if err != nil {
		t.Fatalf("marshal caller CloseReport: %v", err)
	}
	ownerRepJSON, err := json.Marshal(workerRes.CloseReport)
	if err != nil {
		t.Fatalf("marshal owner CloseReport: %v", err)
	}
	attrBundleJSON, err := json.Marshal(struct {
		Owner  *lend.PathAttribution `json:"owner"`
		Caller *lend.PathAttribution `json:"caller"`
	}{
		Owner:  hist.OwnerAttribution,
		Caller: hist.CallerAttribution,
	})
	if err != nil {
		t.Fatalf("marshal history attributions: %v", err)
	}
	rawHistoryBytes, err := os.ReadFile(lend.HistoryPath(stateDir))
	if err != nil {
		t.Fatalf("read history.jsonl: %v", err)
	}

	// Zero regex matches for IPv4, IPv6, port, URL, and username across
	// CloseReport and attribution JSON payloads.
	zeroSecretRegexes := []*regexp.Regexp{
		regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`),
		regexp.MustCompile(`(?i)\b[0-9a-f]{1,4}:[0-9a-f:]*:[0-9a-f]{1,4}\b`),
		regexp.MustCompile(`[0-9A-Za-z\]]:\d{2,5}\b|\b54321\b`),
		regexp.MustCompile(`(?i)(?:https?|wss?|stun|turn)://|stun:[a-z0-9.-]+`),
		regexp.MustCompile(`(?i)sentineluser`),
	}
	for label, payload := range map[string]string{
		"caller_close_report":  string(callerJSON),
		"owner_close_report":   string(ownerRepJSON),
		"history_attributions": string(attrBundleJSON),
	} {
		for _, re := range zeroSecretRegexes {
			if m := re.FindString(payload); m != "" {
				t.Fatalf("%s leaked pattern %s match %q in: %s", label, re, m, payload)
			}
		}
	}

	// Verify none of the injected sentinels appear anywhere in history.jsonl
	// (including detail/cause/close_report/owner_attribution/caller_attribution).
	rawHistory := string(rawHistoryBytes)
	for _, needle := range []string{sentinelIPv4, sentinelIPv6, sentinelPort, sentinelUser, sentinelURL, sentinelSTUN} {
		if strings.Contains(rawHistory, needle) {
			t.Fatalf("history.jsonl leaked sentinel %q in: %s", needle, rawHistory)
		}
	}
}

type bootstrappedPair struct {
	sec        *lend.CallerSecret
	callerBoot *lend.BootstrapResult
	hostBoot   *lend.BootstrapResult
	hostPriv   ed25519.PrivateKey
	hostEph    *ecdh.PrivateKey
	leaseDL    *tunnel.DualDeadline
	ctlDL      *tunnel.DualDeadline
}

func setupPipeBootstrappedPair(
	t *testing.T,
	ctx context.Context,
	brokerURL string,
	callerTransport, ownerTransport lend.TransportMode,
) *bootstrappedPair {
	t.Helper()
	sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
	if err != nil {
		t.Fatalf("NewCallerSecret: %v", err)
	}
	offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "adb shell echo hi", lend.CallerOfferOptions{
		Transport: callerTransport,
	})
	if err != nil {
		t.Fatalf("NewCallerOffer: %v", err)
	}
	cPipe, hPipe := net.Pipe()
	type cRes struct {
		boot *lend.BootstrapResult
		err  error
	}
	cCh := make(chan cRes, 1)
	go func() {
		br, _, berr := offer.ServeBootstrapConnWithSignaling(ctx, cPipe, func() { _ = cPipe.Close() })
		cCh <- cRes{boot: br, err: berr}
	}()

	var (
		hostPriv ed25519.PrivateKey
		hostEph  *ecdh.PrivateKey
	)
	ownerSTUN := true
	hBoot, err := lend.RunProviderBootstrapWithSignaling(ctx, hPipe, sec.Invitation(), lend.ProviderBootstrapOptions{}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
		g, hp, he, gerr := lend.BuildSignedGrant(req, lend.GrantSpec{
			Serial:         "USB-PIPE-1",
			LeaseID:        "sl-pipe-1",
			Fence:          3,
			Rights:         lend.RightsDebug,
			TTL:            2 * time.Minute,
			IssuedAt:       time.Now().UTC(),
			OwnerTransport: ownerTransport,
			OwnerSTUN:      &ownerSTUN,
		})
		if gerr != nil {
			return lend.ProviderDecision{}, gerr
		}
		hostPriv = hp
		hostEph = he
		return lend.ProviderDecision{Grant: g}, nil
	})
	if err != nil {
		_ = cPipe.Close()
		_ = hPipe.Close()
		t.Fatalf("RunProviderBootstrapWithSignaling: %v", err)
	}
	cr := <-cCh
	if cr.err != nil {
		_ = hBoot.Signaling.Close()
		t.Fatalf("ServeBootstrapConnWithSignaling: %v", cr.err)
	}
	tk := hBoot.Grant.Ticket
	expWall := time.Unix(tk.ExpiresAtUnix, 0).UTC()
	ttl := expWall.Sub(time.Unix(tk.IssuedAtUnix, 0).UTC())
	leaseDL := tunnel.NewDualDeadline(tk.LeaseID, expWall, ttl, time.Now, nil)
	ctlDL := leaseDL.WithGrace(tunnel.DefaultCtlTerminalGrace)
	t.Cleanup(func() {
		if cr.boot != nil && cr.boot.Signaling != nil {
			_ = cr.boot.Signaling.Close()
		}
		if hBoot != nil && hBoot.Signaling != nil {
			_ = hBoot.Signaling.Close()
		}
	})
	return &bootstrappedPair{
		sec:        sec,
		callerBoot: cr.boot,
		hostBoot:   hBoot,
		hostPriv:   hostPriv,
		hostEph:    hostEph,
		leaseDL:    leaseDL,
		ctlDL:      ctlDL,
	}
}

func TestNegotiatePostAcceptCapClampsForcedRelayAndLateFallback(t *testing.T) {
	_, brokerURL := startTestLendBroker(t)

	stalledDialer := tunnel.DataChannelDialer(func(dctx context.Context, _, _, _ string) (*websocket.Conn, error) {
		<-dctx.Done()
		return nil, dctx.Err()
	})

	t.Run("forced_relay_short_post_accept_cap", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		bp := setupPipeBootstrappedPair(t, ctx, brokerURL, lend.TransportRelay, lend.TransportAuto)

		start := time.Now()
		if sess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			Boot:             bp.callerBoot,
			Secret:           bp.sec,
			DataDialer:       stalledDialer,
			RelayDialTimeout: 20 * time.Second,
			PostAcceptCap:    200 * time.Millisecond,
			LeaseDL:          bp.leaseDL,
			CtlDL:            bp.ctlDL,
		}); err == nil {
			_ = sess.Close()
			t.Fatal("expected forced relay caller abort under short PostAcceptCap")
		}
		if elapsed := time.Since(start); elapsed > 600*time.Millisecond {
			t.Fatalf("forced relay caller took %s, exceeded 200ms PostAcceptCap", elapsed)
		}

		hStart := time.Now()
		if res, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
			Boot:              bp.hostBoot,
			HostPriv:          bp.hostPriv,
			HostEphPriv:       bp.hostEph,
			ExpectedCallerPub: bp.sec.CallerPub,
			DataDialer:        stalledDialer,
			RelayDialTimeout:  20 * time.Second,
			PostAcceptCap:     200 * time.Millisecond,
			LeaseDL:           bp.leaseDL,
			CtlDL:             bp.ctlDL,
		}); err == nil {
			_ = res.Session.Close()
			t.Fatal("expected forced relay host abort under short PostAcceptCap")
		}
		if elapsed := time.Since(hStart); elapsed > 600*time.Millisecond {
			t.Fatalf("forced relay host took %s, exceeded 200ms PostAcceptCap", elapsed)
		}
	})

	t.Run("late_fallback_near_cap_clamps_relay_dial", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		bp := setupPipeBootstrappedPair(t, ctx, brokerURL, lend.TransportAuto, lend.TransportAuto)

		direct := newPipeDirectProvider()
		direct.callerDelayBeforeOK = 160 * time.Millisecond
		direct.callerErr = &lend.DirectFallbackError{Reason: tunnel.FallbackICETimeout, Err: errors.New("ice timeout")}
		direct.hostErr = &lend.DirectFallbackError{Reason: tunnel.FallbackICETimeout, Err: errors.New("host ice timeout")}

		hDone := make(chan time.Duration, 1)
		go func() {
			hs := time.Now()
			res, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
				Boot:              bp.hostBoot,
				HostPriv:          bp.hostPriv,
				HostEphPriv:       bp.hostEph,
				ExpectedCallerPub: bp.sec.CallerPub,
				DataDialer:        stalledDialer,
				Direct:            direct,
				DirectWaitCap:     320 * time.Millisecond,
				PostAcceptCap:     320 * time.Millisecond,
				RelayDialTimeout:  20 * time.Second,
				LeaseDL:           bp.leaseDL,
				CtlDL:             bp.ctlDL,
			})
			if err == nil && res.Session != nil {
				_ = res.Session.Close()
			}
			hDone <- time.Since(hs)
		}()

		cStart := time.Now()
		if sess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			Boot:                   bp.callerBoot,
			Secret:                 bp.sec,
			DataDialer:             stalledDialer,
			Direct:                 direct,
			DirectTimeout:          200 * time.Millisecond,
			DirectHandshakeTimeout: 200 * time.Millisecond,
			PostAcceptCap:          320 * time.Millisecond,
			RelayDialTimeout:       20 * time.Second,
			LeaseDL:                bp.leaseDL,
			CtlDL:                  bp.ctlDL,
		}); err == nil {
			_ = sess.Close()
			t.Fatal("expected late fallback relay dial to time out inside PostAcceptCap")
		}
		if cElapsed := time.Since(cStart); cElapsed > 700*time.Millisecond {
			t.Fatalf("late fallback caller took %s, exceeded 320ms PostAcceptCap", cElapsed)
		}
		if hElapsed := <-hDone; hElapsed > 700*time.Millisecond {
			t.Fatalf("late fallback host took %s, exceeded 320ms PostAcceptCap", hElapsed)
		}
	})
}

func TestNegotiateHostRacesCommitVsPathChooseAndSecurityErrorAndPhase1SigLost(t *testing.T) {
	_, brokerURL := startTestLendBroker(t)

	t.Run("phase2_concurrent_commit_vs_path_choose_single_commit", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		bp := setupPipeBootstrappedPair(t, ctx, brokerURL, lend.TransportAuto, lend.TransportAuto)

		var relayDials atomic.Int32
		baseDialer, err := lend.NewLendDataDialer(brokerURL, bp.hostBoot.Grant.DataRouteID, nil)
		if err != nil {
			t.Fatal(err)
		}
		countingDialer := tunnel.DataChannelDialer(func(dctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
			relayDials.Add(1)
			return baseDialer(dctx, leaseID, channel, role)
		})

		direct := newPipeDirectProvider()
		hostDirectReady := make(chan struct{}, 1)
		direct.onHostSessReady = func(_ *tunnel.Session) {
			select {
			case hostDirectReady <- struct{}{}:
			default:
			}
		}

		type hOut struct {
			res lend.HostNegotiateResult
			err error
		}
		hCh := make(chan hOut, 1)
		go func() {
			r, herr := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
				Boot:              bp.hostBoot,
				HostPriv:          bp.hostPriv,
				HostEphPriv:       bp.hostEph,
				ExpectedCallerPub: bp.sec.CallerPub,
				DataDialer:        countingDialer,
				Direct:            direct,
				DirectWaitCap:     2 * time.Second,
				LeaseDL:           bp.leaseDL,
				CtlDL:             bp.ctlDL,
			})
			hCh <- hOut{res: r, err: herr}
		}()

		cRes, err := direct.EstablishCaller(ctx, lend.DirectAttemptParams{
			Token:                  bp.callerBoot.Token,
			Signaling:              bp.callerBoot.Signaling,
			Ticket:                 bp.callerBoot.Grant.Ticket,
			CallerPriv:             bp.sec.CallerPriv,
			CallerDataPriv:         bp.sec.CallerDataPriv,
			ExpectedHostPub:        bp.callerBoot.Grant.HostPubKey,
			DirectTimeout:          2 * time.Second,
			DirectHandshakeTimeout: 2 * time.Second,
			Epoch:                  1,
		})
		if err != nil {
			t.Fatalf("EstablishCaller: %v", err)
		}
		defer cRes.Session.Close()
		<-hostDirectReady

		// Direct Commit completes -> CommitAck received -> then send
		// path_choose{relay}; Host MUST stay on direct and NEVER dial relay.
		if err := cRes.Session.SendCommit(ctx, cRes.Session.Path(), 1); err != nil {
			t.Fatalf("SendCommit: %v", err)
		}
		_ = bp.callerBoot.Signaling.SendChoose(ctx, lend.PathChoose{
			Path:    tunnel.PathRelay,
			Attempt: 1,
			Reason:  tunnel.FallbackICETimeout,
		})

		ho := <-hCh
		if ho.err != nil || ho.res.Session == nil {
			t.Fatalf("expected Host to stay on committed direct session, got err=%v", ho.err)
		}
		defer ho.res.Session.Close()
		if ho.res.Session.Path() != tunnel.PathDirectP2P {
			t.Fatalf("Host switched path to %q after direct Commit won", ho.res.Session.Path())
		}
		if relayDials.Load() != 0 {
			t.Fatalf("Host illegally dialed relay (%d) after direct Commit won", relayDials.Load())
		}
	})

	t.Run("phase1_non_reachability_error_vs_path_choose_aborts", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		bp := setupPipeBootstrappedPair(t, ctx, brokerURL, lend.TransportAuto, lend.TransportAuto)

		var relayDials atomic.Int32
		baseDialer, err := lend.NewLendDataDialer(brokerURL, bp.hostBoot.Grant.DataRouteID, nil)
		if err != nil {
			t.Fatal(err)
		}
		countingDialer := tunnel.DataChannelDialer(func(dctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
			relayDials.Add(1)
			return baseDialer(dctx, leaseID, channel, role)
		})

		direct := newPipeDirectProvider()
		direct.hostDelayBeforeErr = 35 * time.Millisecond
		direct.hostErr = envelope.New(envelope.CodeApprovalBindingFailed, "tls pin mismatch during direct handshake")

		type hOut struct {
			res lend.HostNegotiateResult
			err error
		}
		hCh := make(chan hOut, 1)
		go func() {
			r, herr := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
				Boot:              bp.hostBoot,
				HostPriv:          bp.hostPriv,
				HostEphPriv:       bp.hostEph,
				ExpectedCallerPub: bp.sec.CallerPub,
				DataDialer:        countingDialer,
				Direct:            direct,
				DirectWaitCap:     2 * time.Second,
				LeaseDL:           bp.leaseDL,
				CtlDL:             bp.ctlDL,
			})
			hCh <- hOut{res: r, err: herr}
		}()

		if err := bp.callerBoot.Signaling.SendChoose(ctx, lend.PathChoose{
			Path:    tunnel.PathRelay,
			Attempt: 1,
			Reason:  tunnel.FallbackQUICFailed,
		}); err != nil {
			t.Fatalf("SendChoose: %v", err)
		}

		ho := <-hCh
		if ho.err == nil {
			_ = ho.res.Session.Close()
			t.Fatal("expected Host abort on non-reachability security error, got active session")
		}
		if envelope.As(ho.err).Code != envelope.CodeApprovalBindingFailed {
			t.Fatalf("Host error code = %q (%v), want approval_binding_failed", envelope.As(ho.err).Code, ho.err)
		}
		if relayDials.Load() != 0 {
			t.Fatalf("Host illegally fell back to relay (%d dials) despite security error", relayDials.Load())
		}
	})

	t.Run("phase1_sig_lost_after_direct_commit_adopts_direct", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		bp := setupPipeBootstrappedPair(t, ctx, brokerURL, lend.TransportAuto, lend.TransportAuto)

		direct := newPipeDirectProvider()
		direct.hostDelayAfterSess = 25 * time.Millisecond

		type hOut struct {
			res lend.HostNegotiateResult
			err error
		}
		hCh := make(chan hOut, 1)
		go func() {
			r, herr := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
				Boot:              bp.hostBoot,
				HostPriv:          bp.hostPriv,
				HostEphPriv:       bp.hostEph,
				ExpectedCallerPub: bp.sec.CallerPub,
				Direct:            direct,
				DirectWaitCap:     2 * time.Second,
				LeaseDL:           bp.leaseDL,
				CtlDL:             bp.ctlDL,
			})
			hCh <- hOut{res: r, err: herr}
		}()

		cSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			Boot:                   bp.callerBoot,
			Secret:                 bp.sec,
			Direct:                 direct,
			DirectTimeout:          2 * time.Second,
			DirectHandshakeTimeout: 2 * time.Second,
			LeaseDL:                bp.leaseDL,
			CtlDL:                  bp.ctlDL,
		})
		if err != nil {
			t.Fatalf("NegotiateCallerSession: %v", err)
		}
		defer cSess.Close()

		ho := <-hCh
		if ho.err != nil || ho.res.Session == nil {
			t.Fatalf("Host Phase 1 sigLostCh dropped committed direct session: err=%v", ho.err)
		}
		defer ho.res.Session.Close()
		if ho.res.Session.Path() != tunnel.PathDirectP2P {
			t.Fatalf("Host path = %q, want direct_p2p", ho.res.Session.Path())
		}
	})
}

func TestNegotiateCallerOwnerDistinctFallbackReasonsPreserved(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, brokerURL := startTestLendBroker(t)
	stateDir := shortWorkerDir(t, "ds-distinct-fb-")

	direct := newPipeDirectProvider()
	direct.callerDelayBeforeOK = 25 * time.Millisecond
	direct.callerAttr = &tunnel.PathAttribution{
		Phases: tunnel.PhaseMilestones{GatherMS: 11, ICESelectedMS: 42, QUICMS: 200},
		SelectedPair: tunnel.SelectedPairAttribution{
			LocalType: tunnel.CandidateTypeSrflx, RemoteType: tunnel.CandidateTypeHost, Family: tunnel.AddrFamilyIPv4,
		},
	}
	direct.hostAttr = &tunnel.PathAttribution{
		Phases: tunnel.PhaseMilestones{GatherMS: 9, ICESelectedMS: 40},
		SelectedPair: tunnel.SelectedPairAttribution{
			LocalType: tunnel.CandidateTypeHost, RemoteType: tunnel.CandidateTypePrflx, Family: tunnel.AddrFamilyIPv4,
		},
	}
	direct.callerErr = &lend.DirectFallbackError{
		Reason:      tunnel.FallbackQUICHandshakeTimeout,
		Err:         errors.New("caller quic handshake timeout"),
		Attribution: direct.callerAttr,
	}
	direct.hostErr = &lend.DirectFallbackError{
		Reason:      tunnel.FallbackICEPairAborted,
		Err:         errors.New("host ice pair aborted"),
		Attribution: direct.hostAttr,
	}

	callerRep, workerRes, hist := runLendRoundTrip(
		t, ctx, brokerURL, stateDir,
		lend.TransportAuto, lend.TransportAuto,
		1*time.Second, 1*time.Second, 10*time.Second,
		direct, "",
	)

	if callerRep.FallbackReason != tunnel.FallbackQUICHandshakeTimeout {
		t.Fatalf("caller FallbackReason = %q, want quic_handshake_timeout", callerRep.FallbackReason)
	}
	if workerRes.CloseReport == nil || workerRes.CloseReport.FallbackReason != tunnel.FallbackQUICHandshakeTimeout {
		t.Fatalf("session CloseReport.FallbackReason = %+v, want quic_handshake_timeout", workerRes.CloseReport)
	}
	if hist.OwnerAttribution == nil || hist.CallerAttribution == nil {
		t.Fatalf("history missing separate attributions: %+v", hist)
	}
	if hist.OwnerAttribution.FallbackReason != tunnel.FallbackICEPairAborted {
		t.Fatalf("owner_attribution.fallback_reason = %q, want ice_pair_aborted (preserved local owner reason)", hist.OwnerAttribution.FallbackReason)
	}
	if hist.CallerAttribution.FallbackReason != tunnel.FallbackQUICHandshakeTimeout {
		t.Fatalf("caller_attribution.fallback_reason = %q, want quic_handshake_timeout", hist.CallerAttribution.FallbackReason)
	}
}

func TestNegotiateDirectCarrierSetupMSPreservedOnCommitFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, brokerURL := startTestLendBroker(t)
	stateDir := shortWorkerDir(t, "ds-commitfail-")
	upstream := startFakeWorkerUpstream(t, "USB-CF-1", map[string]string{"ro.product.model": "Pixel_9"})

	sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
	if err != nil {
		t.Fatalf("NewCallerSecret: %v", err)
	}
	offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "adb shell echo hi", lend.CallerOfferOptions{
		Transport: lend.TransportDirect,
	})
	if err != nil {
		t.Fatalf("NewCallerOffer: %v", err)
	}
	waiting := make(chan struct{}, 2)
	offer.OnWaiting = func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}
	type bootOut struct {
		res *lend.BootstrapResult
		err error
	}
	bootCh := make(chan bootOut, 1)
	go func() {
		br, berr := offer.WaitForGrantWithSignaling(ctx, nil)
		bootCh <- bootOut{res: br, err: berr}
	}()
	<-waiting

	direct := newPipeDirectProvider()
	wDone := make(chan lend.WorkerResult, 1)
	go func() {
		res, _ := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
			HostDriver:        androidhost.Driver{},
			StateDir:          stateDir,
			ConfiguredBrokers: []string{brokerURL},
			MaxTTL:            10 * time.Minute,
			Transport:         lend.TransportDirect,
			Direct:            direct,
			DirectWaitCap:     1 * time.Second,
			DiscoverDevices: func(context.Context) ([]lend.DeviceOption, error) {
				return []lend.DeviceOption{{Serial: "USB-CF-1", State: "device", TransportID: 3}}, nil
			},
			DialUpstream: upstream.dialer(),
			StartControl: startTestControl,
			Presenter: lend.PresenterFunc(func(_ context.Context, _ lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-CF-1", Rights: lend.RightsDebug, TTL: 2 * time.Minute}, nil
			}),
		})
		wDone <- res
	}()

	bo := <-bootCh
	if bo.err != nil {
		t.Fatalf("WaitForGrantWithSignaling: %v", bo.err)
	}
	bootRes := bo.res
	defer bootRes.Signaling.Close()

	cRes, err := direct.EstablishCaller(ctx, lend.DirectAttemptParams{
		Token:                  bootRes.Token,
		Signaling:              bootRes.Signaling,
		Ticket:                 bootRes.Grant.Ticket,
		CallerPriv:             sec.CallerPriv,
		CallerDataPriv:         sec.CallerDataPriv,
		ExpectedHostPub:        bootRes.Grant.HostPubKey,
		DirectTimeout:          2 * time.Second,
		DirectHandshakeTimeout: 2 * time.Second,
		Epoch:                  1,
	})
	if err != nil {
		t.Fatalf("EstablishCaller: %v", err)
	}
	_ = bootRes.Signaling.Close()
	_ = cRes.Session.Close()

	wRes := <-wDone
	if wRes.CloseReport == nil {
		t.Fatal("worker missing CloseReport on post-carrier Commit failure")
	}
	if wRes.CloseReport.SetupMS <= 0 {
		t.Fatalf("expected SetupMS > 0 when direct carrier completed before Commit failure, got %+v", wRes.CloseReport)
	}
	if wRes.CloseReport.NegotiateMS <= 0 {
		t.Fatalf("expected NegotiateMS > 0 on post-carrier Commit failure, got %+v", wRes.CloseReport)
	}
}

func TestNegotiateLostCommitAckAbortsWithoutFallbackAndRespectsPostAcceptCap(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, brokerURL := startTestLendBroker(t)
	bp := setupPipeBootstrappedPair(t, ctx, brokerURL, lend.TransportAuto, lend.TransportAuto)

	var callerRelayDials, hostRelayDials atomic.Int32
	baseDialer, err := lend.NewLendDataDialer(brokerURL, bp.hostBoot.Grant.DataRouteID, nil)
	if err != nil {
		t.Fatalf("NewLendDataDialer: %v", err)
	}
	callerDialer := tunnel.DataChannelDialer(func(dctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
		callerRelayDials.Add(1)
		return baseDialer(dctx, leaseID, channel, role)
	})
	hostDialer := tunnel.DataChannelDialer(func(dctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
		hostRelayDials.Add(1)
		return baseDialer(dctx, leaseID, channel, role)
	})

	direct := newPipeDirectProvider()
	var hostCommitted atomic.Bool

	type hOut struct {
		res lend.HostNegotiateResult
		err error
	}
	hCh := make(chan hOut, 1)
	go func() {
		res, herr := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
			Boot:              bp.hostBoot,
			HostPriv:          bp.hostPriv,
			HostEphPriv:       bp.hostEph,
			ExpectedCallerPub: bp.sec.CallerPub,
			DataDialer:        hostDialer,
			Direct:            direct,
			DirectWaitCap:     2 * time.Second,
			LeaseDL:           bp.leaseDL,
			CtlDL:             bp.ctlDL,
			OnHostCommit: func(_ tunnel.PathKind, _ uint64) error {
				// Owner accepts Commit, then drops CommitAck on hCtl before it
				// reaches Caller (true possible-prior-Commit / lost CommitAck).
				hostCommitted.Store(true)
				direct.dropHostCtlWrites.Store(true)
				return nil
			},
		})
		hCh <- hOut{res: res, err: herr}
	}()

	start := time.Now()
	sess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		Boot:                   bp.callerBoot,
		Secret:                 bp.sec,
		DataDialer:             callerDialer,
		Direct:                 direct,
		DirectTimeout:          200 * time.Millisecond,
		DirectHandshakeTimeout: 200 * time.Millisecond,
		PostAcceptCap:          400 * time.Millisecond,
		LeaseDL:                bp.leaseDL,
		CtlDL:                  bp.ctlDL,
	})
	elapsed := time.Since(start)
	if err == nil {
		_ = sess.Close()
		t.Fatal("expected Caller abort when CommitAck is dropped after Owner Commit")
	}
	if !hostCommitted.Load() {
		t.Fatal("Owner never reached OnHostCommit before CommitAck drop")
	}
	if elapsed > 700*time.Millisecond {
		t.Fatalf("lost CommitAck took %s, exceeded bounded 400ms PostAcceptCap", elapsed)
	}
	if callerRelayDials.Load() != 0 || hostRelayDials.Load() != 0 {
		t.Fatalf("lost CommitAck illegally fell back to relay: caller=%d host=%d",
			callerRelayDials.Load(), hostRelayDials.Load())
	}

	ho := <-hCh
	if ho.res.Session != nil {
		_ = ho.res.Session.Close()
	}
}

func TestPreviousALPNsRejectedCleanly(t *testing.T) {
	now := time.Now().UTC()

	t.Run("lend_alpn_v5_rejected", func(t *testing.T) {
		sec, err := lend.NewCallerSecret("https://broker.example.test/slot", 5*time.Minute, now)
		if err != nil {
			t.Fatal(err)
		}
		pPub, pPriv, err := sec.Invitation().RecipientKey()
		if err != nil {
			t.Fatal(err)
		}
		srvCfg, err := lend.CallerServerTLSConfig(sec.CallerPriv, pPub, now)
		if err != nil {
			t.Fatal(err)
		}
		cliCfg, err := lend.ProviderClientTLSConfig(pPriv, sec.CallerPub, now)
		if err != nil {
			t.Fatal(err)
		}
		cliCfg.NextProtos = []string{"device-slot-lend/5"}

		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()
		srvErrCh := make(chan error, 1)
		go func() {
			s := tls.Server(c1, srvCfg)
			srvErrCh <- s.Handshake()
		}()
		cliErr := tls.Client(c2, cliCfg).Handshake()
		srvErr := <-srvErrCh
		if cliErr == nil && srvErr == nil {
			t.Fatal("expected TLS ALPN rejection for previous device-slot-lend/5")
		}
	})

	t.Run("direct_alpn_v6_rejected", func(t *testing.T) {
		hPub, hPriv, err := tunnel.GenerateEd25519Keypair()
		if err != nil {
			t.Fatal(err)
		}
		cPub, cPriv, err := tunnel.GenerateEd25519Keypair()
		if err != nil {
			t.Fatal(err)
		}
		srvCfg, err := lend.DirectServerTLSConfig(hPriv, cPub, now)
		if err != nil {
			t.Fatal(err)
		}
		cliCfg, err := lend.DirectClientTLSConfig(cPriv, hPub, now)
		if err != nil {
			t.Fatal(err)
		}
		cliCfg.NextProtos = []string{"device-slot-data/6"}

		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()
		srvErrCh := make(chan error, 1)
		go func() {
			s := tls.Server(c1, srvCfg)
			srvErrCh <- s.Handshake()
		}()
		cliErr := tls.Client(c2, cliCfg).Handshake()
		srvErr := <-srvErrCh
		if cliErr == nil && srvErr == nil {
			t.Fatal("expected TLS ALPN rejection for previous device-slot-data/6")
		}
	})
}

// codex S2-2: in auto mode the Caller signals relay_dial early, the Host's
// relay dial fails, and the direct attempt then completes and commits. The
// Host must return the direct session, not wait on the finished relay dial.
func TestNegotiateHostRelayFailsThenDirectCommits(t *testing.T) {
	_, brokerURL := startTestLendBroker(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	bp := setupPipeBootstrappedPair(t, ctx, brokerURL, lend.TransportAuto, lend.TransportAuto)
	failDialer := tunnel.DataChannelDialer(func(context.Context, string, string, string) (*websocket.Conn, error) {
		return nil, errors.New("relay unreachable")
	})
	direct := newPipeDirectProvider()
	direct.callerDelayBeforeOK = 400 * time.Millisecond

	type hOut struct {
		res lend.HostNegotiateResult
		err error
	}
	hCh := make(chan hOut, 1)
	go func() {
		r, herr := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
			Boot:              bp.hostBoot,
			HostPriv:          bp.hostPriv,
			HostEphPriv:       bp.hostEph,
			ExpectedCallerPub: bp.sec.CallerPub,
			DataDialer:        failDialer,
			Direct:            direct,
			DirectWaitCap:     3 * time.Second,
			LeaseDL:           bp.leaseDL,
			CtlDL:             bp.ctlDL,
		})
		hCh <- hOut{res: r, err: herr}
	}()
	cSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		Boot:               bp.callerBoot,
		Secret:             bp.sec,
		DataDialer:         failDialer,
		Direct:             direct,
		HappyEyeballsDelay: 50 * time.Millisecond,
		LeaseDL:            bp.leaseDL,
		CtlDL:              bp.ctlDL,
	})
	if err != nil {
		t.Fatalf("caller: %v", err)
	}
	defer cSess.Close()
	if p := cSess.Path(); p == tunnel.PathRelay {
		t.Fatalf("caller committed %s, want direct", p)
	}
	select {
	case h := <-hCh:
		if h.err != nil {
			t.Fatalf("host: %v", h.err)
		}
		defer h.res.Session.Close()
		if p := h.res.Session.Path(); p == tunnel.PathRelay {
			t.Fatalf("host committed %s, want direct", p)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("host did not return after the direct commit (waiting on a finished relay dial)")
	}
}

// lateSecurityCaller is a direct provider whose Caller attempt reports a
// security failure after relay is ready, even when cancelled.
type lateSecurityCaller struct {
	*pipeDirectProvider
	after time.Duration
}

func (l lateSecurityCaller) EstablishCaller(context.Context, lend.DirectAttemptParams) (*lend.DirectResult, error) {
	time.Sleep(l.after)
	return &lend.DirectResult{}, envelope.New(envelope.CodeApprovalBindingFailed, "tls pin mismatch")
}

// codex S2-3: relay commits first under Happy Eyeballs while the direct
// attempt then reports a security/policy failure: the lease aborts instead
// of committing relay.
func TestNegotiateCallerRelayWinStillAbortsOnDirectSecurityError(t *testing.T) {
	_, brokerURL := startTestLendBroker(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	bp := setupPipeBootstrappedPair(t, ctx, brokerURL, lend.TransportAuto, lend.TransportAuto)
	dialer, err := lend.NewLendDataDialer(brokerURL, bp.hostBoot.Grant.DataRouteID, nil)
	if err != nil {
		t.Fatal(err)
	}
	direct := lateSecurityCaller{pipeDirectProvider: newPipeDirectProvider(), after: 1500 * time.Millisecond}
	go func() {
		r, herr := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
			Boot:              bp.hostBoot,
			HostPriv:          bp.hostPriv,
			HostEphPriv:       bp.hostEph,
			ExpectedCallerPub: bp.sec.CallerPub,
			DataDialer:        dialer,
			Direct:            direct,
			DirectWaitCap:     3 * time.Second,
			LeaseDL:           bp.leaseDL,
			CtlDL:             bp.ctlDL,
		})
		if herr == nil && r.Session != nil {
			_ = r.Session.Close()
		}
	}()
	sess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		Boot:               bp.callerBoot,
		Secret:             bp.sec,
		DataDialer:         dialer,
		Direct:             direct,
		HappyEyeballsDelay: 50 * time.Millisecond,
		LeaseDL:            bp.leaseDL,
		CtlDL:              bp.ctlDL,
	})
	if err == nil {
		p := sess.Path()
		_ = sess.Close()
		t.Fatalf("caller committed %s despite a direct security failure", p)
	}
	if c := envelope.As(err).Code; c != envelope.CodeApprovalBindingFailed {
		t.Fatalf("caller error code = %v (%v), want approval_binding_failed", c, err)
	}
}
