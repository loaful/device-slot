package screen

import (
	"bytes"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/tunnel"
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

func ShortTmpDirForTest(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "ds-scr-t-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func (p *RemoteProxy) ActiveLaneForTest() *tunnel.ScreenLane {
	p.laneMu.Lock()
	defer p.laneMu.Unlock()
	return p.lane
}

func (p *RemoteProxy) CloseRemoteLaneForTest(end *EndMessage) {
	closeProxyRemoteLane(p, end)
}

// InstanceCountForTest counts the scrcpy-server instances ever launched.
func (f *FakeUpstreamForTest) InstanceCountForTest() int {
	f.inner.mu.Lock()
	defer f.inner.mu.Unlock()
	return len(f.inner.instances)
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

// holdWriter stalls the first write containing marker for hold (a slow or
// wedged control socket), or until the capture ends.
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
func HoldControlWriteForTest(hp *HostParking, marker []byte, hold time.Duration) (held <-chan struct{}, queued func() int) {
	hp.mu.Lock()
	sess := hp.sess
	hp.mu.Unlock()
	if sess == nil {
		panic("HoldControlWriteForTest: no capture")
	}
	cw := sess.ctrlWriter
	closed := make(chan struct{})
	sess.mu.Lock()
	sess.controlStream = &closeNotifyRWC{ReadWriteCloser: sess.controlStream, closed: closed}
	sess.mu.Unlock()
	h := &holdWriter{marker: marker, hold: hold, ended: sess.Done(), closed: closed, heldCh: make(chan struct{})}
	cw.mu.Lock()
	h.inner = cw.w
	cw.w = h
	cw.mu.Unlock()
	return h.heldCh, func() int {
		cw.mu.Lock()
		defer cw.mu.Unlock()
		return len(cw.queue)
	}
}

// SetBeforeResumeForTest runs fn after a replacement lane opened (its Hello
// read and its readers started) and before the proxy publishes it.
// SetBeforeShotWriteForTest runs fn after a shot was admitted, before its
// request is written to the lane.
func (p *RemoteProxy) SetBeforeShotWriteForTest(fn func()) { p.beforeShotWrite.Store(&fn) }

func (p *RemoteProxy) SetBeforeResumeForTest(fn func()) { p.beforeResume.Store(&fn) }

// CrashScrcpyForTest ends the running scrcpy-server the way a device-side
// encoder failure does: it logs line, its process dies, and both its sockets
// close while the device stays online.
func (f *FakeUpstreamForTest) CrashScrcpyForTest(t *testing.T, line string) {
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
	wc := inst.wrapperConn
	f.inner.mu.Unlock()
	if line != "" {
		_, _ = io.WriteString(wc, line+"\n")
		time.Sleep(50 * time.Millisecond) // the log line precedes the socket EOF
	}
	inst.stop()
}
