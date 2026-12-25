package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/ioshost"
	"github.com/loaful/device-slot/internal/leaseconn/leasetest"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/tunnel"
	"github.com/loaful/device-slot/internal/upgrade"
)

// pictureJob is what scripts/record-ios-picture.sh asks of one run of
// TestIOSPicture.
type pictureJob struct {
	DeviceSet string `json:"device_set"` // a throwaway set under /tmp
	UDID      string `json:"udid"`       // booted, with the scene installed
	// StateDir is the Owner's: what `lend setup --ios` put there decides what
	// makes the picture. Without Runs the job is that setup.
	StateDir string       `json:"state_dir"`
	Probe    string       `json:"probe"` // picture-probe.mjs
	Out      string       `json:"out"`   // one JSON object a line is added
	Runs     []pictureAsk `json:"runs"`
	WatchMS  int          `json:"watch_ms"`
	Taps     int          `json:"taps"`
}

type pictureAsk struct {
	Picture string `json:"picture"` // what has to make it: a key of the record
	Path    string `json:"path"`    // of picturePaths
	Checks  bool   `json:"checks"`  // also turn it, hold it still, and use the commands
}

// picturePath is a network that a borrowed iPhone is watched over.
type picturePath struct {
	transport lend.TransportMode
	host      string        // the Owner's address, the borrower's is 10.90.0.1/24
	rtt       time.Duration // of the way that serves
	mbps      float64       // of a direct way
	rate      int64         // bytes a second that each side can send to the broker
	want      string        // the path that must serve
	args      []string      // of `borrow`
}

var picturePaths = map[string]picturePath{
	"lan": {transport: lend.TransportAuto, host: "10.90.0.2/24", rtt: 4 * time.Millisecond, mbps: 200, want: "direct_lan"},
	"relay_400ms": {transport: lend.TransportRelay, rtt: 400 * time.Millisecond, rate: 1_000_000, want: "relay",
		args: []string{"--relay-max-fps", "60", "--relay-bit-rate", "2000000"}},
}

// pictureRun is one line of the output: what the page saw (picture-probe.mjs),
// and what was counted around it.
type pictureRun struct {
	pictureAsk
	Checks    *pictureChecks `json:"checks,omitempty"`
	RTTMS     int64          `json:"rtt_ms"`
	BytesPerS int64          `json:"link_bytes_per_s"`
	pageView
	LinkMbit float64 `json:"link_mbit_per_s"` // all that the Host sent to the broker
	Messages float64 `json:"messages_per_s"`  // of the broker, on every lane and both ways
	// Of the encoder's processes while the page watched, 0 of MJPEG.
	Encoders     int    `json:"encoders"`
	TCPListeners int    `json:"tcp_listeners"` // and any other socket of the network
	LeakedProcs  int    `json:"leaked_procs"`  // encoders and WebDriverAgent after the lease
	Load         string `json:"load"`
}

// pageView is the result of picture-probe.mjs.
type pageView struct {
	Codec        string   `json:"codec"`
	Fallback     string   `json:"fallback,omitempty"`
	ArrivedFPS   float64  `json:"arrived_fps"`
	DrawnFPS     float64  `json:"drawn_fps"`
	Mbit         float64  `json:"mbit_per_s"` // of the screen's records at the page
	Size         string   `json:"page_size"`
	GapP95       int      `json:"gap_p95_ms"`
	GapMax       int      `json:"gap_max_ms"`
	Echo         int      `json:"echo_ms"`
	Taps         []int    `json:"tap_ms"` // from the press on the page until the page shows it
	TapMisses    int      `json:"tap_misses"`
	DecodeErrors []string `json:"decode_errors"`
	Turned       string   `json:"turned_size,omitempty"` // the picture after the turn
	StillFrames  int      `json:"still_frames"`          // that arrived in 5 s of a still screen
	Red          bool     `json:"-"`
}

type pictureChecks struct {
	TurnedSize    string  `json:"turned_size"`
	Rotation      bool    `json:"rotation_ok"`
	StillFrames   int     `json:"still_frames"`
	StillMessages float64 `json:"still_messages_per_s"`
	Still         bool    `json:"still_screen_ok"`
	FreshShot     bool    `json:"fresh_shot_ok"`
	FreshShotMS   int64   `json:"fresh_shot_ms"`
	ShotPNG       bool    `json:"shot_png_ok"`
	ShotH264      bool    `json:"shot_h264_ok"`
	WatchWire     bool    `json:"watch_wire_ok"`
	WatchH264     bool    `json:"watch_h264_ok"`
}

// messageCounter counts what the broker forwards, on every lane and both ways.
type messageCounter struct{ n atomic.Int64 }

func (m *messageCounter) OnDataFrame(kind, _, _ string, _ []byte) ([]byte, bool) {
	if kind == "room" {
		m.n.Add(1)
	}
	return nil, false
}

// TestIOSPicture measures the picture of a borrowed iPhone: a real simulator,
// the encoders and WebDriverAgent that `lend setup --ios` brings, whole leases as
// `borrow` and `lend accept` make them over a network of a given speed, and
// `screen ui` in Chromium. scripts/record-ios-picture.sh runs it and judges.
func TestIOSPicture(t *testing.T) {
	raw := os.Getenv("DEVICE_SLOT_IOS_PICTURE")
	if raw == "" {
		t.Skip("scripts/record-ios-picture.sh runs this")
	}
	var job pictureJob
	if err := json.Unmarshal([]byte(raw), &job); err != nil {
		t.Fatal(err)
	}
	if len(job.Runs) == 0 {
		// Without MacTools the setup leaves the Mac's own applications alone.
		p := envProcess("device-slot", []string{"--json", "lend", "setup", "--ios"}, job.StateDir, pictureEnv(job.StateDir),
			envelope.Streams{In: strings.NewReader(""), Out: os.Stderr, Err: os.Stderr})
		p.WDAFetch, p.SimVideoFetch = &upgrade.PinnedFetchConfig{}, &upgrade.PinnedFetchConfig{}
		if code := Execute(BuildFor("device-slot"), p); code != 0 {
			t.Fatalf("lend setup --ios: exit %d", code)
		}
		return
	}
	if !strings.HasPrefix(job.DeviceSet, "/tmp/") {
		t.Fatalf("device set %q is not a throwaway one", job.DeviceSet)
	}
	out, err := os.OpenFile(job.Out, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	for _, ask := range job.Runs {
		b, err := json.Marshal(runPicture(t, job, ask))
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s", b)
		if _, err := out.Write(append(b, '\n')); err != nil {
			t.Fatal(err)
		}
	}
}

func pictureEnv(state string) map[string]string {
	return map[string]string{"DEVICE_SLOT_STATE_DIR": state, "HOME": state, "PATH": os.Getenv("PATH")}
}

func loadAverage() string {
	b, _ := exec.Command("/usr/sbin/sysctl", "-n", "vm.loadavg").Output()
	return strings.Trim(strings.TrimSpace(string(b)), "{} ")
}

// pidsOf lists the processes whose command holds the text.
func pidsOf(t *testing.T, text string) (pids []string) {
	b, err := exec.Command("/bin/ps", "-axo", "pid=,command=").Output()
	if err != nil {
		t.Fatal(err)
	}
	for l := range strings.Lines(string(b)) {
		if pid, command, _ := strings.Cut(strings.TrimSpace(l), " "); strings.Contains(command, text) {
			pids = append(pids, pid)
		}
	}
	return pids
}

// encoders are the processes that make the H.264: setup put their programs under
// <state>/ios.
func (job pictureJob) encoders(t *testing.T) []string { return pidsOf(t, job.StateDir+"/ios/") }

func (job pictureJob) simctl(t *testing.T, args ...string) {
	args = append([]string{"simctl", "--set", job.DeviceSet}, args...)
	if b, err := exec.Command("/usr/bin/xcrun", args...).CombinedOutput(); err != nil {
		t.Fatalf("%v: %v: %s", args, err, b)
	}
}

// scene tells the app in front what to do: move, still or rotate.
func (job pictureJob) scene(t *testing.T, what string) {
	job.simctl(t, "spawn", job.UDID, "notifyutil", "-p", "com.loaful.device-slot.scene."+what)
}

func runPicture(t *testing.T, job pictureJob, ask pictureAsk) pictureRun {
	p, ok := picturePaths[ask.Path]
	if !ok {
		t.Fatalf("no path %q", ask.Path)
	}
	msgs := &messageCounter{}
	hold, l := borrowPicture(t, job, p, msgs)
	r := pictureRun{pictureAsk: ask, RTTMS: p.rtt.Milliseconds(), BytesPerS: p.rate}
	func() {
		defer l.end()
		if hold.Path != p.want {
			t.Fatalf("%s serves instead of %s", hold.Path, p.want)
		}
		watchPicture(t, job, l, hold.DeviceSlotScreenSocket, msgs, &r)
	}()
	r.LeakedProcs = len(job.encoders(t)) + len(pidsOf(t, "WebDriverAgentRunner-Runner.app/"))
	r.Load = loadAverage()
	return r
}

func watchPicture(t *testing.T, job pictureJob, l *pictureLease, socket string, msgs *messageCounter, r *pictureRun) {
	cmd := exec.Command("node", job.Probe)
	cmd.Env = append(os.Environ(), "URL="+l.screenUI(socket), fmt.Sprintf("WATCH_MS=%d", job.WatchMS), fmt.Sprintf("TAPS=%d", job.Taps), fmt.Sprintf("CHECKS=%v", r.pictureAsk.Checks))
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
		at         time.Time
		msgs, sent int64
	}
	look := func() counts { return counts{time.Now(), msgs.n.Load(), l.relay.Host.Sent.Load()} }
	since := func(a counts) (messages, mbit float64) {
		b := look()
		s := b.at.Sub(a.at).Seconds()
		return float64(b.msgs-a.msgs) / s, float64(b.sent-a.sent) * 8 / 1e6 / s
	}
	var from counts
	var stillMessages float64
	done := false
	for sc := bufio.NewScanner(stdout); sc.Scan(); {
		var ev struct {
			Event string `json:"event"`
			Red   bool   `json:"red"`
			pageView
		}
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("probe said %q", sc.Text())
		}
		switch ev.Event {
		case "picture": // the start of WebDriverAgent put its own app in front
			job.simctl(t, "launch", "--terminate-running-process", job.UDID, "com.loaful.device-slot.scene")
		case "watch", "still_from":
			from = look()
		case "watched":
			r.Messages, r.LinkMbit = since(from)
			pids := job.encoders(t)
			r.Encoders = len(pids)
			if len(pids) > 0 {
				// lsof fails when it finds nothing.
				b, _ := exec.Command("/usr/sbin/lsof", "-nP", "-a", "-p", strings.Join(pids, ","), "-i").Output()
				r.TCPListeners = strings.Count(string(b), "\n")
			}
		case "still_to":
			stillMessages, _ = since(from)
		case "rotate", "still":
			job.scene(t, ev.Event)
		case "done":
			r.pageView, done = ev.pageView, true
			r.Red = ev.Red
		}
	}
	if err := cmd.Wait(); err != nil || !done {
		t.Fatalf("probe: %v\n%s", err, stderr.String())
	}
	if !r.pictureAsk.Checks {
		return
	}
	c := &pictureChecks{
		TurnedSize: r.Turned, Rotation: r.Turned != "",
		StillFrames: r.StillFrames, StillMessages: stillMessages, Still: r.StillFrames <= 2,
	}
	r.Checks = c
	checkCommands(t, job, l, socket, r.Codec, r.Red, c)
}

// checkCommands uses the lease's screen from the command line, while it is still
// and then while it moves. red is the band's colour as the page saw it last.
func checkCommands(t *testing.T, job pictureJob, l *pictureLease, socket, codec string, red bool, c *pictureChecks) {
	dir := t.TempDir()
	run := func(args ...string) map[string]any {
		var out bytes.Buffer
		var doc struct {
			OK   bool
			Data map[string]any
		}
		code := Execute(BuildFor("device-slot"), l.process(&out, io.Discard, append([]string{"screen"}, append(args, "--socket", socket)...)...))
		if err := json.Unmarshal(out.Bytes(), &doc); err != nil || code != 0 || !doc.OK {
			t.Errorf("screen %v: exit %d: %s", args, code, out.Bytes())
			return nil
		}
		return doc.Data
	}
	// decoded is the picture of a file and the colour of its band.
	decoded := func(file string) (size image.Point, isRed bool) {
		if !strings.HasSuffix(file, ".png") {
			if b, err := exec.Command("ffmpeg", "-v", "error", "-y", "-i", file, "-frames:v", "1", file+".png").CombinedOutput(); err != nil || len(b) > 0 {
				t.Errorf("%s does not decode: %v: %s", filepath.Base(file), err, b)
				return
			}
			file += ".png"
		}
		f, err := os.Open(file)
		if err != nil {
			t.Error(err)
			return
		}
		defer f.Close()
		img, err := png.Decode(f)
		if err != nil {
			t.Error(err)
			return
		}
		size = img.Bounds().Size()
		r, _, b, _ := img.At(size.X/2, size.Y*92/100).RGBA()
		return size, r > b
	}
	shot := func(name string, args ...string) (size image.Point, isRed bool) {
		file := filepath.Join(dir, name)
		if run(append([]string{"shot", "--out", file}, args...)...) == nil {
			return
		}
		return decoded(file)
	}

	size, was := shot("a.png")
	c.ShotPNG = size.X > 0 && was == red
	// What the shot after a tap shows is the screen after the tap.
	run("tap", strconv.Itoa(size.X/2), strconv.Itoa(size.Y*92/100))
	from := time.Now()
	turned, now := shot("b.png", "--fresh")
	c.FreshShotMS = time.Since(from).Milliseconds()
	c.FreshShot = turned == size && now != was
	raw := "h264"
	if codec == "mjpeg" {
		raw = "jpeg"
	}
	again, same := shot("c."+raw, "--format", raw)
	c.ShotH264 = codec == "h264" && again == size && same == now

	job.scene(t, "move")
	const frames = 60
	file := filepath.Join(dir, "w.dsscreen")
	c.WatchWire = run("watch", "--out", file, "--frames", strconv.Itoa(frames)) != nil && countVideo(t, file) >= frames
	if codec == "h264" {
		file = filepath.Join(dir, "w.h264")
		if run("watch", "--out", file, "--format", "h264", "--frames", strconv.Itoa(frames)) != nil {
			b, err := exec.Command("ffprobe", "-v", "error", "-count_frames", "-show_entries", "stream=nb_read_frames", "-of", "csv=p=0", file).CombinedOutput()
			n, nerr := strconv.Atoi(strings.TrimSpace(string(b)))
			if c.WatchH264 = err == nil && nerr == nil && n >= frames; !c.WatchH264 {
				t.Errorf("screen watch --format h264: %v: %s", err, b)
			}
		}
	}
}

// countVideo counts the pictures of a `screen watch` file.
func countVideo(t *testing.T, file string) (n int) {
	f, err := os.Open(file)
	if err != nil {
		t.Error(err)
		return 0
	}
	defer f.Close()
	for r := bufio.NewReader(f); ; {
		rec, err := screen.ReadRawRecord(r)
		if err != nil {
			if err != io.EOF {
				t.Errorf("record %d: %v", n, err)
			}
			return n
		}
		if rec.Type == screen.RecordVideo {
			n++
		}
	}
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

func borrowPicture(t *testing.T, job pictureJob, p picturePath, msgs *messageCounter) (borrowHoldInfo, *pictureLease) {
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
		pr := pl.process(outW, errW, append([]string{"borrow", "--broker", brokerURL, "--platform", "ios", "--kind", "simulator",
			"--rights", "interact", "--transport", string(p.transport), "--hold"}, p.args...)...)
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
	host := pictureEnv(job.StateDir)
	cfg, _, err := lend.LoadConfig(job.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	dev := lend.DeviceOption{
		Platform: tunnel.PlatformIOS, DeviceKind: tunnel.DeviceKindSimulator, Serial: job.UDID,
		State: "booted", Model: "iPhone", DeviceSet: job.DeviceSet, WDAEligibility: hostcap.WDAEligible,
	}
	both.Go(func() {
		_, err := lend.RunWorker(context.Background(), inv, lend.WorkerConfig{
			OpenLease: openLease, StateDir: job.StateDir, ConfiguredBrokers: []string{brokerURL},
			Transport: p.transport, Direct: l.direct(labHost), StartControl: startControlAdapter,
			HostDriver: ioshost.Driver{
				Ops: ios.Runner{}, Getenv: func(k string) string { return host[k] }, PIDAlive: pidAlive,
				WDA: iosWDAConfigFromLend(job.StateDir, cfg),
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

// screenUI serves the page of the lease's screen, until the lease ends. The
// command gives up after 5 s, and WebDriverAgent takes longer to start.
func (l *pictureLease) screenUI(socket string) (url string) {
	var doc struct {
		OK    bool
		Data  screenUIInfo
		Error json.RawMessage
	}
	for began := time.Now(); !doc.OK; {
		outR, outW := io.Pipe()
		page := make(chan struct{})
		l.page = page
		go func() {
			defer close(page)
			defer outW.Close()
			Execute(BuildFor("device-slot"), l.process(outW, io.Discard, "screen", "ui", "--socket", socket, "--no-open"))
		}()
		err := json.NewDecoder(outR).Decode(&doc)
		go func() { _, _ = io.Copy(io.Discard, outR) }()
		if err != nil || !doc.OK && time.Since(began) > time.Minute {
			l.t.Fatalf("no page: %v %s", err, doc.Error)
		}
	}
	return doc.Data.URL
}
