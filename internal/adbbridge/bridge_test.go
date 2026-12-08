package adbbridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
)

// fakeUpstreamADB is a minimal in-process smart-socket ADB server used to test
// HostBridge without invoking any adb binary or touching port 5037.
type fakeUpstreamADB struct {
	ln           net.Listener
	serial       string
	features     string
	mu           sync.Mutex
	reverses     map[uint16]string // devicePort -> localSpec ("localfilesystem:...")
	killFail     bool
	stickyRev    bool
	listFail     bool
	dropSecondOK bool
	onFeatures   func(conn net.Conn) bool
	onReverseAdd func(port uint16, localSpec string, conn net.Conn) bool
	onKillRev    func(port uint16, conn net.Conn) bool
	openServices []string
	onService    func(service string, conn net.Conn)
	wg           sync.WaitGroup
}

func startFakeUpstreamADB(t *testing.T, serial string) *fakeUpstreamADB {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeUpstreamADB{
		ln:       ln,
		serial:   serial,
		features: "shell_v2,cmd,stat_v2,ls_v2,fixed_push_mkdir,abb,abb_exec,sendrecv_v2,remount_shell,sendrecv_v2_zstd",
		reverses: map[uint16]string{},
	}
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			f.wg.Add(1)
			go func(conn net.Conn) {
				defer f.wg.Done()
				defer conn.Close()
				f.handleConn(conn)
			}(c)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		f.wg.Wait()
	})
	return f
}

func (f *fakeUpstreamADB) dialer() UpstreamDialer {
	addr := f.ln.Addr().String()
	return func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}
}

func (f *fakeUpstreamADB) handleConn(conn net.Conn) {
	selected := false
	for {
		req, err := adbproto.ReadMessage(conn)
		if err != nil {
			return
		}
		if !selected {
			switch req {
			case "host-serial:" + f.serial + ":features":
				f.mu.Lock()
				fn := f.onFeatures
				f.mu.Unlock()
				if fn != nil && fn(conn) {
					return
				}
				_ = adbproto.WriteOKAYData(conn, f.features)
				return
			case "host:tport:serial:" + f.serial:
				_ = adbproto.WriteOKAYTransport(conn, 1)
				selected = true
				continue
			default:
				_ = adbproto.WriteFAIL(conn, "unknown host req: "+req)
				return
			}
		}

		f.mu.Lock()
		f.openServices = append(f.openServices, req)
		handler := f.onService
		f.mu.Unlock()

		if strings.HasPrefix(req, "reverse:forward:norebind:") {
			rest := strings.TrimPrefix(req, "reverse:forward:norebind:")
			devSpec, localSpec, ok := strings.Cut(rest, ";")
			if !ok || !strings.HasPrefix(devSpec, "tcp:") {
				_ = adbproto.WriteFAIL(conn, "bad reverse spec")
				return
			}
			var port uint16
			if _, err := fmt.Sscanf(strings.TrimPrefix(devSpec, "tcp:"), "%d", &port); err != nil {
				_ = adbproto.WriteFAIL(conn, "bad reverse port")
				return
			}
			f.mu.Lock()
			_, exists := f.reverses[port]
			dropSecond := f.dropSecondOK
			onAdd := f.onReverseAdd
			if exists {
				f.mu.Unlock()
				_ = adbproto.WriteOKAY(conn)
				_ = adbproto.WriteFAIL(conn, "cannot rebind existing socket")
				return
			}
			f.reverses[port] = localSpec
			f.mu.Unlock()
			if onAdd != nil && onAdd(port, localSpec, conn) {
				return
			}
			_ = adbproto.WriteOKAY(conn)
			if dropSecond {
				return
			}
			_ = adbproto.WriteOKAY(conn)
			return
		}
		if strings.HasPrefix(req, "reverse:killforward:tcp:") {
			var port uint16
			_, _ = fmt.Sscanf(strings.TrimPrefix(req, "reverse:killforward:tcp:"), "%d", &port)
			f.mu.Lock()
			onKill := f.onKillRev
			f.mu.Unlock()
			if onKill != nil && onKill(port, conn) {
				return
			}
			f.mu.Lock()
			killFail := f.killFail
			sticky := f.stickyRev
			if !killFail && !sticky {
				delete(f.reverses, port)
			}
			f.mu.Unlock()
			_ = adbproto.WriteOKAY(conn)
			if killFail {
				_ = adbproto.WriteFAIL(conn, "device offline during killforward")
			} else {
				_ = adbproto.WriteOKAY(conn)
			}
			return
		}
		if req == "reverse:list-forward" {
			f.mu.Lock()
			listFail := f.listFail
			var b strings.Builder
			for p, loc := range f.reverses {
				fmt.Fprintf(&b, "UsbFfs tcp:%d %s\n", p, loc)
			}
			f.mu.Unlock()
			if listFail {
				_ = adbproto.WriteFAIL(conn, "device offline during list-forward")
				return
			}
			_ = adbproto.WriteOKAYData(conn, b.String())
			return
		}

		if handler != nil {
			handler(req, conn)
			return
		}
		_ = adbproto.WriteOKAY(conn)
		_, _ = io.Copy(conn, conn)
		return
	}
}

func (f *fakeUpstreamADB) reverseSockPath(port uint16) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	loc, ok := f.reverses[port]
	if !ok {
		return "", false
	}
	return strings.TrimPrefix(loc, "localfilesystem:"), true
}

func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "dsb-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestHostBridgeRefusesForbiddenServicesAndStaleFence(t *testing.T) {
	upstream := startFakeUpstreamADB(t, "FAKE01")
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	b, err := New(Config{
		Meta: LeaseMeta{
			LeaseID:   "sl-0001",
			Slot:      "FAKE01",
			Serial:    "FAKE01",
			Fence:     7,
			Profile:   adbproto.ProfileFull,
			ExpiresAt: now.Add(5 * time.Minute),
		},
		Policy:             adbproto.FullPolicy(),
		DialUpstream:       upstream.dialer(),
		RevSocketRoot:      shortTempDir(t),
		Now:                func() time.Time { return now },
		DisableExpiryTimer: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	ctx := context.Background()
	feats, err := b.DeviceFeatures(ctx)
	if err != nil {
		t.Fatalf("DeviceFeatures: %v", err)
	}
	for _, f := range feats {
		if f == "remount_shell" || f == "sendrecv_v2_zstd" {
			t.Fatalf("unexpected excluded feature %q in %v", f, feats)
		}
	}

	// HostBridge must refuse host:forward:*, host:killforward*, host:attach,
	// raw reverse:*, root:, remount:, etc. BEFORE dialing upstream.
	for _, svc := range []string{
		"host:forward:tcp:9000;tcp:8080",
		"host:killforward:tcp:9000",
		"host:killforward-all",
		"host:attach",
		"reverse:forward:tcp:8080;tcp:3000",
		"root:",
		"remount:",
		"reboot:",
		"usb:",
		"tcpip:5555",
		"sideload:123",
		"emu:kill",
		"localabstract:evil",
		"localfilesystem:/tmp/a",
		"localreserved:foo",
		"dev:/dev/null",
		"vsock:2:5555",
	} {
		_, err := b.OpenService(ctx, svc)
		sna, ok := adbproto.IsServiceNotAllowed(err)
		if !ok || sna.Service != svc {
			t.Errorf("OpenService(%q) = %v, want ServiceNotAllowedError(%q)", svc, err, svc)
		}
	}
	upstream.mu.Lock()
	if len(upstream.openServices) != 0 {
		t.Fatalf("forbidden services reached upstream ADB: %v", upstream.openServices)
	}
	upstream.mu.Unlock()

	// Stale fence must fail with fence_mismatch.
	if _, err := b.OpenServiceWithFence(ctx, 6, "shell:echo hi"); envelope.As(err).Code != envelope.CodeFenceMismatch {
		t.Fatalf("stale fence err = %v, want fence_mismatch", err)
	}
	if err := b.OpenReverseWithFence(ctx, 6, 8080, func(io.ReadWriteCloser) {}); envelope.As(err).Code != envelope.CodeFenceMismatch {
		t.Fatalf("stale reverse fence err = %v, want fence_mismatch", err)
	}
}

func TestHostBridgeBarrierStalledWriterDeliversZeroBytesAfterRevoke(t *testing.T) {
	// Use net.Pipe so writes are unbuffered and stall until the device reads.
	clientConn, serverConn := net.Pipe()
	defer serverConn.Close()

	var afterRevoke atomic.Bool
	var bytesAfterRevoke atomic.Int64
	var bytesBeforeRevoke atomic.Int64
	firstChunkRead := make(chan struct{})
	releaseReads := make(chan struct{})
	readerDone := make(chan struct{})

	go func() {
		defer close(readerDone)
		// Perform server-side tport + service handshake on pipe.
		req, err := adbproto.ReadMessage(serverConn)
		if err != nil || req != "host:tport:serial:FAKE01" {
			return
		}
		if err := adbproto.WriteOKAYTransport(serverConn, 1); err != nil {
			return
		}
		svc, err := adbproto.ReadMessage(serverConn)
		if err != nil || svc != "shell:cat" {
			return
		}
		if err := adbproto.WriteOKAY(serverConn); err != nil {
			return
		}

		// Read initial chunk so we know stream is live, then stall reads until
		// Revoke has been initiated and completed.
		buf := make([]byte, 16)
		n, err := serverConn.Read(buf)
		if err != nil {
			return
		}
		bytesBeforeRevoke.Add(int64(n))
		close(firstChunkRead)

		<-releaseReads
		// Drain anything left after revoke returned.
		for {
			n, err := serverConn.Read(buf)
			if n > 0 && afterRevoke.Load() {
				bytesAfterRevoke.Add(int64(n))
			}
			if err != nil {
				return
			}
		}
	}()

	var dialed atomic.Int32
	b, err := New(Config{
		Meta: LeaseMeta{
			LeaseID:   "sl-barrier",
			Slot:      "FAKE01",
			Serial:    "FAKE01",
			Fence:     1,
			Profile:   adbproto.ProfileFull,
			ExpiresAt: time.Now().Add(time.Minute),
		},
		Policy: adbproto.FullPolicy(),
		DialUpstream: func(context.Context) (net.Conn, error) {
			if dialed.Add(1) == 1 {
				return clientConn, nil
			}
			return nil, errors.New("unexpected second dial")
		},
		RevSocketRoot: shortTempDir(t),
	})
	if err != nil {
		t.Fatal(err)
	}

	stream, err := b.OpenService(context.Background(), "shell:cat")
	if err != nil {
		t.Fatalf("OpenService: %v", err)
	}

	if _, err := stream.Write([]byte("before-1")); err != nil {
		t.Fatalf("initial write: %v", err)
	}
	<-firstChunkRead

	// Launch a stalled writer that blocks inside Write while serverConn isn't reading.
	writerEntered := make(chan struct{})
	writerErrCh := make(chan error, 1)
	go func() {
		close(writerEntered)
		_, werr := stream.Write([]byte("stalled-after-revoke"))
		writerErrCh <- werr
	}()
	<-writerEntered
	time.Sleep(30 * time.Millisecond)

	// Revoke MUST unblock the stalled writer, join it, and acknowledge cleanly.
	if err := b.Revoke(envelope.CodePreempted); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	afterRevoke.Store(true)
	close(releaseReads)
	<-readerDone

	select {
	case werr := <-writerErrCh:
		if werr == nil {
			t.Fatalf("stalled writer unexpectedly succeeded after Revoke")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("stalled writer did not unblock on Revoke")
	}

	// Subsequent writes must also fail immediately with zero bytes delivered.
	if n, err := stream.Write([]byte("post-revoke")); err == nil || n != 0 {
		t.Fatalf("post-revoke Write = (%d, %v), want (0, error)", n, err)
	}
	if got := bytesAfterRevoke.Load(); got != 0 {
		t.Fatalf("delivered %d byte(s) after Revoke acknowledged, want 0", got)
	}
	if bytesBeforeRevoke.Load() != int64(len("before-1")) {
		t.Fatalf("bytesBeforeRevoke = %d, want %d", bytesBeforeRevoke.Load(), len("before-1"))
	}
}

func TestHostBridgeReverseUnixSocketAndCleanupPending(t *testing.T) {
	upstream := startFakeUpstreamADB(t, "FAKE01")
	revRoot := shortTempDir(t)

	var pendingSerial, pendingDetail string
	var confirmedSerial string
	b, err := New(Config{
		Meta: LeaseMeta{
			LeaseID:   "sl-rev1",
			Slot:      "FAKE01",
			Serial:    "FAKE01",
			Fence:     2,
			Profile:   adbproto.ProfileH5,
			ExpiresAt: time.Now().Add(time.Minute),
		},
		Policy:        adbproto.H5Policy(nil, false),
		DialUpstream:  upstream.dialer(),
		RevSocketRoot: revRoot,
		OnCleanupPending: func(serial, detail string) error {
			pendingSerial, pendingDetail = serial, detail
			return nil
		},
		OnCleanupConfirmed: func(serial string) error {
			confirmedSerial = serial
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Port < 1024 must be rejected.
	if err := b.OpenReverse(context.Background(), 80, func(io.ReadWriteCloser) {}); err == nil {
		t.Fatalf("expected port 80 rejected")
	}

	// Open valid reverse mapping on port 18080.
	accepted := make(chan io.ReadWriteCloser, 1)
	if err := b.OpenReverse(context.Background(), 18080, func(s io.ReadWriteCloser) {
		accepted <- s
		_, _ = io.Copy(s, s)
		_ = s.Close()
	}); err != nil {
		t.Fatalf("OpenReverse(18080): %v", err)
	}

	sockPath, ok := upstream.reverseSockPath(18080)
	if !ok {
		t.Fatalf("upstream did not record reverse mapping for 18080")
	}
	if !strings.HasPrefix(sockPath, revRoot) {
		t.Fatalf("reverse socket path %q outside host RevSocketRoot %q", sockPath, revRoot)
	}
	fi, err := os.Stat(sockPath)
	if err != nil {
		t.Fatalf("stat reverse sock: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("reverse sock perm = %#o, want 0600", fi.Mode().Perm())
	}

	// Simulate adbd dialing the host reverse unix socket and exchanging bytes both ways.
	devConn, err := net.Dial("unix", sockPath)
	if err != nil {
		t.Fatalf("dial host reverse unix socket: %v", err)
	}
	defer devConn.Close()
	if _, err := devConn.Write([]byte("ping-from-device")); err != nil {
		t.Fatalf("write reverse: %v", err)
	}
	got := make([]byte, len("ping-from-device"))
	if _, err := io.ReadFull(devConn, got); err != nil {
		t.Fatalf("read reverse echo: %v", err)
	}
	if string(got) != "ping-from-device" {
		t.Fatalf("reverse echo = %q", string(got))
	}
	<-accepted

	// Inject unconfirmable killforward failure (device unplugged / sticky rule)
	// and verify Revoke closes live streams, unlinks the unix socket, AND parks
	// the slot in cleanup_pending.
	upstream.mu.Lock()
	upstream.killFail = true
	upstream.mu.Unlock()

	err = b.Revoke(envelope.CodePreempted)
	if envelope.As(err).Code != envelope.CodeCleanupPending {
		t.Fatalf("Revoke with unconfirmable reverse cleanup = %v, want cleanup_pending", err)
	}
	if !b.CleanupPending() || pendingSerial != "FAKE01" || pendingDetail == "" {
		t.Fatalf("cleanup_pending state not recorded: pend=%v serial=%q detail=%q", b.CleanupPending(), pendingSerial, pendingDetail)
	}
	// Live reverse connection must close promptly.
	_ = devConn.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 8)
	if _, rerr := devConn.Read(buf); rerr == nil {
		t.Fatalf("expected live reverse stream to close on Revoke")
	}
	if _, serr := os.Stat(sockPath); !os.IsNotExist(serr) {
		t.Fatalf("reverse unix socket survived Revoke: %v", serr)
	}

	// VerifyReverseClean fails while stale mapping remains, then clears once clean.
	if err := b.VerifyReverseClean(context.Background()); envelope.As(err).Code != envelope.CodeCleanupPending {
		t.Fatalf("VerifyReverseClean while dirty = %v, want cleanup_pending", err)
	}
	upstream.mu.Lock()
	upstream.reverses = map[uint16]string{}
	upstream.mu.Unlock()
	if err := b.VerifyReverseClean(context.Background()); err != nil {
		t.Fatalf("VerifyReverseClean once clean failed: %v", err)
	}
	if b.CleanupPending() || confirmedSerial != "FAKE01" {
		t.Fatalf("cleanup_pending not cleared after VerifyReverseClean")
	}
}

func TestHostBridgeReverseMax16AndCleanRevoke(t *testing.T) {
	upstream := startFakeUpstreamADB(t, "FAKE01")
	b, err := New(Config{
		Meta: LeaseMeta{
			LeaseID:   "sl-rev16",
			Slot:      "FAKE01",
			Serial:    "FAKE01",
			Fence:     3,
			Profile:   adbproto.ProfileH5,
			ExpiresAt: time.Now().Add(time.Minute),
		},
		Policy:        adbproto.H5Policy(nil, false),
		DialUpstream:  upstream.dialer(),
		RevSocketRoot: shortTempDir(t),
	})
	if err != nil {
		t.Fatal(err)
	}

	for i := 0; i < adbproto.MaxReverseMappingsPerLease; i++ {
		port := uint16(20000 + i)
		if err := b.OpenReverse(context.Background(), port, func(s io.ReadWriteCloser) { _ = s.Close() }); err != nil {
			t.Fatalf("OpenReverse(%d) #%d failed: %v", port, i+1, err)
		}
	}
	// 17th mapping must be refused.
	if err := b.OpenReverse(context.Background(), 20100, func(s io.ReadWriteCloser) { _ = s.Close() }); err == nil {
		t.Fatalf("17th reverse mapping unexpectedly succeeded")
	}
	ports, err := b.ListReverse(context.Background())
	if err != nil || len(ports) != adbproto.MaxReverseMappingsPerLease {
		t.Fatalf("ListReverse = (%v, %v)", ports, err)
	}

	// Clean revocation removes all 16 mappings and confirms clean list-forward.
	if err := b.Revoke(envelope.CodeLeaseExpired); err != nil {
		t.Fatalf("clean Revoke failed: %v", err)
	}
	if b.CleanupPending() {
		t.Fatalf("unexpected cleanup_pending after clean Revoke")
	}
	upstream.mu.Lock()
	left := len(upstream.reverses)
	upstream.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d reverse mapping(s) left on upstream after Revoke", left)
	}
	// Host reverse lease dir removed.
	if _, err := os.Stat(filepath.Join(b.cfg.RevSocketRoot, "sl-rev16")); !os.IsNotExist(err) {
		t.Fatalf("reverse socket lease dir still exists after Revoke: %v", err)
	}
}

type fakeDevToolsInspector struct {
	sockets []string
	pkgs    map[int]string
}

func (f fakeDevToolsInspector) ListRawSockets(context.Context) ([]string, error) {
	return f.sockets, nil
}

func (f fakeDevToolsInspector) PackageForPID(_ context.Context, pid int) (string, error) {
	if pkg, ok := f.pkgs[pid]; ok {
		return pkg, nil
	}
	return "", fmt.Errorf("pid %d not found", pid)
}

func TestHostBridgeH5EnrolledDevToolsAuthorization(t *testing.T) {
	upstream := startFakeUpstreamADB(t, "FAKE01")
	upstream.onService = func(svc string, conn net.Conn) {
		_ = adbproto.WriteOKAY(conn)
		_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\n\r\n" + svc))
	}

	insp := fakeDevToolsInspector{
		sockets: []string{
			"webview_devtools_remote_1111",
			"webview_devtools_remote_2222",
			"chrome_devtools_remote",
		},
		pkgs: map[int]string{
			1111: "com.example.app",
			2222: "com.other.app",
		},
	}

	b, err := New(Config{
		Meta: LeaseMeta{
			LeaseID:          "sl-h5dt",
			Slot:             "FAKE01",
			Serial:           "FAKE01",
			Fence:            4,
			Profile:          adbproto.ProfileH5,
			ExpiresAt:        time.Now().Add(time.Minute),
			EnrolledPackages: []string{"com.example.app"},
		},
		Policy:            adbproto.H5Policy(nil, false),
		DialUpstream:      upstream.dialer(),
		RevSocketRoot:     shortTempDir(t),
		DevToolsInspector: insp,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	targets, err := b.ListDevToolsTargets(context.Background())
	if err != nil {
		t.Fatalf("ListDevToolsTargets: %v", err)
	}
	if len(targets) != 1 || targets[0].PID != 1111 || targets[0].Package != "com.example.app" {
		t.Fatalf("unexpected h5 authorized targets: %+v", targets)
	}

	// Enrolled pid 1111 opens cleanly.
	s, err := b.OpenService(context.Background(), "localabstract:webview_devtools_remote_1111")
	if err != nil {
		t.Fatalf("enrolled webview failed: %v", err)
	}
	data, _ := io.ReadAll(s)
	_ = s.Close()
	if !bytes.Contains(data, []byte("webview_devtools_remote_1111")) {
		t.Fatalf("unexpected webview response: %q", string(data))
	}

	// Non-enrolled pid 2222 and chrome_devtools_remote are refused.
	for _, svc := range []string{"localabstract:webview_devtools_remote_2222", "localabstract:chrome_devtools_remote"} {
		_, err := b.OpenService(context.Background(), svc)
		sna, ok := adbproto.IsServiceNotAllowed(err)
		if !ok || sna.Service != svc {
			t.Errorf("h5 OpenService(%q) = %v, want ServiceNotAllowedError", svc, err)
		}
	}
}

func TestHostBridgeExpiryTimerClosesStreams(t *testing.T) {
	upstream := startFakeUpstreamADB(t, "FAKE01")
	b, err := New(Config{
		Meta: LeaseMeta{
			LeaseID:   "sl-exp",
			Slot:      "FAKE01",
			Serial:    "FAKE01",
			Fence:     5,
			Profile:   adbproto.ProfileFull,
			ExpiresAt: time.Now().Add(150 * time.Millisecond),
		},
		Policy:        adbproto.FullPolicy(),
		DialUpstream:  upstream.dialer(),
		RevSocketRoot: shortTempDir(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := b.OpenService(context.Background(), "shell:cat")
	if err != nil {
		t.Fatalf("OpenService: %v", err)
	}
	defer s.Close()

	select {
	case <-b.Done():
	case <-time.After(2 * time.Second):
		t.Fatalf("HostBridge expiry timer did not fire")
	}
	if _, err := s.Write([]byte("late")); err == nil {
		t.Fatalf("write succeeded after expiry")
	}
	if _, err := b.OpenService(context.Background(), "shell:echo hi"); envelope.As(err).Code != envelope.CodeLeaseExpired {
		t.Fatalf("OpenService after expiry = %v, want lease_expired", err)
	}
}

func TestLostReverseAckReconcilesOrParksAndPreservesForeignNorebind(t *testing.T) {
	t.Run("lost_ack_reconciles_host_owned_rule", func(t *testing.T) {
		upstream := startFakeUpstreamADB(t, "FAKE01")
		upstream.mu.Lock()
		upstream.dropSecondOK = true
		upstream.mu.Unlock()

		b, err := New(Config{
			Meta: LeaseMeta{
				LeaseID:   "sl-lost1",
				Slot:      "FAKE01",
				Serial:    "FAKE01",
				Fence:     1,
				Profile:   adbproto.ProfileH5,
				ExpiresAt: time.Now().Add(time.Minute),
			},
			Policy:        adbproto.H5Policy(nil, false),
			DialUpstream:  upstream.dialer(),
			RevSocketRoot: shortTempDir(t),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()

		if err := b.OpenReverse(context.Background(), 18080, func(s io.ReadWriteCloser) { _ = s.Close() }); err == nil {
			t.Fatalf("expected OpenReverse error on dropped second OKAY")
		}
		// Reconciliation must have found our exact socket rule and removed it cleanly.
		if _, exists := upstream.reverseSockPath(18080); exists {
			t.Fatalf("device rule for 18080 survived ambiguous ACK reconciliation")
		}
		if b.CleanupPending() {
			t.Fatalf("unexpected cleanup_pending when reconciliation confirmed removal")
		}
	})

	t.Run("lost_ack_unconfirmable_parks_cleanup_pending", func(t *testing.T) {
		upstream := startFakeUpstreamADB(t, "FAKE01")
		upstream.mu.Lock()
		upstream.dropSecondOK = true
		upstream.killFail = true
		upstream.mu.Unlock()

		var parked bool
		b, err := New(Config{
			Meta: LeaseMeta{
				LeaseID:   "sl-lost2",
				Slot:      "FAKE01",
				Serial:    "FAKE01",
				Fence:     2,
				Profile:   adbproto.ProfileH5,
				ExpiresAt: time.Now().Add(time.Minute),
			},
			Policy:        adbproto.H5Policy(nil, false),
			DialUpstream:  upstream.dialer(),
			RevSocketRoot: shortTempDir(t),
			OnCleanupPending: func(serial, detail string) error {
				parked = true
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		err = b.OpenReverse(context.Background(), 18080, func(s io.ReadWriteCloser) { _ = s.Close() })
		if envelope.As(err).Code != envelope.CodeCleanupPending {
			t.Fatalf("OpenReverse on unconfirmable lost ACK = %v, want cleanup_pending", err)
		}
		if !parked || !b.CleanupPending() {
			t.Fatalf("slot was not parked as cleanup_pending")
		}
		if revErr := b.Revoke(envelope.CodePreempted); envelope.As(revErr).Code != envelope.CodeCleanupPending {
			t.Fatalf("Revoke = %v, want cleanup_pending surfaced", revErr)
		}
	})

	t.Run("norebind_rejection_preserves_existing_device_rule", func(t *testing.T) {
		upstream := startFakeUpstreamADB(t, "FAKE01")
		upstream.mu.Lock()
		upstream.reverses[18080] = "tcp:9999"
		upstream.mu.Unlock()

		b, err := New(Config{
			Meta: LeaseMeta{
				LeaseID:   "sl-norebind",
				Slot:      "FAKE01",
				Serial:    "FAKE01",
				Fence:     3,
				Profile:   adbproto.ProfileH5,
				ExpiresAt: time.Now().Add(time.Minute),
			},
			Policy:        adbproto.H5Policy(nil, false),
			DialUpstream:  upstream.dialer(),
			RevSocketRoot: shortTempDir(t),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()

		if err := b.OpenReverse(context.Background(), 18080, func(s io.ReadWriteCloser) { _ = s.Close() }); err == nil {
			t.Fatalf("expected norebind rejection")
		}
		upstream.mu.Lock()
		got := upstream.reverses[18080]
		upstream.mu.Unlock()
		if got != "tcp:9999" {
			t.Fatalf("pre-existing device rule was modified/deleted: got %q, want tcp:9999", got)
		}
		if b.CleanupPending() {
			t.Fatalf("unexpected cleanup_pending on explicit norebind rejection")
		}
	})

	t.Run("lost_ack_with_space_in_host_socket_path_reconciles_and_removes", func(t *testing.T) {
		upstream := startFakeUpstreamADB(t, "FAKE01")
		upstream.mu.Lock()
		upstream.dropSecondOK = true
		upstream.mu.Unlock()

		base := shortTempDir(t)
		spacedRoot := filepath.Join(base, "host state")
		if err := os.MkdirAll(spacedRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		b, err := New(Config{
			Meta: LeaseMeta{
				LeaseID:   "sl-sp1",
				Slot:      "FAKE01",
				Serial:    "FAKE01",
				Fence:     4,
				Profile:   adbproto.ProfileH5,
				ExpiresAt: time.Now().Add(time.Minute),
			},
			Policy:        adbproto.H5Policy(nil, false),
			DialUpstream:  upstream.dialer(),
			RevSocketRoot: spacedRoot,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()

		if err := b.OpenReverse(context.Background(), 18080, func(s io.ReadWriteCloser) { _ = s.Close() }); err == nil {
			t.Fatalf("expected OpenReverse error on lost ACK")
		}
		if got, exists := upstream.reverseSockPath(18080); exists {
			t.Fatalf("spaced-path device rule %q survived reconciliation!", got)
		}
		if b.CleanupPending() {
			t.Fatalf("unexpected cleanup_pending after clean spaced-path reconciliation")
		}
	})
}

func TestRevokeJoinsInFlightCloseReverseAndSurfacesEarlierCleanupPending(t *testing.T) {
	upstream := startFakeUpstreamADB(t, "FAKE01")
	killEntered := make(chan struct{})
	releaseKill := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseKill) }) }
	t.Cleanup(release)
	upstream.mu.Lock()
	upstream.onKillRev = func(port uint16, conn net.Conn) bool {
		close(killEntered)
		<-releaseKill
		return false // fall through to standard deletion + OKAYOKAY
	}
	upstream.mu.Unlock()

	b, err := New(Config{
		Meta: LeaseMeta{
			LeaseID:   "sl-joinclose",
			Slot:      "FAKE01",
			Serial:    "FAKE01",
			Fence:     1,
			Profile:   adbproto.ProfileH5,
			ExpiresAt: time.Now().Add(time.Minute),
		},
		Policy:        adbproto.H5Policy(nil, false),
		DialUpstream:  upstream.dialer(),
		RevSocketRoot: shortTempDir(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.OpenReverse(context.Background(), 18080, func(s io.ReadWriteCloser) { _ = s.Close() }); err != nil {
		t.Fatalf("OpenReverse: %v", err)
	}

	closeErrCh := make(chan error, 1)
	go func() {
		closeErrCh <- b.CloseReverse(context.Background(), 18080)
	}()
	<-killEntered

	revokeDone := make(chan error, 1)
	go func() {
		revokeDone <- b.Revoke(envelope.CodePreempted)
	}()

	// Revoke MUST stay blocked while CloseReverse's killforward is still in progress.
	select {
	case rerr := <-revokeDone:
		t.Fatalf("Revoke returned %v while CloseReverse killforward was still in flight!", rerr)
	case <-time.After(80 * time.Millisecond):
	}

	// Release killforward and verify both finish cleanly with mapping gone.
	release()
	if cerr := <-closeErrCh; cerr != nil {
		t.Fatalf("CloseReverse: %v", cerr)
	}
	if rerr := <-revokeDone; rerr != nil {
		t.Fatalf("Revoke: %v", rerr)
	}
	if _, exists := upstream.reverseSockPath(18080); exists {
		t.Fatalf("mapping 18080 still present after Revoke joined CloseReverse")
	}

	// Also verify an EARLIER failed CloseReverse causes subsequent Revoke to surface cleanup_pending.
	upstream2 := startFakeUpstreamADB(t, "FAKE02")
	b2, err := New(Config{
		Meta: LeaseMeta{
			LeaseID:   "sl-prevfail",
			Slot:      "FAKE02",
			Serial:    "FAKE02",
			Fence:     2,
			Profile:   adbproto.ProfileH5,
			ExpiresAt: time.Now().Add(time.Minute),
		},
		Policy:        adbproto.H5Policy(nil, false),
		DialUpstream:  upstream2.dialer(),
		RevSocketRoot: shortTempDir(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := b2.OpenReverse(context.Background(), 18081, func(s io.ReadWriteCloser) { _ = s.Close() }); err != nil {
		t.Fatalf("OpenReverse b2: %v", err)
	}
	upstream2.mu.Lock()
	upstream2.killFail = true
	upstream2.mu.Unlock()
	if err := b2.CloseReverse(context.Background(), 18081); envelope.As(err).Code != envelope.CodeCleanupPending {
		t.Fatalf("CloseReverse err = %v, want cleanup_pending", err)
	}
	if err := b2.Revoke(envelope.CodePreempted); envelope.As(err).Code != envelope.CodeCleanupPending {
		t.Fatalf("Revoke after earlier failed CloseReverse = %v, want cleanup_pending", err)
	}
}

func TestConcurrentSamePortOpenReverseDoesNotUnlinkWinningSocket(t *testing.T) {
	upstream := startFakeUpstreamADB(t, "FAKE01")
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	t.Cleanup(release)
	var calls atomic.Int32
	upstream.mu.Lock()
	upstream.onReverseAdd = func(port uint16, localSpec string, conn net.Conn) bool {
		if calls.Add(1) == 1 {
			close(firstEntered)
			<-releaseFirst
		}
		return false
	}
	upstream.mu.Unlock()

	b, err := New(Config{
		Meta: LeaseMeta{
			LeaseID:   "sl-race",
			Slot:      "FAKE01",
			Serial:    "FAKE01",
			Fence:     1,
			Profile:   adbproto.ProfileH5,
			ExpiresAt: time.Now().Add(time.Minute),
		},
		Policy:        adbproto.H5Policy(nil, false),
		DialUpstream:  upstream.dialer(),
		RevSocketRoot: shortTempDir(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	firstErrCh := make(chan error, 1)
	go func() {
		firstErrCh <- b.OpenReverse(context.Background(), 18080, func(s io.ReadWriteCloser) { _ = s.Close() })
	}()
	<-firstEntered

	// Second concurrent OpenReverse for the same port must fail immediately
	// with conflict WITHOUT touching or unlinking the first listener's socket.
	secondErr := b.OpenReverse(context.Background(), 18080, func(s io.ReadWriteCloser) { _ = s.Close() })
	if envelope.As(secondErr).Code != envelope.CodeAlreadyLeased {
		t.Fatalf("second concurrent OpenReverse = %v, want already_leased", secondErr)
	}

	release()
	if err := <-firstErrCh; err != nil {
		t.Fatalf("first OpenReverse failed: %v", err)
	}
	sockPath, ok := upstream.reverseSockPath(18080)
	if !ok {
		t.Fatalf("winning reverse mapping missing")
	}
	if _, err := os.Stat(sockPath); err != nil {
		t.Fatalf("winning socket was unlinked or missing: %v", err)
	}
}

func TestRevokeCancelsStalledUpstreamControlHandshakes(t *testing.T) {
	upstream := startFakeUpstreamADB(t, "FAKE01")
	featEntered := make(chan struct{})
	releaseFeat := make(chan struct{})
	upstream.mu.Lock()
	upstream.onFeatures = func(conn net.Conn) bool {
		close(featEntered)
		<-releaseFeat
		return true
	}
	upstream.mu.Unlock()
	defer close(releaseFeat)

	b, err := New(Config{
		Meta: LeaseMeta{
			LeaseID:   "sl-cancel",
			Slot:      "FAKE01",
			Serial:    "FAKE01",
			Fence:     1,
			Profile:   adbproto.ProfileFull,
			ExpiresAt: time.Now().Add(time.Minute),
		},
		Policy:        adbproto.FullPolicy(),
		DialUpstream:  upstream.dialer(),
		RevSocketRoot: shortTempDir(t),
	})
	if err != nil {
		t.Fatal(err)
	}

	featCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	featErrCh := make(chan error, 1)
	go func() {
		_, ferr := b.DeviceFeatures(featCtx)
		featErrCh <- ferr
	}()
	<-featEntered

	start := time.Now()
	if err := b.Revoke(envelope.CodePreempted); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Revoke blocked %s on stalled feature query", elapsed)
	}
	select {
	case ferr := <-featErrCh:
		if ferr == nil {
			t.Fatalf("stalled DeviceFeatures unexpectedly succeeded after Revoke")
		}
	case <-time.After(time.Second):
		t.Fatalf("stalled DeviceFeatures did not unblock after Revoke")
	}
}

func TestRevokeBoundsEarlierStalledReverseCleanup(t *testing.T) {
	upstream := startFakeUpstreamADB(t, "FAKE01")
	killEntered := make(chan struct{})
	releaseKill := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseKill) }) }
	t.Cleanup(release)

	upstream.mu.Lock()
	upstream.onKillRev = func(port uint16, conn net.Conn) bool {
		close(killEntered)
		<-releaseKill
		return true
	}
	upstream.mu.Unlock()

	b, err := New(Config{
		Meta: LeaseMeta{
			LeaseID:   "sl-bound",
			Slot:      "FAKE01",
			Serial:    "FAKE01",
			Fence:     1,
			Profile:   adbproto.ProfileH5,
			ExpiresAt: time.Now().Add(time.Minute),
		},
		Policy:                adbproto.H5Policy(nil, false),
		DialUpstream:          upstream.dialer(),
		RevSocketRoot:         shortTempDir(t),
		ReverseCleanupTimeout: 60 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.OpenReverse(context.Background(), 18080, func(s io.ReadWriteCloser) { _ = s.Close() }); err != nil {
		t.Fatalf("OpenReverse: %v", err)
	}

	// Caller gives CloseReverse a 30s deadline; HostBridge must still cap it at
	// ReverseCleanupTimeout (60ms) so joining Revoke does not hang for 30s (S4).
	callerCtx, callerCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer callerCancel()
	closeErrCh := make(chan error, 1)
	go func() {
		closeErrCh <- b.CloseReverse(callerCtx, 18080)
	}()
	<-killEntered

	start := time.Now()
	revErr := b.Revoke(envelope.CodePreempted)
	elapsed := time.Since(start)
	if elapsed > time.Second {
		t.Fatalf("Revoke waited %s (expected bounded by ReverseCleanupTimeout=60ms)", elapsed)
	}
	if envelope.As(revErr).Code != envelope.CodeCleanupPending {
		t.Fatalf("Revoke err = %v, want cleanup_pending", revErr)
	}
	if !b.CleanupPending() {
		t.Fatalf("expected CleanupPending=true after timed-out killforward")
	}
	select {
	case cerr := <-closeErrCh:
		if envelope.As(cerr).Code != envelope.CodeCleanupPending {
			t.Fatalf("CloseReverse err = %v, want cleanup_pending", cerr)
		}
	case <-time.After(time.Second):
		t.Fatalf("CloseReverse did not return after ReverseCleanupTimeout")
	}
}

func TestRevokeRetiresReverseJournalAndSurfacesJournalErrors(t *testing.T) {
	t.Run("CleanRevokeCallsOnAfterReverseCleanForAllActiveTargets", func(t *testing.T) {
		upstream := startFakeUpstreamADB(t, "FAKE01")
		var mu sync.Mutex
		retired := map[uint16]int{}
		b, err := New(Config{
			Meta: LeaseMeta{
				LeaseID:   "sl-rev-retire",
				Slot:      "FAKE01",
				Serial:    "FAKE01",
				Fence:     7,
				Profile:   adbproto.ProfileH5,
				ExpiresAt: time.Now().Add(time.Minute),
			},
			Policy:        adbproto.H5Policy(nil, false),
			DialUpstream:  upstream.dialer(),
			RevSocketRoot: shortTempDir(t),
			OnAfterReverseClean: func(serial, leaseID string, fence uint64, devicePort uint16) error {
				mu.Lock()
				retired[devicePort]++
				mu.Unlock()
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, port := range []uint16{18101, 18102} {
			if err := b.OpenReverse(context.Background(), port, func(s io.ReadWriteCloser) { _ = s.Close() }); err != nil {
				t.Fatalf("OpenReverse %d: %v", port, err)
			}
		}
		if err := b.Revoke(envelope.CodeSuperseded); err != nil {
			t.Fatalf("Revoke: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		for _, port := range []uint16{18101, 18102} {
			if retired[port] != 1 {
				t.Fatalf("expected OnAfterReverseClean count=1 for port %d, got %d", port, retired[port])
			}
		}
	})

	t.Run("JournalUpdateFailureDuringRevokeParksCleanupPending", func(t *testing.T) {
		upstream := startFakeUpstreamADB(t, "FAKE01")
		var parkedDetail string
		b, err := New(Config{
			Meta: LeaseMeta{
				LeaseID:   "sl-rev-jfail",
				Slot:      "FAKE01",
				Serial:    "FAKE01",
				Fence:     8,
				Profile:   adbproto.ProfileH5,
				ExpiresAt: time.Now().Add(time.Minute),
			},
			Policy:        adbproto.H5Policy(nil, false),
			DialUpstream:  upstream.dialer(),
			RevSocketRoot: shortTempDir(t),
			OnAfterReverseClean: func(serial, leaseID string, fence uint64, devicePort uint16) error {
				return envelope.New(envelope.CodeInternal, "simulated journal write failure on tcp:%d", devicePort)
			},
			OnCleanupPending: func(serial, detail string) error {
				parkedDetail = detail
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := b.OpenReverse(context.Background(), 18103, func(s io.ReadWriteCloser) { _ = s.Close() }); err != nil {
			t.Fatalf("OpenReverse: %v", err)
		}
		revErr := b.Revoke(envelope.CodeSuperseded)
		if envelope.As(revErr).Code != envelope.CodeCleanupPending {
			t.Fatalf("Revoke with journal retirement failure expected cleanup_pending, got %v", revErr)
		}
		if !b.CleanupPending() || !strings.Contains(parkedDetail, "retire reverse journal tcp:18103") {
			t.Fatalf("expected CleanupPending=true with journal detail, got pending=%v detail=%q", b.CleanupPending(), parkedDetail)
		}
	})
}

func TestOpenScrcpySocketHostInternalAndBarrierHook(t *testing.T) {
	upstream := startFakeUpstreamADB(t, "FAKE01")
	upstream.mu.Lock()
	upstream.onService = func(service string, conn net.Conn) {
		if service == "localabstract:scrcpy_0123abcd" {
			_ = adbproto.WriteOKAY(conn)
			_, _ = conn.Write([]byte{0})
			_, _ = io.Copy(io.Discard, conn)
			return
		}
		_ = adbproto.WriteFAIL(conn, "unexpected service: "+service)
	}
	upstream.mu.Unlock()

	b, err := New(Config{
		Meta: LeaseMeta{
			LeaseID:   "sl-scrcpy1",
			Slot:      "FAKE01",
			Serial:    "FAKE01",
			Fence:     1,
			Profile:   adbproto.ProfileFull,
			ExpiresAt: time.Now().Add(time.Minute),
		},
		Policy:        adbproto.FullPolicy(),
		DialUpstream:  upstream.dialer(),
		RevSocketRoot: shortTempDir(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	// Caller-facing OpenService MUST still refuse localabstract:scrcpy_*.
	if c, err := b.OpenService(context.Background(), "localabstract:scrcpy_0123abcd"); err == nil {
		_ = c.Close()
		t.Fatalf("caller OpenService unexpectedly allowed localabstract:scrcpy_0123abcd")
	}

	// Host-internal typed OpenScrcpySocket opens it under fence & barrier.
	s, err := b.OpenScrcpySocket(context.Background(), 0x0123abcd)
	if err != nil {
		t.Fatalf("OpenScrcpySocket failed: %v", err)
	}
	var dummy [1]byte
	if _, err := io.ReadFull(s, dummy[:]); err != nil || dummy[0] != 0 {
		t.Fatalf("read dummy byte = (%x, %v), want (00, nil)", dummy[0], err)
	}

	hookRan := false
	b.RegisterBarrierHook(func() { hookRan = true })
	if err := b.Revoke(envelope.CodePreempted); err != nil {
		t.Fatalf("Revoke failed: %v", err)
	}
	if !hookRan {
		t.Fatalf("expected RegisterBarrierHook callback to run synchronously inside Revoke")
	}
	if _, err := s.Write([]byte("after-revoke")); err == nil {
		t.Fatalf("expected write to scrcpy stream after Revoke to fail")
	}
}
