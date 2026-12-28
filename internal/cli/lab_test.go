package cli

// The lab runs whole leases: `borrow --hold` and `lend accept` as they ship,
// over a network that a test can stall, block, slow down and move, with a
// phone that notices everything done to it. Leases of one test process may
// run side by side.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/leaseconn"
	"github.com/loaful/device-slot/internal/leaseconn/leasetest"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/p2p"
	"github.com/loaful/device-slot/internal/route"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

type labConfig struct {
	Transport lend.TransportMode // default auto
	Rights    lend.Rights        // default debug
	NoUDP     bool               // from the start
	TURN      bool               // the direct route passes for the owner's TURN

	RTT  time.Duration // of the direct path, default 8 ms
	Mbps float64       // of the direct path, default 50
	Loss float64       // of the direct path

	RelayRTT  time.Duration // both sides' ways and back, default 400 ms
	Dial      time.Duration // to an open room socket, default 560 ms
	RelayRate int64         // bytes a second each side can send, default 1.25 MB/s

	HighMotion           bool          // the picture has a tier that the relay cannot carry
	FrameEvery           time.Duration // default 33 ms
	KeyBytes, DeltaBytes int           // default 24 and 4 KB, about 1 Mbit/s

	// Of the direct tier alone, when they differ from the above.
	HighKeyBytes, HighDeltaBytes int
	Launch, Encode               time.Duration // of the phone's screen server, until it listens and until its first frame
	OneEncoder                   bool          // the phone runs no second encoder
	Encoder                      labEncoder    // the pictures follow what the phone is asked for, not the sizes and times above

	CleanupDelay time.Duration // of each verification of the screen's cleanup
	AtVideo      func()        // when the Host has opened the capture

	// What the borrower asks of the relay's picture: --relay-max-fps and
	// --relay-bit-rate, 0 without the flag.
	RelayFPS, RelayBitRate int

	Broker broker.Observer // sees the messages of the lease's room

	RelayAfter time.Duration // until the borrower takes the relay beside a direct attempt; negative: never, default as shipped

	OwnerErr  io.Writer     // the Owner's stderr
	OwnerGate func()        // when the Owner clicks
	HostRound func()        // when the Host's first round begins
	Grace     time.Duration // without a route, default as shipped

	Edit    func(*leaseconn.Config)         // of both sides' transports
	Stopped func()                          // when the Owner hears that the access ended
	Seen    func(side labSide, what string) // of a selector's events
}

// lab is one lease.
type lab struct {
	t      testing.TB
	cfg    labConfig
	dev    *labDevice
	sinks  *labSinks
	router *labRouter
	nets   [2]*labNet
	relay  *leasetest.Relay

	ownerState, ownerHome, callerHome string
	ownerEnv, callerEnv               map[string]string
	ownerADB                          borrowTestADBClient

	clicked time.Duration // when the Owner granted
	granted chan struct{}
	hold    borrowHoldInfo // valid once held is closed without an error
	holdErr string         // the published code
	held    chan struct{}

	mu     sync.Mutex
	conns  [2]*leaseconn.Config
	events [2][]labRouteEvent
	stderr []map[string]any // the borrower's events

	ownerOut           bytes.Buffer // once ownerDone is closed
	ownerDone          chan struct{}
	callerDone         chan struct{}
	ownerRC, callerRC  int
	released, finished bool
}

type labRouteEvent struct {
	At time.Duration
	route.Event
}

var labsByBroker sync.Map // URL -> *lab

func init() {
	leaseHook = func(c *leaseconn.Config) {
		v, ok := labsByBroker.Load(c.Broker)
		if !ok {
			return
		}
		l := v.(*lab)
		side, link := labHost, &l.relay.Host
		if c.Caller {
			side, link = labCaller, &l.relay.Caller
		}
		link.Wanted = func() bool { return l.inRoom(side) }
		c.Room, c.Grace = link.Room(l.t, c.Secret, c.Caller), l.cfg.Grace
		if l.cfg.Edit != nil {
			l.cfg.Edit(c)
		}
		c.Observe = func(e route.Event) {
			l.mu.Lock()
			l.events[side] = append(l.events[side], labRouteEvent{labNow(), e})
			l.mu.Unlock()
			if l.cfg.Seen != nil {
				l.cfg.Seen(side, e.What)
			}
		}
	}
}

// startLab makes a lease and waits until the borrower holds it.
func startLab(t testing.TB, cfg labConfig) *lab {
	t.Helper()
	l := beginLab(t, cfg)
	select {
	case <-l.held:
	case <-time.After(guard(40 * time.Second)):
		t.Fatal("no lease in time")
	}
	if l.holdErr != "" {
		t.Fatalf("no lease: %s", l.holdErr)
	}
	return l
}

func beginLab(t testing.TB, cfg labConfig) *lab {
	t.Helper()
	def := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	def(&cfg.RTT, 8*time.Millisecond)
	def(&cfg.RelayRTT, 400*time.Millisecond)
	def(&cfg.Dial, 560*time.Millisecond)
	def(&cfg.FrameEvery, 33*time.Millisecond)
	if cfg.Mbps == 0 {
		cfg.Mbps = 50
	}
	if cfg.RelayRate == 0 {
		cfg.RelayRate = 1_250_000
	}
	if cfg.DeltaBytes == 0 {
		cfg.DeltaBytes, cfg.KeyBytes = 4<<10, 24<<10
	}
	if cfg.Transport == "" {
		cfg.Transport = lend.TransportAuto
	}
	if cfg.Rights == "" {
		cfg.Rights = lend.RightsDebug
	}
	if cfg.OwnerErr == nil {
		cfg.OwnerErr = io.Discard
	}
	watchStalls()
	l := &lab{
		t: t, cfg: cfg, relay: leasetest.NewBroker(t, cfg.Broker),
		granted: make(chan struct{}), held: make(chan struct{}),
		ownerDone: make(chan struct{}), callerDone: make(chan struct{}),
	}
	l.dev = startLabDevice(t, &labDevice{
		frameEvery: cfg.FrameEvery, keyBytes: cfg.KeyBytes, deltaBytes: cfg.DeltaBytes,
		highKeyBytes: cfg.HighKeyBytes, highDeltaBytes: cfg.HighDeltaBytes,
		launch: cfg.Launch, encode: cfg.Encode, oneEncoder: cfg.OneEncoder, encoder: cfg.Encoder,
		cleanupDelay: cfg.CleanupDelay, atVideo: cfg.AtVideo,
	})
	l.sinks = &labSinks{addr: l.dev.ln.Addr().String()}
	for _, link := range l.relay.Links() {
		link.Delay.Store(int64(cfg.RelayRTT / 4))
		// The upgrade of the connection takes one way to the broker and back.
		link.Connect.Store(int64(cfg.Dial - cfg.RelayRTT/2))
		link.Rate.Store(cfg.RelayRate)
	}
	l.router = newLabRouter(cfg.RTT, cfg.Mbps)
	t.Cleanup(l.router.close)
	l.router.setLoss(cfg.Loss)
	l.router.blocked.Store(cfg.NoUDP)
	for _, s := range labSides {
		l.nets[s] = &labNet{router: l.router, side: s}
		l.nets[s].move(fmt.Sprintf("10.90.0.%d/24", 1+s))
	}
	// Both sides reach the broker under the Caller's name for it; which way
	// they take is decided per side.
	broker := l.relay.Caller.URL
	labsByBroker.Store(broker, l)
	t.Cleanup(func() { labsByBroker.Delete(broker) })

	dir := func(prefix string) string {
		d, err := os.MkdirTemp("/tmp", prefix)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(d) })
		return d
	}
	l.ownerState, l.ownerHome, l.callerHome = dir("ds-lab-os-"), dir("ds-lab-oh-"), dir("ds-lab-ch-")
	_, port, _ := strings.Cut(l.dev.ln.Addr().String(), ":")
	l.ownerEnv = map[string]string{"DEVICE_SLOT_STATE_DIR": l.ownerState, "DEVICE_SLOT_ADB_PORT": port, "HOME": l.ownerHome}
	l.callerEnv = map[string]string{"DEVICE_SLOT_STATE_DIR": dir("ds-lab-cs-"), "HOME": l.callerHome, "PATH": os.Getenv("PATH")}
	l.ownerADB = borrowTestADBClient{devices: map[string]adb.DeviceInfo{
		labSerial: {Serial: labSerial, State: "device", Props: map[string]string{"model": "Lab_Phone", "transport_id": "1"}},
	}}
	if _, err := lend.SaveConfig(l.ownerState, lend.Config{Version: lend.ConfigVersion, Brokers: []string{broker}, Transport: cfg.Transport}); err != nil {
		t.Fatal(err)
	}

	link := l.borrow(broker)
	go l.lend(link)
	t.Cleanup(l.release)
	return l
}

func (l *lab) direct(s labSide) lend.DirectProvider {
	d := labDirect{turn: l.cfg.TURN, DirectProvider: &p2p.Provider{NetFactory: func(c p2p.FilteredNetConfig) *p2p.FilteredNet {
		c.BaseNet = l.nets[s]
		return p2p.NewFilteredNet(c)
	}}}
	if s == labHost {
		d.begin = l.cfg.HostRound
	}
	return d
}

// labDirect tells when a side looks for a direct path, and may call what it
// finds a TURN route, which a lease treats differently and the lab's network
// does not have.
type labDirect struct {
	lend.DirectProvider
	begin func()
	turn  bool
}

type labTURNRoute struct{ lend.UDPRoute }

func (labTURNRoute) Path() tunnel.PathKind { return tunnel.PathTurnUDP }

// An allocation knows only the address it was made from.
func (labTURNRoute) Seek()        {}
func (labTURNRoute) Rebind() bool { return false }

func (d labDirect) Round(ctx context.Context, p lend.RoundParams) (lend.UDPRoute, *tunnel.PathAttribution, error) {
	if d.begin != nil {
		d.begin()
	}
	r, a, err := d.DirectProvider.Round(ctx, p)
	if d.turn && r != nil {
		r = labTURNRoute{r}
	}
	return r, a, err
}

// borrow runs the borrower and returns its invitation.
func (l *lab) borrow(broker string) string {
	errR, errW := io.Pipe()
	outR, outW := io.Pipe()
	go func() {
		defer close(l.callerDone)
		defer errW.Close()
		defer outW.Close()
		args := []string{
			"borrow", "--broker", broker, "--rights", string(l.cfg.Rights),
			"--transport", string(l.cfg.Transport), "--ttl", "30m", "--hold", "--json",
		}
		if l.cfg.RelayFPS > 0 {
			args = append(args, "--relay-max-fps", strconv.Itoa(l.cfg.RelayFPS))
		}
		if l.cfg.RelayBitRate > 0 {
			args = append(args, "--relay-bit-rate", strconv.Itoa(l.cfg.RelayBitRate))
		}
		p := envProcess("device-slot", args, l.callerHome, l.callerEnv, envelope.Streams{In: strings.NewReader(""), Out: outW, Err: errW})
		p.DirectProvider, p.RelayAfter = l.direct(labCaller), l.cfg.RelayAfter
		if !l.cfg.HighMotion && l.cfg.Encoder == "" {
			p.ScreenAsk = tunnel.ScreenOpenRequest{MaxSize: 1024, MaxFPS: 20, VideoBitRate: 1_000_000}
		}
		l.callerRC = execBorrowTestProc(p)
	}()
	go func() {
		defer close(l.held)
		line, _ := bufio.NewReader(outR).ReadString('\n')
		var env struct {
			OK    bool
			Data  borrowHoldInfo
			Error struct{ Code, Message string }
		}
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			l.holdErr = "no envelope: " + line
		} else if !env.OK {
			l.holdErr = env.Error.Code
		}
		l.hold = env.Data
		go func() { _, _ = io.Copy(io.Discard, outR) }()
	}()
	invite := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(errR)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			var ev map[string]any
			if json.Unmarshal(sc.Bytes(), &ev) != nil {
				continue
			}
			if url, ok := ev["direct_url"].(string); ok && ev["event"] == "lend_link" {
				invite <- url
			}
			l.mu.Lock()
			l.stderr = append(l.stderr, ev)
			l.mu.Unlock()
		}
	}()
	select {
	case url := <-invite:
		return url
	case <-time.After(guard(20 * time.Second)):
		l.t.Fatal("no invitation")
		return ""
	}
}

func (l *lab) lend(link string) {
	defer close(l.ownerDone)
	l.ownerRC = Execute(BuildFor("device-slot"), Process{
		Argv0: "device-slot", Args: []string{"--json", "lend", "accept"},
		Getenv: func(k string) string { return l.ownerEnv[k] }, Environ: func() []string { return nil },
		Home: l.ownerHome, Cwd: l.ownerHome, ADB: l.ownerADB,
		DirectProvider: l.direct(labHost), UpstreamDialer: l.sinks.dial,
		LendPresenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
			l.clicked = labNow()
			close(l.granted)
			if l.cfg.OwnerGate != nil {
				l.cfg.OwnerGate()
			}
			return lend.ConsentSelection{Action: lend.ActionGrant, Serial: labSerial, Rights: l.cfg.Rights, TTL: 20 * time.Minute}, nil
		}),
		Streams: envelope.Streams{In: strings.NewReader(link + "\n"), Out: &l.ownerOut, Err: l.cfg.OwnerErr},
	})
}

// release ends the lease from the borrower's side, waits for both commands,
// and may be called again.
func (l *lab) release() {
	l.t.Helper()
	if l.finished {
		return
	}
	l.finished = true
	select {
	case <-l.held:
		l.callerRelease()
	default:
	}
	for name, done := range map[string]chan struct{}{"borrow": l.callerDone, "lend accept": l.ownerDone} {
		select {
		case <-done:
		case <-time.After(guard(30 * time.Second)):
			l.t.Errorf("%s did not end in time after the release", name)
		}
	}
}

func (l *lab) callerRelease() {
	if l.hold.LeaseID != "" {
		_ = execBorrowTestProc(envProcess("device-slot", []string{"borrow", "release", "--lease", l.hold.LeaseID, "--json"},
			l.callerHome, l.callerEnv, envelope.Streams{Out: io.Discard, Err: io.Discard}))
	}
}

// history is the Owner's last entry.
func (l *lab) history() (h lend.HistoryEntry) {
	l.t.Helper()
	raw, err := os.ReadFile(lend.HistoryPath(l.ownerState))
	if err != nil {
		l.t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &h); err != nil {
		l.t.Fatal(err)
	}
	return h
}

// serving is the route a side's packets now take.
func (l *lab) serving(s labSide) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.events[s]) - 1; i >= 0; i-- {
		if e := l.events[s][i]; e.What == "serve" {
			kind, _, _ := strings.Cut(e.Slot, "/")
			return kind
		}
	}
	return ""
}

func (l *lab) waitServing(k string, d time.Duration) {
	l.t.Helper()
	d = guard(d)
	for end := time.Now().Add(d); l.serving(labCaller) != k || l.serving(labHost) != k; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			l.t.Fatalf("the lease is on %v and %v, not on %s, after %v", l.serving(labCaller), l.serving(labHost), k, d)
		}
	}
}

// dials counts the room connections begun by both sides.
func (l *lab) dials() int64 { return l.relay.Caller.Dials.Load() + l.relay.Host.Dials.Load() }

// open counts both sides' connections to the broker.
func (l *lab) open() int64 { return l.relay.Caller.Open.Load() + l.relay.Host.Open.Load() }

// unwanted counts both sides' connections to the broker that were made after
// their dials had been given up.
func (l *lab) unwanted() int64 {
	return l.relay.Caller.Unwanted.Load() + l.relay.Host.Unwanted.Load()
}

// inRoom reports whether side s dials the room, or has a socket there.
func (l *lab) inRoom(s labSide) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	last := map[string]string{}
	for _, e := range l.events[s] {
		last[e.Slot] = e.What
	}
	for slot, what := range last {
		if strings.HasPrefix(slot, "relay") && what != "dial_given_up" && what != "room_left" {
			return true
		}
	}
	return false
}

func (l *lab) link(s labSide) *leasetest.Link { return l.relay.Links()[s] }

// lease is the Owner's record of the lease, once there is one.
func (l *lab) lease(ctx context.Context) (rec store.LeaseRecord, err error) {
	for {
		if rec, ok, _ := store.ReadLeaseRaw(l.ownerState, labSerial); ok && rec.LeaseID != "" {
			return rec, nil
		}
		if err := ctx.Err(); err != nil {
			return rec, err
		}
		time.Sleep(time.Millisecond)
	}
}

// stop is an Owner Stop: from the click until the access has ended.
func (l *lab) stop(ctx context.Context) (click, barrier time.Duration, err error) {
	rec, err := l.lease(ctx)
	if err != nil {
		return 0, 0, err
	}
	l.sinks.beginStop()
	defer l.sinks.endStop()
	time.Sleep(30 * time.Millisecond) // for the phone to have something held back
	click = labNow()
	err = adbadapter.RequestControlRevokeAccess(ctx, l.ownerState, rec.LeaseID, rec.Fence, envelope.CodePreempted, func() {
		barrier = labNow()
		if l.cfg.Stopped != nil {
			l.cfg.Stopped()
		}
	})
	if barrier == 0 {
		barrier = labNow()
	}
	return click, barrier, err
}
