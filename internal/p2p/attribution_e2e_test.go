package p2p_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"github.com/loaful/device-slot/internal/adbcap"
	"github.com/loaful/device-slot/internal/androidhost"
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
	brokerURL    string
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
	releaseReason   string
	ttl             time.Duration
	directWaitCap   time.Duration
	postAcceptCap   time.Duration
	// heDelay sets the Caller's Happy Eyeballs relay dial delay; zero or
	// negative keeps the race off (heDelayOrOff).
	heDelay time.Duration
}

// heDelayOrOff keeps the Happy Eyeballs race off unless a test asks for
// it: these e2e tests witness the direct/TURN machinery.
func heDelayOrOff(d time.Duration) time.Duration {
	if d == 0 {
		return -1
	}
	return d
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
			HostDriver:             androidhost.Driver{},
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
		HappyEyeballsDelay:     heDelayOrOff(cfg.heDelay),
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

	releaseReason := cfg.releaseReason
	if releaseReason == "" {
		releaseReason = "done"
	}
	rs := adbcap.NewRemoteSessionWithOptions(tk, callerSess, adbcap.RemoteSessionOptions{})
	if err := rs.NotifyCallerReleased(ctx, releaseReason); err != nil {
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
		brokerURL:    brokerURL,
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
		// The split ICE/handshake budget is what this witnesses; with the
		// Happy Eyeballs relay the loopback relay would win first (X4 rows).
		heDelay: -1,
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
		wantHostFailure  p2p.DirectFailureKind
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
			name:            "lane_handshake_failed",
			wantReason:      tunnel.FallbackLaneHandshakeFailed,
			expectSelected:  true,
			expectQUIC:      true,
			expectLaneAuth:  true,
			wantHostFailure: p2p.FailureLaneHandshakeFailed,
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
				peerErrText := "forced lane failure 198.51.100.30:54321 " + sentinelIPv6 + " " + sentinelURL + " " + sentinelUser
				dropping := make(chan struct{})
				onQUIC := func(role string, qc *quic.Conn) {
					mu.Lock()
					if role == "caller" {
						callerQC = qc
					} else {
						hostQC = qc
					}
					mu.Unlock()
					if role == "caller" {
						// v0.9.0: the Host's half of the epoch handshake is one
						// read and one write, so hold the Caller's EpochHello
						// until packets stop and both sides fail in lane auth.
						defer func() {
							select {
							case <-dropping:
							case <-time.After(2 * time.Second):
							}
						}()
					}
					if connected.Add(1) == 2 {
						// Stop packets immediately so dual-lane handshakes cannot finish,
						// then close both QUIC connections cleanly with sentinel-tainted
						// peer error text once both sides enter lane auth.
						dropAfterQUIC.Store(true)
						close(dropping)
						go func() {
							time.Sleep(30 * time.Millisecond)
							mu.Lock()
							c, h := callerQC, hostQC
							mu.Unlock()
							if h != nil {
								_ = h.CloseWithError(0x42, peerErrText)
							}
							if c != nil {
								_ = c.CloseWithError(0x42, peerErrText)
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

			var (
				hostMetricsMu sync.Mutex
				hostMetrics   p2p.DirectAttemptMetrics
				hostRecorded  bool
			)
			hProv.OnAttemptMetrics = func(_ string, m p2p.DirectAttemptMetrics) {
				hostMetricsMu.Lock()
				hostMetrics = m
				hostRecorded = true
				hostMetricsMu.Unlock()
			}

			out := runRealP2PLendE2E(t, p2pE2ERunConfig{
				callerProv:      cProv,
				hostProv:        hProv,
				callerDirectTO:  directTO,
				handshakeTO:     hsTO,
				stunURI:         sentinelSTUN,
				stunGatherTO:    300 * time.Millisecond,
				ownerName:       sentinelUser,
				advisoryCommand: "adb shell echo " + sentinelUser + " " + sentinelIPv6 + " " + sentinelURL,
				releaseReason:   "done " + sentinelUser + " " + sentinelURL + " " + sentinelIPv6,
				directWaitCap:   10 * time.Second,
				// Each case forces one direct failure class and checks its
				// two-sided attribution on the confirmed-reachability fallback
				// path; the Happy Eyeballs relay would win first and hide it.
				heDelay: -1,
			})

			hostMetricsMu.Lock()
			hm, hmOK := hostMetrics, hostRecorded
			hostMetricsMu.Unlock()
			if !hmOK {
				t.Fatal("expected OnAttemptMetrics callback for host")
			}
			if hm.GatherMS <= 0 || hm.FirstRemoteWaveMS <= 0 {
				t.Fatalf("host DirectAttemptMetrics missing gather/wave timings: %+v", hm)
			}
			if tc.expectSelected && hm.ICESelectedMS <= 0 {
				t.Fatalf("host DirectAttemptMetrics expected ICESelectedMS > 0, got %+v", hm)
			}
			if tc.expectQUIC && hm.QUICHandshakeMS <= 0 {
				t.Fatalf("host DirectAttemptMetrics expected QUICHandshakeMS > 0, got %+v", hm)
			}
			if tc.expectLaneAuth && hm.LaneAuthMS <= 0 {
				t.Fatalf("host DirectAttemptMetrics expected LaneAuthMS > 0, got %+v", hm)
			}
			if tc.wantHostFailure != "" && hm.FailureKind != tc.wantHostFailure {
				t.Fatalf("host DirectAttemptMetrics.FailureKind = %q, want %q", hm.FailureKind, tc.wantHostFailure)
			}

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

			// Zero-secret sentinel audit over CloseReport, full raw history.jsonl
			// (stripping ONLY exact trusted brokerURL + RFC3339 timestamps), and
			// events produced by this actual run. Never print raw payloads on failure.
			if out.historyEntry.Broker != out.brokerURL {
				t.Fatalf("historyEntry.Broker mismatch (got_len=%d want_len=%d)", len(out.historyEntry.Broker), len(out.brokerURL))
			}
			callerRepJSON, err := json.Marshal(out.callerReport)
			if err != nil {
				t.Fatalf("marshal caller CloseReport: %v", err)
			}
			ownerRepJSON, err := json.Marshal(out.workerResult.CloseReport)
			if err != nil {
				t.Fatalf("marshal owner CloseReport: %v", err)
			}
			rawHistRedacted := rfc3339Re.ReplaceAllString(strings.ReplaceAll(out.rawHistory, out.brokerURL, ""), "")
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
				"raw_history_jsonl":   rawHistRedacted,
				"active_event":        rfc3339Re.ReplaceAllString(string(evJSON), ""),
			} {
				for idx, re := range zeroSecretRegexes {
					if re.MatchString(payload) {
						t.Fatalf("%s leaked zero-secret sentinel pattern #%d (%s)", label, idx, re.String())
					}
				}
			}
			for idx, needle := range rawNeedles {
				if strings.Contains(rawHistRedacted, needle) {
					t.Fatalf("raw history.jsonl leaked sentinel needle #%d", idx)
				}
			}
		})
	}
}

// Regression test for G2S1-F7 & G2S3-F5: start with a 3.2 s lease (> 3 s
// DefaultDirectHandshakeTimeout so ComputeDirectBudgets preserves the full 3 s
// handshake budget), delay ICE selection so ~1.5-1.8 s of lease remain AFTER
// ICE selects, then blackhole QUIC. Assert ICE actually selected + QUIC started,
// and BOTH Caller and Owner abort cleanly at lease expiry (well before
// ICE_selected + 3 s) with 0 relay dials.
func TestE2EShortLeaseClampsPostSelectionHandshakeBudget(t *testing.T) {
	bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, false, false)
	if cerr != nil || herr != nil {
		t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
	}

	const shortLease = 3200 * time.Millisecond
	shortExp := time.Now().UTC().Add(shortLease)
	tk := bp.callerBoot.Grant.Ticket
	shortLeaseDL := tunnel.NewDualDeadline(tk.LeaseID, shortExp, shortLease, time.Now, nil)
	shortCtlDL := shortLeaseDL.WithGrace(tunnel.DefaultCtlTerminalGrace)

	// Drop UDP packets for the first 1.1 s so ICE selects at ~1.3-1.6 s, leaving
	// ~1.6-1.9 s (< 3 s DefaultDirectHandshakeTimeout) remaining on the lease.
	var (
		dropUntil    atomic.Int64
		dropAfterICE atomic.Bool
		selected     atomic.Int32
	)
	dropUntil.Store(time.Now().Add(1100 * time.Millisecond).UnixNano())
	callerNet, hostNet, _, _ := buildVNetRoutedOverlay(t, 5*time.Millisecond, func(_ vnet.Chunk) bool {
		if dropAfterICE.Load() {
			return false
		}
		return time.Now().UnixNano() >= dropUntil.Load()
	})
	onPair := func(_ string, _ *ice.Agent, _ *ice.CandidatePair) {
		if selected.Add(1) >= 2 {
			dropAfterICE.Store(true)
		}
	}

	var (
		metricsMu     sync.Mutex
		callerMetrics p2p.DirectAttemptMetrics
		hostMetrics   p2p.DirectAttemptMetrics
	)
	callerProv := &p2p.Provider{
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = callerNet
			return p2p.NewFilteredNet(cfg)
		},
		OnPairSelected: onPair,
		OnAttemptMetrics: func(_ string, m p2p.DirectAttemptMetrics) {
			metricsMu.Lock()
			callerMetrics = m
			metricsMu.Unlock()
		},
	}
	hostProv := &p2p.Provider{
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = hostNet
			return p2p.NewFilteredNet(cfg)
		},
		OnPairSelected: onPair,
		OnAttemptMetrics: func(_ string, m p2p.DirectAttemptMetrics) {
			metricsMu.Lock()
			hostMetrics = m
			metricsMu.Unlock()
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	type hOut struct {
		res lend.HostNegotiateResult
		err error
	}
	hostDone := make(chan hOut, 1)
	go func() {
		res, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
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
		hostDone <- hOut{res: res, err: err}
	}()

	start := time.Now()
	sess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		HappyEyeballsDelay:     -1, // direct/TURN machinery under test; the race has its own rows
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
	ho := <-hostDone

	if selected.Load() < 2 {
		t.Fatalf("expected ICE selection on both sides before lease expiry, got selected=%d", selected.Load())
	}
	metricsMu.Lock()
	cm, hm := callerMetrics, hostMetrics
	metricsMu.Unlock()
	if cm.ICESelectedMS < 1000 || cm.QUICHandshakeMS <= 0 {
		t.Fatalf("expected Caller to select ICE (>=1000ms) and enter QUIC, got %+v", cm)
	}
	if hm.ICESelectedMS < 1000 || hm.QUICHandshakeMS <= 0 {
		t.Fatalf("expected Host to select ICE (>=1000ms) and enter QUIC, got %+v", hm)
	}
	if err == nil {
		t.Fatal("expected Caller short-lease post-selection handshake to abort, got nil error")
	}
	if gotCode := envelope.As(err).Code; gotCode != envelope.CodeLeaseExpired {
		t.Fatalf("caller error code = %q (%v), want lease_expired", gotCode, err)
	}
	if ho.err == nil {
		t.Fatal("expected Host short-lease post-selection handshake to abort, got nil error")
	}
	if ho.res.Cause != tunnel.CauseExpired {
		t.Fatalf("host cause = %q (err=%v), want expired", ho.res.Cause, ho.err)
	}
	// ICE selected >= 1.1 s, so an unclamped 3 s handshake would exceed 4.1 s;
	// clamping to the 3.2 s lease must finish well before 4.0 s.
	if elapsed >= 4000*time.Millisecond {
		t.Fatalf("short-lease post-selection handshake took %s, expected clamping to ~3.2s lease (ice=%dms)", elapsed, cm.ICESelectedMS)
	}
	if bp.relayDials.Load() != 0 {
		t.Fatalf("expired short-lease attempt illegally dialed relay (%d dials)", bp.relayDials.Load())
	}
}

// Regression test for G2S3-F1: when ctl lane fails with a security/fence/deadline
// error and cancels the concurrent data lane, pickLaneHandshakeError preserves
// the security error so direct negotiation aborts with 0 relay dials on that side
// (never falling back as lane_handshake_failed). Covers BOTH Host and Caller.
// securityHEDelay is the Caller's Happy Eyeballs delay in the security
// abort tests below: off for the direct machinery, and the production
// default (0) in their *UnderHappyEyeballs wrappers (codex S2 round 1: a
// security or policy failure aborts under the race too, never relay).
var securityHEDelay time.Duration = -1

func TestE2ECtlLaneSecurityErrorAbortsUnderHappyEyeballs(t *testing.T) {
	securityHEDelay = 0
	defer func() { securityHEDelay = -1 }()
	TestE2ECtlLaneSecurityErrorOverridesDataCancelAndAborts(t)
}

func TestE2EWrongCallerPinAbortsUnderHappyEyeballs(t *testing.T) {
	securityHEDelay = 0
	defer func() { securityHEDelay = -1 }()
	TestE2EWrongCallerEd25519PinAbortsBothSidesWithoutFallback(t)
}

func TestE2ECtlLaneSecurityErrorOverridesDataCancelAndAborts(t *testing.T) {
	t.Run("host_ctl_fence_mismatch_aborts_without_host_relay_dial", func(t *testing.T) {
		bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, false, false)
		if cerr != nil || herr != nil {
			t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
		}

		callerNet, hostNet, _, _ := buildVNetRoutedOverlay(t, 5*time.Millisecond, nil)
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

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		var hostRelayDials atomic.Int64
		hostDialer := func(dctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
			hostRelayDials.Add(1)
			return bp.dataDialer(dctx, leaseID, channel, role)
		}

		// Stall data lane briefly while ctl lane fails immediately with CodeFenceMismatch,
		// forcing data lane to fail with cancellation/close via cancelLanes().
		ctlFailed := make(chan struct{})
		var ctlFailOnce sync.Once
		hostCheckDataFence := func(string, uint64) error {
			select {
			case <-ctlFailed:
			case <-time.After(100 * time.Millisecond):
			}
			time.Sleep(30 * time.Millisecond)
			return nil
		}
		hostCheckCtlFence := func(string, uint64) error {
			ctlFailOnce.Do(func() { close(ctlFailed) })
			return envelope.New(envelope.CodeFenceMismatch, "simulated ctl fence mismatch")
		}

		type hOut struct {
			res lend.HostNegotiateResult
			err error
		}
		hostDone := make(chan hOut, 1)
		go func() {
			res, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
				Boot:                   bp.hostBoot,
				HostPriv:               bp.hostPriv,
				HostEphPriv:            bp.hostEphPriv,
				ExpectedCallerPub:      bp.callerSecret.CallerPub,
				DataDialer:             hostDialer,
				Direct:                 hostProv,
				DirectWaitCap:          3 * time.Second,
				DirectHandshakeTimeout: 2 * time.Second,
				CheckFence:             hostCheckDataFence,
				CtlCheckFence:          hostCheckCtlFence,
				LeaseDL:                bp.leaseDL,
				CtlDL:                  bp.ctlDL,
			})
			if res.Session != nil {
				_ = res.Session.Close()
			}
			hostDone <- hOut{res: res, err: err}
		}()

		cCtx, cCancel := context.WithTimeout(ctx, 1*time.Second)
		defer cCancel()
		sess, cErr := lend.NegotiateCallerSession(cCtx, lend.CallerNegotiateParams{
			HappyEyeballsDelay:     securityHEDelay, // off, and the production race in the *UnderHappyEyeballs wrappers
			Boot:                   bp.callerBoot,
			Secret:                 bp.callerSecret,
			DataDialer:             bp.dataDialer,
			Direct:                 callerProv,
			DirectTimeout:          2 * time.Second,
			DirectHandshakeTimeout: 2 * time.Second,
			RelayDialTimeout:       500 * time.Millisecond,
			LeaseDL:                bp.leaseDL,
			CtlDL:                  bp.ctlDL,
		})
		if sess != nil {
			_ = sess.Close()
		}
		ho := <-hostDone

		if ho.err == nil {
			t.Fatal("expected Host to abort on ctl CodeFenceMismatch, got active session")
		}
		if gotCode := envelope.As(ho.err).Code; gotCode != envelope.CodeFenceMismatch {
			t.Fatalf("host error code = %q (%v), want fence_mismatch", gotCode, ho.err)
		}
		if cErr == nil {
			t.Fatal("expected Caller to fail when Host aborted on ctl CodeFenceMismatch")
		}
		if hostRelayDials.Load() != 0 {
			t.Fatalf("Host ctl fence_mismatch illegally triggered %d relay dials", hostRelayDials.Load())
		}
	})

	t.Run("caller_ctl_deadline_aborts_without_relay_dial", func(t *testing.T) {
		bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, false, false)
		if cerr != nil || herr != nil {
			t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
		}

		callerNet, hostNet, _, _ := buildVNetRoutedOverlay(t, 5*time.Millisecond, nil)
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

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		// Caller's data lane deadline is still live while ctl lane deadline is
		// already expired -> ctl fails with CodeLeaseExpired and cancels data lane.
		// pickLaneHandshakeError must preserve CodeLeaseExpired over data's
		// cancellation so Caller aborts immediately with 0 relay dials.
		tk := bp.callerBoot.Grant.Ticket
		expiredCtlDL := tunnel.NewDualDeadline(tk.LeaseID, time.Now().UTC().Add(-1*time.Second), 0, time.Now, nil)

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
				DirectWaitCap:          3 * time.Second,
				DirectHandshakeTimeout: 2 * time.Second,
				LeaseDL:                bp.leaseDL,
				CtlDL:                  bp.ctlDL,
			})
			if res.Session != nil {
				_ = res.Session.Close()
			}
		}()

		sess, cErr := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			HappyEyeballsDelay:     securityHEDelay, // off, and the production race in the *UnderHappyEyeballs wrappers
			Boot:                   bp.callerBoot,
			Secret:                 bp.callerSecret,
			DataDialer:             bp.dataDialer,
			Direct:                 callerProv,
			DirectTimeout:          2 * time.Second,
			DirectHandshakeTimeout: 2 * time.Second,
			LeaseDL:                bp.leaseDL,
			CtlDL:                  expiredCtlDL,
		})
		if sess != nil {
			_ = sess.Close()
		}
		<-hostDone

		if cErr == nil {
			t.Fatal("expected Caller to abort on ctl CodeLeaseExpired, got active session")
		}
		if gotCode := envelope.As(cErr).Code; gotCode != envelope.CodeLeaseExpired {
			t.Fatalf("caller error code = %q (%v), want lease_expired", gotCode, cErr)
		}
		if bp.relayDials.Load() != 0 {
			t.Fatalf("caller ctl lease_expired illegally triggered %d relay dials", bp.relayDials.Load())
		}
	})
}

// Regression test for G2S3-F2: when Caller presents a wrong Ed25519 certificate
// to Owner's pinned QUIC server, BOTH Owner and Caller MUST abort promptly with
// CodeApprovalBindingFailed and 0 relay dials (never falling back as
// quic_handshake_timeout or lane_handshake_failed).
func TestE2EWrongCallerEd25519PinAbortsBothSidesWithoutFallback(t *testing.T) {
	bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, false, false)
	if cerr != nil || herr != nil {
		t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
	}

	// Build a rogue Caller TLS config that still pins the real Host key, but
	// presents a different Ed25519 client key so Owner rejects Caller's pin.
	_, rogueCallerPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rogueTLS, err := lend.DirectClientTLSConfig(rogueCallerPriv, bp.callerBoot.Grant.HostPubKey, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	callerNet, hostNet, _, _ := buildVNetRoutedOverlay(t, 5*time.Millisecond, nil)
	callerProv := &p2p.Provider{
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = callerNet
			return p2p.NewFilteredNet(cfg)
		},
		DirectTLSConfigOverride: func(_ string, _ *tls.Config) *tls.Config {
			return rogueTLS.Clone()
		},
	}
	hostProv := &p2p.Provider{
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = hostNet
			return p2p.NewFilteredNet(cfg)
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	type hOut struct {
		res lend.HostNegotiateResult
		err error
	}
	hostDone := make(chan hOut, 1)
	start := time.Now()
	go func() {
		res, herr := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
			Boot:                   bp.hostBoot,
			HostPriv:               bp.hostPriv,
			HostEphPriv:            bp.hostEphPriv,
			ExpectedCallerPub:      bp.callerSecret.CallerPub,
			DataDialer:             bp.dataDialer,
			Direct:                 hostProv,
			DirectWaitCap:          10 * time.Second,
			DirectHandshakeTimeout: lend.DefaultDirectHandshakeTimeout,
			LeaseDL:                bp.leaseDL,
			CtlDL:                  bp.ctlDL,
		})
		if res.Session != nil {
			_ = res.Session.Close()
		}
		hostDone <- hOut{res: res, err: herr}
	}()

	sess, cErr := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		HappyEyeballsDelay:     securityHEDelay, // off, and the production race in the *UnderHappyEyeballs wrappers
		Boot:                   bp.callerBoot,
		Secret:                 bp.callerSecret,
		DataDialer:             bp.dataDialer,
		Direct:                 callerProv,
		DirectTimeout:          lend.DefaultDirectTimeout,
		DirectHandshakeTimeout: lend.DefaultDirectHandshakeTimeout,
		LeaseDL:                bp.leaseDL,
		CtlDL:                  bp.ctlDL,
	})
	if sess != nil {
		_ = sess.Close()
	}
	ho := <-hostDone
	elapsed := time.Since(start)

	if cErr == nil {
		t.Fatal("expected Caller to abort on wrong Caller Ed25519 pin, got active session")
	}
	if gotCode := envelope.As(cErr).Code; gotCode != envelope.CodeApprovalBindingFailed {
		t.Fatalf("caller error code = %q (%v), want approval_binding_failed", gotCode, cErr)
	}
	if ho.err == nil {
		t.Fatal("expected Host to abort on wrong Caller Ed25519 pin, got active session")
	}
	if gotCode := envelope.As(ho.err).Code; gotCode != envelope.CodeApprovalBindingFailed {
		t.Fatalf("host error code = %q (%v), want approval_binding_failed", gotCode, ho.err)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("TLS pin rejection waited %s (likely hit handshake timeout instead of immediate abort)", elapsed)
	}
	if bp.relayDials.Load() != 0 {
		t.Fatalf("wrong Caller Ed25519 pin illegally triggered %d relay dials", bp.relayDials.Load())
	}
}
