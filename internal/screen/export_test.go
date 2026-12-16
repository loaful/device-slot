package screen

import (
	"os"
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
