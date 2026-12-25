package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/ioshost"
	"github.com/loaful/device-slot/internal/leaseconn/leasetest"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
	"github.com/loaful/device-slot/internal/upgrade"
	"github.com/loaful/device-slot/internal/wda"
)

// pictureJob is what scripts/record-ios-picture.sh asks of one run of
// TestIOSPicture.
type pictureJob struct {
	DeviceSet string   `json:"device_set"` // a throwaway set under /tmp
	UDID      string   `json:"udid"`       // booted, with the scene in front
	StateDir  string   `json:"state_dir"`  // where WebDriverAgent is built, once
	Probe     string   `json:"probe"`      // picture-probe.mjs
	Out       string   `json:"out"`        // one JSON object a line is added
	Label     string   `json:"label"`      // "before" or "after"
	Paths     []string `json:"paths"`      // of picturePaths, one run of each
	WatchMS   int      `json:"watch_ms"`
	Taps      int      `json:"taps"`
	// Device measures WebDriverAgent alone instead, at these settings.
	Device []wda.MJPEGSettings `json:"device"`
}

// picturePath is a network that a borrowed iPhone is watched over.
type picturePath struct {
	transport lend.TransportMode
	host      string        // the Owner's address, the borrower's is 10.90.0.1/24
	rtt       time.Duration // of the way that serves
	mbps      float64       // of a direct way
	rate      int64         // bytes a second that each side can send to the broker
	want      string        // the path that must serve
}

var picturePaths = map[string]picturePath{
	"lan":   {transport: lend.TransportAuto, host: "10.90.0.2/24", rtt: 4 * time.Millisecond, mbps: 200, want: "direct_lan"},
	"p2p":   {transport: lend.TransportAuto, host: "10.91.0.2/24", rtt: 40 * time.Millisecond, mbps: 20, want: "direct_p2p"},
	"relay": {transport: lend.TransportRelay, rtt: 400 * time.Millisecond, rate: 1_000_000, want: "relay"},
	"slow":  {transport: lend.TransportRelay, rtt: 400 * time.Millisecond, rate: 400_000, want: "relay"},
}

// pictureRun is one line of the output.
type pictureRun struct {
	Label      string  `json:"label"`
	Path       string  `json:"path"`
	RTTMS      int64   `json:"rtt_ms"`
	BytesPerS  int64   `json:"link_bytes_per_s"`
	WDAFPS     float64 `json:"wda_fps"`     // pictures WebDriverAgent delivered to the Host
	ArrivedFPS float64 `json:"arrived_fps"` // of them, at the page
	DrawnFPS   float64 `json:"drawn_fps"`
	WDAKiB     float64 `json:"wda_kib"`   // a picture, as WebDriverAgent made it
	PagePic    string  `json:"page_size"` // width x height
	GapP95     int     `json:"gap_p95_ms"`
	GapMax     int     `json:"gap_max_ms"`
	LinkKBs    float64 `json:"link_kb_per_s"` // what the Host sent to the broker
	Messages   float64 `json:"messages_per_s"`
	Echo       int     `json:"echo_ms"`
	Taps       []int   `json:"tap_ms"` // from the press on the page until the page shows it
	TapMisses  int     `json:"tap_misses"`
	ActionMS   []int64 `json:"action_ms"` // of them, within WebDriverAgent
	Load       string  `json:"load"`
}

// countingSource is WebDriverAgent as the Host's screen sees it, counted.
type countingSource struct {
	*wda.Client
	mu      sync.Mutex
	frames  int
	bytes   int64
	actions []int64
}

func (s *countingSource) StreamMJPEG(ctx context.Context, onFrame func(wda.JPEGFrame) bool) error {
	return s.Client.StreamMJPEG(ctx, func(f wda.JPEGFrame) bool {
		s.mu.Lock()
		s.frames++
		s.bytes += int64(len(f.Data))
		s.mu.Unlock()
		return onFrame(f)
	})
}

func (s *countingSource) PerformActions(ctx context.Context, sid string, steps []wda.PointerStep, win wda.WindowSize) error {
	from := time.Now()
	err := s.Client.PerformActions(ctx, sid, steps, win)
	s.mu.Lock()
	s.actions = append(s.actions, time.Since(from).Milliseconds())
	s.mu.Unlock()
	return err
}

func (s *countingSource) count() (int, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.frames, s.bytes
}

// messageCounter counts what the broker forwards, on every lane and both ways.
type messageCounter struct {
	mu sync.Mutex
	n  int
}

func (m *messageCounter) OnDataFrame(kind, _, _ string, _ []byte) ([]byte, bool) {
	if kind == "room" {
		m.mu.Lock()
		m.n++
		m.mu.Unlock()
	}
	return nil, false
}

func (m *messageCounter) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.n
}

// TestIOSPicture measures how many pictures a second a borrowed iPhone shows:
// a real simulator and WebDriverAgent, whole leases as `borrow` and `lend
// accept` make them over a network of a given speed, and `screen ui` in
// Chromium. scripts/record-ios-picture.sh runs it; it checks nothing itself.
func TestIOSPicture(t *testing.T) {
	raw := os.Getenv("DEVICE_SLOT_IOS_PICTURE")
	if raw == "" {
		t.Skip("scripts/record-ios-picture.sh runs this")
	}
	var job pictureJob
	if err := json.Unmarshal([]byte(raw), &job); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(job.DeviceSet, "/tmp/") {
		t.Fatalf("device set %q is not a throwaway one", job.DeviceSet)
	}
	out, err := os.OpenFile(job.Out, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	line := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s", b)
		if _, err := out.Write(append(b, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	client, sid, win := startPictureWDA(t, job)
	for _, s := range job.Device {
		line(measureDevice(t, client, sid, s))
	}
	for _, name := range job.Paths {
		line(runPicture(t, job, name, client, sid, win))
	}
}

// startPictureWDA starts WebDriverAgent on the simulator, for all runs.
func startPictureWDA(t *testing.T, job pictureJob) (*wda.Client, string, wda.WindowSize) {
	runner := ios.Runner{}
	xcrun, err := runner.FindXcrun(os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	ver := upgrade.PinnedWDAVersion
	// A generation of a fixed name: the next run takes the same build again.
	gen := ios.WDALookupConfig{Generation: "gen-ios-picture"}
	arts := ios.FindWDABuildArtifactsForConfig(job.StateDir, ver, gen)
	if !arts.SimBuilt {
		src, err := upgrade.FetchAndExtractWDAArchive(ctx, upgrade.PinnedFetchConfig{
			URL: upgrade.PinnedWDAURL, ExpectedSHA256: upgrade.PinnedWDASHA256, DestDir: ios.WDASourceDir(job.StateDir, ver),
		})
		if err != nil {
			t.Fatal(err)
		}
		simBuildDir := filepath.Join(ios.WDAGenerationDir(job.StateDir, ver, gen.Generation), "build-sim")
		if err := runner.BuildWDASimulator(ctx, os.Getenv, ios.WDABuildOptions{ProjectDir: src, DerivedDataDir: simBuildDir}); err != nil {
			t.Fatal(err)
		}
		writeWDAGeneration(t, job.StateDir, ios.WDAGenerationManifest{Generation: gen.Generation, WDAVersion: ver, SimBuilt: true})
		if arts = ios.FindWDABuildArtifactsForConfig(job.StateDir, ver, gen); !arts.SimBuilt {
			t.Fatalf("no simulator runner under %s", simBuildDir)
		}
	}
	gate := session.NewGate(nil)
	client, err := wda.NewClient(wda.Endpoint{IsSimulator: true, LoopbackHost: "127.0.0.1", WDAPort: wda.DefaultSimWDAPort, MJPEGPort: wda.DefaultSimMJPEGPort, Gate: gate})
	if err != nil {
		t.Fatal(err)
	}
	run, err := runner.StartWDARunner(ctx, ios.WDARunnerConfig{
		Target:   ios.Target{IsSimulator: true, UDID: job.UDID, DeviceSet: job.DeviceSet},
		StateDir: job.StateDir, StagingDir: t.TempDir(), LeaseID: "sl-ios-picture", Fence: 1,
		RunnerAppPath: arts.SimRunnerApp, ProductsDir: arts.SimProductsDir, BundleID: ios.DefaultWDARunnerBundleID,
		WDAPort: wda.DefaultSimWDAPort, MJPEGPort: wda.DefaultSimMJPEGPort,
		XcrunPath: xcrun, LsofPath: ios.DefaultLsofPath, StartupTimeout: 2 * time.Minute, Gate: gate,
	}, func(ctx context.Context, token string) (bool, error) {
		st, err := client.Status(ctx)
		return err == nil && st.Ready && st.UpgradedAt == token, err
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = gate.Revoke(envelope.CodeLeaseExpired)
		_ = run.WaitCleanup()
	})
	sid, err := client.CreateSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	win, err := client.WindowSize(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	// The runner's start put its own app in front.
	if b, err := exec.Command(xcrun, "simctl", "--set", job.DeviceSet, "launch", job.UDID, "com.loaful.device-slot.scene").CombinedOutput(); err != nil {
		t.Fatalf("launch the scene: %v: %s", err, b)
	}
	time.Sleep(2 * time.Second)
	return client, sid, win
}

// deviceRun is what WebDriverAgent alone delivers at one setting.
type deviceRun struct {
	Label string `json:"label"`
	wda.MJPEGSettings
	FPS  float64 `json:"fps"`
	KiB  float64 `json:"kib"`
	Load string  `json:"load"`
}

func measureDevice(t *testing.T, client *wda.Client, sid string, s wda.MJPEGSettings) deviceRun {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := client.ApplyMJPEGSettings(ctx, sid, s); err != nil {
		t.Fatal(err)
	}
	var first, last time.Time
	seen, n, size := 0, 0, 0
	err := client.StreamMJPEG(ctx, func(f wda.JPEGFrame) bool {
		last = time.Now()
		if seen++; seen <= 5 { // of the setting before
			first = last
			return true
		}
		n++
		size += len(f.Data)
		return last.Sub(first) < 6*time.Second
	})
	if n == 0 {
		t.Fatalf("%d pictures at %+v: %v", seen, s, err)
	}
	return deviceRun{Label: "device", MJPEGSettings: s, FPS: float64(n) / last.Sub(first).Seconds(), KiB: float64(size) / float64(n) / 1024, Load: loadAverage()}
}

func loadAverage() string {
	b, _ := exec.Command("/usr/sbin/sysctl", "-n", "vm.loadavg").Output()
	return strings.Trim(strings.TrimSpace(string(b)), "{} ")
}

func runPicture(t *testing.T, job pictureJob, name string, client *wda.Client, sid string, win wda.WindowSize) pictureRun {
	p, ok := picturePaths[name]
	if !ok {
		t.Fatalf("no path %q", name)
	}
	src := &countingSource{Client: client}
	msgs := &messageCounter{}
	hold, l := borrowPicture(t, job, p, msgs, src, sid, win)
	defer l.end()
	if hold.Path != p.want {
		t.Fatalf("%s serves instead of %s", hold.Path, p.want)
	}
	url := l.screenUI(hold.DeviceSlotScreenSocket)

	cmd := exec.Command("node", job.Probe)
	cmd.Env = append(os.Environ(), "URL="+url, fmt.Sprintf("WATCH_MS=%d", job.WatchMS), fmt.Sprintf("TAPS=%d", job.Taps))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop := time.AfterFunc(3*time.Minute, func() { _ = cmd.Process.Kill() })
	defer stop.Stop()

	type counts struct {
		at     time.Time
		frames int
		bytes  int64
		msgs   int
		sent   int64
	}
	look := func() counts {
		c := counts{at: time.Now(), msgs: msgs.count(), sent: l.relay.Host.Sent.Load()}
		c.frames, c.bytes = src.count()
		return c
	}
	r := pictureRun{Label: job.Label, Path: name, RTTMS: p.rtt.Milliseconds(), BytesPerS: p.rate}
	if p.rate == 0 {
		r.BytesPerS = int64(p.mbps * 1e6 / 8)
	}
	var a, b counts
	for sc := bufio.NewScanner(stdout); sc.Scan(); {
		var ev struct {
			Event          string
			Seconds        float64
			Arrived, Drawn int
			Width, Height  int
			GapP95         int   `json:"gap_p95_ms"`
			GapMax         int   `json:"gap_max_ms"`
			Echo           int   `json:"echo_ms"`
			Taps           []int `json:"tap_ms"`
			TapMisses      int   `json:"tap_misses"`
			Errors         []string
		}
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("probe said %q", sc.Text())
		}
		switch ev.Event {
		case "watch":
			a = look()
		case "watched":
			b = look()
		case "done":
			r.ArrivedFPS, r.DrawnFPS = float64(ev.Arrived)/ev.Seconds, float64(ev.Drawn)/ev.Seconds
			r.PagePic, r.GapP95, r.GapMax, r.Echo = fmt.Sprintf("%dx%d", ev.Width, ev.Height), ev.GapP95, ev.GapMax, ev.Echo
			r.Taps, r.TapMisses = ev.Taps, ev.TapMisses
			if len(ev.Errors) > 0 {
				t.Errorf("the page reports %q", ev.Errors)
			}
		}
	}
	if err := cmd.Wait(); err != nil || len(r.Taps)+r.TapMisses == 0 {
		t.Fatalf("probe: %v\n%s", err, stderr.String())
	}
	s := b.at.Sub(a.at).Seconds()
	r.WDAFPS = float64(b.frames-a.frames) / s
	if n := b.frames - a.frames; n > 0 {
		r.WDAKiB = float64(b.bytes-a.bytes) / float64(n) / 1024
	}
	r.Messages, r.LinkKBs = float64(b.msgs-a.msgs)/s, float64(b.sent-a.sent)/s/1000
	src.mu.Lock()
	r.ActionMS = slices.Clone(src.actions)
	src.mu.Unlock()
	r.Load = loadAverage()
	return r
}

// pictureLease is a lease of the simulator, made by the borrower's command and
// the Owner's worker as they ship, over the lab's networks.
type pictureLease struct {
	*lab
	state string // the borrower's
	id    string
	done  chan struct{} // both sides have ended
	page  chan struct{} // so has the page's command
}

func borrowPicture(t *testing.T, job pictureJob, p picturePath, msgs *messageCounter, src *countingSource, sid string, win wda.WindowSize) (borrowHoldInfo, *pictureLease) {
	mbps := p.mbps
	if mbps == 0 {
		mbps = 50
	}
	rate := p.rate
	if rate == 0 { // a direct way serves; the broker's only sets the lease up
		rate = 1_000_000
	}
	l := &lab{t: t, cfg: labConfig{Transport: p.transport}, relay: leasetest.NewBroker(t, msgs), router: newLabRouter(p.rtt, mbps)}
	t.Cleanup(l.router.close)
	for _, link := range l.relay.Links() {
		link.Delay.Store(int64(400 * time.Millisecond / 4))
		link.Connect.Store(int64(360 * time.Millisecond))
		link.Rate.Store(rate)
	}
	for s, cidr := range map[labSide]string{labCaller: "10.90.0.1/24", labHost: p.host} {
		l.nets[s] = &labNet{router: l.router, side: s}
		l.nets[s].move(cidr)
	}
	brokerURL := l.relay.Caller.URL
	labsByBroker.Store(brokerURL, l)
	t.Cleanup(func() { labsByBroker.Delete(brokerURL) })

	dir := func() string {
		d, err := os.MkdirTemp("/tmp", "ds-pic-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(d) })
		return d
	}
	pl := &pictureLease{lab: l, state: dir(), done: make(chan struct{}), page: make(chan struct{})}
	close(pl.page) // until there is one
	outR, outW := io.Pipe()
	errR, errW := io.Pipe()
	var both sync.WaitGroup
	both.Go(func() {
		defer outW.Close()
		defer errW.Close()
		pr := pl.process(outW, errW, "borrow", "--broker", brokerURL, "--platform", "ios", "--kind", "simulator",
			"--rights", "interact", "--transport", string(p.transport), "--hold")
		pr.DirectProvider = l.direct(labCaller)
		Execute(BuildFor("device-slot"), pr)
	})
	link := make(chan string, 1)
	go func() {
		for sc := bufio.NewScanner(errR); sc.Scan(); {
			var ev map[string]any
			if json.Unmarshal(sc.Bytes(), &ev) == nil && ev["event"] == "lend_link" {
				link <- ev["direct_url"].(string)
			}
		}
	}()
	inv, err := lend.ParseInvitationURL(<-link)
	if err != nil {
		t.Fatal(err)
	}
	dev := lend.DeviceOption{
		Platform: tunnel.PlatformIOS, DeviceKind: tunnel.DeviceKindSimulator, Serial: job.UDID,
		State: "booted", Model: "iPhone", DeviceSet: job.DeviceSet, WDAEligibility: hostcap.WDAEligible,
	}
	both.Go(func() {
		_, err := lend.RunWorker(context.Background(), inv, lend.WorkerConfig{
			OpenLease: openLease, StateDir: dir(), ConfiguredBrokers: []string{brokerURL},
			Transport: p.transport, Direct: l.direct(labHost), StartControl: startControlAdapter,
			HostDriver: ioshost.Driver{
				Ops: ios.Runner{}, Getenv: os.Getenv,
				StartWDA: func(context.Context, ioshost.WDAStartRequest) (ioshost.WDAHandle, error) {
					return ioshost.WDAHandle{Source: src, SessionID: sid, Window: win}, nil
				},
			},
			DiscoverDevices: func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) {
				return []lend.DeviceOption{dev}, nil
			},
			Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{
					Action: lend.ActionGrant, Serial: dev.Serial, Platform: dev.Platform, DeviceKind: dev.DeviceKind,
					DeviceSet: dev.DeviceSet, WDAEligibility: dev.WDAEligibility, Rights: lend.RightsInteract, TTL: 10 * time.Minute,
				}, nil
			}),
		})
		if err != nil {
			t.Errorf("the Owner's side: %v", err)
		}
	})
	go func() { both.Wait(); close(pl.done) }()

	var doc struct {
		OK    bool
		Data  borrowHoldInfo
		Error json.RawMessage
	}
	if err := json.NewDecoder(outR).Decode(&doc); err != nil || !doc.OK {
		t.Fatalf("no lease: %v %s", err, doc.Error)
	}
	go func() { _, _ = io.Copy(io.Discard, outR) }()
	pl.id = doc.Data.LeaseID
	return doc.Data, pl
}

func (l *pictureLease) process(out, errw io.Writer, args ...string) Process {
	return envProcess("device-slot", append([]string{"--json"}, args...), l.state,
		map[string]string{"DEVICE_SLOT_STATE_DIR": l.state, "HOME": l.state, "PATH": os.Getenv("PATH")},
		envelope.Streams{In: strings.NewReader(""), Out: out, Err: errw})
}

func (l *pictureLease) end() {
	Execute(BuildFor("device-slot"), l.process(io.Discard, io.Discard, "borrow", "release", "--lease", l.id))
	for what, done := range map[string]chan struct{}{"lease": l.done, "page": l.page} {
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			l.t.Errorf("the %s did not end", what)
		}
	}
}

// screenUI serves the page of the lease's screen, until the lease ends.
func (l *pictureLease) screenUI(socket string) (url string) {
	outR, outW := io.Pipe()
	l.page = make(chan struct{})
	go func() {
		defer close(l.page)
		defer outW.Close()
		Execute(BuildFor("device-slot"), l.process(outW, io.Discard, "screen", "ui", "--socket", socket, "--no-open"))
	}()
	var doc struct {
		OK    bool
		Data  screenUIInfo
		Error json.RawMessage
	}
	if err := json.NewDecoder(outR).Decode(&doc); err != nil || !doc.OK {
		l.t.Fatalf("no page: %v %s", err, doc.Error)
	}
	go func() { _, _ = io.Copy(io.Discard, outR) }()
	return doc.Data.URL
}
