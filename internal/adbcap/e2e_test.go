package adbcap_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbcap"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/leaseconn"
	"github.com/loaful/device-slot/internal/leaseconn/leasetest"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

func shortTmpDir(t *testing.T, prefix string) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatalf("mkdtemp /tmp/%s: %v", prefix, err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

func requireRealADB(t *testing.T) string {
	t.Helper()
	home, _ := os.UserHomeDir()
	path, err := (adb.Runner{}).FindBinary(os.Getenv, home)
	if err != nil {
		t.Fatalf("stock adb binary required for TunnelE2E: %v", err)
	}
	return path
}

func runStockADB(t *testing.T, adbBin, sockEnv, serial string, timeout time.Duration, args ...string) (int, string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, adbBin, args...)
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		"ADB_SERVER_SOCKET=" + sockEnv,
	}
	if serial != "" {
		env = append(env, "ANDROID_SERIAL="+serial)
	}
	cmd.Env = env
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatalf("adb %v timed out (stdout=%q stderr=%q)", args, outBuf.String(), errBuf.String())
	}
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			t.Fatalf("exec adb %v: %v", args, err)
		}
	}
	return code, outBuf.String(), errBuf.String()
}

// fakeUpstreamADB mimics an upstream host ADB server for one physical Android device.
type fakeUpstreamADB struct {
	ln     net.Listener
	serial string

	mu                  sync.Mutex
	reverses            map[uint16]string
	holdReverseReply    chan struct{} // when non-nil, reverse:forward blocks after installing until closed
	reverseInstalled    chan uint16   // notified when reverse:forward installs a port
	failReverseKillPort uint16        // when non-zero, killforward for this port fails to exercise cleanup_pending
	streamBytes         bytes.Buffer
	afterRevoke         atomic.Bool
	bytesAfterRev       atomic.Int64
	installCount        atomic.Int64
	lastInstall         struct {
		bytes int64
		hash  string
	}
}

func startFakeUpstreamADB(t *testing.T, serial string) *fakeUpstreamADB {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake upstream adb: %v", err)
	}
	f := &fakeUpstreamADB{
		ln:       ln,
		serial:   serial,
		reverses: map[uint16]string{},
	}
	go f.serve()
	t.Cleanup(func() { _ = ln.Close() })
	return f
}

func (f *fakeUpstreamADB) dialer() adbbridge.UpstreamDialer {
	addr := f.ln.Addr().String()
	return func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}
}

func (f *fakeUpstreamADB) serve() {
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		go f.handle(c)
	}
}

func (f *fakeUpstreamADB) handle(c net.Conn) {
	defer c.Close()
	selected := false
	for {
		req, err := adbproto.ReadMessage(c)
		if err != nil {
			return
		}
		if !selected {
			switch {
			case req == "host-serial:"+f.serial+":features":
				_ = adbproto.WriteOKAYData(c, strings.Join(adbproto.SupportedFeatures, ","))
				return
			case req == "host:tport:serial:"+f.serial:
				_ = adbproto.WriteOKAYTransport(c, 1)
				selected = true
				continue
			default:
				_ = adbproto.WriteFAIL(c, "unsupported host req: "+req)
				return
			}
		}

		// Stage 2 device service
		switch {
		case strings.HasPrefix(req, "shell:") || strings.HasPrefix(req, "shell,"):
			cmd := req
			if idx := strings.IndexByte(req, ':'); idx >= 0 {
				cmd = req[idx+1:]
			}
			_ = adbproto.WriteOKAY(c)
			if cmd == "sink" {
				// Streaming sink for barrier/replay tests: records every byte received.
				buf := make([]byte, 4096)
				for {
					n, rerr := c.Read(buf)
					if n > 0 {
						if f.afterRevoke.Load() {
							f.bytesAfterRev.Add(int64(n))
						}
						f.mu.Lock()
						f.streamBytes.Write(buf[:n])
						f.mu.Unlock()
					}
					if rerr != nil {
						return
					}
				}
			}
			if cmd == "hash-eof" {
				// True half-close oracle (S1-08): reads strictly until client
				// CloseWrite/EOF with NO size prefix, then replies with SHA-256.
				h := sha256.New()
				n, _ := io.Copy(h, c)
				_, _ = fmt.Fprintf(c, "EOF:%d:%s\n", n, hex.EncodeToString(h.Sum(nil)))
				return
			}
			reply := "OK:" + cmd + "\n"
			if strings.Contains(cmd, "SECRET_SENTINEL_CMD_94821") {
				reply = "SECRET_SENTINEL_REPLY_73619\n"
			}
			if strings.HasPrefix(req, "shell,v2") {
				var pkt bytes.Buffer
				pkt.WriteByte(1)
				var l4 [4]byte
				l4[0] = byte(len(reply))
				l4[1] = byte(len(reply) >> 8)
				l4[2] = byte(len(reply) >> 16)
				l4[3] = byte(len(reply) >> 24)
				pkt.Write(l4[:])
				pkt.WriteString(reply)
				pkt.Write([]byte{3, 1, 0, 0, 0, 0})
				_, _ = c.Write(pkt.Bytes())
			} else {
				_, _ = c.Write([]byte(reply))
			}
			return

		case strings.HasPrefix(req, "abb_exec:settings\x00"):
			_ = adbproto.WriteOKAY(c)
			_, _ = c.Write([]byte("0\n"))
			return

		case strings.HasPrefix(req, "abb_exec:package\x00install\x00"):
			_ = adbproto.WriteOKAY(c)
			args := strings.Split(strings.TrimPrefix(req, "abb_exec:"), "\x00")
			size := int64(-1)
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "-S" {
					_, _ = fmt.Sscanf(args[i+1], "%d", &size)
					break
				}
			}
			h := sha256.New()
			var n int64
			if size >= 0 {
				n, _ = io.CopyN(h, c, size)
			} else {
				n, _ = io.Copy(h, c)
			}
			f.mu.Lock()
			f.lastInstall.bytes = n
			f.lastInstall.hash = hex.EncodeToString(h.Sum(nil))
			f.mu.Unlock()
			f.installCount.Add(1)
			_, _ = c.Write([]byte("Success\n"))
			return

		case req == "tcp:7777":
			_ = adbproto.WriteOKAY(c)
			_, _ = c.Write([]byte("DEVICE-TCP-7777-OK"))
			return

		case req == "localabstract:webview_devtools_remote_4321":
			_ = adbproto.WriteOKAY(c)
			buf := make([]byte, 1024)
			_, _ = c.Read(buf)
			body := `{"Browser":"WebView/129","Protocol-Version":"1.3"}`
			resp := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
			_, _ = c.Write([]byte(resp))
			return

		case strings.HasPrefix(req, "reverse:forward:norebind:"):
			spec := strings.TrimPrefix(req, "reverse:forward:norebind:")
			devPart, sockPart, ok := strings.Cut(spec, ";")
			if !ok || !strings.HasPrefix(devPart, "tcp:") || !strings.HasPrefix(sockPart, "localfilesystem:") {
				_ = adbproto.WriteFAIL(c, "bad reverse spec")
				return
			}
			var port uint16
			_, _ = fmt.Sscanf(strings.TrimPrefix(devPart, "tcp:"), "%d", &port)
			sockPath := strings.TrimPrefix(sockPart, "localfilesystem:")
			f.mu.Lock()
			if _, exists := f.reverses[port]; exists {
				f.mu.Unlock()
				_ = adbproto.WriteFAIL(c, "cannot rebind existing socket")
				return
			}
			f.reverses[port] = sockPath
			holdCh := f.holdReverseReply
			instCh := f.reverseInstalled
			f.mu.Unlock()
			if instCh != nil {
				select {
				case instCh <- port:
				default:
				}
			}
			if holdCh != nil {
				<-holdCh
			}
			_ = adbproto.WriteOKAY(c)
			_ = adbproto.WriteOKAY(c)
			return

		case strings.HasPrefix(req, "reverse:killforward:tcp:"):
			var port uint16
			_, _ = fmt.Sscanf(strings.TrimPrefix(req, "reverse:killforward:tcp:"), "%d", &port)
			f.mu.Lock()
			failPort := f.failReverseKillPort
			if failPort != port {
				delete(f.reverses, port)
			}
			f.mu.Unlock()
			if failPort == port {
				_ = adbproto.WriteFAIL(c, "simulated killforward failure")
				return
			}
			_ = adbproto.WriteOKAY(c)
			_ = adbproto.WriteOKAY(c)
			return

		case req == "reverse:list-forward":
			f.mu.Lock()
			var b strings.Builder
			for p, sp := range f.reverses {
				fmt.Fprintf(&b, "UsbFfs tcp:%d localfilesystem:%s\n", p, sp)
			}
			f.mu.Unlock()
			_ = adbproto.WriteOKAYData(c, b.String())
			return

		default:
			_ = adbproto.WriteFAIL(c, "unknown device service: "+req)
			return
		}
	}
}

func (f *fakeUpstreamADB) reverseSocket(port uint16) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reverses[port]
}

type staticDevToolsInspector struct{}

func (staticDevToolsInspector) ListRawSockets(context.Context) ([]string, error) {
	return []string{"webview_devtools_remote_4321"}, nil
}

func (staticDevToolsInspector) PackageForPID(context.Context, int) (string, error) {
	return "com.example.h5app", nil
}

func startSharedPortBrokerProxy(t *testing.T, obs broker.Observer) (siteRoot, brokerURL string, srv *broker.Server) {
	t.Helper()
	var err error
	srv, err = broker.NewServer(broker.Config{
		PathPrefix: "/slot",
		Observer:   obs,
	})
	if err != nil {
		t.Fatalf("broker.NewServer: %v", err)
	}
	backend := httptest.NewServer(srv.Handler())
	bu, _ := url.Parse(backend.URL)
	rp := httputil.NewSingleHostReverseProxy(bu)
	rp.FlushInterval = -1 // reverse proxy response buffering off (spec §2)

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("shared-port-other-site"))
	})
	mux.Handle("/slot/", rp)

	front := httptest.NewServer(mux)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
		front.Close()
		backend.Close()
	})
	return front.URL, front.URL + "/slot", srv
}

// stack is a lease of fake's device whose only way is the room at a broker.
type stack struct {
	bridge *adbbridge.HostBridge
	hs     *adbcap.HostSession
	rs     *adbcap.RemoteSession
	tk     *tunnel.Ticket
}

func startStack(t *testing.T, brokerURL string, fake *fakeUpstreamADB, fence uint64, ttl time.Duration) stack {
	t.Helper()
	now := time.Now()
	lease := leasetest.NewLease(t, func(tk *tunnel.Ticket) {
		tk.Slot, tk.Serial, tk.Fence = fake.serial, fake.serial, fence
		tk.LeaseID = fmt.Sprintf("sl-stack-%d", fence)
		// More than a lend may grant: the driver's whole surface.
		tk.RightsVersion, tk.Rights, tk.Diskless, tk.Principal, tk.CallerLabel = 0, "", false, "alice", "alice"
		tk.Executor, tk.TrustMode = "isolated-ws", "isolated_network"
		tk.Capabilities = tunnel.Capabilities{Profile: tunnel.ProfileFull, AllowForward: true, AllowReverse: true}
		tk.ExpiresAtUnix = now.Add(ttl).Unix()
	})
	tk := lease.Ticket
	bridge, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID: tk.LeaseID, Slot: tk.Slot, Serial: tk.Serial, Fence: fence, Profile: adbproto.ProfileFull,
			ExpiresAt: now.Add(ttl), TransportID: 1, DeviceProps: map[string]string{"model": "Pixel_Test"},
		},
		Policy: adbproto.FullPolicy(), DialUpstream: fake.dialer(), RevSocketRoot: shortTmpDir(t, "dsr-*"),
		DevToolsInspector: staticDevToolsInspector{}, ReverseCleanupTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("adbbridge.New: %v", err)
	}
	caller, host := lease.Connect(t, leasetest.Options{Broker: brokerURL, Edit: func(c *leaseconn.Config) {
		if !c.Caller {
			c.CheckFence = func(string, uint64) error { return bridge.CheckActive() }
		}
	}})
	s := stack{bridge: bridge, tk: tk, hs: adbcap.ServeHostSession(bridge, host, adbcap.HostSessionOptions{}), rs: adbcap.NewRemoteSession(tk, caller, adbcap.RemoteSessionOptions{})}
	t.Cleanup(func() {
		_ = s.rs.Close()
		_ = s.hs.Revoke(envelope.CodeLeaseExpired)
		_ = bridge.Close()
	})
	return s
}

func (s stack) adapter(t *testing.T) *adbadapter.Server {
	t.Helper()
	a, err := adbadapter.Start(adbadapter.Config{Session: s.rs, Policy: adbcap.PolicyFor(s.tk.Capabilities), StateDir: shortTmpDir(t, "dsc-*")})
	if err != nil {
		t.Fatalf("adbadapter.Start: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

// Stock adb reaches a leased device through the routing-only broker behind a
// reverse proxy whose port another site shares.
func TestTunnelE2E(t *testing.T) {
	adbBin := requireRealADB(t)
	siteRoot, brokerURL, _ := startSharedPortBrokerProxy(t, nil)

	// Confirm another website shares the exact same reverse-proxy port.
	resp, err := http.Get(siteRoot + "/other-page")
	if err != nil {
		t.Fatalf("GET shared-port other site: %v", err)
	}
	siteBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(siteBody) != "shared-port-other-site" {
		t.Fatalf("other site = (%d, %q), want (200, shared-port-other-site)", resp.StatusCode, string(siteBody))
	}

	fake := startFakeUpstreamADB(t, "DEV-TUN-01")
	s := startStack(t, brokerURL, fake, 1, 2*time.Minute)
	rs := s.rs

	adapter := s.adapter(t)

	// 1. Stock `adb devices -l` sees only the leased device.
	code, out, errOut := runStockADB(t, adbBin, adapter.ADBServerSocketEnv(), "", 10*time.Second, "devices", "-l")
	if code != 0 || !strings.Contains(out, "DEV-TUN-01") {
		t.Fatalf("adb devices -l = (%d, %q, %q), want DEV-TUN-01", code, out, errOut)
	}

	// 2. Stock `adb shell` traverses the E2EE WebSocket tunnel.
	code, out, errOut = runStockADB(t, adbBin, adapter.ADBServerSocketEnv(), "DEV-TUN-01", 10*time.Second, "shell", "echo", "hello-tunnel")
	if code != 0 || !strings.Contains(out, "OK:echo hello-tunnel") {
		t.Fatalf("adb shell = (%d, %q, %q)", code, out, errOut)
	}

	// 3. True half-close (CloseWrite) oracle (S1-08): shell:hash-eof reads
	//    strictly until client EOF (no size prefix) and replies with SHA-256.
	payload := bytes.Repeat([]byte("HALF-CLOSE-DATA-0123456789\x00"), 1024)
	wantEOFHash := sha256.Sum256(payload)
	hcStream, err := rs.OpenService(context.Background(), "shell:hash-eof")
	if err != nil {
		t.Fatalf("OpenService shell:hash-eof: %v", err)
	}
	if _, err := hcStream.Write(payload); err != nil {
		t.Fatalf("write hash-eof: %v", err)
	}
	cw, ok := hcStream.(interface{ CloseWrite() error })
	if !ok {
		t.Fatalf("stream %T does not implement CloseWrite", hcStream)
	}
	if err := cw.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	eofResp, err := io.ReadAll(hcStream)
	hcStream.Close()
	wantLine := fmt.Sprintf("EOF:%d:%s\n", len(payload), hex.EncodeToString(wantEOFHash[:]))
	if err != nil || string(eofResp) != wantLine {
		t.Fatalf("half-close oracle = (%q, %v), want %q", string(eofResp), err, wantLine)
	}

	// 4. Stock `adb install` streams a synthetic APK (containing NUL bytes)
	//    with verified byte count and SHA-256.
	apkPath := filepath.Join(t.TempDir(), "app-debug.apk")
	apkBytes := bytes.Repeat([]byte{0x50, 0x4b, 0x03, 0x04, 0x00, 0xff, 0x11, 0x22}, 16*1024)
	wantSum := sha256.Sum256(apkBytes)
	if err := os.WriteFile(apkPath, apkBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = runStockADB(t, adbBin, adapter.ADBServerSocketEnv(), "DEV-TUN-01", 15*time.Second, "install", "-r", "-t", apkPath)
	if code != 0 || !strings.Contains(out, "Success") {
		t.Fatalf("adb install = (%d, %q, %q)", code, out, errOut)
	}
	fake.mu.Lock()
	gotBytes, gotHash := fake.lastInstall.bytes, fake.lastInstall.hash
	fake.mu.Unlock()
	if gotBytes != int64(len(apkBytes)) || gotHash != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("install sink got (%d bytes, %s), want (%d bytes, %s)", gotBytes, gotHash, len(apkBytes), hex.EncodeToString(wantSum[:]))
	}

	// 5. Caller-local `adb forward` reaches device tcp:7777 through tunnel.
	code, out, errOut = runStockADB(t, adbBin, adapter.ADBServerSocketEnv(), "DEV-TUN-01", 10*time.Second, "forward", "tcp:0", "tcp:7777")
	if code != 0 {
		t.Fatalf("adb forward = (%d, %q, %q)", code, out, errOut)
	}
	fwdPort := strings.TrimSpace(out)
	fc, err := net.DialTimeout("tcp", "127.0.0.1:"+fwdPort, 3*time.Second)
	if err != nil {
		t.Fatalf("dial forward 127.0.0.1:%s: %v", fwdPort, err)
	}
	fwdData, _ := io.ReadAll(fc)
	fc.Close()
	if string(fwdData) != "DEVICE-TCP-7777-OK" {
		t.Fatalf("forward read = %q, want DEVICE-TCP-7777-OK", string(fwdData))
	}

	// 6. `adb reverse` opens host AF_UNIX reverse socket and relays back to
	//    caller's workspace loopback dev server over the tunnel.
	wsLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer wsLn.Close()
	wsPort := wsLn.Addr().(*net.TCPAddr).Port
	go func() {
		conn, aerr := wsLn.Accept()
		if aerr != nil {
			return
		}
		defer conn.Close()
		buf := make([]byte, 64)
		n, _ := conn.Read(buf)
		_, _ = conn.Write([]byte("WS-REPLY:" + string(buf[:n])))
	}()
	code, out, errOut = runStockADB(t, adbBin, adapter.ADBServerSocketEnv(), "DEV-TUN-01", 10*time.Second, "reverse", "tcp:18080", fmt.Sprintf("tcp:%d", wsPort))
	if code != 0 {
		t.Fatalf("adb reverse = (%d, %q, %q)", code, out, errOut)
	}
	hostRevSock := fake.reverseSocket(18080)
	if hostRevSock == "" {
		t.Fatal("host reverse unix socket was not registered")
	}
	devConn, err := net.Dial("unix", hostRevSock)
	if err != nil {
		t.Fatalf("dial host reverse unix socket %s: %v", hostRevSock, err)
	}
	_, _ = devConn.Write([]byte("PING-FROM-DEVICE"))
	_ = devConn.(*net.UnixConn).CloseWrite()
	revReply, _ := io.ReadAll(devConn)
	devConn.Close()
	if string(revReply) != "WS-REPLY:PING-FROM-DEVICE" {
		t.Fatalf("reverse reply = %q, want WS-REPLY:PING-FROM-DEVICE", string(revReply))
	}

	// 7. DevTools proxy works over the remote tunnel.
	targets, err := rs.ListDevToolsTargets(context.Background())
	if err != nil || len(targets) != 1 {
		t.Fatalf("ListDevToolsTargets = (%+v, %v)", targets, err)
	}
	proxy, err := adbadapter.StartDevToolsProxy(rs, targets[0], 0)
	if err != nil {
		t.Fatalf("StartDevToolsProxy: %v", err)
	}
	cdpResp, err := http.Get(proxy.BaseURL() + "/json/version")
	if err != nil {
		t.Fatalf("GET CDP /json/version: %v", err)
	}
	cdpBody, _ := io.ReadAll(cdpResp.Body)
	cdpResp.Body.Close()
	_ = proxy.Close()
	if !strings.Contains(string(cdpBody), "WebView/129") {
		t.Fatalf("CDP response = %q, want WebView/129", string(cdpBody))
	}

	// 8. Forbidden device service fails fast with exact service_not_allowed.
	code, out, errOut = runStockADB(t, adbBin, adapter.ADBServerSocketEnv(), "DEV-TUN-01", 10*time.Second, "root")
	if code == 0 || !strings.Contains(out+errOut, "service_not_allowed") {
		t.Fatalf("adb root should fail with service_not_allowed, got (%d, %q, %q)", code, out, errOut)
	}
}

// Cancelling an in-flight reverse add after adbd installed the mapping rolls it
// back on the Host; when that cannot be confirmed, the Caller hears
// cleanup_pending (S1-01).
func TestTunnelReverseCancelReconciliation(t *testing.T) {
	adbBin := requireRealADB(t)
	t.Run("CleanRollback", func(t *testing.T) {
		_, brokerURL, _ := startSharedPortBrokerProxy(t, nil)
		fake := startFakeUpstreamADB(t, "DEV-REV-01")
		fake.holdReverseReply = make(chan struct{})
		fake.reverseInstalled = make(chan uint16, 4)

		s := startStack(t, brokerURL, fake, 1, 2*time.Minute)
		rs := s.rs

		adapter := s.adapter(t)

		// Start `adb reverse tcp:8123 tcp:3000` in background; fake adbd
		// installs tcp:8123 and holds its reply.
		addDone := make(chan int, 1)
		go func() {
			code, _, _ := runStockADB(t, adbBin, adapter.ADBServerSocketEnv(), "DEV-REV-01", 10*time.Second, "reverse", "tcp:8123", "tcp:3000")
			addDone <- code
		}()

		select {
		case p := <-fake.reverseInstalled:
			if p != 8123 {
				t.Fatalf("installed port = %d, want 8123", p)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for fake adbd to install tcp:8123")
		}

		// Concurrent `adb reverse --remove tcp:8123` cancels the pending open
		// and releases holdReverseReply once cancellation starts.
		rmDone := make(chan struct {
			code int
			out  string
			err  string
		}, 1)
		go func() {
			code, out, errOut := runStockADB(t, adbBin, adapter.ADBServerSocketEnv(), "DEV-REV-01", 10*time.Second, "reverse", "--remove", "tcp:8123")
			rmDone <- struct {
				code int
				out  string
				err  string
			}{code, out, errOut}
		}()

		time.Sleep(100 * time.Millisecond)
		close(fake.holdReverseReply)

		addCode := <-addDone
		rmRes := <-rmDone
		if addCode == 0 {
			t.Fatalf("cancelled adb reverse add unexpectedly exited 0")
		}
		if rmRes.code != 0 && !strings.Contains(rmRes.out+rmRes.err, "not found") {
			t.Fatalf("concurrent adb reverse --remove = (%d, %q, %q), want clean exit 0 or not-found after rollback", rmRes.code, rmRes.out, rmRes.err)
		}

		// Host MUST NOT retain an orphaned tcp:8123 mapping!
		ports, err := rs.ListReverse(context.Background())
		if err != nil {
			t.Fatalf("ListReverse: %v", err)
		}
		if len(ports) != 0 {
			t.Fatalf("orphaned host reverse mapping survived cancellation: %v", ports)
		}
		if sock := fake.reverseSocket(8123); sock != "" {
			t.Fatalf("orphaned device reverse mapping survived cancellation: %s", sock)
		}

		// Verify refused/cancelled CloseReverse does NOT delete a live callback (S1-01).
		called := make(chan struct{}, 1)
		if err := rs.OpenReverse(context.Background(), 18125, func(c io.ReadWriteCloser) {
			defer c.Close()
			select {
			case called <- struct{}{}:
			default:
			}
		}); err != nil {
			t.Fatalf("OpenReverse 18125: %v", err)
		}
		cancCtx, canc := context.WithCancel(context.Background())
		canc()
		if err := rs.CloseReverse(cancCtx, 18125); err == nil {
			t.Fatal("expected cancelled CloseReverse to fail")
		}
		sock18125 := fake.reverseSocket(18125)
		if sock18125 == "" {
			t.Fatal("reverse 18125 disappeared on failed CloseReverse")
		}
		dc, err := net.Dial("unix", sock18125)
		if err != nil {
			t.Fatalf("dial live reverse 18125 after failed CloseReverse: %v", err)
		}
		dc.Close()
		select {
		case <-called:
		case <-time.After(3 * time.Second):
			t.Fatal("failed CloseReverse removed live reverse callback (S1-01)")
		}
		if err := rs.CloseReverse(context.Background(), 18125); err != nil {
			t.Fatalf("final CloseReverse 18125: %v", err)
		}
	})

	t.Run("UnconfirmedCleanupPropagatesCleanupPending", func(t *testing.T) {
		_, brokerURL, _ := startSharedPortBrokerProxy(t, nil)
		fake := startFakeUpstreamADB(t, "DEV-REV-02")
		fake.holdReverseReply = make(chan struct{})
		fake.reverseInstalled = make(chan uint16, 4)
		fake.failReverseKillPort = 8124

		s := startStack(t, brokerURL, fake, 1, 2*time.Minute)
		bridge, rs := s.bridge, s.rs

		openCtx, openCancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- rs.OpenReverse(openCtx, 8124, func(c io.ReadWriteCloser) { _ = c.Close() })
		}()

		select {
		case <-fake.reverseInstalled:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for fake adbd to install tcp:8124")
		}

		// Cancel caller openCtx, then let fake adbd finish sending OKAY.
		openCancel()
		time.Sleep(50 * time.Millisecond)
		close(fake.holdReverseReply)

		err := <-errCh
		if err == nil || envelope.As(err).Code != envelope.CodeCleanupPending {
			t.Fatalf("cancelled reverse with failed killforward returned %v, want cleanup_pending", err)
		}
		if !bridge.CleanupPending() {
			t.Fatal("host bridge did not park slot as cleanup_pending")
		}
	})
}

// Nothing reaches the device after the Host's barrier, whatever the network
// does: preemption and expiry while the broker loses everything, a reverse
// callback that cannot get through, and a restarted Host.
func TestTunnelBarrier(t *testing.T) {
	t.Run("PreemptionUnderBrokerPartition", func(t *testing.T) {
		_, brokerURL, srv := startSharedPortBrokerProxy(t, nil)
		fake := startFakeUpstreamADB(t, "DEV-BAR-01")

		s := startStack(t, brokerURL, fake, 1, 2*time.Minute)
		bridge, hs, rs := s.bridge, s.hs, s.rs

		ctx := context.Background()
		st, err := rs.OpenService(ctx, "shell:sink")
		if err != nil {
			t.Fatalf("OpenService shell:sink: %v", err)
		}
		defer st.Close()

		if _, err := st.Write([]byte("BEFORE-PARTITION")); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(2 * time.Second)
		arrived := false
		for time.Now().Before(deadline) {
			fake.mu.Lock()
			arrived = strings.Contains(fake.streamBytes.String(), "BEFORE-PARTITION")
			fake.mu.Unlock()
			if arrived {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !arrived {
			t.Fatal("pre-partition marker never reached fake upstream device")
		}

		// Partition the broker AND start a stalled writer BEFORE host revoke (S1-08).
		srv.SetPartition(true)
		writerDone := make(chan struct{})
		go func() {
			defer close(writerDone)
			for i := 0; i < 4; i++ {
				_, _ = st.Write([]byte("STALLED-BEFORE-REVOKE"))
				time.Sleep(15 * time.Millisecond)
			}
		}()
		time.Sleep(25 * time.Millisecond)

		// Host preempts locally while partitioned via unified HostSession.Revoke!
		if err := hs.Revoke(envelope.CodePreempted); err != nil {
			t.Fatalf("local host Revoke during partition failed: %v", err)
		}
		fake.afterRevoke.Store(true)

		srv.SetPartition(false)
		<-writerDone
		_, _ = st.Write([]byte("POST-PREEMPT-AFTER-HEAL"))
		openCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_, openErr := rs.OpenService(openCtx, "shell:echo should-fail")
		if openErr == nil {
			t.Fatal("OpenService succeeded after host preemption")
		}
		time.Sleep(100 * time.Millisecond)

		if n := fake.bytesAfterRev.Load(); n != 0 {
			t.Fatalf("upstream device received %d bytes after preemption barrier, want 0", n)
		}
		_ = bridge
	})

	t.Run("ReverseCallbackBlockedRendezvousJoinedBeforeRevokeReturns", func(t *testing.T) {
		_, brokerURL, srv := startSharedPortBrokerProxy(t, nil)
		fake := startFakeUpstreamADB(t, "DEV-BAR-REV")

		s := startStack(t, brokerURL, fake, 1, 2*time.Minute)
		hs, rs := s.hs, s.rs

		if err := rs.OpenReverse(context.Background(), 18222, func(c io.ReadWriteCloser) {
			defer c.Close()
			_, _ = io.Copy(io.Discard, c)
		}); err != nil {
			t.Fatalf("OpenReverse: %v", err)
		}
		hostRevSock := fake.reverseSocket(18222)
		if hostRevSock == "" {
			t.Fatal("missing host reverse socket")
		}

		// Partition broker so the reverse callback's OpenStream / data rendezvous blocks!
		srv.SetPartition(true)
		devConn, err := net.Dial("unix", hostRevSock)
		if err != nil {
			t.Fatalf("dial host reverse socket: %v", err)
		}
		defer devConn.Close()
		_, _ = devConn.Write([]byte("BLOCKED-REVERSE-WORK"))
		time.Sleep(80 * time.Millisecond)

		// Synchronous HostSession.Revoke MUST cancel the blocked reverse
		// rendezvous and join all handlers promptly (S1-06).
		revDone := make(chan error, 1)
		go func() {
			revDone <- hs.Revoke(envelope.CodePreempted)
		}()
		select {
		case err := <-revDone:
			if err != nil {
				t.Fatalf("HostSession.Revoke failed: %v", err)
			}
		case <-time.After(4 * time.Second):
			t.Fatal("HostSession.Revoke blocked on reverse callback / data rendezvous (S1-06)")
		}
		// Verify devConn is closed/unusable immediately after barrier returns.
		_ = devConn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		var b [1]byte
		if _, rerr := devConn.Read(b[:]); rerr == nil {
			t.Fatal("reverse device connection still open after HostSession.Revoke returned")
		}
	})

	t.Run("ExpiryUnderBrokerPartition", func(t *testing.T) {
		_, brokerURL, srv := startSharedPortBrokerProxy(t, nil)
		fake := startFakeUpstreamADB(t, "DEV-BAR-02")

		s := startStack(t, brokerURL, fake, 1, 1500*time.Millisecond)
		bridge, rs := s.bridge, s.rs

		st, err := rs.OpenService(context.Background(), "shell:sink")
		if err != nil {
			t.Fatalf("OpenService: %v", err)
		}
		defer st.Close()
		_, _ = st.Write([]byte("BEFORE-EXPIRY"))
		deadline := time.Now().Add(1 * time.Second)
		for time.Now().Before(deadline) {
			fake.mu.Lock()
			ok := strings.Contains(fake.streamBytes.String(), "BEFORE-EXPIRY")
			fake.mu.Unlock()
			if ok {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		srv.SetPartition(true)
		select {
		case <-bridge.Done():
		case <-time.After(4 * time.Second):
			t.Fatal("host bridge did not expire locally while broker was partitioned")
		}
		fake.afterRevoke.Store(true)

		_, _ = st.Write([]byte("AFTER-EXPIRY-1"))
		srv.SetPartition(false)
		_, _ = st.Write([]byte("AFTER-EXPIRY-2"))
		time.Sleep(100 * time.Millisecond)

		if n := fake.bytesAfterRev.Load(); n != 0 {
			t.Fatalf("upstream device received %d bytes after host expiry barrier, want 0", n)
		}
	})

	t.Run("HostRestartInvalidatesOldLease", func(t *testing.T) {
		_, brokerURL, _ := startSharedPortBrokerProxy(t, nil)
		fake := startFakeUpstreamADB(t, "DEV-BAR-03")
		stateDir := t.TempDir()
		f1, err := store.BumpFence(stateDir, fake.serial, 0, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		old := startStack(t, brokerURL, fake, f1, 2*time.Minute)
		st, err := old.rs.OpenService(context.Background(), "shell:echo gen1")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(st)
		_ = st.Close()
		_ = old.hs.Revoke(envelope.CodePreempted)
		fake.afterRevoke.Store(true)

		f2, err := store.BumpFence(stateDir, fake.serial, 0, time.Now())
		if err != nil || f2 <= f1 {
			t.Fatalf("persisted fence after restart = %d (err=%v), want > %d", f2, err, f1)
		}
		startStack(t, brokerURL, fake, f2, 2*time.Minute)
		if _, err := old.rs.OpenService(context.Background(), "shell:echo stale-after-restart"); err == nil {
			t.Fatal("stale session opened service after host restart")
		}
		if n := fake.bytesAfterRev.Load(); n != 0 {
			t.Fatalf("upstream device received %d bytes from old lease after restart, want 0", n)
		}
	})
}

// hostile is a broker that keeps every frame of the rooms and changes some.
type hostile struct {
	mu      sync.Mutex
	frames  [][]byte
	changed int
	change  func(n int, frame []byte, earlier [][]byte) ([]byte, bool)
}

func (h *hostile) OnDataFrame(kind, _, _ string, raw []byte) ([]byte, bool) {
	if kind != "room" {
		return nil, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	raw = bytes.Clone(raw)
	h.frames = append(h.frames, raw)
	if h.change == nil {
		return nil, false
	}
	out, drop := h.change(len(h.frames), bytes.Clone(raw), h.frames[:len(h.frames)-1])
	if out != nil || drop {
		h.changed++
	}
	return out, drop
}

// The broker reads nothing, and whatever it does to the frames, what arrives is
// exactly what was sent, once.
func TestBrokerUntrusted(t *testing.T) {
	t.Run("sees only ciphertext", func(t *testing.T) {
		obs := &hostile{}
		_, brokerURL, _ := startSharedPortBrokerProxy(t, obs)
		s := startStack(t, brokerURL, startFakeUpstreamADB(t, "DEV-SEC-01"), 1, 2*time.Minute)
		st, err := s.rs.OpenService(context.Background(), "shell:echo SECRET_SENTINEL_CMD_94821")
		if err != nil {
			t.Fatalf("OpenService: %v", err)
		}
		reply, err := io.ReadAll(st)
		_ = st.Close()
		if err != nil || !strings.Contains(string(reply), "SECRET_SENTINEL_REPLY_73619") {
			t.Fatalf("reply = (%q, %v)", reply, err)
		}
		obs.mu.Lock()
		defer obs.mu.Unlock()
		if len(obs.frames) < 4 {
			t.Fatalf("the broker saw only %d frames", len(obs.frames))
		}
		for i, frame := range obs.frames {
			for _, secret := range []string{"SECRET_SENTINEL_CMD_94821", "SECRET_SENTINEL_REPLY_73619", "shell:echo", "open_service", s.tk.LeaseID, s.tk.Serial} {
				if bytes.Contains(frame, []byte(secret)) {
					t.Fatalf("frame %d shows %q", i, secret)
				}
			}
		}
	})
	flip := func(at func(frame []byte) int) func(int, []byte, [][]byte) ([]byte, bool) {
		return func(n int, frame []byte, _ [][]byte) ([]byte, bool) {
			if n%7 != 0 {
				return nil, false
			}
			frame[at(frame)] ^= 0x40
			return frame, false
		}
	}
	for name, change := range map[string]func(int, []byte, [][]byte) ([]byte, bool){
		"header changed": flip(func([]byte) int { return 3 }),
		"body changed":   flip(func(f []byte) int { return len(f) - 1 }),
		"dropped":        func(n int, _ []byte, _ [][]byte) ([]byte, bool) { return nil, n%7 == 0 },
		"replayed": func(n int, _ []byte, earlier [][]byte) ([]byte, bool) {
			if n%7 != 0 {
				return nil, false
			}
			return bytes.Clone(earlier[len(earlier)*(n%5)/5]), false
		},
	} {
		t.Run(name, func(t *testing.T) {
			obs := &hostile{change: change}
			_, brokerURL, _ := startSharedPortBrokerProxy(t, obs)
			s := startStack(t, brokerURL, startFakeUpstreamADB(t, "DEV-SEC-02"), 1, 2*time.Minute)
			payload := bytes.Repeat([]byte("exactly once "), 20_000)
			sum := sha256.Sum256(payload)
			for range 3 {
				st, err := s.rs.OpenService(context.Background(), "shell:hash-eof")
				if err != nil {
					t.Fatalf("OpenService: %v", err)
				}
				if _, err := st.Write(payload); err != nil {
					t.Fatalf("Write: %v", err)
				}
				if err := st.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
					t.Fatalf("CloseWrite: %v", err)
				}
				got, err := io.ReadAll(st)
				_ = st.Close()
				if want := fmt.Sprintf("EOF:%d:%x\n", len(payload), sum); err != nil || string(got) != want {
					t.Fatalf("the device got (%q, %v), want %q", got, err, want)
				}
			}
			obs.mu.Lock()
			defer obs.mu.Unlock()
			if obs.changed == 0 {
				t.Fatal("the broker changed nothing")
			}
		})
	}
}
