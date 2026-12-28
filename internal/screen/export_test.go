package screen

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/tunnel"
	"github.com/loaful/device-slot/internal/wda"
)

// FakeUpstreamForTest wraps fakeUpstreamADB for package screen_test E2E tests.
type FakeUpstreamForTest struct {
	inner *fakeUpstreamADB
}

func StartFakeUpstreamForTest(t *testing.T, serial string) *FakeUpstreamForTest {
	return &FakeUpstreamForTest{inner: startFakeUpstreamADB(t, serial)}
}

func (f *FakeUpstreamForTest) Serial() string { return f.inner.serial }

func (f *FakeUpstreamForTest) Dialer() adbbridge.UpstreamDialer { return f.inner.dialer() }

func (f *FakeUpstreamForTest) SetContinuous(interval time.Duration, payloadBytes int) {
	f.inner.mu.Lock()
	f.inner.continuousInterval = interval
	f.inner.framePayloadBytes = payloadBytes
	for _, inst := range f.inner.instances {
		select {
		case inst.paceCh <- struct{}{}:
		default:
		}
	}
	f.inner.mu.Unlock()
}

func (f *FakeUpstreamForTest) SetOnControlWrite(fn func(opcode uint8, raw []byte)) {
	f.inner.mu.Lock()
	f.inner.onControlWrite = fn
	f.inner.mu.Unlock()
}

func (f *FakeUpstreamForTest) LastInstanceInfo() (scid, jarPath string, args []string, ok bool) {
	f.inner.mu.Lock()
	inst := f.inner.lastInst
	f.inner.mu.Unlock()
	if inst == nil {
		return "", "", nil, false
	}
	return inst.scid, inst.jarPath, append([]string(nil), inst.args...), true
}

func (f *FakeUpstreamForTest) HasAliveScrcpy(scid string) bool {
	f.inner.mu.Lock()
	defer f.inner.mu.Unlock()
	for _, p := range f.inner.procs {
		if p.alive && p.scid == scid {
			return true
		}
	}
	return false
}

func (f *FakeUpstreamForTest) HasFile(path string) bool {
	f.inner.mu.Lock()
	defer f.inner.mu.Unlock()
	_, ok := f.inner.files[path]
	return ok
}

// Jars tells how often a jar was pushed, how many are on the device, and
// whether every server started from the pinned one.
func (f *FakeUpstreamForTest) Jars() (pushes, left int, pinned bool) {
	f.inner.mu.Lock()
	defer f.inner.mu.Unlock()
	pinned = len(f.inner.launched) > 0
	for _, jar := range f.inner.launched {
		pinned = pinned && VerifyJarBytes(jar) == nil
	}
	return f.inner.pushes, len(f.inner.files), pinned
}

// ChangeJars replaces every jar on the device by what change makes of it, and
// removes it when that is nil.
func (f *FakeUpstreamForTest) ChangeJars(change func([]byte) []byte) {
	f.inner.mu.Lock()
	defer f.inner.mu.Unlock()
	for path, jar := range f.inner.files {
		if jar = change(bytes.Clone(jar)); jar == nil {
			delete(f.inner.files, path)
		} else {
			f.inner.files[path] = jar
		}
	}
}

// EncodersForTest is how many encoders run, and how many ran at once.
func (f *FakeUpstreamForTest) EncodersForTest() (now, most int) {
	f.inner.mu.Lock()
	defer f.inner.mu.Unlock()
	return f.inner.encoders, f.inner.encodersMax
}

// ServersForTest counts the servers ever launched.
func (f *FakeUpstreamForTest) ServersForTest() int {
	f.inner.mu.Lock()
	defer f.inner.mu.Unlock()
	return len(f.inner.launched)
}

// SetBindDelay makes the servers launched from now on listen only after d.
func (f *FakeUpstreamForTest) SetBindDelay(d time.Duration) {
	f.inner.mu.Lock()
	defer f.inner.mu.Unlock()
	f.inner.bindDelay = d
}

// SetOneEncoder makes a second encoder beside a running one fail.
func (f *FakeUpstreamForTest) SetOneEncoder() {
	f.inner.mu.Lock()
	defer f.inner.mu.Unlock()
	f.inner.oneEncoder = true
}

// KillWaitingForTest kills every server that nobody is connected to.
func (f *FakeUpstreamForTest) KillWaitingForTest() (n int) {
	f.inner.mu.Lock()
	defer f.inner.mu.Unlock()
	for scid, inst := range f.inner.instances {
		p := f.inner.procs[inst.pid]
		inst.mu.Lock()
		waits := inst.acceptCount == 0 && p != nil && p.alive
		inst.mu.Unlock()
		if waits {
			p.alive = false
			delete(f.inner.instances, scid)
			n++
		}
	}
	return n
}

// SetOffline makes the device unreachable, or reachable again.
func (f *FakeUpstreamForTest) SetOffline(on bool) {
	f.inner.mu.Lock()
	defer f.inner.mu.Unlock()
	f.inner.offline = on
}

// AliveServersForTest counts the servers that run.
func (f *FakeUpstreamForTest) AliveServersForTest() (n int) {
	f.inner.mu.Lock()
	defer f.inner.mu.Unlock()
	for _, p := range f.inner.procs {
		if p.alive {
			n++
		}
	}
	return n
}

func ShortTmpDirForTest(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "ds-scr-t-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// ServeLocalForTest serves conn as a connection of the screen.sock.
func (p *RemoteProxy) ServeLocalForTest(conn net.Conn) { handleProxyLocalConn(p, conn) }

func (p *RemoteProxy) ActiveLaneForTest() *tunnel.ScreenLane {
	p.laneMu.Lock()
	defer p.laneMu.Unlock()
	return p.lane
}

// InstanceCountForTest counts the captures the device ever ran: servers that
// were connected to.
func (f *FakeUpstreamForTest) InstanceCountForTest() int {
	f.inner.mu.Lock()
	defer f.inner.mu.Unlock()
	return f.inner.captures
}

// TransportID is the transport id the fake upstream answers host:tport with.
func (f *FakeUpstreamForTest) TransportID() uint64 { return 11 }

// BrowserFakeUpstreamForTest exposes the browser harness's fake device (real
// H.264 RED/GREEN frames, DS_HARNESS_EVENT touch log) to package screen_test.
type BrowserFakeUpstreamForTest struct{ inner *browserFakeADB }

func StartBrowserFakeUpstreamForTest(t *testing.T, serial string, emit func(prefix string, v any)) *BrowserFakeUpstreamForTest {
	return &BrowserFakeUpstreamForTest{inner: startBrowserFakeADB(t, serial, emit)}
}

func (f *BrowserFakeUpstreamForTest) Serial() string                   { return f.inner.serial }
func (f *BrowserFakeUpstreamForTest) Dialer() adbbridge.UpstreamDialer { return f.inner.dialer() }
func (f *BrowserFakeUpstreamForTest) TransportID() uint64              { return 21 }

// InstanceCount counts the scrcpy-server instances ever launched.
func (f *BrowserFakeUpstreamForTest) InstanceCount() int {
	f.inner.mu.Lock()
	defer f.inner.mu.Unlock()
	return len(f.inner.instances)
}

// BrowserTestGeometry returns the harness frame size.
func BrowserTestGeometry() (uint32, uint32) { return browserTestWidth, browserTestHeight }

// closeNotifyRWC reports when the capture closes its control socket.
type closeNotifyRWC struct {
	io.ReadWriteCloser
	closed chan struct{}
	once   sync.Once
}

func (c *closeNotifyRWC) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.ReadWriteCloser.Close()
}

// holdWriter stalls the first write containing marker for hold (a slow or
// wedged control socket), or until the capture ends.
type holdWriter struct {
	inner  io.Writer
	marker []byte
	hold   time.Duration
	ended  <-chan struct{}
	closed <-chan struct{} // the control socket was closed
	heldCh chan struct{}
	once   sync.Once
}

func (h *holdWriter) Write(b []byte) (int, error) {
	if bytes.Contains(b, h.marker) {
		first := false
		h.once.Do(func() { first = true; close(h.heldCh) })
		if first {
			t := time.NewTimer(h.hold)
			defer t.Stop()
			select {
			case <-t.C:
			case <-h.ended:
				return 0, io.ErrClosedPipe
			case <-h.closed:
				return 0, io.ErrClosedPipe // a closed socket fails the stuck write
			}
		}
	}
	return h.inner.Write(b)
}

// HoldControlWriteForTest makes the device writer of the lease's current
// capture stall the first write containing marker for hold. held closes once
// that write started; queued reports how many writes wait behind it.
func HoldControlWriteForTest(h *HostScreen, marker []byte, hold time.Duration) (held <-chan struct{}, queued func() int) {
	h.mu.Lock()
	if len(h.running) == 0 {
		panic("HoldControlWriteForTest: no capture")
	}
	c := h.running[len(h.running)-1].(androidCapture)
	h.mu.Unlock()
	sess := c.Session
	cw := sess.ctrlWriter
	closed := make(chan struct{})
	sess.mu.Lock()
	sess.controlStream = &closeNotifyRWC{ReadWriteCloser: sess.controlStream, closed: closed}
	sess.mu.Unlock()
	hw := &holdWriter{marker: marker, hold: hold, ended: sess.Done(), closed: closed, heldCh: make(chan struct{})}
	cw.mu.Lock()
	hw.inner = cw.w
	cw.w = hw
	cw.mu.Unlock()
	return hw.heldCh, func() int {
		cw.mu.Lock()
		defer cw.mu.Unlock()
		return len(cw.queue)
	}
}

// SetBeforeShotWriteForTest runs fn after a shot was admitted, before its
// request is written to the lane.
func (p *RemoteProxy) SetBeforeShotWriteForTest(fn func()) { p.beforeShotWrite.Store(&fn) }

// HoldLaunchForTest makes the device start no scrcpy-server until release is
// called.
func (f *FakeUpstreamForTest) HoldLaunchForTest() (release func()) {
	gate := make(chan struct{})
	f.inner.mu.Lock()
	f.inner.launchGate = gate
	f.inner.mu.Unlock()
	return sync.OnceFunc(func() { close(gate) })
}

// HoldPushForTest keeps a push at its first part until release is called.
func (f *FakeUpstreamForTest) HoldPushForTest() (release func()) {
	gate := make(chan struct{})
	f.inner.mu.Lock()
	f.inner.pushGate = gate
	f.inner.mu.Unlock()
	return sync.OnceFunc(func() { close(gate) })
}

// RefuseLaunchForTest makes the device refuse to start a server, or start one
// again.
func (f *FakeUpstreamForTest) RefuseLaunchForTest(on bool) {
	f.inner.mu.Lock()
	defer f.inner.mu.Unlock()
	f.inner.refuseLaunch = on
}

// RefusedForTest is how many launches the device refused.
func (f *FakeUpstreamForTest) RefusedForTest() int {
	f.inner.mu.Lock()
	defer f.inner.mu.Unlock()
	return f.inner.refused
}

// RefuseCleanupForTest makes every cleanup command fail, or work again.
func (f *FakeUpstreamForTest) RefuseCleanupForTest(on bool) {
	f.inner.mu.Lock()
	defer f.inner.mu.Unlock()
	f.inner.failShellCleanup = on
}

// WaitingForTest is the arguments of the servers that listen and that nobody is
// connected to.
func (f *FakeUpstreamForTest) WaitingForTest() (args []string) {
	f.inner.mu.Lock()
	defer f.inner.mu.Unlock()
	for _, inst := range f.inner.instances {
		p := f.inner.procs[inst.pid]
		inst.mu.Lock()
		if inst.acceptCount == 0 && p != nil && p.alive {
			args = append(args, strings.Join(inst.args, " "))
		}
		inst.mu.Unlock()
	}
	return args
}

// RunningForTest reports whether a capture runs.
func (h *HostScreen) RunningForTest() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.running) > 0
}

// LastWordsForTest makes the running scrcpy-server's output end with line,
// which is on its way only once the Host has ended the wrapper's input.
func (f *FakeUpstreamForTest) LastWordsForTest(t *testing.T, line string) {
	t.Helper()
	f.inner.mu.Lock()
	defer f.inner.mu.Unlock()
	if f.inner.lastInst == nil {
		t.Fatal("no scrcpy-server to say it")
	}
	f.inner.lastInst.lastWords = line + "\n"
}

// CrashScrcpyForTest ends the running scrcpy-server the way a device-side
// encoder failure does: its process dies, and both its sockets close while the
// device stays online.
func (f *FakeUpstreamForTest) CrashScrcpyForTest(t *testing.T) {
	t.Helper()
	f.inner.mu.Lock()
	inst := f.inner.lastInst
	if inst == nil {
		f.inner.mu.Unlock()
		t.Fatal("no scrcpy-server to crash")
	}
	if p := f.inner.procs[inst.pid]; p != nil {
		p.alive = false
	}
	f.inner.mu.Unlock()
	inst.stop()
}

// TurnForTest gives the display another size, as a turned device does: the
// server that runs begins a new session, with a new keyframe.
func (f *FakeUpstreamForTest) TurnForTest(t *testing.T, w, h uint32) {
	t.Helper()
	f.inner.mu.Lock()
	inst := f.inner.lastInst
	f.inner.mu.Unlock()
	if inst == nil {
		t.Fatal("no scrcpy-server to turn")
	}
	inst.mu.Lock()
	inst.width, inst.height = w, h
	inst.mu.Unlock()
	inst.resetCh <- struct{}{}
}

// SizeForTest is the display's size for every server that starts from now on.
func (f *FakeUpstreamForTest) SizeForTest(w, h uint32) {
	f.inner.mu.Lock()
	defer f.inner.mu.Unlock()
	f.inner.initWidth, f.inner.initHeight = w, h
}

// GeometryForTest waits until the capture that runs has a picture of the given
// epoch, which a shot is served from, and returns its hello.
func (h *HostScreen) GeometryForTest(t *testing.T, epoch uint32) HelloMessage {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		h.mu.Lock()
		running := h.running
		h.mu.Unlock()
		for _, c := range running {
			has := false
			switch c := c.(type) {
			case androidCapture:
				has = c.feed.pictureForTest()
			case *videoCapture:
				has = c.feed.pictureForTest()
			case *mjpegCapture:
				c.mu.Lock()
				has = c.lastFrame != nil
				c.mu.Unlock()
			}
			if hello := c.Info(); has && hello.Epoch == epoch {
				return hello
			}
		}
	}
	t.Fatalf("the capture has no picture of epoch %d", epoch)
	return HelloMessage{}
}

// StartLocalScreenForTest serves a fake phone the way "screen serve" does for
// one that is plugged in.
func StartLocalScreenForTest(t *testing.T) (*Session, *FakeUpstreamForTest, string) {
	t.Helper()
	up := StartFakeUpstreamForTest(t, "USB-LOCAL-TURN")
	sess, err := StartSession(context.Background(), SessionConfig{
		Bridge: newTestBridge(t, up.inner, adbproto.FullPolicy(), "sl-turn", 1), StateDir: t.TempDir(), Rights: RightsInteract,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	srv, err := StartSocketServer(SocketServerConfig{Session: sess, ExplicitSocketPath: filepath.Join(ShortTmpDirForTest(t), "screen.sock")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return sess, up, srv.SocketPath()
}

// GeometryForTest is HostScreen.GeometryForTest.
func (s *Session) GeometryForTest(t *testing.T, epoch uint32) HelloMessage {
	h := &HostScreen{running: []hostCapture{androidCapture{s}}}
	return h.GeometryForTest(t, epoch)
}

func (f *videoFeed) pictureForTest() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, _, _, _, ok := f.gop.Snapshot()
	return ok
}

// PipeLinkForTest is a tunnel.ScreenLink in memory: what OpenGroup writes
// blocks until the group that AcceptGroup returns is read.
type PipeLinkForTest struct {
	mu     sync.Mutex
	path   tunnel.PathKind
	rtt    time.Duration
	fell   func()
	busy   int
	groups chan tunnel.Group
}

func (l *PipeLinkForTest) OpenGroup(ctx context.Context) (tunnel.Group, error) {
	w, r := net.Pipe()
	select {
	case l.groups <- pipeGroup{r}:
		return pipeGroup{w}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *PipeLinkForTest) AcceptGroup(ctx context.Context) (tunnel.Group, error) {
	select {
	case g := <-l.groups:
		return g, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *PipeLinkForTest) Path() tunnel.PathKind {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.path
}

func (l *PipeLinkForTest) SetPath(p tunnel.PathKind) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.path = p
}

func (l *PipeLinkForTest) RTT() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rtt
}

func (l *PipeLinkForTest) SetRTT(d time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rtt = d
}

func (l *PipeLinkForTest) HoldPicture(fell func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fell = fell
}

// Holds reports whether the picture asked for a hold.
func (l *PipeLinkForTest) Holds() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fell != nil
}

// Fall ends the picture's hold.
func (l *PipeLinkForTest) Fall() {
	l.mu.Lock()
	fell := l.fell
	l.mu.Unlock()
	fell()
}

func (l *PipeLinkForTest) Busy() func() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.busy++
	return sync.OnceFunc(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.busy--
	})
}

// NewPipeLaneForTest returns a Host's lane in memory, the Caller's end of its
// control stream and its link.
func NewPipeLaneForTest(path tunnel.PathKind) (*tunnel.ScreenLane, net.Conn, *PipeLinkForTest) {
	host, caller := net.Pipe()
	link := &PipeLinkForTest{path: path, groups: make(chan tunnel.Group, 64)}
	return &tunnel.ScreenLane{Control: pipeStream{host}, Link: link, Rights: string(RightsInteract)}, caller, link
}

// RecompressJPEGForTest is recompressJPEG.
func RecompressJPEGForTest(data []byte, quality int) []byte { return recompressJPEG(data, quality) }

// mjpegForTest returns the MJPEG stream of the newest capture, once it runs.
func (h *HostScreen) mjpegForTest() *MJPEGSession {
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		h.mu.Lock()
		var m *MJPEGSession
		for _, c := range h.running {
			if mc, ok := c.(*mjpegCapture); ok {
				m = mc.MJPEGSession
			}
		}
		h.mu.Unlock()
		if m != nil {
			return m
		}
	}
	panic("no MJPEG capture runs")
}

// IngestForTest is a picture of WebDriverAgent for the capture that runs.
func (h *HostScreen) IngestForTest(f wda.JPEGFrame) { h.mjpegForTest().IngestFrame(f) }

// WindowIsFullForTest reports whether the stream of the capture that runs holds a
// picture back, because the inFlight ones that the test has taken fill its window.
// While another one is on its way to the test it does not.
func (h *HostScreen) WindowIsFullForTest(inFlight int) bool {
	m := h.mjpegForTest()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, sub := range m.subs {
		if sub.shotOnly {
			continue
		}
		sub.mu.Lock()
		defer sub.mu.Unlock()
		return sub.pendingFrame != nil && !sub.credits.CanSend() && sub.credits.InFlight() == inFlight
	}
	return false
}

// MJPEGStatsForTest are the counts of the capture that runs.
func (h *HostScreen) MJPEGStatsForTest() MJPEGStats { return h.mjpegForTest().Stats() }
