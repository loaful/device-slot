package lend_test

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/json"
	"errors"
	"github.com/loaful/device-slot/internal/adbcap"
	"github.com/loaful/device-slot/internal/androidhost"
	"github.com/loaful/device-slot/internal/leaseconn/leasetest"
	"net"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/tunnel"
)

func runLendRoundTrip(
	t *testing.T,
	ctx context.Context,
	brokerURL string,
	stateDir string,
	callerTransport lend.TransportMode,
	ownerTransport lend.TransportMode,
	callerDirectTimeout time.Duration,
	callerLimit time.Duration,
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
			HostDriver:        androidhost.Driver{},
			OpenLease:         leasetest.Open,
			StateDir:          stateDir,
			ConfiguredBrokers: []string{brokerURL},
			MaxTTL:            10 * time.Minute,
			Transport:         ownerTransport,
			STUNURI:           stunURI,
			Direct:            direct,
			DiscoverDevices: func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) {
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
		})
		wCh <- wOut{res: res, err: err}
	}()

	bo := <-bootCh
	if bo.err != nil {
		t.Fatalf("WaitForGrantWithSignaling: %v", bo.err)
	}
	bootRes := bo.res
	defer bootRes.Signaling.Close()

	tk := bootRes.Grant.Ticket
	leaseDL, ctlDL := leaseDeadlines(tk, nil, nil)
	neg, err := lend.Negotiate(ctx, lend.NegotiateParams{
		Boot: bootRes, Key: sec.CallerPriv, Broker: brokerURL, Open: leasetest.Open, Direct: direct,
		STUNURI: stunURI, DirectTimeout: callerDirectTimeout, Limit: callerLimit,
		LeaseDL: leaseDL, CtlDL: ctlDL,
	})
	if err != nil {
		t.Fatalf("Negotiate: %v", err)
	}
	callerSess := neg.Lease

	rs := adbcap.NewRemoteSession(tk, callerSess, adbcap.RemoteSessionOptions{})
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
			direct := newFakeDirect()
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
				direct.caller.after = 20 * time.Millisecond
				direct.caller.attr = &cAttr
				direct.host.attr = &hAttr
				direct.caller.err = &lend.DirectFallbackError{
					Reason:      tc.reason,
					Err:         errors.New("forced reachability failure for " + string(tc.reason)),
					Attribution: &cAttr,
				}
				direct.host.err = &lend.DirectFallbackError{
					Reason:      tc.reason,
					Err:         errors.New("host forced reachability failure for " + string(tc.reason)),
					Attribution: &hAttr,
				}
			}

			callerRep, workerRes, hist := runLendRoundTrip(
				t, ctx, brokerURL, stateDir,
				tc.callerTransport, tc.ownerTransport,
				1*time.Second, 10*time.Second,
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
				if direct.caller.rounds.Load() != 0 || direct.host.rounds.Load() != 0 {
					t.Fatalf("forced_relay invoked DirectProvider: caller=%d host=%d", direct.caller.rounds.Load(), direct.host.rounds.Load())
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

	for _, tc := range abortCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			b := startRoomBroker(t)
			brokerURL := b.url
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

			direct := newFakeDirect()
			direct.caller.err = tc.err
			direct.host.err = tc.err

			wDone := make(chan lend.WorkerResult, 1)
			go func() {
				res, _ := lend.RunWorker(ctx, inv, lend.WorkerConfig{
					HostDriver:        androidhost.Driver{},
					OpenLease:         leasetest.Open,
					StateDir:          stateDir,
					ConfiguredBrokers: []string{brokerURL},
					MaxTTL:            10 * time.Minute,
					Transport:         lend.TransportAuto,
					Direct:            direct,
					DiscoverDevices: func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) {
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

			leaseDL, ctlDL := leaseDeadlines(bootRes.Grant.Ticket, nil, nil)
			neg, err := lend.Negotiate(ctx, lend.NegotiateParams{
				Boot: bootRes, Key: sec.CallerPriv, Broker: b.url, Open: leasetest.Open, Direct: direct,
				LeaseDL: leaseDL, CtlDL: ctlDL,
			})
			if err == nil {
				t.Fatalf("expected abort for %s, got an active lease on %s", tc.name, neg.Lease.Path())
			}
			_ = bootRes.Signaling.Close()

			wRes := <-wDone
			if wRes.CloseReport == nil {
				t.Fatal("worker missing CloseReport on pre-active abort")
			}
			if wRes.CloseReport.SetupMS != 0 {
				t.Fatalf("pre-active abort should preserve setup_ms=0 (no carrier setup), got %d", wRes.CloseReport.SetupMS)
			}
			if n := b.rooms.Load(); n != 0 {
				t.Fatalf("abort failure %s illegally joined the relay (%d sockets)", tc.name, n)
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

	direct := newFakeDirect()
	direct.caller.after = 15 * time.Millisecond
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
	direct.caller.attr = taintedCaller
	direct.host.attr = taintedHost
	direct.caller.err = &lend.DirectFallbackError{
		Reason:      tunnel.FallbackQUICFailed,
		Err:         errors.New("dial udp " + sentinelIPv4 + ":" + sentinelPort + " [" + sentinelIPv6 + "]:" + sentinelPort + " " + sentinelURL + " user=" + sentinelUser),
		Attribution: taintedCaller,
	}
	direct.host.err = &lend.DirectFallbackError{
		Reason:      tunnel.FallbackQUICFailed,
		Err:         errors.New("accept udp " + sentinelIPv4 + ":" + sentinelPort + " " + sentinelSTUN + " user=" + sentinelUser),
		Attribution: taintedHost,
	}

	callerRep, workerRes, hist := runLendRoundTrip(
		t, ctx, brokerURL, stateDir,
		lend.TransportAuto, lend.TransportAuto,
		1*time.Second, 10*time.Second,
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
	leaseDL    *tunnel.DualDeadline
	ctlDL      *tunnel.DualDeadline

	callerClosed, hostClosed *atomic.Bool // the ends of /v1/lend
}

// leaseDeadlines are the deadlines of a ticket on the given clocks.
func leaseDeadlines(tk *tunnel.Ticket, now func() time.Time, mono func() time.Duration) (lease, ctl *tunnel.DualDeadline) {
	exp := time.Unix(tk.ExpiresAtUnix, 0).UTC()
	lease = tunnel.NewDualDeadline(tk.LeaseID, exp, exp.Sub(time.Unix(tk.IssuedAtUnix, 0).UTC()), now, mono)
	return lease, lease.WithGrace(tunnel.DefaultCtlTerminalGrace)
}

// closeWatch notes the end of a connection.
type closeWatch struct {
	net.Conn
	closed atomic.Bool
}

func (c *closeWatch) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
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
	a, b := net.Pipe()
	cPipe, hPipe := &closeWatch{Conn: a}, &closeWatch{Conn: b}
	type cRes struct {
		boot *lend.BootstrapResult
		err  error
	}
	cCh := make(chan cRes, 1)
	go func() {
		br, _, berr := offer.ServeBootstrapConnWithSignaling(ctx, cPipe, func() { _ = cPipe.Close() })
		cCh <- cRes{boot: br, err: berr}
	}()

	var hostPriv ed25519.PrivateKey
	ownerSTUN := true
	hBoot, err := lend.RunProviderBootstrapWithSignaling(ctx, hPipe, sec.Invitation(), lend.ProviderBootstrapOptions{}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
		g, hp, _, gerr := lend.BuildSignedGrant(req, lend.GrantSpec{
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
	leaseDL, ctlDL := leaseDeadlines(hBoot.Grant.Ticket, nil, nil)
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
		leaseDL:    leaseDL,
		ctlDL:      ctlDL,

		callerClosed: &cPipe.closed, hostClosed: &hPipe.closed,
	}
}

func TestNegotiateCallerOwnerDistinctFallbackReasonsPreserved(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, brokerURL := startTestLendBroker(t)
	stateDir := shortWorkerDir(t, "ds-distinct-fb-")

	direct := newFakeDirect()
	direct.caller.after = 25 * time.Millisecond
	direct.caller.attr = &tunnel.PathAttribution{
		Phases: tunnel.PhaseMilestones{GatherMS: 11, ICESelectedMS: 42, QUICMS: 200},
		SelectedPair: tunnel.SelectedPairAttribution{
			LocalType: tunnel.CandidateTypeSrflx, RemoteType: tunnel.CandidateTypeHost, Family: tunnel.AddrFamilyIPv4,
		},
	}
	direct.host.attr = &tunnel.PathAttribution{
		Phases: tunnel.PhaseMilestones{GatherMS: 9, ICESelectedMS: 40},
		SelectedPair: tunnel.SelectedPairAttribution{
			LocalType: tunnel.CandidateTypeHost, RemoteType: tunnel.CandidateTypePrflx, Family: tunnel.AddrFamilyIPv4,
		},
	}
	direct.caller.err = &lend.DirectFallbackError{
		Reason:      tunnel.FallbackQUICHandshakeTimeout,
		Err:         errors.New("caller quic handshake timeout"),
		Attribution: direct.caller.attr,
	}
	direct.host.err = &lend.DirectFallbackError{
		Reason:      tunnel.FallbackICEPairAborted,
		Err:         errors.New("host ice pair aborted"),
		Attribution: direct.host.attr,
	}

	callerRep, workerRes, hist := runLendRoundTrip(
		t, ctx, brokerURL, stateDir,
		lend.TransportAuto, lend.TransportAuto,
		1*time.Second, 10*time.Second,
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

// Both sides' own milestones of a direct first route reach the history
// separately, next to what the transport itself took.
func TestNegotiateDirectAttributionIsTwoSided(t *testing.T) {
	if lend.DefaultDirectTimeout != 5*time.Second {
		t.Fatalf("DefaultDirectTimeout = %s, want 5s", lend.DefaultDirectTimeout)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, brokerURL := startTestLendBroker(t)
	stateDir := shortWorkerDir(t, "ds-split-")

	direct := newFakeDirect()
	direct.caller.after = 230 * time.Millisecond
	counts := tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 2, Srflx: 1}}
	direct.caller.attr = &tunnel.PathAttribution{
		Phases:       tunnel.PhaseMilestones{GatherMS: 12, FirstRemoteWaveMS: 28, ICESelectedMS: 140},
		Candidates:   tunnel.CandidateCounts{Collected: counts, Sent: counts, Accepted: counts},
		SelectedPair: tunnel.SelectedPairAttribution{LocalType: tunnel.CandidateTypeSrflx, RemoteType: tunnel.CandidateTypeHost, Family: tunnel.AddrFamilyIPv4},
	}
	direct.host.attr = &tunnel.PathAttribution{
		Phases:       tunnel.PhaseMilestones{GatherMS: 9, FirstRemoteWaveMS: 21, ICESelectedMS: 138},
		Candidates:   tunnel.CandidateCounts{Collected: counts, Sent: counts, Accepted: counts},
		SelectedPair: tunnel.SelectedPairAttribution{LocalType: tunnel.CandidateTypeHost, RemoteType: tunnel.CandidateTypeSrflx, Family: tunnel.AddrFamilyIPv4},
	}
	callerRep, workerRes, hist := runLendRoundTrip(t, ctx, brokerURL, stateDir, lend.TransportAuto, lend.TransportAuto, 300*time.Millisecond, 5*time.Second, direct, "")

	if got := direct.caller.first.Timeout; got != 300*time.Millisecond {
		t.Fatalf("the Caller's round got %s, want its direct timeout", got)
	}
	if got := direct.host.first.Timeout; got <= 5*time.Second || got > lend.DefaultPostAcceptNegotiationCap {
		t.Fatalf("the Host's round got %s, want the whole negotiation", got)
	}
	if callerRep.Path != tunnel.PathDirectP2P || workerRes.Path != string(tunnel.PathDirectP2P) {
		t.Fatalf("path mismatch: caller=%q owner=%q, want direct_p2p", callerRep.Path, workerRes.Path)
	}
	if callerRep.FallbackReason != "" || callerRep.NegotiateMS < 200 || callerRep.DirectAttemptMS < 200 {
		t.Fatalf("expected no fallback and caller negotiate_ms/direct_attempt_ms >= 200ms, got %+v", callerRep)
	}
	o, c := hist.OwnerAttribution, hist.CallerAttribution
	if o == nil || c == nil {
		t.Fatalf("history missing separate attributions: owner=%+v caller=%+v", o, c)
	}
	if o.Phases.ICESelectedMS != 138 || c.Phases.ICESelectedMS != 140 {
		t.Fatalf("owner/caller ice_selected_ms mixed up: owner=%d caller=%d", o.Phases.ICESelectedMS, c.Phases.ICESelectedMS)
	}
	for side, a := range map[string]*lend.PathAttribution{"owner": o, "caller": c} {
		if a.Phases.QUICMS <= 0 || a.Phases.CommitMS <= 0 || a.Phases.WSSetupMS != 0 || a.FallbackReason != "" {
			t.Fatalf("%s: want quic_ms and commit_ms without a relay, got %+v", side, a)
		}
	}
	if o.SelectedPair != direct.host.attr.SelectedPair || c.SelectedPair != direct.caller.attr.SelectedPair {
		t.Fatalf("selected pair attribution mismatch: owner=%+v caller=%+v", o.SelectedPair, c.SelectedPair)
	}
}

// Limit bounds the whole negotiation on both sides, however long the relay
// itself might be waited for.
func TestNegotiateLimitBoundsRelayDial(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mode   lend.TransportMode
		direct func() *fakeDirect
	}{
		{"forced relay", lend.TransportRelay, newFakeDirect},
		{"after a failed round", lend.TransportAuto, func() *fakeDirect {
			d := newFakeDirect()
			d.caller.after, d.caller.err = 160*time.Millisecond, noPair(tunnel.FallbackICETimeout)
			d.host.err = noPair(tunnel.FallbackICETimeout)
			return d
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := startRoomBroker(t)
			b.setRoom(stalledRoom)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			bp := setupPipeBootstrappedPair(t, ctx, b.url, tc.mode, lend.TransportAuto)
			c, h := negotiateBoth(t, ctx, bp, b.url, tc.direct(), func(_ bool, p *lend.NegotiateParams) {
				p.Limit, p.RelayDialTimeout = 400*time.Millisecond, 20*time.Second
			})
			for side, n := range map[string]negotiated{"caller": c, "host": h} {
				if envelope.As(n.err).Code != envelope.CodeBrokerUnreachable || n.Lease != nil {
					t.Fatalf("%s: %v", side, n.err)
				}
				if n.took > time.Second {
					t.Fatalf("%s took %s with a limit of 400 ms", side, n.took)
				}
			}
			if c.Phase != tunnel.PhaseRelayDial || c.Cause != tunnel.CauseTransportError {
				t.Fatalf("caller reports phase %q, cause %q", c.Phase, c.Cause)
			}
		})
	}
	t.Run("the lease expires first", func(t *testing.T) {
		b := startRoomBroker(t)
		b.setRoom(stalledRoom)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		bp := setupPipeBootstrappedPair(t, ctx, b.url, lend.TransportRelay, lend.TransportAuto)
		p := bp.params(true, b.url, nil)
		p.LeaseDL = tunnel.NewDualDeadline("sl-pipe-1", time.Now().Add(400*time.Millisecond), 400*time.Millisecond, nil, nil)
		c := <-negotiate(t, ctx, p)
		if envelope.As(c.err).Code != envelope.CodeLeaseExpired || c.Cause != tunnel.CauseExpired || c.took > time.Second {
			t.Fatalf("caller: %v (%s) after %s", c.err, c.Cause, c.took)
		}
	})
	t.Run("relay dial timeout", func(t *testing.T) {
		b := startRoomBroker(t)
		b.setRoom(stalledRoom)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		bp := setupPipeBootstrappedPair(t, ctx, b.url, lend.TransportRelay, lend.TransportAuto)
		p := bp.params(true, b.url, nil)
		p.RelayDialTimeout = 300 * time.Millisecond
		c := <-negotiate(t, ctx, p)
		if envelope.As(c.err).Code != envelope.CodeBrokerUnreachable || c.took > time.Second {
			t.Fatalf("caller: %v after %s", c.err, c.took)
		}
	})
}

// What the peer or the network does around the commit of a direct lease.
func TestNegotiateHostRaces(t *testing.T) {
	start := func(t *testing.T, direct *fakeDirect) (context.Context, *roomBroker, *bootstrappedPair, <-chan negotiated) {
		b := startRoomBroker(t)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		t.Cleanup(cancel)
		bp := setupPipeBootstrappedPair(t, ctx, b.url, lend.TransportAuto, lend.TransportAuto)
		return ctx, b, bp, negotiate(t, ctx, bp.params(false, b.url, direct))
	}
	choose := lend.PathChoose{Path: tunnel.PathRelay, Attempt: 1, Reason: tunnel.FallbackICETimeout}

	// A path_choose that arrives after the commit opens no room. The
	// Caller here never closes /v1/lend, so the Host still reads it.
	for _, path := range []tunnel.PathKind{tunnel.PathDirectP2P, tunnel.PathTurnUDP} {
		t.Run("path_choose after a commit on "+string(path), func(t *testing.T) {
			direct := newFakeDirect()
			direct.path = path
			ctx, b, bp, hostCh := start(t, direct)
			// The Caller's half without Negotiate, so that /v1/lend stays open.
			lease, err := leasetest.Open(lend.LeaseConfig{
				Caller: true, Transport: lend.TransportAuto, LeaseTerms: lend.LeaseTerms{Ticket: bp.callerBoot.Grant.Ticket}, Key: bp.sec.CallerPriv,
				Secret: bp.callerBoot.Secret, Broker: b.url,
				Round: func(ctx context.Context, r lend.RoundRequest) (lend.UDPRoute, *tunnel.PathAttribution, error) {
					return direct.Round(ctx, lend.RoundParams{Token: bp.callerBoot.Token, RoundRequest: r})
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			if _, err := lease.FirstRound(ctx, lend.RoundRequest{}); err != nil {
				t.Fatal(err)
			}
			if err := lease.Handshake(ctx); err != nil {
				t.Fatal(err)
			}
			h := <-hostCh
			if h.err != nil || h.Lease.Path() != path {
				t.Fatalf("host: %v", h.err)
			}
			if err := bp.callerBoot.Signaling.SendChoose(ctx, choose); err != nil {
				t.Fatal(err)
			}
			echo(t, ctx, lease, h.Lease, "still on the first route")
			time.Sleep(100 * time.Millisecond)
			if n := b.rooms.Load(); n != 0 || h.Lease.Path() != path {
				t.Fatalf("host on %s with %d room sockets after a late path_choose", h.Lease.Path(), n)
			}
		})
	}

	t.Run("a security failure beats path_choose", func(t *testing.T) {
		direct := newFakeDirect()
		direct.host.after = 35 * time.Millisecond
		direct.host.err = envelope.New(envelope.CodeApprovalBindingFailed, "tls pin mismatch")
		ctx, b, bp, hostCh := start(t, direct)
		b.setRoom(stalledRoom)
		if err := bp.callerBoot.Signaling.SendChoose(ctx, choose); err != nil {
			t.Fatal(err)
		}
		h := <-hostCh
		if envelope.As(h.err).Code != envelope.CodeApprovalBindingFailed || h.Lease != nil {
			t.Fatalf("host: %v, want approval_binding_failed", h.err)
		}
	})

	t.Run("the caller closes /v1/lend right after the commit", func(t *testing.T) {
		direct := newFakeDirect()
		ctx, b, bp, hostCh := start(t, direct)
		c := <-negotiate(t, ctx, bp.params(true, b.url, direct))
		h := <-hostCh
		mustBoth(t, c, h)
		eventually(t, time.Second, "the Caller's /v1/lend closed", bp.callerClosed.Load)
		echo(t, ctx, c.Lease, h.Lease, "kept")
		if h.Lease.Path() != tunnel.PathDirectP2P {
			t.Fatalf("host path = %q, want direct_p2p", h.Lease.Path())
		}
	})

	t.Run("/v1/lend lost before any route", func(t *testing.T) {
		direct := newFakeDirect()
		direct.host.after = 5 * time.Second
		_, b, bp, hostCh := start(t, direct)
		_ = bp.callerBoot.Signaling.Close()
		h := <-hostCh
		if envelope.As(h.err).Code != envelope.CodeBrokerUnreachable || h.took > time.Second || b.rooms.Load() != 0 {
			t.Fatalf("host: %v after %s", h.err, h.took)
		}
	})
}

// A message of the exchange that makes the lease is lost with the route it was
// sent on. No second lease may begin: the same one gets the message over the
// room, or, where there is none, the side that waits for it has no lease.
func TestNegotiateLostConfirmationNeverMakesASecondLease(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mode   lend.TransportMode
		caller bool // the Caller's last word is lost, not the Host's answer
	}{
		{"auto, the answer", lend.TransportAuto, false},
		{"auto, the last word", lend.TransportAuto, true},
		{"direct, the answer", lend.TransportDirect, false},
		{"direct, the last word", lend.TransportDirect, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := startRoomBroker(t)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			bp := setupPipeBootstrappedPair(t, ctx, b.url, tc.mode, lend.TransportAuto)
			direct := newFakeDirect()
			var checks, opened atomic.Int32
			const limit = 900 * time.Millisecond
			c, h := negotiateBoth(t, ctx, bp, b.url, direct, func(caller bool, p *lend.NegotiateParams) {
				p.Open = func(cfg lend.LeaseConfig) (lend.Lease, error) {
					opened.Add(1)
					return leasetest.Open(cfg)
				}
				if caller {
					p.RelayAfter = -1
				}
				if tc.mode == lend.TransportDirect {
					p.Limit = limit
				}
				if caller != tc.caller {
					return
				}
				p.CheckFence = func(string, uint64) error {
					// The first check is before the handshake, the second
					// right before this side's message.
					if checks.Add(1) == 2 {
						if caller {
							direct.caller.lost.Store(true)
						} else {
							direct.host.lost.Store(true)
						}
					}
					return nil
				}
			})
			if n := opened.Load(); n != 2 {
				t.Fatalf("%d leases opened, want one on each side", n)
			}
			if tc.mode == lend.TransportAuto {
				if c.err != nil || h.err != nil || b.rooms.Load() == 0 {
					t.Fatalf("caller: %v, host: %v, %d room sockets", c.err, h.err, b.rooms.Load())
				}
				echo(t, ctx, c.Lease, h.Lease, "the same lease")
				return
			}
			if h.err == nil || h.took > limit+600*time.Millisecond {
				t.Fatalf("host: %v after %s, want none by its %s limit", h.err, h.took, limit)
			}
			if !tc.caller {
				if c.err == nil || c.took > limit+600*time.Millisecond {
					t.Fatalf("caller: %v after %s, want none by its %s limit", c.err, c.took, limit)
				}
			}
		})
	}
}

// A relay that cannot be reached does not end a lease whose direct round
// still goes on.
func TestNegotiateRelayFailsThenDirectCommits(t *testing.T) {
	b := startRoomBroker(t)
	b.setRoom(refusedRoom)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	bp := setupPipeBootstrappedPair(t, ctx, b.url, lend.TransportAuto, lend.TransportAuto)
	direct := newFakeDirect()
	direct.caller.after = 400 * time.Millisecond
	c, h := negotiateBoth(t, ctx, bp, b.url, direct, func(caller bool, p *lend.NegotiateParams) {
		p.RelayAfter = 50 * time.Millisecond
	})
	mustBoth(t, c, h)
	if b.rooms.Load() == 0 {
		t.Fatal("the relay was never tried")
	}
	for side, n := range map[string]negotiated{"caller": c, "host": h} {
		if n.Lease.Path() != tunnel.PathDirectP2P || n.FallbackReason != "" {
			t.Fatalf("%s on %s (%q), want direct without a fallback", side, n.Lease.Path(), n.FallbackReason)
		}
	}
}

// A pin or policy failure of the direct attempt ends a lease that waits for
// the relay as well: it is never hidden by the fallback.
func TestNegotiateSecurityFailureEndsAPendingRelay(t *testing.T) {
	b := startRoomBroker(t)
	b.setRoom(stalledRoom)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	bp := setupPipeBootstrappedPair(t, ctx, b.url, lend.TransportAuto, lend.TransportAuto)
	direct := newFakeDirect()
	direct.caller.after, direct.caller.err = 300*time.Millisecond, envelope.New(envelope.CodeApprovalBindingFailed, "tls pin mismatch")
	direct.host.after = 5 * time.Second
	c, h := negotiateBoth(t, ctx, bp, b.url, direct, func(_ bool, p *lend.NegotiateParams) {
		p.RelayAfter, p.RelayDialTimeout = 50*time.Millisecond, time.Second
	})
	if h.err == nil {
		t.Fatal("the Host has a lease that the Caller refused")
	}
	if envelope.As(c.err).Code != envelope.CodeApprovalBindingFailed || c.Lease != nil {
		t.Fatalf("caller: %v, want approval_binding_failed", c.err)
	}
	if b.rooms.Load() == 0 {
		t.Fatal("the relay was not under way")
	}
}

func TestPreviousALPNsRejectedCleanly(t *testing.T) {
	now := time.Now().UTC()
	refused := func(t *testing.T, srvCfg, cliCfg *tls.Config, old string) {
		t.Helper()
		handshake := func(alpn string) (srv, cli error) {
			c1, c2 := net.Pipe()
			defer c1.Close()
			defer c2.Close()
			srvErr := make(chan error, 1)
			go func() {
				s := tls.Server(c1, srvCfg)
				err := s.Handshake()
				if err != nil {
					_ = c1.Close()
				}
				srvErr <- err
			}()
			cfg := cliCfg.Clone()
			cfg.NextProtos = []string{alpn}
			cli = tls.Client(c2, cfg).Handshake()
			if cli != nil {
				_ = c2.Close()
			}
			return <-srvErr, cli
		}
		if srv, cli := handshake(cliCfg.NextProtos[0]); srv != nil || cli != nil {
			t.Fatalf("control: %s refused: %v / %v", cliCfg.NextProtos[0], srv, cli)
		}
		if srv, cli := handshake(old); srv == nil || cli == nil {
			t.Fatalf("%s accepted: server %v, client %v", old, srv, cli)
		}
	}
	for _, old := range []string{"device-slot-lend/5", "device-slot-lend/6", "device-slot-lend/7", "device-slot-lend/8", "device-slot-claim/2", "device-slot-claim/3"} {
		t.Run("lend refuses "+old, func(t *testing.T) {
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
			refused(t, srvCfg, cliCfg, old)
		})
	}
	hPub, hPriv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	cPub, cPriv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	for _, old := range []string{"device-slot-data/6", "device-slot-data/7", "device-slot-lease/1-interactive", "device-slot-lease/2-bulk"} {
		t.Run("lease refuses "+old, func(t *testing.T) {
			srvCfg, err := lend.PinnedServerTLS(hPriv, cPub, now, "device-slot-lease/2-interactive", lend.ConnProof{})
			if err != nil {
				t.Fatal(err)
			}
			cliCfg, err := lend.PinnedClientTLS(cPriv, hPub, now, "device-slot-lease/2-interactive", lend.ConnProof{})
			if err != nil {
				t.Fatal(err)
			}
			refused(t, srvCfg, cliCfg, old)
		})
	}
}
