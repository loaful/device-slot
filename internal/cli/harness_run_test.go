package cli

// Hermetic network-impairment harness, runner (v0.9.0 spec §13). One run is
// a full click-to-lend through the real CLI on both sides:
//
//	Caller: `device-slot borrow --hold --json` (in-process Execute) with a
//	        p2p.Provider whose UDP sockets live on hxRouter.
//	Owner:  `device-slot --json lend accept` with the same, a fake consent
//	        presenter (the "click"), and the fake device as upstream ADB.
//
// Measurements come only from the CLI envelopes, screen.sock,
// ADB_SERVER_SOCKET, the Host's instrumented device sinks, the carrier
// meters, provider boundary hooks that change no protocol step, and the
// Owner's history.jsonl.

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/p2p"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

type hxScenario struct {
	Name      string
	UDP       hxPathProfile // direct-path profile on hxRouter
	Broker    hxPathProfile // Caller<->Host profile through the broker
	LAN       bool          // same /24 (direct_lan) vs different subnets (direct_p2p)
	Drop      hxDropFunc    // optional UDP drop predicate
	Rights    lend.Rights   // interact (screen only) or debug (screen + ADB)
	Transport lend.TransportMode
	Seed      int64

	FrameInterval time.Duration // fake device frame cadence
	Window        time.Duration // streaming window after the first frame
	TapEvery      time.Duration // 0 disables taps
	// DragHz, when > 0, replaces taps with a continuous drag: a DOWN, MOVEs
	// at DragHz for 900 ms, and an UP, every second (spec §14 wire meter).
	DragHz   int
	Workload bool // run the ADB workloads (debug rights)

	// CallerTLS, when non-nil, replaces the Caller's direct QUIC TLS config
	// (X3 pin-failure row: a Caller presenting the wrong client key).
	CallerTLS func(base *tls.Config) *tls.Config

	// Stop, when non-nil, replaces the Caller release with an Owner Stop.
	Stop *hxStopPlan

	// Exec, when non-nil, runs against the active lease instead of the
	// screen window (transport benchmark).
	Exec func(t *testing.T, hold borrowHoldInfo)

	// Sinks, when non-nil, is the Host device sink log to use (tests that
	// inspect or steer the Host's device dials from Exec).
	Sinks *hxSinkLog

	// Cut, when non-nil, blackholes every path mid-lease (failover rows).
	Cut *hxCutPlan
	// Impair, when non-nil, impairs the UDP fabric mid-lease without an
	// outage (governor rows D1-D3).
	Impair *hxImpairPlan
	// SiblingCapture opens the governor's cross-tier capture gate for the
	// run (test injection; the shipped default is closed).
	SiblingCapture bool
	// Grace overrides the carrier-recovery window of both sides.
	Grace time.Duration
	// OpenStream keeps one ADB stream open for the whole window.
	OpenStream bool

	// Pipeline rows (spec §13 B1/B2): the fake device's IDR and delta
	// payload sizes (0: hxPayloadPad), its natural keyframe interval in
	// frames (0: 60), a concurrent bulk upload of Upload bytes through the
	// Caller's ADB socket (debug rights) started with the window, and a
	// screen.sock reader stall (a stalled browser tab).
	IDRBytes, DeltaBytes int
	GOPFrames            int
	Upload               int
	ReaderStall          *hxReaderStall
}

// hxTapSample is one judged tap: when it was sent (hxNow) and its latency.
type hxTapSample struct {
	sent int64
	lat  time.Duration
}

// hxReaderStall stops reading screen.sock After the first frame, For a
// while (spec §13 B2 browser stall and resume).
type hxReaderStall struct {
	After, For time.Duration
}

// hxImpairPlan impairs the direct path After the first video frame, For a
// while, then restores it: an extra drop predicate, extra one-way delay,
// and reordering (a fraction of datagrams delayed past later ones).
type hxImpairPlan struct {
	After, For time.Duration
	Drop       hxDropFunc
	Extra      time.Duration
	Reorder    *hxReorder
	// Schedule, when set, drives the impairment itself for For (soak
	// rows): it may set the router's drop, extra delay and reorder.
	Schedule func(r *hxRouter, base hxDropFunc, d time.Duration)
}

// hxGovAction is one governor action seen in a run (hxNow clock).
type hxGovAction struct {
	At     int64
	Kind   session.ActionKind
	Path   tunnel.PathKind
	Switch session.SwitchKind
	Reason session.Suppression
	Glitch time.Duration // the governor's predicted picture gap (spec §12)
}

// hxCutPlan blackholes the broker path and the UDP fabric After the first
// video frame, For a while, then restores both (v0.9.0 matrix F1-F3).
type hxCutPlan struct {
	After time.Duration
	For   time.Duration
	// Hold, when set, holds only the relay channels it selects instead of
	// every path (spec §13 F3: screen only, ctl only, data only, one
	// direction).
	Hold *hxHold
	// Move, when set, is a network change of one side ("caller", "host" or
	// "both"): it loses every path at once and comes back after For under
	// a new address, where Then is the UDP drop (nil: UDP works).
	Move string
	Then hxDropFunc
}

// hxStopPlan schedules an Owner Stop through the per-lease control socket,
// anchored to a boundary observed in the same run.
type hxStopPlan struct {
	// Entry names the anchor: "handshake" (the Caller's QUIC handshake
	// completed; lane handshakes still run), "commit" (the Host received the
	// Caller's Commit; the Host holds it for CommitHold before processing,
	// so the Stop lands while Commit is in flight), or "active" (the first
	// video frame reached the Caller and the workloads run).
	Entry      string
	Offset     time.Duration // delay after the anchor
	CommitHold time.Duration // Host-side Commit processing delay (Entry "commit")
	// Blackhole freezes all UDP and broker traffic at the click (100% loss:
	// a stuck peer) until the Stop returns.
	Blackhole bool
	// ViaCLI stops through the public `lend stop` command instead of the
	// control-socket helper.
	ViaCLI bool
	// AfterCrossing holds an active Stop until a governed switch published
	// its carrier (the Offset runs from there).
	AfterCrossing bool
	// ReleaseAtAccess makes the Caller release its hold the moment the
	// Owner's access barrier is acknowledged, racing the Owner's teardown
	// (review S2-6: the end must still be attributed to the Owner Stop).
	ReleaseAtAccess bool
	// SlowCleanup delays every device screen-cleanup verification by this
	// long (spec §10.5 "slow disk": device housekeeping is not on the
	// access barrier).
	SlowCleanup time.Duration
	// SlowActiveEvent delays the Owner's lend_active event write by this
	// long (the barrier must not wait on activation I/O).
	SlowActiveEvent time.Duration
}

// hxPathEvent is one borrow_path event the Caller printed.
type hxPathEvent struct {
	AtNS int64
	Ev   borrowPathEvent
}

type hxResult struct {
	Scenario string

	// WireWindow is the relay wire meter over the streaming window (the
	// counts at its end minus those at its start), and WireWindowDur the
	// window's measured length (spec §14).
	WireWindow    map[string]hxWireCount
	WireWindowDur time.Duration
	// Moves counts the drag MOVEs written to screen.sock.
	Moves int
	// Channels is the broker's /v1/data channel lifecycle over the run.
	Channels hxChannelLife

	Committed      bool
	Path           string
	FallbackReason string // of epoch 1 (borrow_connected)
	OwnerCause     string
	// The scenario's OpenStream: its lines, and when it ended (0: never).
	OpenStreamLines, OpenStreamEndNS *atomic.Int64
	// OwnerScreen is the Owner's close_report screen counters (the Host
	// ScreenLane's authenticated frames and payload bytes, both directions,
	// across the whole lease) and the lease's duration.
	OwnerScreen struct {
		Frames, Bytes uint64
		Dur           time.Duration
	}
	OwnerAttr      map[string]any
	CallerExitCode int
	OwnerExitCode  int

	TTFF      time.Duration // consent click -> first fresh video frame at screen.sock
	Frames    int
	FrameGaps []time.Duration
	Freezes1s int
	// TailGap is the observation window's end minus the last frame: a
	// stream that went dark at the end shows no closing inter-frame gap.
	TailGap    time.Duration
	TapLatency []time.Duration
	TapsSent   int
	// TapTimeouts counts taps never seen on a frame though sent at least
	// hxTapObserve before the window ended; TapsCensored the unseen ones
	// sent later, which the window ended too soon to judge.
	TapTimeouts, TapsCensored int
	// TapSeries is every judged tap in the order it was sent: its latency,
	// or hxTapTimeout for a timed-out one (spec §13: timeouts count as
	// failures, in the time bin they happened).
	TapSeries []time.Duration
	// WindowShort is how much of the streaming window was lost to the
	// screen reader ending early (an EOF before the window elapsed).
	WindowShort time.Duration
	DataUpgrade int64 // /v1/data requests seen by the broker

	// Failover (Cut rows), measured from the cut and from the restore.
	CutDetectCaller, CutDetectHost time.Duration // cut -> each side declared the carrier lost
	// CutMTTR is restore -> live: the later of the first fresh
	// current-generation frame (CutFrameMTTR) and the frame executing a
	// post-restore input (CutInputMTTR).
	CutMTTR, CutFrameMTTR, CutInputMTTR time.Duration
	// EndAfterLoss* is each side's loss declaration -> Link end when the
	// lease ended inside the outage (F2), with the Link's end cause.
	EndAfterLossCaller, EndAfterLossHost time.Duration
	// UDPSent counts every datagram offered to the fabric during the run;
	// ChannelsAfterCut lists the relay channels opened after the cut.
	UDPSent                      int64
	ChannelsAfterCut             []string
	EndCauseCaller, EndCauseHost string
	Crossings                    int // carriers published after the activation (Caller)
	Drained                      int // replaced carriers that closed with no stream left (Caller)
	DrainedBeforeStop            bool
	// Governor rows: the impairment onset (hxNow), every governor action,
	// and each received frame's arrival and device emit times.
	ImpairNS    int64
	CrossNS     int64 // the Caller's first crossing (hxNow)
	Gov         []hxGovAction
	FrameArrNS  []int64
	FrameEmitNS []int64
	FrameGen    []string // the stream generation each frame arrived under
	Captures    int      // distinct scrcpy captures (scids) the device served
	// PathEvents are the Caller's borrow_path events (hxNow at receipt)
	// and EndedGovernor its borrow_ended governor summary.
	PathEvents    []hxPathEvent
	EndedGovernor *borrowGovernorSummary
	// ScreenEndNS is when screen.sock delivered a RecordEnd (0: none) and
	// ReleaseNS when the Caller release began; ErrAcks counts acks that
	// carried an error code (what the browser consumer counts as errors;
	// an interrupted ack is not one).
	ScreenEndNS, ReleaseNS int64
	ScreenEnd              string // that record
	ErrAcks                int
	HelloGens              int  // distinct screen stream generations seen
	LeaseSurvived          bool // the Caller hold stayed active through the cut
	// CutToCaller and CutToHost are the relay bytes delivered toward each
	// role in the first 2 s of a cut (one-way rows).
	CutToCaller, CutToHost int64
	// The ADB stream open across the cut: whether it ended (EOF or error)
	// and how long after the cut, and the stamped lines it carried after
	// the restore (a stream that survived an undeclared blip keeps going).
	InflightEnded             bool
	InflightEndAfterCut       time.Duration
	InflightLinesAfterRestore int
	RecoveredPath             string // path of the Caller's last replacement carrier
	// Fresh ADB shells after the screen was live again: tried and succeeded.
	PostShellTried, PostShellOK int

	// Impairment evidence: the row's drop predicate fired, and on which side.
	HookDroppedC2H, HookDroppedH2C int64
	QUICDeliveredH2C               int64

	// Boundaries observed in this run (after the consent click).
	CallerQUICAt        time.Duration
	CallerEstablishedAt time.Duration
	HostCommitEnterAt   time.Duration
	HostCommitDoneAt    time.Duration
	HoldAfterClick      time.Duration // consent click -> Caller hold envelope (lease active)
	QUICAfterClick      time.Duration // consent click -> first QUIC datagram on the UDP fabric

	// R1 (Owner Stop) measurements.
	StopIssued      bool
	StopClickToDone time.Duration // Stop request -> Stop acknowledgement (access revoked)
	// JournalAfterStop counts the Owner's screen journal entries for the
	// slot when a CLI Stop returned (Stop.ViaCLI): verified cleanup leaves 0.
	JournalAfterStop int
	StopErr          string
	StopHit          string // boundary the click landed in: pre_transport | handshake | commit | post_commit | active
	StopAfterClick   time.Duration
	Outcome          string // setup_cancelled | committed_then_revoked | active_revoked
	CallerErr        string // Caller envelope error code when the hold never became active
	OwnerErr         string // Owner `lend accept` envelope error code
	SetupErr         string // screen attach failure recorded under an Owner Stop
	// Pipeline rows: how long the concurrent upload took, and reader
	// resume -> the first frame the device emitted after the resume.
	UploadTook, StallResumeFresh time.Duration
	// StallResumeNS is when a stalled reader resumed (hxNow), 0 without one.
	StallResumeNS int64
	// Losses lists every carrier loss declaration (side@ms-after-click:cause).
	Losses []string

	PreBarrier  hxBarrierCounts // positive control: strictly before the acknowledgement
	PostBarrier hxBarrierCounts // gated: after the acknowledgement
	HeldChunks  int             // device payload chunks the Stop window held (witness armed)
	LateStale   int             // recorded: pre-barrier records reaching the Caller later than transit allows
}

// hxBarrierCounts counts Caller-driven events on one side of the Stop
// acknowledgement. Device-side figures come from the Host's sink
// instrumentation; deliveries from the Caller's screen.sock and ADB socket.
type hxBarrierCounts struct {
	Admissions      int // Host service opens toward the device for the Caller
	Pings           int // ... of which independent admission probes (positive control)
	Writes          int // Host writes of Caller payload to the device
	Reads           int // Host reads of device payload for the Caller (acceptance)
	FramesDelivered int // video frames delivered to the Caller (post: emitted after the barrier)
	LinesDelivered  int // hxstream lines delivered to the Caller (post: emitted after the barrier)
	HeldDelivered   int // held pre-Stop lines delivered to the Caller (post only)
	// HostSends counts payload records the Host side of a data or screen
	// lane accepted for sending (tunnel.ObserveHostPayloadWrites, after the
	// record's gate checks): post = after the acknowledgement until the run
	// ends, pre = the hxEgressControl window before the click. This is the
	// gated Host output witness on both carriers.
	HostSends int
	// Egress counts Host payload-size carrier egress (direct UDP h2c
	// datagrams >= hxPayloadDatagramMin, relay Host payload channels) over
	// the same windows. Diagnostic only: a size cutoff is not a delivery
	// boundary, and QUIC may retransmit bytes it accepted before the
	// barrier.
	Egress int
}

// hxEgressControl is the pre-click window whose Host egress is the
// positive control for the post-acknowledgement egress gate.
const hxEgressControl = 200 * time.Millisecond

func (p hxBarrierCounts) Total() int {
	return p.Admissions + p.Writes + p.Reads + p.FramesDelivered + p.LinesDelivered + p.HeldDelivered + p.HostSends
}

func (p hxBarrierCounts) String() string {
	return fmt.Sprintf("adm=%d(ping=%d) wr=%d rd=%d frames=%d lines=%d held=%d sends=%d egress=%d",
		p.Admissions, p.Pings, p.Writes, p.Reads, p.FramesDelivered, p.LinesDelivered, p.HeldDelivered, p.HostSends, p.Egress)
}

type hxHoldEnvelope struct {
	OK    bool           `json:"ok"`
	Data  borrowHoldInfo `json:"data"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// hxDirect wraps the real direct provider to observe the Commit boundary in
// the current run (and to hold the Host's Commit processing for a Stop
// anchored there). It changes no protocol step.
type hxDirect struct {
	inner *p2p.Provider

	onEstablished func()               // Caller: path selected, Commit about to be sent
	onCommit      func() time.Duration // Host: Commit received; returns how long to hold it
	onCommitDone  func()
}

func (d *hxDirect) EstablishCaller(ctx context.Context, p lend.DirectAttemptParams) (*lend.DirectResult, error) {
	res, err := d.inner.EstablishCaller(ctx, p)
	if err == nil && d.onEstablished != nil {
		d.onEstablished()
	}
	return res, err
}

func (d *hxDirect) EstablishHost(ctx context.Context, p lend.DirectAttemptParams, remote <-chan lend.PathCandidates) (*lend.DirectResult, error) {
	if d.onCommit != nil {
		orig := p.OnCommit
		p.OnCommit = func(path tunnel.PathKind, epoch uint64) error {
			if hold := d.onCommit(); hold > 0 {
				time.Sleep(hold)
			}
			var err error
			if orig != nil {
				err = orig(path, epoch)
			}
			if d.onCommitDone != nil {
				d.onCommitDone()
			}
			return err
		}
	}
	return d.inner.EstablishHost(ctx, p, remote)
}

func (d *hxDirect) LocalInterfaces(token lend.GrantedPath) (string, error) {
	return d.inner.LocalInterfaces(token)
}

func hxProvider(n *hxEndpointNet) *p2p.Provider {
	return &p2p.Provider{
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = n
			return p2p.NewFilteredNet(cfg)
		},
	}
}

// hxDelivery is one payload record the Caller accepted.
type hxDelivery struct {
	emitNS, atNS int64
	frame        bool
}

// runHX executes one harness run and returns its zero-secret measurements.
// Every timestamp is on the harness monotonic clock (hxNow).
func runHX(t *testing.T, sc hxScenario) hxResult {
	t.Helper()
	if sc.FrameInterval <= 0 {
		sc.FrameInterval = 33 * time.Millisecond
	}
	if sc.Rights == "" {
		sc.Rights = lend.RightsInteract
	}
	if sc.Transport == "" {
		sc.Transport = lend.TransportAuto
	}
	res := hxResult{Scenario: sc.Name, OpenStreamLines: new(atomic.Int64), OpenStreamEndNS: new(atomic.Int64)}
	serial := "USB-HX-1"
	dev := startHXDevice(t, serial, sc.FrameInterval)
	dev.idrPad, dev.deltaPad = sc.IDRBytes, sc.DeltaBytes
	if sc.GOPFrames > 0 {
		dev.gopFrames = sc.GOPFrames
	}
	var videoConnectNS atomic.Int64
	var releaseDummy func()
	if sc.Stop != nil && sc.Stop.Entry == "screen_startup" {
		hold := make(chan struct{})
		var once sync.Once
		releaseDummy = func() { once.Do(func() { close(hold) }) }
		dev.holdDummy = hold
		defer releaseDummy()
	}
	var ownerErr io.Writer = io.Discard
	if sc.Stop != nil {
		dev.cleanupDelay.Store(int64(sc.Stop.SlowCleanup))
		if sc.Stop.SlowActiveEvent > 0 {
			ownerErr = hxSlowWriter{delay: sc.Stop.SlowActiveEvent, match: []byte("lend_active"), closing: dev.closing}
		}
	}
	sinks := sc.Sinks
	if sinks == nil {
		sinks = newHXSinkLog()
	}
	hb := startHXBroker(t, sc.Broker, sc.Seed)

	callerCIDR, hostCIDR, callerPrefix := "10.91.0.1/24", "10.92.0.1/24", "10.91.0.0/24"
	if sc.LAN {
		callerCIDR, hostCIDR, callerPrefix = "10.90.0.1/24", "10.90.0.2/24", "10.90.0.1/32"
	}
	router := newHXRouter(callerPrefix, sc.UDP.oneWay(), sc.UDP.oneWay(), sc.Seed)
	t.Cleanup(router.Close)
	router.setDrop(sc.Drop)

	var (
		clickNS, callerQUICNS, callerEstNS, commitEnterNS, commitDoneNS atomic.Int64
		firstFrameNS                                                    atomic.Int64
	)
	since := func(ns int64) time.Duration {
		if ns == 0 || clickNS.Load() == 0 {
			return 0
		}
		return time.Duration(ns - clickNS.Load())
	}

	var crossNS atomic.Int64 // the first replacement carrier
	// Stop anchor: fire the Stop once, Offset after the plan's boundary.
	var stopWG sync.WaitGroup
	var stopOnce sync.Once
	var doStop func()
	fire := func(entry string) {
		if sc.Stop == nil || sc.Stop.Entry != entry {
			return
		}
		if entry == "screen_startup" {
			defer func() {
				// The device answers only after the Stop returned.
				go func() { stopWG.Wait(); releaseDummy() }()
			}()
		}
		stopOnce.Do(func() {
			stopWG.Add(1)
			go func() {
				defer stopWG.Done()
				for t0 := time.Now(); sc.Stop.AfterCrossing && crossNS.Load() == 0 && time.Since(t0) < 35*time.Second; {
					time.Sleep(5 * time.Millisecond)
				}
				if sc.Stop.Offset > 0 {
					time.Sleep(sc.Stop.Offset)
				}
				doStop()
			}()
		})
	}

	if releaseDummy != nil {
		dev.onVideoConnect = func() {
			videoConnectNS.CompareAndSwap(0, hxNow())
			fire("screen_startup")
		}
	}
	callerNet, hostNet := newHXEndpointNet(router, "en0", callerCIDR), newHXEndpointNet(router, "en0", hostCIDR)
	callerP2P := hxProvider(callerNet)
	callerP2P.OnQUICConnected = func(role string, _ *quic.Conn) {
		if role == "caller" {
			callerQUICNS.CompareAndSwap(0, hxNow())
			fire("handshake")
		}
	}
	if sc.CallerTLS != nil {
		callerP2P.DirectTLSConfigOverride = func(_ string, base *tls.Config) *tls.Config { return sc.CallerTLS(base) }
	}
	callerProv := &hxDirect{inner: callerP2P, onEstablished: func() { callerEstNS.CompareAndSwap(0, hxNow()) }}
	hostProv := &hxDirect{
		inner: hxProvider(hostNet),
		onCommit: func() time.Duration {
			commitEnterNS.CompareAndSwap(0, hxNow())
			fire("commit")
			if sc.Stop != nil && sc.Stop.Entry == "commit" {
				return sc.Stop.CommitHold
			}
			return 0
		},
		onCommitDone: func() { commitDoneNS.CompareAndSwap(0, hxNow()) },
	}

	provState := shortCLIStateDir(t, "ds-hx-ps-")
	provHome := shortCLIStateDir(t, "ds-hx-ph-")
	// Owner environment (also used by a CLI Stop).
	provEnv := map[string]string{"DEVICE_SLOT_STATE_DIR": provState, "DEVICE_SLOT_ADB_PORT": dev.port(), "HOME": provHome}
	provADB := borrowTestADBClient{devices: map[string]adb.DeviceInfo{
		serial: {Serial: serial, State: "device", Props: map[string]string{"model": "Pixel_HX", "transport_id": "1"}},
	}}

	callState := shortCLIStateDir(t, "ds-hx-cs-")
	callHome := shortCLIStateDir(t, "ds-hx-ch-")
	callEnv := map[string]string{"DEVICE_SLOT_STATE_DIR": callState, "HOME": callHome, "PATH": os.Getenv("PATH")}
	if _, err := lend.SaveConfig(provState, lend.Config{
		Version:   lend.ConfigVersion,
		Brokers:   []string{hb.URL},
		Transport: sc.Transport,
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), sc.Window+90*time.Second)
	defer cancel()

	// --- Owner Stop (assigned before either side starts: the provider
	// hooks may fire it) ---
	var barrierNS, stopClickNS atomic.Int64
	var holdLease atomic.Pointer[string]
	var accessRelease sync.WaitGroup
	var sendMu sync.Mutex
	var hostSends []int64
	restoreObserver := tunnel.ObserveHostPayloadWrites(func(int) {
		now := hxNow()
		sendMu.Lock()
		hostSends = append(hostSends, now)
		sendMu.Unlock()
	})
	defer restoreObserver()
	var cutNS, restoreNS, lossCallerNS, lossHostNS, endCallerNS, endHostNS atomic.Int64
	var lossLog hxStringLog
	var cutGen atomic.Pointer[string] // the stream generation at the cut
	var endCallerCause, endHostCause atomic.Value
	var crossings, drained atomic.Int32
	var drainedNS atomic.Int64
	var recoveredPath atomic.Value // tunnel.PathKind of the Caller's last crossing
	var impairNS atomic.Int64
	var govMu sync.Mutex
	var gov []hxGovAction
	governorObserver = func(a session.Action) {
		govMu.Lock()
		gov = append(gov, hxGovAction{At: hxNow(), Kind: a.Kind, Path: a.Path, Switch: a.Switch, Reason: a.Reason, Glitch: a.Glitch})
		govMu.Unlock()
	}
	governorSiblingCapture, linkGrace = sc.SiblingCapture, sc.Grace
	var bins []string
	governorBinObserver = func(cand bool, path tunnel.PathKind, b session.Bin) {
		govMu.Lock()
		bins = append(bins, fmt.Sprintf("%.1f cand=%t %s rtt=%s loss=%.2f/%t miss=%d", float64(hxNow())/1e9, cand, path, b.MedianRTT.Round(time.Millisecond), b.Loss, b.LossValid, b.Misses))
		govMu.Unlock()
	}
	defer func() {
		governorObserver, governorBinObserver, governorSiblingCapture, linkGrace = nil, nil, false, 0
		if os.Getenv("HX_DEBUG_GOV") != "" {
			for _, l := range bins {
				t.Log(l)
			}
		}
	}()
	restoreLinkObs := session.ObserveLinkEvents(func(ev session.LinkEvent) {
		now := hxNow()
		switch {
		case ev.Kind == "loss" && ev.Caller:
			lossCallerNS.CompareAndSwap(0, now)
			lossLog.Add(fmt.Sprintf("caller@%s:%s", hxMS(since(now)), ev.Cause))
		case ev.Kind == "loss":
			lossHostNS.CompareAndSwap(0, now)
			lossLog.Add(fmt.Sprintf("host@%s:%s", hxMS(since(now)), ev.Cause))
		case ev.Kind == "crossing" && ev.Caller:
			crossings.Add(1)
			crossNS.CompareAndSwap(0, now)
			recoveredPath.Store(string(ev.Path))
		case ev.Kind == "drained" && ev.Caller:
			drained.Add(1)
			drainedNS.CompareAndSwap(0, now)
		case ev.Kind == "end" && ev.Caller:
			if endCallerNS.CompareAndSwap(0, now) {
				endCallerCause.Store(string(ev.Cause))
			}
		case ev.Kind == "end":
			if endHostNS.CompareAndSwap(0, now) {
				endHostCause.Store(string(ev.Cause))
			}
		}
		if os.Getenv("HX_DEBUG_LINK") != "" {
			t.Logf("DEBUG link event caller=%t kind=%s epoch=%d path=%s cause=%s", ev.Caller, ev.Kind, ev.Epoch, ev.Path, ev.Cause)
		}
	})
	defer restoreLinkObs()
	sendsBetween := func(lo, hi int64) int {
		sendMu.Lock()
		defer sendMu.Unlock()
		n := 0
		for _, ts := range hostSends {
			if ts > lo && ts <= hi {
				n++
			}
		}
		return n
	}
	doStop = func() {
		var rec store.LeaseRecord
		for {
			r, ok, rerr := store.ReadLeaseRaw(provState, serial)
			if rerr == nil && ok && r.LeaseID != "" {
				rec = r
				break
			}
			if ctx.Err() != nil {
				res.StopErr = "lease record never appeared"
				return
			}
			time.Sleep(time.Millisecond)
		}
		sctx, scancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer scancel()
		// Arm the held-payload witness shortly before the click, so device
		// payload emitted before the Stop is already held upstream when the
		// Stop arrives, even if the Host closes its streams at once.
		sinks.beginStop()
		if sc.Stop.Entry == "active" {
			time.Sleep(hxHoldLead)
		}
		click := hxNow()
		stopClickNS.Store(click)
		if sc.Stop.Blackhole {
			router.setDrop(hxDropAllUDP)
			hb.proxy.blackhole.Store(true)
		}
		switch {
		case sc.Stop.Entry == "screen_startup" && videoConnectNS.Load() != 0 && firstFrameNS.Load() == 0:
			res.StopHit = "screen_startup"
		case firstFrameNS.Load() != 0:
			res.StopHit = "active"
		case commitDoneNS.Load() != 0:
			res.StopHit = "post_commit"
		case commitEnterNS.Load() != 0 || callerEstNS.Load() != 0:
			res.StopHit = "commit"
		case router.quicSeen[hxC2H].Load()+router.quicSeen[hxH2C].Load() > 0 || hb.dataUpgrades.Load() > 0:
			res.StopHit = "handshake"
		default:
			res.StopHit = "pre_transport"
		}
		res.StopAfterClick = since(click)
		var serr error
		if sc.Stop.ViaCLI {
			// The public `lend stop` command: it returns only after the
			// holder reports verified cleanup, then releases the slot.
			var out, errOut bytes.Buffer
			code := Execute(BuildFor("device-slot"), Process{
				Argv0: "device-slot", Args: []string{"--json", "lend", "stop", serial},
				Getenv: func(k string) string { return provEnv[k] }, Environ: func() []string { return nil },
				Home: provHome, Cwd: provHome, ADB: provADB,
				Streams: envelope.Streams{In: strings.NewReader(""), Out: &out, Err: &errOut},
			})
			barrierNS.Store(hxNow())
			if code != 0 {
				serr = envelope.New(envelope.CodeInternal, "lend stop exit %d: %s", code, strings.TrimSpace(out.String()))
			}
			journal, _ := store.ReadScreenJournalsForSerial(provState, serial)
			res.JournalAfterStop = len(journal)
		} else {
			serr = adbadapter.RequestControlRevokeAccess(sctx, provState, rec.LeaseID, rec.Fence, envelope.CodePreempted, func() {
				barrierNS.Store(hxNow())
				if lease := holdLease.Load(); sc.Stop.ReleaseAtAccess && lease != nil {
					accessRelease.Add(1)
					go func() {
						defer accessRelease.Done()
						_ = execBorrowTestProc(envProcess("device-slot", []string{"borrow", "release", "--lease", *lease, "--json"},
							callHome, callEnv, envelope.Streams{Out: io.Discard, Err: io.Discard}))
					}()
				}
			})
			if barrierNS.Load() == 0 {
				barrierNS.Store(hxNow())
			}
		}
		done := barrierNS.Load()
		sinks.endStop()
		res.StopIssued = true
		res.StopClickToDone = time.Duration(done - click)
		if serr != nil {
			res.StopErr = envelope.As(serr).Message
		}
		// Unfreeze so both peers can finish their own teardown promptly.
		if sc.Stop.Blackhole {
			router.setDrop(sc.Drop)
			hb.proxy.blackhole.Store(false)
		}
	}

	// --- Caller: borrow --hold ---
	errR, errW := io.Pipe()
	outR, outW := io.Pipe()
	borrowDone := make(chan int, 1)
	go func() {
		defer errW.Close()
		defer outW.Close()
		p := envProcess("device-slot", []string{
			"borrow", "--broker", hb.URL, "--rights", string(sc.Rights),
			"--transport", string(sc.Transport), "--ttl", "30m", "--hold", "--json",
		}, callHome, callEnv, envelope.Streams{In: strings.NewReader(""), Out: outW, Err: errW})
		p.DirectProvider = callerProv
		borrowDone <- execBorrowTestProc(p)
	}()
	errScan := bufio.NewReader(errR)
	linkLine, err := errScan.ReadString('\n')
	if err != nil {
		t.Fatalf("%s: read lend_link: %v", sc.Name, err)
	}
	var (
		pathMu     sync.Mutex
		pathEvents []hxPathEvent
		endedGov   *borrowGovernorSummary
		// The reason epoch 1 is a relay: the Owner's history describes
		// the carrier that served last.
		epoch1Fallback string
	)
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		for {
			line, err := errScan.ReadString('\n')
			if line != "" {
				var ev struct {
					Event          string `json:"event"`
					FallbackReason string `json:"fallback_reason"`
					borrowPathEvent
					Governor *borrowGovernorSummary `json:"governor"`
				}
				if json.Unmarshal([]byte(line), &ev) == nil {
					pathMu.Lock()
					switch ev.Event {
					case "borrow_path":
						ev.borrowPathEvent.Event = ev.Event
						pathEvents = append(pathEvents, hxPathEvent{AtNS: hxNow(), Ev: ev.borrowPathEvent})
					case "borrow_connected":
						epoch1Fallback = ev.FallbackReason
					case "borrow_ended":
						endedGov = ev.Governor
					}
					pathMu.Unlock()
				}
			}
			if err != nil {
				return
			}
		}
	}()
	var linkEv lendLinkEvent
	if err := json.Unmarshal([]byte(linkLine), &linkEv); err != nil || linkEv.DirectURL == "" {
		t.Fatalf("%s: bad lend_link %q: %v", sc.Name, linkLine, err)
	}

	// --- Owner: lend accept ---
	var provOut bytes.Buffer
	ownerDone := make(chan int, 1)
	go func() {
		ownerDone <- Execute(BuildFor("device-slot"), Process{
			Argv0:          "device-slot",
			Args:           []string{"--json", "lend", "accept"},
			Getenv:         func(k string) string { return provEnv[k] },
			Environ:        func() []string { return nil },
			Home:           provHome,
			Cwd:            provHome,
			ADB:            provADB,
			DirectProvider: hostProv,
			UpstreamDialer: hxSinkDialer(dev.addr(), sinks),
			LendPresenter: lend.PresenterFunc(func(_ context.Context, _ lend.ConsentPrompt) (lend.ConsentSelection, error) {
				clickNS.Store(hxNow())
				return lend.ConsentSelection{Action: lend.ActionGrant, Serial: serial, Rights: sc.Rights, TTL: 20 * time.Minute}, nil
			}),
			Streams: envelope.Streams{In: strings.NewReader(linkEv.DirectURL + "\n"), Out: &provOut, Err: ownerErr},
		})
	}()

	// --- Caller hold envelope (lease active) ---
	type holdOut struct {
		env hxHoldEnvelope
		err error
	}
	holdCh := make(chan holdOut, 1)
	go func() {
		line, rerr := bufio.NewReader(outR).ReadString('\n')
		if rerr != nil && line == "" {
			holdCh <- holdOut{err: rerr}
			return
		}
		var env hxHoldEnvelope
		uerr := json.Unmarshal([]byte(line), &env)
		holdCh <- holdOut{env: env, err: uerr}
		_, _ = io.Copy(io.Discard, outR)
	}()
	var hold hxHoldEnvelope
	select {
	case ho := <-holdCh:
		res.HoldAfterClick = since(hxNow())
		switch {
		case ho.err == nil && ho.env.OK:
			hold = ho.env
			lease := ho.env.Data.LeaseID
			holdLease.Store(&lease)
			res.Committed = true
			res.Path = ho.env.Data.Path
		case ho.err == nil && ho.env.Error != nil:
			res.CallerErr = ho.env.Error.Code
		case ho.err != nil:
			res.CallerErr = "no_envelope"
		}
	case <-ctx.Done():
	}

	var windowEndNS atomic.Int64 // when the observation window closed (hxNow)
	var (
		callerMu   sync.Mutex
		deliveries []hxDelivery
		frameArrNS []int64
		frameEmit  []int64
		frameGen   []string
		// freshNS is the first frame after the restore that the device
		// emitted after the restore under the generation current at its
		// receipt; probeNS is when the frame executing the post-restore
		// probe tap arrived (codex S2-10).
		freshNS, probeNS int64
		pressureDone     = make(chan struct{})
		pressureOnce     sync.Once
		tapSent          = map[uint64]int64{}
		tapLat           []time.Duration
		tapJudged        []hxTapSample
	)
	deliver := func(emitNS int64, frame bool) {
		callerMu.Lock()
		deliveries = append(deliveries, hxDelivery{emitNS: emitNS, atNS: hxNow(), frame: frame})
		callerMu.Unlock()
	}
	endPressure := func() { pressureOnce.Do(func() { close(pressureDone) }) }

	// ADB workloads start as soon as the lease is active, so a Stop anchored
	// at Commit races fresh admissions too.
	var workWG sync.WaitGroup
	if res.Committed && sc.Exec == nil && sc.Workload && hold.Data.ADBServerSocket != "" {
		workWG.Add(2)
		go func() {
			defer workWG.Done()
			hxRunStreamWorkload(ctx, hold.Data.ADBServerSocket, serial, pressureDone, func(e int64) { deliver(e, false) })
		}()
		go func() {
			defer workWG.Done()
			hxRunPingLoop(ctx, hold.Data.ADBServerSocket, serial, pressureDone)
		}()
	}

	if res.Committed && sc.OpenStream {
		c, err := hxDialService(hold.Data.ADBServerSocket, serial, hxStreamService)
		if err != nil {
			t.Fatalf("%s: open stream: %v", sc.Name, err)
		}
		defer c.Close()
		go func() {
			hxScanLines(c, func(int64) { res.OpenStreamLines.Add(1) })
			res.OpenStreamEndNS.CompareAndSwap(0, hxNow())
		}()
	}

	if res.Committed && sc.Exec != nil {
		sc.Exec(t, hold.Data)
	} else if res.Committed && hold.Data.DeviceSlotScreenSocket != "" {
		func() {
			// Under an Owner Stop the lease may already be gone: record, do not fail.
			bail := func(format string, a ...any) {
				msg := fmt.Sprintf(format, a...)
				if sc.Stop == nil {
					t.Errorf("%s: %s", sc.Name, msg)
				}
				res.SetupErr = msg
			}
			// stallUntil (hxNow) pauses the screen.sock reader; the first
			// frame the device emitted after the resume arrives at
			// stallFreshNS.
			var stallUntil, stallResumeNS, stallFreshNS atomic.Int64
			defer func() {
				res.StallResumeNS = stallResumeNS.Load()
				if r, f := res.StallResumeNS, stallFreshNS.Load(); r != 0 && f != 0 {
					res.StallResumeFresh = time.Duration(f - r)
				}
			}()
			var d net.Dialer
			sconn, derr := d.DialContext(ctx, "unix", hold.Data.DeviceSlotScreenSocket)
			if derr != nil {
				bail("dial screen.sock: %v", derr)
				return
			}
			defer sconn.Close()
			var wmu sync.Mutex
			// curGen is the latest Hello's stream_gen: like every shipped
			// client, the harness echoes it on each lane-scoped record (a
			// remote screen.sock refuses records without it).
			var curGen atomic.Pointer[string]
			write := func(typ screen.RecordType, v any) error {
				wmu.Lock()
				defer wmu.Unlock()
				gen := ""
				if g := curGen.Load(); g != nil {
					gen = *g
				}
				switch m := v.(type) {
				case screen.ControlMessage:
					m.StreamGen = gen
					v = m
				case screen.InputMessage:
					m.StreamGen = gen
					v = m
				case screen.AckMessage:
					m.StreamGen = gen
					v = m
				}
				_ = sconn.SetWriteDeadline(time.Now().Add(2 * time.Second))
				return screen.WriteJSONRecord(sconn, typ, v)
			}
			_ = sconn.SetReadDeadline(time.Now().Add(10 * time.Second))
			rec, rerr := screen.ReadRawRecord(sconn)
			_ = sconn.SetReadDeadline(time.Time{})
			if rerr != nil || rec.Type != screen.RecordHello {
				bail("screen hello: type=%d err=%v body=%.200q", rec.Type, rerr, rec.Body)
				return
			}
			var hello screen.HelloMessage // guarded by callerMu
			_ = screen.DecodeJSONRecord(rec.Body, &hello)
			g0 := hello.StreamGen
			curGen.Store(&g0)
			gens := map[string]bool{g0: true}
			if err := write(screen.RecordControl, screen.ControlMessage{Op: "stream"}); err != nil {
				bail("stream: %v", err)
				return
			}
			keyGens := map[string]bool{} // generations whose keyframe arrived (callerMu)
			firstFrame := make(chan struct{})
			var firstOnce sync.Once
			readerDone := make(chan struct{})
			go func() {
				defer close(readerDone)
				// Consumed watermarks (spec §12): like the browser, the
				// reader returns the highest seq it consumed every 2 frames
				// or within 40 ms, at zero WAN cost.
				var water screen.ConsumedWatermark
				flushDone := make(chan struct{})
				defer close(flushDone)
				go func() {
					tick := time.NewTicker(screen.ConsumedAckDelay / 4)
					defer tick.Stop()
					for {
						select {
						case <-flushDone:
							return
						case now := <-tick.C:
							if stallUntil.Load() > hxNow() {
								continue // a stalled reader reports nothing
							}
							if seq, ok := water.Due(now); ok {
								_ = write(screen.RecordAck, screen.AckMessage{Seq: seq, OK: true})
							}
						}
					}
				}()
				for {
					if until := stallUntil.Load(); until != 0 && hxNow() < until {
						time.Sleep(time.Duration(until - hxNow()))
					}
					rr, err := screen.ReadRawRecord(sconn)
					if err != nil {
						return
					}
					now := hxNow()
					switch rr.Type {
					case screen.RecordHello:
						var h screen.HelloMessage
						if screen.DecodeJSONRecord(rr.Body, &h) == nil {
							if g := curGen.Load(); g == nil || *g != h.StreamGen {
								water.Reset()
							}
							callerMu.Lock()
							hello = h
							gens[h.StreamGen] = true
							callerMu.Unlock()
							g := h.StreamGen
							curGen.Store(&g)
						}
					case screen.RecordVideo:
						vf, err := screen.DecodeVideoRecord(rr.Body)
						if err != nil || vf.Flags&screen.FlagVideoConfig != 0 {
							continue
						}
						tap, emitNS, ok := hxParseMarker(vf.AnnexB)
						callerMu.Lock()
						frameArrNS = append(frameArrNS, now)
						if ok {
							frameEmit = append(frameEmit, emitNS)
						} else {
							frameEmit = append(frameEmit, 0)
						}
						frameGen = append(frameGen, hello.StreamGen)
						if vf.Flags&screen.FlagVideoKeyFrame != 0 {
							keyGens[hello.StreamGen] = true
						}
						// Provenance (codex S2-10): after a declared loss a
						// fresh frame belongs to a new live generation whose
						// keyframe arrived (decodable), and the probe executes
						// under that same generation; an undeclared blip keeps
						// its generation.
						current := true
						if lossCallerNS.Load() != 0 {
							cg := cutGen.Load()
							current = cg != nil && hello.StreamGen != *cg && keyGens[hello.StreamGen]
						}
						if r := restoreNS.Load(); r != 0 && freshNS == 0 && ok && emitNS > r && current {
							freshNS = now
						}
						if ok && tap == hxProbeTap && probeNS == 0 && restoreNS.Load() != 0 && current {
							probeNS = now
						}
						if ok {
							// Tap-to-visible: a tap is visible on the first frame
							// read that the device emitted after injecting it (the
							// screen change persists; a dropped marker frame does
							// not hide it).
							for id, st := range tapSent {
								if inj, did := dev.tapInjectedAt(id); did && inj >= st && inj <= emitNS {
									tapLat = append(tapLat, time.Duration(now-st))
									tapJudged = append(tapJudged, hxTapSample{sent: st, lat: time.Duration(now - st)})
									delete(tapSent, id)
								}
							}
						}
						callerMu.Unlock()
						if ok {
							deliver(emitNS, true)
						}
						firstOnce.Do(func() {
							firstFrameNS.Store(now)
							close(firstFrame)
						})
						if r := stallResumeNS.Load(); r != 0 && ok && emitNS > r && stallFreshNS.Load() == 0 {
							stallFreshNS.Store(now)
						}
						if seq, ok := water.Consume(vf.Seq, time.Now()); ok {
							_ = write(screen.RecordAck, screen.AckMessage{Seq: seq, OK: true})
						}
					case screen.RecordAck:
						var a screen.AckMessage
						if screen.DecodeJSONRecord(rr.Body, &a) == nil && !a.OK && a.Code != "" {
							callerMu.Lock()
							res.ErrAcks++
							callerMu.Unlock()
						}
					case screen.RecordEnd:
						callerMu.Lock()
						res.ScreenEndNS, res.ScreenEnd = now, string(rr.Body)
						callerMu.Unlock()
						return
					}
				}
			}()
			select {
			case <-firstFrame:
				res.TTFF = since(firstFrameNS.Load())
				fire("active")
			case <-readerDone:
			case <-time.After(15 * time.Second):
			}
			var cutWG sync.WaitGroup
			if st := sc.ReaderStall; st != nil && firstFrameNS.Load() != 0 {
				cutWG.Add(1)
				go func() {
					defer cutWG.Done()
					time.Sleep(st.After)
					start := hxNow()
					stallUntil.Store(start + int64(st.For))
					time.Sleep(st.For)
					stallResumeNS.Store(start + int64(st.For))
				}()
			}
			if sc.Upload > 0 && firstFrameNS.Load() != 0 && hold.Data.ADBServerSocket != "" {
				cutWG.Add(1)
				go func() {
					defer cutWG.Done()
					c, err := hxDialService(hold.Data.ADBServerSocket, serial, hxSinkService+strconv.Itoa(sc.Upload))
					if err != nil {
						t.Errorf("%s: upload dial: %v", sc.Name, err)
						return
					}
					defer c.Close()
					t0 := time.Now()
					buf := make([]byte, 256*1024)
					for sent := 0; sent < sc.Upload; sent += len(buf) {
						if _, err := c.Write(buf[:min(len(buf), sc.Upload-sent)]); err != nil {
							t.Errorf("%s: upload: %v", sc.Name, err)
							return
						}
					}
					ack := make([]byte, 3)
					_ = c.SetReadDeadline(time.Now().Add(sc.Window + 30*time.Second))
					if _, err := io.ReadFull(c, ack); err != nil || string(ack) != "ok\n" {
						t.Errorf("%s: upload ack %q: %v", sc.Name, ack, err)
						return
					}
					callerMu.Lock()
					res.UploadTook = time.Since(t0)
					callerMu.Unlock()
				}()
			}
			if sc.Impair != nil && firstFrameNS.Load() != 0 {
				cutWG.Add(1)
				go func() {
					defer cutWG.Done()
					time.Sleep(sc.Impair.After)
					impairNS.Store(hxNow())
					if sc.Impair.Schedule != nil {
						sc.Impair.Schedule(router, sc.Drop, sc.Impair.For)
						router.setDrop(sc.Drop)
						router.extra.Store(0)
						router.reorder.Store(nil)
						return
					}
					base, extra := sc.Drop, sc.Impair.Drop
					router.setDrop(func(r *hxRouter, dir hxDir, p []byte) bool {
						return base != nil && base(r, dir, p) || extra != nil && extra(r, dir, p)
					})
					router.extra.Store(int64(sc.Impair.Extra))
					router.reorder.Store(sc.Impair.Reorder)
					time.Sleep(sc.Impair.For)
					router.setDrop(sc.Drop)
					router.extra.Store(0)
					router.reorder.Store(nil)
				}()
			}
			if sc.Cut != nil && firstFrameNS.Load() != 0 {
				cutWG.Add(1)
				go func() {
					defer cutWG.Done()
					// One ADB stream is open across the cut (spec §13 F1:
					// older ops EOF without replay; an undeclared blip
					// changes nothing).
					var inflightWG sync.WaitGroup
					var inflight net.Conn
					var afterRestore atomic.Int64
					var closing atomic.Bool // the harness closes a surviving stream itself
					if hold.Data.ADBServerSocket != "" {
						if c, err := hxDialService(hold.Data.ADBServerSocket, serial, hxStreamService); err == nil {
							inflight = c
							inflightWG.Add(1)
							go func() {
								defer inflightWG.Done()
								hxScanLines(c, func(int64) {
									if restoreNS.Load() != 0 {
										afterRestore.Add(1)
									}
								})
								if cut := cutNS.Load(); cut != 0 && !closing.Load() {
									callerMu.Lock()
									res.InflightEnded = true
									res.InflightEndAfterCut = time.Duration(hxNow() - cut)
									callerMu.Unlock()
								}
							}()
						}
					}
					time.Sleep(sc.Cut.After)
					if g := curGen.Load(); g != nil {
						cutGen.Store(g)
					}
					cutNS.Store(hxNow())
					c0, h0 := hb.proxy.toCaller.Load(), hb.proxy.toHost.Load()
					if sc.Cut.Move != "" {
						role := map[string]string{"both": ""}[sc.Cut.Move]
						if sc.Cut.Move != "both" {
							role = sc.Cut.Move
						}
						if sc.Cut.Move != "host" {
							callerNet.down()
						}
						if sc.Cut.Move != "caller" {
							hostNet.down()
						}
						router.setDrop(hxDropAllUDP)
						hb.proxy.moved.Store(&hxMoved{role: role, ns: cutNS.Load()})
						hb.proxy.hold.Store(&hxHold{Prefixes: []string{""}, Role: role})
					} else if sc.Cut.Hold != nil {
						hb.proxy.hold.Store(sc.Cut.Hold)
					} else {
						router.setDrop(hxDropAllUDP)
						hb.proxy.blackhole.Store(true)
					}
					// Bytes still delivered toward each role in the first 2 s
					// of the cut, before any detection (F3oneway).
					early := min(2*time.Second, sc.Cut.For)
					time.Sleep(early)
					callerMu.Lock()
					res.CutToCaller, res.CutToHost = hb.proxy.toCaller.Load()-c0, hb.proxy.toHost.Load()-h0
					callerMu.Unlock()
					time.Sleep(sc.Cut.For - early)
					if sc.Cut.Move == "caller" || sc.Cut.Move == "both" {
						router.move(callerNet, true, "10.90.0.31/24")
					}
					if sc.Cut.Move == "host" || sc.Cut.Move == "both" {
						router.move(hostNet, false, "10.90.0.32/24")
					}
					if sc.Cut.Move != "" {
						router.setDrop(sc.Cut.Then)
					} else {
						router.setDrop(sc.Drop)
					}
					hb.proxy.blackhole.Store(false)
					hb.proxy.hold.Store(nil)
					restore := hxNow()
					restoreNS.Store(restore)
					// Live again = a distinct frame the device emitted after the
					// restore under the current generation, plus one input that
					// executed (its frame came back); then fresh shells (or 10 s).
					live := time.Now().Add(10 * time.Second)
					waitFor := func(cond func() bool) bool {
						for time.Now().Before(live) {
							callerMu.Lock()
							ok := cond()
							callerMu.Unlock()
							if ok {
								return true
							}
							time.Sleep(10 * time.Millisecond)
						}
						return false
					}
					if waitFor(func() bool { return freshNS != 0 }) && sc.Rights != lend.RightsView {
						// Probe taps until one executes: the first may still
						// race the reattachment.
						for probeID := uint64(1 << 40); time.Now().Before(live); probeID += 2 {
							callerMu.Lock()
							ep, w, h := hello.Epoch, uint16(hello.Width), uint16(hello.Height)
							done := probeNS != 0
							callerMu.Unlock()
							if done {
								break
							}
							_ = write(screen.RecordInput, screen.InputMessage{ID: probeID, Epoch: ep, Op: "touch", Action: "down", X: int32(hxProbeTap), Y: 100, Width: w, Height: h, Pressure: 1})
							_ = write(screen.RecordInput, screen.InputMessage{ID: probeID + 1, Epoch: ep, Op: "touch", Action: "up", X: int32(hxProbeTap), Y: 100, Width: w, Height: h})
							t0 := time.Now()
							waitFor(func() bool { return probeNS != 0 || time.Since(t0) > 300*time.Millisecond })
						}
					}
					if hold.Data.ADBServerSocket != "" {
						tried, ok := 0, 0
						for i := 0; i < 10; i++ {
							tried++
							c, err := hxDialService(hold.Data.ADBServerSocket, serial, hxPingService)
							if err != nil {
								continue
							}
							_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
							b, rerr := io.ReadAll(c)
							_ = c.Close()
							if rerr == nil && bytes.Contains(b, []byte("pong")) {
								ok++
							}
						}
						callerMu.Lock()
						res.PostShellTried, res.PostShellOK = tried, ok
						callerMu.Unlock()
					}
					if inflight != nil {
						time.Sleep(300 * time.Millisecond) // a surviving stream keeps emitting
						closing.Store(true)
						_ = inflight.Close()
						inflightWG.Wait()
						callerMu.Lock()
						res.InflightLinesAfterRestore = int(afterRestore.Load())
						callerMu.Unlock()
					}
				}()
			}
			defer func() {
				cutWG.Wait()
				callerMu.Lock()
				res.HelloGens = len(gens)
				callerMu.Unlock()
			}()

			wireStart, wireStartAt := hb.wire.snapshot(), time.Now()
			wireEnd := func() {
				end := hb.wire.snapshot()
				for k, v := range wireStart {
					e := end[k]
					e.Msgs -= v.Msgs
					e.Bytes -= v.Bytes
					end[k] = e
				}
				callerMu.Lock()
				res.WireWindow, res.WireWindowDur = end, time.Since(wireStartAt)
				callerMu.Unlock()
			}
			// Taps: DOWN carries the tap id in x; the device stamps the next frame.
			var tapWG sync.WaitGroup
			if sc.DragHz > 0 && sc.Rights != lend.RightsView {
				tapWG.Add(1)
				go func() {
					defer tapWG.Done()
					var id uint64
					deadline := time.Now().Add(sc.Window)
					step := time.Second / time.Duration(sc.DragHz)
					for time.Now().Before(deadline) {
						callerMu.Lock()
						ep := hello.Epoch
						w, h := uint16(hello.Width), uint16(hello.Height)
						callerMu.Unlock()
						cycle := time.Now()
						id++
						if write(screen.RecordInput, screen.InputMessage{ID: id, Epoch: ep, Op: "touch", Action: "down", X: 10, Y: 100, Width: w, Height: h, Pressure: 1}) != nil {
							return
						}
						x := int32(10)
						for time.Since(cycle) < 900*time.Millisecond {
							select {
							case <-pressureDone:
								return
							case <-time.After(step):
							}
							id++
							x = x%int32(max(w, 20)-10) + 1
							if write(screen.RecordInput, screen.InputMessage{ID: id, Epoch: ep, Op: "touch", Action: "move", X: x, Y: 100, Width: w, Height: h, Pressure: 1}) != nil {
								return
							}
							callerMu.Lock()
							res.Moves++
							callerMu.Unlock()
						}
						id++
						_ = write(screen.RecordInput, screen.InputMessage{ID: id, Epoch: ep, Op: "touch", Action: "up", X: x, Y: 100, Width: w, Height: h})
						if d := time.Until(cycle.Add(time.Second)); d > 0 {
							time.Sleep(d)
						}
					}
				}()
			} else if sc.TapEvery > 0 && sc.Rights != lend.RightsView {
				tapWG.Add(1)
				go func() {
					defer tapWG.Done()
					var id uint64
					tick := time.NewTicker(sc.TapEvery)
					defer tick.Stop()
					// Taps run for the window, and under an Owner Stop until the
					// post-barrier observation window ends (pressure on the gate).
					deadline := time.Now().Add(sc.Window)
					for sc.Stop != nil || time.Now().Before(deadline) {
						select {
						case <-pressureDone:
							return
						case <-tick.C:
						}
						id++
						tapID := id%1000 + 1
						callerMu.Lock()
						tapSent[tapID] = hxNow()
						ep := hello.Epoch
						w, h := uint16(hello.Width), uint16(hello.Height)
						callerMu.Unlock()
						if write(screen.RecordInput, screen.InputMessage{ID: id*2 - 1, Epoch: ep, Op: "touch", Action: "down", X: int32(tapID), Y: 100, Width: w, Height: h, Pressure: 1}) != nil {
							if sc.Stop != nil {
								continue // keep pressing until the observation window ends
							}
							return
						}
						_ = write(screen.RecordInput, screen.InputMessage{ID: id * 2, Epoch: ep, Op: "touch", Action: "up", X: int32(tapID), Y: 100, Width: w, Height: h})
						res.TapsSent++
					}
				}()
			}
			windowStart := time.Now()
			select {
			case <-time.After(sc.Window):
			case <-readerDone:
				if sc.Stop == nil {
					callerMu.Lock()
					res.WindowShort = max(sc.Window-time.Since(windowStart), 0)
					callerMu.Unlock()
				}
			}
			wireEnd()
			windowEndNS.Store(hxNow())
			stopWG.Wait()
			if sc.Stop != nil {
				time.Sleep(hxObserveAfterBarrier) // pressure continues past the barrier
			}
			endPressure()
			tapWG.Wait()
			_ = sconn.Close()
			<-readerDone
		}()
	}
	if sc.Stop != nil && sc.Stop.Entry != "active" {
		// A Stop anchored before the lease is active fires from the
		// provider hooks; if its anchor was never reached, say so.
		if res.Committed || res.CallerErr != "" {
			stopOnce.Do(func() { res.StopErr = "stop anchor " + sc.Stop.Entry + " never reached" })
		}
	}
	stopWG.Wait()
	accessRelease.Wait()
	if sc.Stop != nil && !pressureClosed(pressureDone) {
		time.Sleep(hxObserveAfterBarrier)
	}
	endPressure()
	// Caller release: the normal end of a run, and after an Owner Stop the
	// Caller-local way to drop a session whose peer vanished under 100% loss
	// (instead of waiting out the liveness watchdog). It is local (bctl) and
	// never decides any R1 figure: those are taken at the Owner and the sinks.
	if res.Committed {
		callerMu.Lock()
		res.ReleaseNS = hxNow()
		callerMu.Unlock()
		var relOut bytes.Buffer
		_ = execBorrowTestProc(envProcess("device-slot", []string{"borrow", "release", "--lease", hold.Data.LeaseID, "--json"},
			callHome, callEnv, envelope.Streams{Out: &relOut, Err: io.Discard}))
	}
	if !res.Committed && sc.Stop == nil {
		cancel() // nothing to release; unblock both sides
	}

	// Join both sides. A side that does not finish is a failed run: cancel
	// the run context (tearing down both CLIs and their transports), and
	// never read a side's output it may still be writing.
	join := func(name string, done <-chan int) (int, bool) {
		select {
		case code := <-done:
			return code, true
		case <-time.After(30 * time.Second):
		}
		cancel()
		select {
		case code := <-done:
			t.Errorf("%s: %s did not finish within 30 s (finished only after cancel, exit %d)", sc.Name, name, code)
			return code, true
		case <-time.After(10 * time.Second):
			t.Errorf("%s: %s did not finish even after cancel", sc.Name, name)
			return -1, false
		}
	}
	res.CallerExitCode, _ = join("Caller borrow", borrowDone)
	select {
	case <-stderrDone:
	case <-time.After(5 * time.Second):
	}
	pathMu.Lock()
	res.PathEvents, res.EndedGovernor, res.FallbackReason = pathEvents, endedGov, epoch1Fallback
	pathMu.Unlock()
	var ownerJoined bool
	res.OwnerExitCode, ownerJoined = join("Owner lend accept", ownerDone)
	workWG.Wait()

	res.CallerQUICAt, res.CallerEstablishedAt = since(callerQUICNS.Load()), since(callerEstNS.Load())
	res.HostCommitEnterAt, res.HostCommitDoneAt = since(commitEnterNS.Load()), since(commitDoneNS.Load())
	res.HookDroppedC2H, res.HookDroppedH2C = router.hookDropped[hxC2H].Load(), router.hookDropped[hxH2C].Load()
	res.QUICDeliveredH2C = router.quicDelivered[hxH2C].Load()

	callerMu.Lock()
	if b := barrierNS.Load(); b != 0 {
		sk := sinks.counts(b)
		chunks, held := sinks.heldInfo()
		res.HeldChunks = chunks
		res.PreBarrier = hxBarrierCounts{Admissions: sk.AdmissionsBefore, Pings: sk.PingsBefore, Writes: sk.WritesBefore, Reads: sk.ReadsBefore}
		res.PostBarrier = hxBarrierCounts{Admissions: sk.AdmissionsAfter, Writes: sk.WritesAfter, Reads: sk.ReadsAfter}
		slack := int64(sc.UDP.oneWay().OneWay + sc.UDP.oneWay().Jitter + sc.Broker.RTT/2 + 25*time.Millisecond)
		for _, dv := range deliveries {
			switch {
			case !dv.frame && held[dv.emitNS]:
				res.PostBarrier.HeldDelivered++
			case dv.emitNS > b && dv.frame:
				res.PostBarrier.FramesDelivered++
			case dv.emitNS > b:
				res.PostBarrier.LinesDelivered++
			default:
				if dv.atNS > b+slack {
					res.LateStale++
				}
				if dv.frame {
					res.PreBarrier.FramesDelivered++
				} else {
					res.PreBarrier.LinesDelivered++
				}
			}
		}
		end, c := hxNow(), stopClickNS.Load()
		res.PostBarrier.Egress = router.largeH2CBetween(b, end) + hb.proxy.hostEgressBetween(b, end)
		res.PreBarrier.Egress = router.largeH2CBetween(c-int64(hxEgressControl), c) + hb.proxy.hostEgressBetween(c-int64(hxEgressControl), c)
		res.PostBarrier.HostSends = sendsBetween(b, end)
		res.PreBarrier.HostSends = sendsBetween(c-int64(hxEgressControl), c)
		switch {
		case !res.Committed:
			res.Outcome = "setup_cancelled"
		case res.PreBarrier.Admissions == 0 && res.PreBarrier.FramesDelivered == 0:
			res.Outcome = "committed_then_revoked"
		default:
			res.Outcome = "active_revoked"
		}
	}
	if f := min(router.firstQUICNS[hxC2H].Load(), router.firstQUICNS[hxH2C].Load()); f != 0 {
		res.QUICAfterClick = since(f)
	} else if f := max(router.firstQUICNS[hxC2H].Load(), router.firstQUICNS[hxH2C].Load()); f != 0 {
		res.QUICAfterClick = since(f)
	}
	res.Frames = len(frameArrNS)
	res.Crossings, res.Drained = int(crossings.Load()), int(drained.Load())
	res.DrainedBeforeStop = drainedNS.Load() != 0 && drainedNS.Load() < stopClickNS.Load()
	res.ImpairNS = impairNS.Load()
	res.CrossNS = crossNS.Load()
	govMu.Lock()
	res.Gov = append([]hxGovAction(nil), gov...)
	res.Losses = lossLog.All()
	govMu.Unlock()
	// callerMu is held here (result assembly).
	res.FrameArrNS = append([]int64(nil), frameArrNS...)
	res.FrameEmitNS = append([]int64(nil), frameEmit...)
	res.FrameGen = append([]string(nil), frameGen...)
	dev.mu.Lock()
	res.Captures = len(dev.accepts)
	dev.mu.Unlock()
	res.UDPSent = router.sent[0].Load() + router.sent[1].Load()
	if c := cutNS.Load(); c != 0 {
		res.ChannelsAfterCut = hb.proxy.channelsAfter(c)
	}
	if c, r := cutNS.Load(), restoreNS.Load(); c != 0 && r != 0 {
		if v := lossCallerNS.Load(); v != 0 {
			res.CutDetectCaller = time.Duration(v - c)
		}
		if v := lossHostNS.Load(); v != 0 {
			res.CutDetectHost = time.Duration(v - c)
		}
		if freshNS != 0 {
			res.CutFrameMTTR = time.Duration(freshNS - r)
		}
		if probeNS != 0 {
			res.CutInputMTTR = time.Duration(probeNS - r)
		}
		if freshNS != 0 && (probeNS != 0 || sc.Rights == lend.RightsView) {
			res.CutMTTR = time.Duration(max(freshNS, probeNS) - r)
		}
		if p, ok := recoveredPath.Load().(string); ok {
			res.RecoveredPath = p
		}
		// A lease that ended inside the outage: loss declaration -> end.
		if v, l := endCallerNS.Load(), lossCallerNS.Load(); v != 0 && l != 0 && v < r {
			res.EndAfterLossCaller = time.Duration(v - l)
			res.EndCauseCaller, _ = endCallerCause.Load().(string)
		}
		if v, l := endHostNS.Load(), lossHostNS.Load(); v != 0 && l != 0 && v < r {
			res.EndAfterLossHost = time.Duration(v - l)
			res.EndCauseHost, _ = endHostCause.Load().(string)
		}
	}
	for i := 1; i < len(frameArrNS); i++ {
		g := time.Duration(frameArrNS[i] - frameArrNS[i-1])
		res.FrameGaps = append(res.FrameGaps, g)
		if g > time.Second {
			res.Freezes1s++
		}
	}
	if end := windowEndNS.Load(); end != 0 && len(frameArrNS) > 0 {
		res.TailGap = max(time.Duration(end-frameArrNS[len(frameArrNS)-1]), 0)
	}
	res.TapLatency = append(res.TapLatency, tapLat...)
	if end := windowEndNS.Load(); end != 0 {
		for _, st := range tapSent {
			if end-st >= int64(hxTapObserve) {
				res.TapTimeouts++
				tapJudged = append(tapJudged, hxTapSample{sent: st, lat: hxTapTimeout})
			} else {
				res.TapsCensored++
			}
		}
	}
	slices.SortStableFunc(tapJudged, func(a, b hxTapSample) int { return cmp.Compare(a.sent, b.sent) })
	for _, ts := range tapJudged {
		res.TapSeries = append(res.TapSeries, ts.lat)
	}
	callerMu.Unlock()
	res.DataUpgrade = hb.dataUpgrades.Load()
	res.Channels = hb.wire.lifecycle()
	ownerOut := ""
	if ownerJoined {
		ownerOut = provOut.String() // the Owner's Execute returned: no writer left
	}
	for _, line := range strings.Split(strings.TrimSpace(ownerOut), "\n") {
		var env hxHoldEnvelope
		if json.Unmarshal([]byte(line), &env) == nil && env.Error != nil {
			res.OwnerErr = env.Error.Code
		}
	}

	if raw, err := os.ReadFile(lend.HistoryPath(provState)); err == nil {
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		var h map[string]any
		if len(lines) > 0 && json.Unmarshal([]byte(lines[len(lines)-1]), &h) == nil {
			if v, ok := h["path"].(string); ok && res.Path == "" {
				res.Path = v
			}
			if v, ok := h["cause"].(string); ok {
				res.OwnerCause = v
			}
			if cr, ok := h["close_report"].(map[string]any); ok {
				num := func(k string) uint64 { f, _ := cr[k].(float64); return uint64(f) }
				res.OwnerScreen.Frames = num("screen_tx_frames") + num("screen_rx_frames")
				res.OwnerScreen.Bytes = num("screen_tx_bytes") + num("screen_rx_bytes")
				res.OwnerScreen.Dur = time.Duration(num("duration_ms")) * time.Millisecond
			}
			if a, ok := h["owner_attribution"].(map[string]any); ok {
				res.OwnerAttr = a
			}
		}
	}
	return res
}

// hxDialService opens one ADB service through the Caller's
// ADB_SERVER_SOCKET with bounded I/O.
func hxDialService(sockEnv, serial, service string) (net.Conn, error) {
	conn, err := net.DialTimeout("unix", strings.TrimPrefix(sockEnv, "localfilesystem:"), time.Second)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if err := adbproto.SendRequest(conn, "host:transport:"+serial); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := adbproto.SendRequest(conn, service); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

// hxRunStreamWorkload keeps one persistent hxstream open through the
// Caller's ADB_SERVER_SOCKET, reads stamped lines, and writes a byte every
// 5 ms. When its stream ends it reopens (new admissions) until stopped.
func hxRunStreamWorkload(ctx context.Context, sockEnv, serial string, stop <-chan struct{}, onLine func(emitNS int64)) {
	for !pressureClosed(stop) && ctx.Err() == nil {
		conn, err := hxDialService(sockEnv, serial, hxStreamService)
		if err != nil {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			hxScanLines(conn, onLine)
		}()
		tick := time.NewTicker(5 * time.Millisecond)
	loop:
		for {
			select {
			case <-stop:
				break loop
			case <-done:
				break loop
			case <-tick.C:
				_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
				if _, err := conn.Write([]byte{'x'}); err != nil {
					break loop
				}
			}
		}
		tick.Stop()
		_ = conn.Close()
		<-done
	}
}

// hxRunPingLoop opens a fresh hxping admission every 25 ms, independent of
// the persistent stream, until stopped: new admissions keep arriving while
// an existing stream survives (spec §11).
func hxRunPingLoop(ctx context.Context, sockEnv, serial string, stop <-chan struct{}) {
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for ctx.Err() == nil {
		select {
		case <-stop:
			return
		case <-tick.C:
		}
		conn, err := hxDialService(sockEnv, serial, hxPingService)
		if err != nil {
			continue
		}
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		_, _ = io.Copy(io.Discard, conn)
		_ = conn.Close()
	}
}

// hxHoldLead is how long before an active-lease click the Stop-window
// witness starts holding device payload and slowing device writes (Stops
// anchored at handshake or Commit click at once: no payload flows yet).
const hxHoldLead = 30 * time.Millisecond

// hxObserveAfterBarrier is how long Caller pressure (taps, ADB writes,
// reopen attempts, fresh admissions) continues after the Owner barrier
// returns.
const hxObserveAfterBarrier = 500 * time.Millisecond

func pressureClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// --- statistics ---

func hxPercentile(ds []time.Duration, p float64) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	c := append([]time.Duration(nil), ds...)
	sort.Slice(c, func(i, j int) bool { return c[i] < c[j] })
	idx := int(math.Ceil(p/100*float64(len(c)))) - 1
	if idx < 0 {
		idx = 0
	}
	return c[idx]
}

func hxMax(ds []time.Duration) time.Duration {
	var m time.Duration
	for _, d := range ds {
		if d > m {
			m = d
		}
	}
	return m
}

func hxMS(d time.Duration) string { return fmt.Sprintf("%.1f", float64(d)/float64(time.Millisecond)) }

func hxAttr(r hxResult, key string) string {
	if r.OwnerAttr == nil {
		return "-"
	}
	if ph, ok := r.OwnerAttr["phases"].(map[string]any); ok {
		if v, ok := ph[key]; ok {
			return fmt.Sprint(v)
		}
	}
	if v, ok := r.OwnerAttr[key]; ok {
		return fmt.Sprint(v)
	}
	return "-"
}

// hxReport appends one markdown line to $DEVICE_SLOT_HARNESS_REPORT when set,
// so the evidence docs are generated from executed runs.
func hxReport(t *testing.T, line string) {
	t.Helper()
	t.Log(line)
	path := os.Getenv("DEVICE_SLOT_HARNESS_REPORT")
	if path == "" {
		return
	}
	f, err := os.OpenFile(filepath.Clean(path), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Logf("harness report: %v", err)
		return
	}
	defer f.Close()
	_, _ = fmt.Fprintln(f, line)
}

func hxSeed(i int) int64 { return int64(1000 + i*7919) }

// hxSlowWriter delays every write that contains match (a slow terminal or
// pipe under the Owner's event stream), discarding the bytes.
type hxSlowWriter struct {
	delay   time.Duration
	match   []byte
	closing <-chan struct{}
}

func (w hxSlowWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, w.match) {
		select {
		case <-time.After(w.delay):
		case <-w.closing:
		}
	}
	return len(p), nil
}

// hxStringLog is a goroutine-safe append-only list of strings.
type hxStringLog struct {
	mu sync.Mutex
	v  []string
}

func (l *hxStringLog) Add(s string) {
	l.mu.Lock()
	l.v = append(l.v, s)
	l.mu.Unlock()
}

func (l *hxStringLog) All() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.v...)
}
