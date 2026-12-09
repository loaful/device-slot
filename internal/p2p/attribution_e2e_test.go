package p2p_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/pion/ice/v4"
	"github.com/pion/transport/v5/vnet"
	"github.com/quic-go/quic-go"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/p2p"
	"github.com/loaful/device-slot/internal/tunnel"
)

type noopLendControl struct{}

func (noopLendControl) Close() error { return nil }

func shortP2PDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// pipeUpstreamDialer serves minimal ADB host verification over in-memory
// net.Pipe so lend.RunWorker runs completely hermetically with zero TCP sockets.
func pipeUpstreamDialer(serial string) adbbridge.UpstreamDialer {
	return func(_ context.Context) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			for {
				req, err := adbproto.ReadMessage(server)
				if err != nil {
					return
				}
				switch req {
				case "host:tport:serial:" + serial:
					_ = adbproto.WriteOKAYTransport(server, 1)
				case "host-serial:" + serial + ":get-state":
					_ = adbproto.WriteOKAYData(server, "device")
					return
				case "host-serial:" + serial + ":features":
					_ = adbproto.WriteOKAYData(server, "cmd,shell_v2")
					return
				default:
					_ = adbproto.WriteFAIL(server, "unsupported")
					return
				}
			}
		}()
		return client, nil
	}
}

type p2pE2ERunResult struct {
	callerReport tunnel.CloseReport
	workerResult lend.WorkerResult
	historyEntry lend.HistoryEntry
	activeEvent  lend.ActiveLendInfo
	rawHistory   string
	relayDials   int64
}

type p2pE2ERunConfig struct {
	callerProv      lend.DirectProvider
	hostProv        lend.DirectProvider
	callerDirectTO  time.Duration
	handshakeTO     time.Duration
	stunURI         string
	stunGatherTO    time.Duration
	disableSTUN     bool
	ownerName       string
	advisoryCommand string
	ttl             time.Duration
	directWaitCap   time.Duration
	postAcceptCap   time.Duration
}

func runRealP2PLendE2E(t *testing.T, cfg p2pE2ERunConfig) p2pE2ERunResult {
	t.Helper()

	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(bs.Handler())
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = bs.Close(cctx)
		ts.CloseClientConnections()
		ts.Close()
	})
	brokerURL := ts.URL + "/slot"
	stateDir := shortP2PDir(t, "ds-p2p-e2e-")

	ttl := cfg.ttl
	if ttl <= 0 {
		ttl = 2 * time.Minute
	}
	advisory := cfg.advisoryCommand
	if advisory == "" {
		advisory = "adb shell echo ok"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
	if err != nil {
		t.Fatalf("NewCallerSecret: %v", err)
	}
	offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, ttl, advisory, lend.CallerOfferOptions{
		Transport:    lend.TransportAuto,
		STUNDisabled: cfg.disableSTUN,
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

	var (
		activeMu sync.Mutex
		activeEv lend.ActiveLendInfo
	)
	type wOut struct {
		res lend.WorkerResult
		err error
	}
	wCh := make(chan wOut, 1)
	ownerSTUN := !cfg.disableSTUN
	go func() {
		res, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
			StateDir:               stateDir,
			ConfiguredBrokers:      []string{brokerURL},
			MaxTTL:                 10 * time.Minute,
			Transport:              lend.TransportAuto,
			STUN:                   &ownerSTUN,
			STUNURI:                cfg.stunURI,
			STUNGatherTimeout:      cfg.stunGatherTO,
			Direct:                 cfg.hostProv,
			DirectWaitCap:          cfg.directWaitCap,
			DirectHandshakeTimeout: cfg.handshakeTO,
			OwnerName:              cfg.ownerName,
			DiscoverDevices: func(context.Context) ([]lend.DeviceOption, error) {
				return []lend.DeviceOption{{Serial: "USB-P2P-E2E", State: "device", Model: "Pixel_9", TransportID: 11}}, nil
			},
			DialUpstream: pipeUpstreamDialer("USB-P2P-E2E"),
			StartControl: func(string, string, uint64, func(envelope.Code) error) (lend.ControlHandle, error) {
				return noopLendControl{}, nil
			},
			Presenter: lend.PresenterFunc(func(_ context.Context, _ lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{
					Action: lend.ActionGrant,
					Serial: "USB-P2P-E2E",
					Rights: lend.RightsDebug,
					TTL:    ttl,
				}, nil
			}),
			OnGrantActivated: func(info lend.ActiveLendInfo) {
				activeMu.Lock()
				activeEv = info
				activeMu.Unlock()
			},
			Watchdog: tunnel.WatchdogConfig{
				CtlIdleTimeout: 500 * time.Millisecond,
				CtlAckTimeout:  1 * time.Second,
				DataAckTimeout: 2 * time.Second,
			},
		})
		wCh <- wOut{res: res, err: werr}
	}()

	bo := <-bootCh
	if bo.err != nil {
		t.Fatalf("WaitForGrantWithSignaling: %v", bo.err)
	}
	bootRes := bo.res
	defer bootRes.Signaling.Close()

	var relayDials atomic.Int64
	rawDialer, err := lend.NewLendDataDialer(brokerURL, bootRes.Grant.DataRouteID, nil)
	if err != nil {
		t.Fatalf("NewLendDataDialer: %v", err)
	}
	countingDialer := func(dctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
		relayDials.Add(1)
		return rawDialer(dctx, leaseID, channel, role)
	}

	tk := bootRes.Grant.Ticket
	expWall := time.Unix(tk.ExpiresAtUnix, 0).UTC()
	leaseTTL := expWall.Sub(time.Unix(tk.IssuedAtUnix, 0).UTC())
	leaseDL := tunnel.NewDualDeadline(tk.LeaseID, expWall, leaseTTL, time.Now, nil)
	ctlDL := leaseDL.WithGrace(tunnel.DefaultCtlTerminalGrace)

	callerSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		Boot:                   bootRes,
		Secret:                 sec,
		DataDialer:             countingDialer,
		Direct:                 cfg.callerProv,
		STUNURI:                cfg.stunURI,
		STUNGatherTimeout:      cfg.stunGatherTO,
		DisableSTUN:            cfg.disableSTUN,
		DirectTimeout:          cfg.callerDirectTO,
		DirectHandshakeTimeout: cfg.handshakeTO,
		PostAcceptCap:          cfg.postAcceptCap,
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

	rs := tunnel.NewRemoteSessionWithOptions(tk, callerSess, tunnel.RemoteSessionOptions{})
	if err := rs.NotifyCallerReleased(ctx, "done"); err != nil {
		t.Fatalf("NotifyCallerReleased: %v", err)
	}
	_ = rs.Close()
	_ = callerSess.Close()
	callerRep := callerSess.CloseReport()

	wo := <-wCh
	if wo.err != nil {
		t.Fatalf("RunWorker: %v", wo.err)
	}

	entries, err := lend.ReadRecentHistory(stateDir, 10)
	if err != nil {
		t.Fatalf("ReadRecentHistory: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("owner history.jsonl has zero entries")
	}
	rawHist, err := os.ReadFile(lend.HistoryPath(stateDir))
	if err != nil {
		t.Fatalf("read history.jsonl: %v", err)
	}

	activeMu.Lock()
	ev := activeEv
	activeMu.Unlock()

	return p2pE2ERunResult{
		callerReport: callerRep,
		workerResult: wo.res,
		historyEntry: entries[0],
		activeEvent:  ev,
		rawHistory:   string(rawHist),
		relayDials:   relayDials.Load(),
	}
}

// Goal 02 DONE WHEN: ICE selects a pair near the end of the ICE budget and
// still completes QUIC + both lanes + Commit inside the separate post-selection
// handshake budget, recording two-sided attribution in Caller CloseReport and
// Owner history.jsonl.
func TestE2ELateICESelectionCompletesInsideSplitHandshakeBudget(t *testing.T) {
	// 120 ms one-way delay (240 ms RTT) so QUIC + dual-lane handshakes need
	// ~500 ms. Drop all packets for 950 ms inside a 1.65 s ICE budget so ICE
	// selects near the end of the ICE budget and QUIC + lanes + Commit complete
	// AFTER the ICE budget expires inside the separate 3 s handshake budget.
	var dropUntil atomic.Int64
	dropUntil.Store(time.Now().Add(950 * time.Millisecond).UnixNano())
	callerNet, hostNet, _, _ := buildVNetRoutedOverlay(t, 120*time.Millisecond, func(_ vnet.Chunk) bool {
		return time.Now().UnixNano() >= dropUntil.Load()
	})

	callerProv := &p2p.Provider{
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = callerNet
			return p2p.NewFilteredNet(cfg)
		},
	}
	hostProv := &p2p.Provider{
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = hostNet
			return p2p.NewFilteredNet(cfg)
		},
	}

	const iceBudget = 1650 * time.Millisecond
	dropUntil.Store(time.Now().Add(950 * time.Millisecond).UnixNano())

	out := runRealP2PLendE2E(t, p2pE2ERunConfig{
		callerProv:     callerProv,
		hostProv:       hostProv,
		callerDirectTO: iceBudget,
		handshakeTO:    lend.DefaultDirectHandshakeTimeout,
		disableSTUN:    true,
		directWaitCap:  10 * time.Second,
	})

	if out.relayDials != 0 {
		t.Fatalf("expected zero relay dials on direct_p2p commit, got %d", out.relayDials)
	}
	if out.callerReport.Path != tunnel.PathDirectP2P || out.workerResult.Path != string(tunnel.PathDirectP2P) {
		t.Fatalf("path = (caller=%q, owner=%q), want direct_p2p", out.callerReport.Path, out.workerResult.Path)
	}
	if out.callerReport.FallbackReason != "" {
		t.Fatalf("unexpected caller fallback_reason %q", out.callerReport.FallbackReason)
	}

	callerAttr := out.callerReport.Attribution
	ownerAttr := out.historyEntry.OwnerAttribution
	histCallerAttr := out.historyEntry.CallerAttribution
	if callerAttr == nil || ownerAttr == nil || histCallerAttr == nil {
		t.Fatalf("missing attributions: caller=%+v owner=%+v histCaller=%+v", callerAttr, ownerAttr, histCallerAttr)
	}
	if callerAttr.Phases.ICESelectedMS < 850 || callerAttr.Phases.ICESelectedMS > iceBudget.Milliseconds() {
		t.Fatalf("expected caller ice_selected_ms in [850, %d], got %d", iceBudget.Milliseconds(), callerAttr.Phases.ICESelectedMS)
	}
	if callerAttr.DirectAttemptMS <= iceBudget.Milliseconds() {
		t.Fatalf("expected direct_attempt_ms (%d) > iceBudget (%d) proving separate handshake budget",
			callerAttr.DirectAttemptMS, iceBudget.Milliseconds())
	}
	for label, a := range map[string]*tunnel.PathAttribution{
		"caller_close_report": callerAttr,
		"owner_history":       ownerAttr,
		"caller_in_history":   histCallerAttr,
	} {
		if a.NegotiateMS <= 0 || a.DirectAttemptMS <= 0 {
			t.Fatalf("%s missing top-level durations: %+v", label, a)
		}
		if a.Phases.GatherMS <= 0 || a.Phases.FirstRemoteWaveMS <= 0 ||
			a.Phases.ICESelectedMS <= 0 || a.Phases.QUICMS <= 0 ||
			a.Phases.LaneAuthMS <= 0 || a.Phases.CommitMS <= 0 {
			t.Fatalf("%s missing direct phase timings: %+v", label, a.Phases)
		}
		if a.Candidates.Collected.Total() == 0 || a.Candidates.Sent.Total() == 0 || a.Candidates.Accepted.Total() == 0 {
			t.Fatalf("%s missing candidate counts: %+v", label, a.Candidates)
		}
		if a.SelectedPair.Family != tunnel.AddrFamilyIPv4 ||
			a.SelectedPair.LocalType == tunnel.CandidateTypeUnknown ||
			a.SelectedPair.RemoteType == tunnel.CandidateTypeUnknown {
			t.Fatalf("%s missing selected pair metadata: %+v", label, a.SelectedPair)
		}
	}
}

// Goal 02 DONE WHEN: Force all 4 failures (ICE timeout, QUIC handshake timeout,
// non-timeout QUIC failure, lane handshake failure) through real internal/p2p +
// internal/lend + internal/tunnel + owner history.jsonl, assert each yields its
// own distinct FallbackReason with nonzero phase timings on BOTH sides, and
// assert zero sentinel regex matches (IPv4, IPv6, port, URL, username) across
// CloseReport, history.jsonl, and events from those actual runs.
func TestE2EForcedFailuresTwoSidedAttributionAndSentinels(t *testing.T) {
	const (
		sentinelPort = 54321
		sentinelUser = "sentineluser"
		sentinelIPv6 = "2001:db8:cafe::42"
		sentinelURL  = "https://sentineluser:secret@secret.example.invalid:54321/tok"
		sentinelSTUN = "stun:198.51.100.30:54321"
	)

	rfc3339Re := regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})`)
	zeroSecretRegexes := []*regexp.Regexp{
		regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`),
		regexp.MustCompile(`(?i)\b[0-9a-f]{1,4}:[0-9a-f:]*:[0-9a-f]{1,4}\b`),
		regexp.MustCompile(`[0-9A-Za-z\]]:\d{2,5}\b|\b54321\b`),
		regexp.MustCompile(`(?i)(?:https?|wss?|stun|turn)://|stun:[a-z0-9.-]+`),
		regexp.MustCompile(`(?i)sentineluser`),
	}
	rawNeedles := []string{
		"198.51.100.",
		"10.10.0.2",
		sentinelIPv6,
		"54321",
		sentinelUser,
		"secret.example.invalid",
		"stun:",
	}

	cases := []struct {
		name             string
		wantReason       tunnel.FallbackReason
		expectSelected   bool
		expectQUIC       bool
		expectLaneAuth   bool
		configureOverlay func(t *testing.T) (*p2p.Provider, *p2p.Provider, time.Duration, time.Duration)
	}{
		{
			name:       "ice_timeout",
			wantReason: tunnel.FallbackICETimeout,
			configureOverlay: func(t *testing.T) (*p2p.Provider, *p2p.Provider, time.Duration, time.Duration) {
				// Allow STUN (port 54321) so candidates gather cleanly, but drop all
				// peer-to-peer ICE checks so ICE times out deterministically.
				callerNet, hostNet, stunNet, _ := buildVNetRoutedOverlay(t, 5*time.Millisecond, func(c vnet.Chunk) bool {
					return c.DestinationAddr().(*net.UDPAddr).Port == sentinelPort ||
						c.SourceAddr().(*net.UDPAddr).Port == sentinelPort
				})
				stunConn, err := stunNet.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("198.51.100.30"), Port: sentinelPort})
				if err != nil {
					t.Fatal(err)
				}
				startFakeSTUNServer(t, stunConn, 0, nil)
				cProv := &p2p.Provider{
					NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
						cfg.BaseNet = callerNet
						return p2p.NewFilteredNet(cfg)
					},
				}
				hProv := &p2p.Provider{
					NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
						cfg.BaseNet = hostNet
						return p2p.NewFilteredNet(cfg)
					},
				}
				return cProv, hProv, 700 * time.Millisecond, 600 * time.Millisecond
			},
		},
		{
			name:           "quic_handshake_timeout",
			wantReason:     tunnel.FallbackQUICHandshakeTimeout,
			expectSelected: true,
			expectQUIC:     true,
			configureOverlay: func(t *testing.T) (*p2p.Provider, *p2p.Provider, time.Duration, time.Duration) {
				var dropAfterICE atomic.Bool
				callerNet, hostNet, stunNet, _ := buildVNetRoutedOverlay(t, 5*time.Millisecond, func(_ vnet.Chunk) bool {
					return !dropAfterICE.Load()
				})
				stunConn, err := stunNet.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("198.51.100.30"), Port: sentinelPort})
				if err != nil {
					t.Fatal(err)
				}
				startFakeSTUNServer(t, stunConn, 0, nil)
				var selected atomic.Int32
				onPair := func(_ string, _ *ice.Agent, _ *ice.CandidatePair) {
					if selected.Add(1) >= 2 {
						dropAfterICE.Store(true)
					}
				}
				cProv := &p2p.Provider{
					NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
						cfg.BaseNet = callerNet
						return p2p.NewFilteredNet(cfg)
					},
					OnPairSelected: onPair,
				}
				hProv := &p2p.Provider{
					NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
						cfg.BaseNet = hostNet
						return p2p.NewFilteredNet(cfg)
					},
					OnPairSelected: onPair,
				}
				return cProv, hProv, 3 * time.Second, 450 * time.Millisecond
			},
		},
		{
			name:           "quic_failed",
			wantReason:     tunnel.FallbackQUICFailed,
			expectSelected: true,
			expectQUIC:     true,
			configureOverlay: func(t *testing.T) (*p2p.Provider, *p2p.Provider, time.Duration, time.Duration) {
				var dropAfterICE atomic.Bool
				callerNet, hostNet, stunNet, _ := buildVNetRoutedOverlay(t, 5*time.Millisecond, func(_ vnet.Chunk) bool {
					return !dropAfterICE.Load()
				})
				stunConn, err := stunNet.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("198.51.100.30"), Port: sentinelPort})
				if err != nil {
					t.Fatal(err)
				}
				startFakeSTUNServer(t, stunConn, 0, nil)
				var (
					mu          sync.Mutex
					callerAgent *ice.Agent
					selected    atomic.Int32
				)
				onPair := func(role string, agent *ice.Agent, _ *ice.CandidatePair) {
					mu.Lock()
					if role == "caller" {
						callerAgent = agent
					}
					mu.Unlock()
					if selected.Add(1) == 2 {
						// Freeze QUIC packets so handshake cannot finish, then close
						// Caller's ICE agent so the underlying ice.Conn closes mid-QUIC
						// handshake (real non-timeout, non-TLS transport failure).
						dropAfterICE.Store(true)
						go func() {
							time.Sleep(25 * time.Millisecond)
							mu.Lock()
							ag := callerAgent
							mu.Unlock()
							if ag != nil {
								_ = ag.Close()
							}
						}()
					}
				}
				cProv := &p2p.Provider{
					NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
						cfg.BaseNet = callerNet
						return p2p.NewFilteredNet(cfg)
					},
					OnPairSelected: onPair,
				}
				hProv := &p2p.Provider{
					NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
						cfg.BaseNet = hostNet
						return p2p.NewFilteredNet(cfg)
					},
					OnPairSelected: onPair,
				}
				return cProv, hProv, 3 * time.Second, 2 * time.Second
			},
		},
		{
			name:           "lane_handshake_failed",
			wantReason:     tunnel.FallbackLaneHandshakeFailed,
			expectSelected: true,
			expectQUIC:     true,
			expectLaneAuth: true,
			configureOverlay: func(t *testing.T) (*p2p.Provider, *p2p.Provider, time.Duration, time.Duration) {
				var dropAfterQUIC atomic.Bool
				callerNet, hostNet, stunNet, _ := buildVNetRoutedOverlay(t, 5*time.Millisecond, func(_ vnet.Chunk) bool {
					return !dropAfterQUIC.Load()
				})
				stunConn, err := stunNet.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("198.51.100.30"), Port: sentinelPort})
				if err != nil {
					t.Fatal(err)
				}
				startFakeSTUNServer(t, stunConn, 0, nil)
				var (
					mu        sync.Mutex
					callerQC  *quic.Conn
					hostQC    *quic.Conn
					connected atomic.Int32
				)
				onQUIC := func(role string, qc *quic.Conn) {
					mu.Lock()
					if role == "caller" {
						callerQC = qc
					} else {
						hostQC = qc
					}
					mu.Unlock()
					if connected.Add(1) == 2 {
						// Stop packets immediately so dual-lane handshakes cannot finish,
						// then close both QUIC connections cleanly once both sides enter
						// lane auth.
						dropAfterQUIC.Store(true)
						go func() {
							time.Sleep(30 * time.Millisecond)
							mu.Lock()
							c, h := callerQC, hostQC
							mu.Unlock()
							if h != nil {
								_ = h.CloseWithError(0x42, "forced lane failure")
							}
							if c != nil {
								_ = c.CloseWithError(0x42, "forced lane failure")
							}
						}()
					}
				}
				cProv := &p2p.Provider{
					NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
						cfg.BaseNet = callerNet
						return p2p.NewFilteredNet(cfg)
					},
					OnQUICConnected: onQUIC,
				}
				hProv := &p2p.Provider{
					NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
						cfg.BaseNet = hostNet
						return p2p.NewFilteredNet(cfg)
					},
					OnQUICConnected: onQUIC,
				}
				return cProv, hProv, 3 * time.Second, 2 * time.Second
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cProv, hProv, directTO, hsTO := tc.configureOverlay(t)

			out := runRealP2PLendE2E(t, p2pE2ERunConfig{
				callerProv:      cProv,
				hostProv:        hProv,
				callerDirectTO:  directTO,
				handshakeTO:     hsTO,
				stunURI:         sentinelSTUN,
				stunGatherTO:    300 * time.Millisecond,
				ownerName:       sentinelUser,
				advisoryCommand: "adb shell echo " + sentinelUser + " " + sentinelIPv6 + " " + sentinelURL,
				directWaitCap:   10 * time.Second,
			})

			if out.callerReport.Path != tunnel.PathRelay || out.workerResult.Path != string(tunnel.PathRelay) {
				t.Fatalf("path = (caller=%q, owner=%q), want relay", out.callerReport.Path, out.workerResult.Path)
			}
			if out.callerReport.FallbackReason != tc.wantReason {
				t.Fatalf("caller CloseReport.FallbackReason = %q, want %q", out.callerReport.FallbackReason, tc.wantReason)
			}
			if out.workerResult.CloseReport == nil || out.workerResult.CloseReport.FallbackReason != tc.wantReason {
				t.Fatalf("owner CloseReport.FallbackReason = %+v, want %q", out.workerResult.CloseReport, tc.wantReason)
			}
			if out.activeEvent.FallbackReason != tc.wantReason {
				t.Fatalf("activeEvent.FallbackReason = %q, want %q", out.activeEvent.FallbackReason, tc.wantReason)
			}

			callerAttr := out.callerReport.Attribution
			ownerAttr := out.historyEntry.OwnerAttribution
			histCallerAttr := out.historyEntry.CallerAttribution
			if callerAttr == nil || ownerAttr == nil || histCallerAttr == nil {
				t.Fatalf("missing attributions: caller=%+v owner=%+v histCaller=%+v", callerAttr, ownerAttr, histCallerAttr)
			}
			if callerAttr.FallbackReason != tc.wantReason ||
				histCallerAttr.FallbackReason != tc.wantReason ||
				ownerAttr.FallbackReason != tc.wantReason {
				t.Fatalf("attribution fallback_reason mismatch: caller=%q histCaller=%q owner=%q want=%q",
					callerAttr.FallbackReason, histCallerAttr.FallbackReason, ownerAttr.FallbackReason, tc.wantReason)
			}

			for label, a := range map[string]*tunnel.PathAttribution{
				"caller_close_report": callerAttr,
				"owner_history":       ownerAttr,
				"caller_in_history":   histCallerAttr,
			} {
				if a.NegotiateMS <= 0 || a.DirectAttemptMS <= 0 {
					t.Fatalf("%s missing negotiate/direct_attempt ms: %+v", label, a)
				}
				if a.Phases.GatherMS <= 0 || a.Phases.FirstRemoteWaveMS <= 0 ||
					a.Phases.WSSetupMS <= 0 || a.Phases.CommitMS <= 0 {
					t.Fatalf("%s missing base phase timings: %+v", label, a.Phases)
				}
				if a.Candidates.Collected.Total() == 0 || a.Candidates.Sent.Total() == 0 || a.Candidates.Accepted.Total() == 0 {
					t.Fatalf("%s missing candidate counts: %+v", label, a.Candidates)
				}
				if tc.expectSelected {
					if a.Phases.ICESelectedMS <= 0 {
						t.Fatalf("%s expected ice_selected_ms > 0, got %+v", label, a.Phases)
					}
					if a.SelectedPair.Family != tunnel.AddrFamilyIPv4 ||
						a.SelectedPair.LocalType == tunnel.CandidateTypeUnknown ||
						a.SelectedPair.RemoteType == tunnel.CandidateTypeUnknown {
						t.Fatalf("%s missing selected pair metadata: %+v", label, a.SelectedPair)
					}
				} else if a.SelectedPair != tunnel.UnknownSelectedPair() {
					t.Fatalf("%s expected unknown selected_pair on ICE timeout, got %+v", label, a.SelectedPair)
				}
				if tc.expectQUIC && a.Phases.QUICMS <= 0 {
					t.Fatalf("%s expected quic_ms > 0, got %+v", label, a.Phases)
				}
				if tc.expectLaneAuth && a.Phases.LaneAuthMS <= 0 {
					t.Fatalf("%s expected lane_auth_ms > 0, got %+v", label, a.Phases)
				}
			}

			// Zero-secret sentinel audit over CloseReport, history.jsonl, and events
			// produced by this actual run.
			callerRepJSON, err := json.Marshal(out.callerReport)
			if err != nil {
				t.Fatalf("marshal caller CloseReport: %v", err)
			}
			ownerRepJSON, err := json.Marshal(out.workerResult.CloseReport)
			if err != nil {
				t.Fatalf("marshal owner CloseReport: %v", err)
			}
			histNoBroker := out.historyEntry
			histNoBroker.Broker = ""
			histJSON, err := json.Marshal(histNoBroker)
			if err != nil {
				t.Fatalf("marshal history entry: %v", err)
			}
			evNoBroker := out.activeEvent
			evNoBroker.Broker = ""
			evNoBroker.ControlSocket = ""
			evJSON, err := json.Marshal(evNoBroker)
			if err != nil {
				t.Fatalf("marshal active event: %v", err)
			}

			for label, payload := range map[string]string{
				"caller_close_report": string(callerRepJSON),
				"owner_close_report":  string(ownerRepJSON),
				"history_entry":       rfc3339Re.ReplaceAllString(string(histJSON), ""),
				"active_event":        rfc3339Re.ReplaceAllString(string(evJSON), ""),
			} {
				for _, re := range zeroSecretRegexes {
					if m := re.FindString(payload); m != "" {
						t.Fatalf("%s leaked pattern %s match %q in: %s", label, re, m, payload)
					}
				}
			}
			for _, needle := range rawNeedles {
				if strings.Contains(out.rawHistory, needle) {
					t.Fatalf("raw history.jsonl leaked sentinel %q in: %s", needle, out.rawHistory)
				}
			}
		})
	}
}

// Regression test for G2S1-F7: when remaining lease lifetime is shorter than
// the 3 s post-selection handshake budget, Caller's post-selection QUIC/lane
// handshake is strictly clamped by the lease deadline and aborts with
// CodeLeaseExpired instead of running a full 3 s handshake or falling back.
func TestE2EShortLeaseClampsPostSelectionHandshakeBudget(t *testing.T) {
	bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, false, false)
	if cerr != nil || herr != nil {
		t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
	}

	// Override lease deadlines to expire in 1.2 s (< 3 s DefaultDirectHandshakeTimeout).
	const shortLease = 1200 * time.Millisecond
	shortExp := time.Now().UTC().Add(shortLease)
	tk := bp.callerBoot.Grant.Ticket
	shortLeaseDL := tunnel.NewDualDeadline(tk.LeaseID, shortExp, shortLease, time.Now, nil)
	shortCtlDL := shortLeaseDL.WithGrace(tunnel.DefaultCtlTerminalGrace)

	var dropAfterICE atomic.Bool
	callerNet, hostNet, _, _ := buildVNetRoutedOverlay(t, 5*time.Millisecond, func(_ vnet.Chunk) bool {
		return !dropAfterICE.Load()
	})
	var selected atomic.Int32
	onPair := func(_ string, _ *ice.Agent, _ *ice.CandidatePair) {
		if selected.Add(1) >= 2 {
			dropAfterICE.Store(true)
		}
	}
	callerProv := &p2p.Provider{
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = callerNet
			return p2p.NewFilteredNet(cfg)
		},
		OnPairSelected: onPair,
	}
	hostProv := &p2p.Provider{
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = hostNet
			return p2p.NewFilteredNet(cfg)
		},
		OnPairSelected: onPair,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	hostDone := make(chan struct{})
	go func() {
		defer close(hostDone)
		res, _ := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
			Boot:                   bp.hostBoot,
			HostPriv:               bp.hostPriv,
			HostEphPriv:            bp.hostEphPriv,
			ExpectedCallerPub:      bp.callerSecret.CallerPub,
			DataDialer:             bp.dataDialer,
			Direct:                 hostProv,
			DirectWaitCap:          10 * time.Second,
			DirectHandshakeTimeout: lend.DefaultDirectHandshakeTimeout,
			LeaseDL:                shortLeaseDL,
			CtlDL:                  shortCtlDL,
		})
		if res.Session != nil {
			_ = res.Session.Close()
		}
	}()

	start := time.Now()
	sess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		Boot:                   bp.callerBoot,
		Secret:                 bp.callerSecret,
		DataDialer:             bp.dataDialer,
		Direct:                 callerProv,
		DirectTimeout:          lend.DefaultDirectTimeout,
		DirectHandshakeTimeout: lend.DefaultDirectHandshakeTimeout,
		LeaseDL:                shortLeaseDL,
		CtlDL:                  shortCtlDL,
	})
	elapsed := time.Since(start)
	if sess != nil {
		_ = sess.Close()
	}
	<-hostDone

	if err == nil {
		t.Fatal("expected short-lease post-selection handshake to abort, got nil error")
	}
	if gotCode := envelope.As(err).Code; gotCode != envelope.CodeLeaseExpired {
		t.Fatalf("error code = %q (%v), want lease_expired", gotCode, err)
	}
	if elapsed >= 2500*time.Millisecond {
		t.Fatalf("short-lease post-selection handshake took %s, expected clamping well below 3 s handshake budget", elapsed)
	}
	if bp.relayDials.Load() != 0 {
		t.Fatalf("expired short-lease attempt illegally dialed relay (%d dials)", bp.relayDials.Load())
	}
}
