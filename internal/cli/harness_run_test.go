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
// ADB_SERVER_SOCKET, the fake device sinks, and the Owner's history.jsonl.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/p2p"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/store"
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
	Workload      bool          // run the ADB hxstream workload (debug rights)

	// Stop, when non-nil, replaces the Caller release with an Owner Stop.
	Stop *hxStopPlan

	// Exec, when non-nil, runs against the active lease instead of the
	// screen window (transport benchmark).
	Exec func(t *testing.T, hold borrowHoldInfo)
}

// hxStopPlan schedules an Owner Stop through the per-lease control socket.
type hxStopPlan struct {
	// AfterGrant fires the Stop this long after the consent click, whether
	// or not the lease is active yet (during handshake/commit).
	AfterGrant time.Duration
	// AfterFirstFrame, when AfterGrant is zero, fires the Stop this long
	// after the first video frame (active lease).
	AfterFirstFrame time.Duration
	// Blackhole freezes all UDP and broker traffic just before the Stop
	// (100% loss: a stuck peer).
	Blackhole bool
}

type hxResult struct {
	Scenario string

	Committed      bool
	Path           string
	FallbackReason string
	OwnerCause     string
	OwnerAttr      map[string]any
	CallerExitCode int
	OwnerExitCode  int

	TTFF        time.Duration // consent click -> first fresh video frame at screen.sock
	Frames      int
	FrameGaps   []time.Duration
	Freezes1s   int
	TapLatency  []time.Duration
	TapsSent    int
	DataUpgrade int64 // /v1/data requests seen by the broker

	// R1 (Owner Stop) measurements.
	StopIssued      bool
	StopClickToDone time.Duration
	StopErr         string
	StopPhaseHit    string        // pre_transport | handshake | active (observed at Stop)
	StopAfterClick  time.Duration // consent click -> Stop request
	HoldAfterClick  time.Duration // consent click -> Caller hold envelope (lease active)
	QUICAfterClick  time.Duration // consent click -> first QUIC datagram on the UDP fabric
	CallerErr       string        // Caller envelope error code when the hold never became active
	PreBarrier      hxPostBarrier // positive control: same counters strictly before the barrier
	SetupErr        string        // screen attach failure recorded under an Owner Stop
	PostBarrier     hxPostBarrier
}

type hxPostBarrier struct {
	DeviceInputs      int // Caller input events reaching the device after the barrier
	DeviceStreamBytes int // Caller bytes reaching the device after the barrier
	DeviceOpens       int // Caller service admissions after the barrier
	FramesDelivered   int // frames emitted after the barrier that reached the Caller
	LinesDelivered    int // hxstream lines emitted after the barrier that reached the Caller
}

func (p hxPostBarrier) Total() int {
	return p.DeviceInputs + p.DeviceStreamBytes + p.DeviceOpens + p.FramesDelivered + p.LinesDelivered
}

type hxHoldEnvelope struct {
	OK    bool           `json:"ok"`
	Data  borrowHoldInfo `json:"data"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func hxProvider(r *hxRouter, n *hxEndpointNet) *p2p.Provider {
	return &p2p.Provider{
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = n
			return p2p.NewFilteredNet(cfg)
		},
	}
}

// runHX executes one harness run and returns its zero-secret measurements.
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
	res := hxResult{Scenario: sc.Name}
	serial := "USB-HX-1"
	dev := startHXDevice(t, serial, sc.FrameInterval)
	hb := startHXBroker(t, sc.Broker, sc.Seed)

	callerCIDR, hostCIDR, callerPrefix := "10.91.0.1/24", "10.92.0.1/24", "10.91.0.0/24"
	if sc.LAN {
		callerCIDR, hostCIDR, callerPrefix = "10.90.0.1/24", "10.90.0.2/24", "10.90.0.1/32"
	}
	router := newHXRouter(callerPrefix, sc.UDP.oneWay(), sc.UDP.oneWay(), sc.Seed)
	t.Cleanup(router.Close)
	router.setDrop(sc.Drop)
	callerProv := hxProvider(router, newHXEndpointNet(router, "en0", callerCIDR))
	hostProv := hxProvider(router, newHXEndpointNet(router, "en0", hostCIDR))

	provState := shortCLIStateDir(t, "ds-hx-ps-")
	provHome := shortCLIStateDir(t, "ds-hx-ph-")
	callState := shortCLIStateDir(t, "ds-hx-cs-")
	callHome := shortCLIStateDir(t, "ds-hx-ch-")
	if _, err := lend.SaveConfig(provState, lend.Config{
		Version:   lend.ConfigVersion,
		Brokers:   []string{hb.URL},
		Transport: sc.Transport,
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), sc.Window+90*time.Second)
	defer cancel()

	// --- Caller: borrow --hold ---
	errR, errW := io.Pipe()
	outR, outW := io.Pipe()
	callEnv := map[string]string{"DEVICE_SLOT_STATE_DIR": callState, "HOME": callHome, "PATH": os.Getenv("PATH")}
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
	go func() { _, _ = io.Copy(io.Discard, errScan) }()
	var linkEv lendLinkEvent
	if err := json.Unmarshal([]byte(linkLine), &linkEv); err != nil || linkEv.DirectURL == "" {
		t.Fatalf("%s: bad lend_link %q: %v", sc.Name, linkLine, err)
	}

	// --- Owner: lend accept ---
	var clickNS atomic.Int64
	provEnv := map[string]string{"DEVICE_SLOT_STATE_DIR": provState, "DEVICE_SLOT_ADB_PORT": dev.port(), "HOME": provHome}
	provADB := borrowTestADBClient{devices: map[string]adb.DeviceInfo{
		serial: {Serial: serial, State: "device", Props: map[string]string{"model": "Pixel_HX", "transport_id": "1"}},
	}}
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
			LendPresenter: lend.PresenterFunc(func(_ context.Context, _ lend.ConsentPrompt) (lend.ConsentSelection, error) {
				clickNS.Store(time.Now().UnixNano())
				return lend.ConsentSelection{Action: lend.ActionGrant, Serial: serial, Rights: sc.Rights, TTL: 20 * time.Minute}, nil
			}),
			Streams: envelope.Streams{In: strings.NewReader(linkEv.DirectURL + "\n"), Out: &provOut, Err: io.Discard},
		})
	}()

	// --- Owner Stop scheduled from the click (during handshake/commit) ---
	var stopWG sync.WaitGroup
	var barrierNS atomic.Int64
	var holdSeen atomic.Bool
	doStop := func() {
		if sc.Stop.Blackhole {
			router.setDrop(hxDropAllUDP)
			hb.proxy.blackhole.Store(true)
		}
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
			time.Sleep(2 * time.Millisecond)
		}
		sctx, scancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer scancel()
		click := time.Now()
		switch {
		case holdSeen.Load():
			res.StopPhaseHit = "active"
		case router.quicSeen[hxC2H].Load()+router.quicSeen[hxH2C].Load() > 0 || hb.dataUpgrades.Load() > 0:
			res.StopPhaseHit = "handshake"
		default:
			res.StopPhaseHit = "pre_transport"
		}
		if c := clickNS.Load(); c != 0 {
			res.StopAfterClick = click.Sub(time.Unix(0, c))
		}
		serr := adbadapter.RequestControlRevoke(sctx, provState, rec.LeaseID, rec.Fence, envelope.CodePreempted)
		done := time.Now()
		barrierNS.Store(done.UnixNano())
		res.StopIssued = true
		res.StopClickToDone = done.Sub(click)
		if serr != nil {
			res.StopErr = envelope.As(serr).Message
		}
		// Unfreeze so both peers can finish their own teardown promptly.
		if sc.Stop.Blackhole {
			router.setDrop(sc.Drop)
			hb.proxy.blackhole.Store(false)
		}
	}
	if sc.Stop != nil && sc.Stop.AfterGrant > 0 {
		stopWG.Add(1)
		go func() {
			defer stopWG.Done()
			for clickNS.Load() == 0 && ctx.Err() == nil {
				time.Sleep(time.Millisecond)
			}
			if d := time.Until(time.Unix(0, clickNS.Load()).Add(sc.Stop.AfterGrant)); d > 0 {
				time.Sleep(d)
			}
			doStop()
		}()
	}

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
		if uerr == nil && env.OK {
			holdSeen.Store(true)
		}
		holdCh <- holdOut{env: env, err: uerr}
		_, _ = io.Copy(io.Discard, outR)
	}()
	var hold hxHoldEnvelope
	select {
	case ho := <-holdCh:
		if c := clickNS.Load(); c != 0 {
			res.HoldAfterClick = time.Since(time.Unix(0, c))
		}
		switch {
		case ho.err == nil && ho.env.OK:
			hold = ho.env
			res.Committed = true
			res.Path = ho.env.Data.Path
		case ho.err == nil && ho.env.Error != nil:
			res.CallerErr = ho.env.Error.Code
		case ho.err != nil:
			res.CallerErr = "no_envelope"
		}
	case <-ctx.Done():
	}

	var (
		callerMu        sync.Mutex
		frameArrivals   []time.Time
		framesAfterBar  int
		linesAfterBar   int
		framesBeforeBar int
		linesBeforeBar  int
		pressureDone    = make(chan struct{})
		pressureOnce    sync.Once
		tapSent         = map[uint64]time.Time{}
		tapLat          []time.Duration
		firstFrameAt    time.Time
		workloadStopped atomic.Bool
	)
	// Caller-side deliveries are classified by the device's emission stamp:
	// anything emitted after the barrier and still delivered is a violation.
	countDelivery := func(emitNS int64, frames bool) {
		b := barrierNS.Load()
		after := b != 0 && emitNS > b
		callerMu.Lock()
		switch {
		case frames && after:
			framesAfterBar++
		case frames:
			framesBeforeBar++
		case after:
			linesAfterBar++
		default:
			linesBeforeBar++
		}
		callerMu.Unlock()
	}
	endPressure := func() {
		pressureOnce.Do(func() {
			close(pressureDone)
			workloadStopped.Store(true)
		})
	}

	var workWG sync.WaitGroup
	if res.Committed && sc.Exec != nil {
		sc.Exec(t, hold.Data)
	} else if res.Committed && hold.Data.DeviceSlotScreenSocket != "" {
		func() {
			// Under an Owner Stop the lease may already be gone: record, do not fail.
			bail := func(format string, a ...any) {
				msg := fmt.Sprintf(format, a...)
				if sc.Stop == nil {
					t.Fatalf("%s: %s", sc.Name, msg)
				}
				res.SetupErr = msg
			}
			var d net.Dialer
			sconn, derr := d.DialContext(ctx, "unix", hold.Data.DeviceSlotScreenSocket)
			if derr != nil {
				bail("dial screen.sock: %v", derr)
				return
			}
			defer sconn.Close()
			var wmu sync.Mutex
			write := func(typ screen.RecordType, v any) error {
				wmu.Lock()
				defer wmu.Unlock()
				return screen.WriteJSONRecord(sconn, typ, v)
			}
			rec, rerr := screen.ReadRawRecord(sconn)
			if rerr != nil || rec.Type != screen.RecordHello {
				bail("screen hello: type=%d err=%v", rec.Type, rerr)
				return
			}
			var hello screen.HelloMessage // guarded by callerMu
			_ = screen.DecodeJSONRecord(rec.Body, &hello)
			if err := write(screen.RecordControl, screen.ControlMessage{Op: "stream"}); err != nil {
				bail("stream: %v", err)
				return
			}
			firstFrame := make(chan struct{})
			var firstOnce sync.Once
			readerDone := make(chan struct{})
			go func() {
				defer close(readerDone)
				pacer := screen.NewCreditPacer(nil)
				for {
					rr, err := screen.ReadRawRecord(sconn)
					if err != nil {
						return
					}
					now := time.Now()
					switch rr.Type {
					case screen.RecordHello:
						var h screen.HelloMessage
						if screen.DecodeJSONRecord(rr.Body, &h) == nil {
							callerMu.Lock()
							hello = h
							callerMu.Unlock()
						}
					case screen.RecordVideo:
						vf, err := screen.DecodeVideoRecord(rr.Body)
						if err != nil || vf.Flags&screen.FlagVideoConfig != 0 {
							continue
						}
						tap, emitNS, ok := hxParseMarker(vf.AnnexB)
						callerMu.Lock()
						frameArrivals = append(frameArrivals, now)
						if ok && tap != 0 {
							if st, sent := tapSent[tap]; sent {
								tapLat = append(tapLat, now.Sub(st))
								delete(tapSent, tap)
							}
						}
						callerMu.Unlock()
						if ok {
							countDelivery(emitNS, true)
						}
						firstOnce.Do(func() {
							firstFrameAt = now
							close(firstFrame)
						})
						pacer.NoteReceived(vf.Seq)
						if seq, ok := pacer.TakeStandalone(); ok {
							_ = write(screen.RecordAck, screen.AckMessage{Seq: seq, OK: true})
						}
					case screen.RecordEnd:
						return
					}
				}
			}()
			select {
			case <-firstFrame:
				if c := clickNS.Load(); c != 0 {
					res.TTFF = firstFrameAt.Sub(time.Unix(0, c))
				}
			case <-readerDone:
			case <-time.After(15 * time.Second):
			}

			if sc.Workload && hold.Data.ADBServerSocket != "" {
				workWG.Add(1)
				go func() {
					defer workWG.Done()
					hxRunStreamWorkload(ctx, hold.Data.ADBServerSocket, serial, &workloadStopped, func(emitNS int64) { countDelivery(emitNS, false) })
				}()
			}

			if sc.Stop != nil && sc.Stop.AfterGrant == 0 {
				stopWG.Add(1)
				go func() {
					defer stopWG.Done()
					time.Sleep(sc.Stop.AfterFirstFrame)
					doStop()
				}()
			}

			// Taps: DOWN carries the tap id in x; the device stamps the next frame.
			var tapWG sync.WaitGroup
			if sc.TapEvery > 0 && sc.Rights != lend.RightsView {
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
						tapSent[tapID] = time.Now()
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
			select {
			case <-time.After(sc.Window):
			case <-readerDone:
			}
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
	stopWG.Wait()
	if sc.Stop != nil && !pressureClosed(pressureDone) {
		time.Sleep(hxObserveAfterBarrier)
	}
	endPressure()
	// Caller release: the normal end of a run, and after an Owner Stop the
	// Caller-local way to drop a session whose peer vanished under 100% loss
	// (instead of waiting out the liveness watchdog). It is local (bctl) and
	// never decides any R1 figure: those are taken at the Owner and the sinks.
	if res.Committed {
		var relOut bytes.Buffer
		_ = execBorrowTestProc(envProcess("device-slot", []string{"borrow", "release", "--lease", hold.Data.LeaseID, "--json"},
			callHome, callEnv, envelope.Streams{Out: &relOut, Err: io.Discard}))
	}
	if !res.Committed && sc.Stop == nil {
		cancel() // nothing to release; unblock both sides
	}

	select {
	case res.CallerExitCode = <-borrowDone:
	case <-time.After(30 * time.Second):
		res.CallerExitCode = -1
	}
	select {
	case res.OwnerExitCode = <-ownerDone:
	case <-time.After(30 * time.Second):
		res.OwnerExitCode = -1
	}
	workWG.Wait()

	if b := barrierNS.Load(); b != 0 {
		in, sb, op := dev.sinkCountsAfter(b)
		inAll, sbAll, opAll := dev.sinkCountsAfter(0)
		callerMu.Lock()
		res.PostBarrier = hxPostBarrier{DeviceInputs: in, DeviceStreamBytes: sb, DeviceOpens: op, FramesDelivered: framesAfterBar, LinesDelivered: linesAfterBar}
		res.PreBarrier = hxPostBarrier{DeviceInputs: inAll - in, DeviceStreamBytes: sbAll - sb, DeviceOpens: opAll - op, FramesDelivered: framesBeforeBar, LinesDelivered: linesBeforeBar}
		callerMu.Unlock()
	}
	if f := min(router.firstQUICNS[hxC2H].Load(), router.firstQUICNS[hxH2C].Load()); f != 0 && clickNS.Load() != 0 {
		res.QUICAfterClick = time.Duration(f - clickNS.Load())
	} else if f := max(router.firstQUICNS[hxC2H].Load(), router.firstQUICNS[hxH2C].Load()); f != 0 && clickNS.Load() != 0 {
		res.QUICAfterClick = time.Duration(f - clickNS.Load())
	}

	callerMu.Lock()
	res.Frames = len(frameArrivals)
	for i := 1; i < len(frameArrivals); i++ {
		g := frameArrivals[i].Sub(frameArrivals[i-1])
		res.FrameGaps = append(res.FrameGaps, g)
		if g > time.Second {
			res.Freezes1s++
		}
	}
	res.TapLatency = append(res.TapLatency, tapLat...)
	callerMu.Unlock()
	res.DataUpgrade = hb.dataUpgrades.Load()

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
			if a, ok := h["owner_attribution"].(map[string]any); ok {
				res.OwnerAttr = a
				if v, ok := a["fallback_reason"].(string); ok {
					res.FallbackReason = v
				}
			}
		}
	}
	return res
}

// hxRunStreamWorkload opens hxstream through the Caller's ADB_SERVER_SOCKET,
// reads stamped lines, and writes a byte every 5 ms. After its stream ends it
// keeps trying to reopen (new admissions) until stopped, so post-barrier
// admissions would be observed at the device.
func hxRunStreamWorkload(ctx context.Context, sockEnv, serial string, stopped *atomic.Bool, onLine func(emitNS int64)) {
	path := strings.TrimPrefix(sockEnv, "localfilesystem:")
	for !stopped.Load() && ctx.Err() == nil {
		conn, err := net.Dial("unix", path)
		if err != nil {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if adbproto.SendRequest(conn, "host:transport:"+serial) != nil || adbproto.SendRequest(conn, hxStreamService) != nil {
			_ = conn.Close()
			time.Sleep(10 * time.Millisecond)
			continue
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			sc := bufio.NewScanner(conn)
			for sc.Scan() {
				if v, ok := strings.CutPrefix(sc.Text(), hxLineMagic); ok {
					if ns, err := strconv.ParseInt(v, 10, 64); err == nil {
						onLine(ns)
					}
				}
			}
		}()
		tick := time.NewTicker(5 * time.Millisecond)
	loop:
		for !stopped.Load() {
			select {
			case <-done:
				break loop
			case <-tick.C:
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

// hxObserveAfterBarrier is how long Caller pressure (taps, ADB writes,
// reopen attempts) continues after the Owner barrier returns.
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

var _ = rand.Int
