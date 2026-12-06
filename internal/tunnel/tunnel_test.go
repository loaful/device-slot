package tunnel_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/relayproto"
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

func makePairKeys(t *testing.T) (hostPub ed25519.PublicKey, hostPriv ed25519.PrivateKey, callerPub ed25519.PublicKey, callerPriv ed25519.PrivateKey) {
	t.Helper()
	var err error
	hostPub, hostPriv, err = tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	callerPub, callerPriv, err = tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	return
}

func startTunnelStack(t *testing.T, brokerURL string, mode tunnel.MuxMode, fake *fakeUpstreamADB, leaseID string, fence uint64, ttl time.Duration, hostPriv ed25519.PrivateKey, callerPub ed25519.PublicKey, callerPriv ed25519.PrivateKey) (*adbbridge.HostBridge, *tunnel.HostSession, *tunnel.RemoteSession, *tunnel.Ticket) {
	t.Helper()
	hostEph, err := tunnel.GenerateX25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	grantSum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%d|full", leaseID, fake.serial, fence)))
	tk := &tunnel.Ticket{
		LeaseID:       leaseID,
		HostID:        "mac-host-1",
		Slot:          "mac-host-1/" + fake.serial,
		Serial:        fake.serial,
		Fence:         fence,
		Principal:     "alice",
		CallerLabel:   "alice",
		Executor:      "isolated-ws",
		TrustMode:     "isolated_network",
		Capabilities:  tunnel.Capabilities{Profile: adbproto.ProfileFull, AllowForward: true, AllowReverse: true},
		HostEphPubKey: hostEph.PublicKey().Bytes(),
		CallerPubKey:  append([]byte(nil), callerPub...),
		GrantDigest:   grantSum[:],
		IssuedAtUnix:  now.Unix() - 1,
		ExpiresAtUnix: now.Add(ttl).Unix(),
		TransportID:   1,
		DeviceProps:   map[string]string{"model": "Pixel_Test"},
	}
	if err := tunnel.SignTicket(tk, hostPriv); err != nil {
		t.Fatal(err)
	}

	revRoot := shortTmpDir(t, "dsr-*")
	bridge, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID:     leaseID,
			Slot:        tk.Slot,
			Serial:      fake.serial,
			Fence:       fence,
			Profile:     adbproto.ProfileFull,
			ExpiresAt:   now.Add(ttl),
			TransportID: 1,
			DeviceProps: map[string]string{"model": "Pixel_Test"},
		},
		Policy:                adbproto.FullPolicy(),
		DialUpstream:          fake.dialer(),
		RevSocketRoot:         revRoot,
		DevToolsInspector:     staticDevToolsInspector{},
		ReverseCleanupTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("adbbridge.New: %v", err)
	}

	dialer, err := tunnel.NewBrokerDataDialer(brokerURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	type res struct {
		tr  tunnel.StreamTransport
		err error
	}
	hostCh := make(chan res, 1)
	go func() {
		tr, derr := tunnel.DialHostTransport(ctx, tunnel.HostAuth{
			Ticket:      tk,
			HostPriv:    hostPriv,
			HostEphPriv: hostEph,
			CheckFence: func(lid string, f uint64) error {
				if bridge.IsRevoked() {
					return envelope.New(envelope.CodePreempted, "lease %s revoked", lid)
				}
				if f != bridge.Fence() {
					return envelope.New(envelope.CodeFenceMismatch, "fence %d != live %d", f, bridge.Fence())
				}
				return nil
			},
		}, tunnel.MuxConfig{Mode: mode, DialData: dialer})
		hostCh <- res{tr, derr}
	}()

	callerTr, err := tunnel.DialCallerTransport(ctx, tk, tunnel.CallerAuth{
		Ed25519Priv:     callerPriv,
		ExpectedHostPub: hostPriv.Public().(ed25519.PublicKey),
	}, tunnel.MuxConfig{Mode: mode, DialData: dialer})
	if err != nil {
		t.Fatalf("DialCallerTransport(%s): %v", mode, err)
	}
	hr := <-hostCh
	if hr.err != nil {
		_ = callerTr.Close()
		t.Fatalf("DialHostTransport(%s): %v", mode, hr.err)
	}
	hostSess := tunnel.ServeHostSession(bridge, hr.tr)
	remoteSess := tunnel.NewRemoteSession(tk, callerTr)
	return bridge, hostSess, remoteSess, tk
}

// TestTunnelE2E verifies DONE WHEN (a): stock adb reaches a leased device
// through the routing-only broker over a WebSocket path (/slot/...) on a port
// shared with another site behind a reverse proxy, and a second principal is
// refused. Exercised on BOTH yamux and conn-per-stream multiplexers.
func TestTunnelE2E(t *testing.T) {
	adbBin := requireRealADB(t)
	for _, mode := range []tunnel.MuxMode{tunnel.MuxYamux, tunnel.MuxConnPerStream} {
		t.Run(string(mode), func(t *testing.T) {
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
			hostPub, hostPriv, alicePub, alicePriv := makePairKeys(t)
			bridge, hostSess, remoteSess, tk := startTunnelStack(t, brokerURL, mode, fake, "sl-e2e-"+string(mode[:3]), 1, 2*time.Minute, hostPriv, alicePub, alicePriv)
			defer func() {
				_ = remoteSess.Close()
				_ = hostSess.Revoke(envelope.CodeLeaseExpired)
				_ = bridge.Close()
			}()

			callerState := shortTmpDir(t, "dsc-*")
			adapter, err := adbadapter.Start(adbadapter.Config{
				Session:  remoteSess,
				Policy:   tk.Capabilities.ToPolicy(),
				StateDir: callerState,
			})
			if err != nil {
				t.Fatalf("adbadapter.Start: %v", err)
			}
			defer adapter.Close()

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
			hcStream, err := remoteSess.OpenService(context.Background(), "shell:hash-eof")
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
			targets, err := remoteSess.ListDevToolsTargets(context.Background())
			if err != nil || len(targets) != 1 {
				t.Fatalf("ListDevToolsTargets = (%+v, %v)", targets, err)
			}
			proxy, err := adbadapter.StartDevToolsProxy(remoteSess, targets[0], 0)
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

			// 9. Second principal (bob) is refused on BOTH caller check and direct wire handshake.
			_, bobPriv, err := tunnel.GenerateEd25519Keypair()
			if err != nil {
				t.Fatal(err)
			}
			dialer, _ := tunnel.NewBrokerDataDialer(brokerURL, nil)
			bobCtx, bobCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer bobCancel()
			hostEph2, _ := tunnel.GenerateX25519Keypair()
			hostErrCh := make(chan error, 1)
			go func() {
				ws, derr := dialer(bobCtx, tk.LeaseID, "bob-direct", "host")
				if derr != nil {
					hostErrCh <- derr
					return
				}
				defer ws.CloseNow()
				_, herr := tunnel.HandshakeHost(bobCtx, ws, tunnel.HostAuth{
					Ticket:      tk,
					HostPriv:    hostPriv,
					HostEphPriv: hostEph2,
				}, "bob-direct", 100)
				hostErrCh <- herr
			}()
			wsBob, derr := dialer(bobCtx, tk.LeaseID, "bob-direct", "caller")
			if derr != nil {
				t.Fatal(derr)
			}
			ephBob, _ := tunnel.GenerateX25519Keypair()
			rawBobHello, _ := json.Marshal(map[string]any{
				"v":              1,
				"lease_id":       tk.LeaseID,
				"fence":          tk.Fence,
				"channel":        "bob-direct",
				"stream_id":      100,
				"caller_eph_pub": ephBob.PublicKey().Bytes(),
				"caller_nonce":   bytes.Repeat([]byte{0x42}, 32),
				"caller_sig":     ed25519.Sign(bobPriv, []byte("forged-by-bob")),
			})
			_ = wsBob.Write(bobCtx, 2, rawBobHello)
			hostErr := <-hostErrCh
			_ = wsBob.CloseNow()
			if hostErr == nil || envelope.As(hostErr).Code != envelope.CodeApprovalBindingFailed {
				t.Fatalf("host accepted second principal bob or wrong error: %v, want approval_binding_failed", hostErr)
			}
			_ = hostPub
		})
	}
}

// TestTunnelReverseCancelReconciliation verifies S1-01 across BOTH yamux and
// conn-per-stream with real stock adb:
//   - Cancelling an in-flight reverse add after adbd installs the mapping rolls
//     back on the host so ZERO orphaned mapping survives on the device.
//   - When host rollback cannot confirm removal, cleanup_pending is propagated
//     to the caller rather than reporting clean removal.
func TestTunnelReverseCancelReconciliation(t *testing.T) {
	adbBin := requireRealADB(t)
	for _, mode := range []tunnel.MuxMode{tunnel.MuxYamux, tunnel.MuxConnPerStream} {
		t.Run(string(mode)+"/CleanRollback", func(t *testing.T) {
			_, brokerURL, _ := startSharedPortBrokerProxy(t, nil)
			fake := startFakeUpstreamADB(t, "DEV-REV-01")
			fake.holdReverseReply = make(chan struct{})
			fake.reverseInstalled = make(chan uint16, 4)

			_, hostPriv, alicePub, alicePriv := makePairKeys(t)
			bridge, hostSess, remoteSess, tk := startTunnelStack(t, brokerURL, mode, fake, "sl-revc-"+string(mode[:3]), 1, 2*time.Minute, hostPriv, alicePub, alicePriv)
			defer func() {
				_ = remoteSess.Close()
				_ = hostSess.Revoke(envelope.CodeLeaseExpired)
				_ = bridge.Close()
			}()

			callerState := shortTmpDir(t, "dsrc-*")
			adapter, err := adbadapter.Start(adbadapter.Config{
				Session:  remoteSess,
				Policy:   tk.Capabilities.ToPolicy(),
				StateDir: callerState,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer adapter.Close()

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
			ports, err := remoteSess.ListReverse(context.Background())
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
			if err := remoteSess.OpenReverse(context.Background(), 18125, func(c io.ReadWriteCloser) {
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
			if err := remoteSess.CloseReverse(cancCtx, 18125); err == nil {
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
			if err := remoteSess.CloseReverse(context.Background(), 18125); err != nil {
				t.Fatalf("final CloseReverse 18125: %v", err)
			}
		})

		t.Run(string(mode)+"/UnconfirmedCleanupPropagatesCleanupPending", func(t *testing.T) {
			_, brokerURL, _ := startSharedPortBrokerProxy(t, nil)
			fake := startFakeUpstreamADB(t, "DEV-REV-02")
			fake.holdReverseReply = make(chan struct{})
			fake.reverseInstalled = make(chan uint16, 4)
			fake.failReverseKillPort = 8124

			_, hostPriv, alicePub, alicePriv := makePairKeys(t)
			bridge, hostSess, remoteSess, _ := startTunnelStack(t, brokerURL, mode, fake, "sl-revp-"+string(mode[:3]), 1, 2*time.Minute, hostPriv, alicePub, alicePriv)
			defer func() {
				_ = remoteSess.Close()
				_ = hostSess.Revoke(envelope.CodeLeaseExpired)
				_ = bridge.Close()
			}()

			openCtx, openCancel := context.WithCancel(context.Background())
			errCh := make(chan error, 1)
			go func() {
				errCh <- remoteSess.OpenReverse(openCtx, 8124, func(c io.ReadWriteCloser) { _ = c.Close() })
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

	// S1-01 regression: fault on final commit ACK delivery AND fault on host
	// final confirmation delivery over conn-per-stream MUST both fail OpenReverse
	// and leave ZERO device reverse mapping behind!
	for _, tc := range []struct {
		name      string
		corruptCh string
		corruptDr string
		corruptCt uint64
		port      uint16
	}{
		{
			name:      "DroppedCommitACK",
			corruptCh: "c-1",
			corruptDr: "c2h",
			corruptCt: 2, // 1=open_reverse req, 2=caller commit ACK
			port:      8131,
		},
		{
			name:      "LostFinalConfirmation",
			corruptCh: "c-1",
			corruptDr: "h2c",
			corruptCt: 2, // 1=host ready OK, 2=host final commit confirmation
			port:      8132,
		},
	} {
		t.Run("conn-per-stream/"+tc.name, func(t *testing.T) {
			obs := &faultObserver{
				corruptChannel: tc.corruptCh,
				corruptDir:     tc.corruptDr,
				corruptCounter: tc.corruptCt,
			}
			_, brokerURL, _ := startSharedPortBrokerProxy(t, obs)
			fake := startFakeUpstreamADB(t, "DEV-REV-CMT")
			_, hostPriv, alicePub, alicePriv := makePairKeys(t)
			bridge, hostSess, remoteSess, _ := startTunnelStack(t, brokerURL, tunnel.MuxConnPerStream, fake, "sl-rcmt-"+tc.name[:4], 1, 2*time.Minute, hostPriv, alicePub, alicePriv)
			defer func() {
				_ = remoteSess.Close()
				_ = hostSess.Revoke(envelope.CodeLeaseExpired)
				_ = bridge.Close()
			}()

			err := remoteSess.OpenReverse(context.Background(), tc.port, func(c io.ReadWriteCloser) { _ = c.Close() })
			if err == nil {
				t.Fatalf("OpenReverse(%d) reported nil success despite %s (device present=%v)", tc.port, tc.name, fake.reverseSocket(tc.port) != "")
			}
			obs.mu.Lock()
			hit := obs.corruptedMatch
			obs.mu.Unlock()
			if !hit {
				t.Fatalf("fault observer did not intercept %s (%s %s counter=%d)", tc.name, tc.corruptCh, tc.corruptDr, tc.corruptCt)
			}
			// Host MUST have rolled back or reconciled the device mapping cleanly!
			ports, lerr := remoteSess.ListReverse(context.Background())
			if lerr != nil {
				t.Fatalf("ListReverse after %s: %v", tc.name, lerr)
			}
			if len(ports) != 0 || fake.reverseSocket(tc.port) != "" {
				t.Fatalf("orphaned mapping survived %s: hostPorts=%v devSock=%q", tc.name, ports, fake.reverseSocket(tc.port))
			}
		})
	}
}

// faultObserver records frames and injects targeted adversarial faults.
type faultObserver struct {
	mu               sync.Mutex
	capturedC2H      [][]byte
	capturedH2C      [][]byte
	replayOnce       bool
	replayed         bool
	dropCounterC2H   uint64 // drops exact c2h frame with this counter (S1-02)
	droppedCounter   bool
	tamperHeader     bool
	tamperCiphertext bool
	substClientPK    []byte
	substHostPK      []byte
	corruptChannel   string
	corruptDir       string
	corruptCounter   uint64
	corruptedMatch   bool
}

func (o *faultObserver) OnDataFrame(leaseID, channel, direction string, raw []byte) ([]byte, bool) {
	cp := append([]byte(nil), raw...)
	o.mu.Lock()
	defer o.mu.Unlock()

	if o.corruptChannel != "" && !o.corruptedMatch && channel == o.corruptChannel && direction == o.corruptDir {
		if hdr, err := tunnel.ParseWireFrameHeader(cp); err == nil && hdr.Version == 1 && hdr.Counter == o.corruptCounter && len(cp) > 32 {
			o.corruptedMatch = true
			cp[len(cp)-1] ^= 0xff
			return cp, false
		}
	}

	if direction == "c2h" {
		o.capturedC2H = append(o.capturedC2H, cp)
		if o.substClientPK != nil && len(o.capturedC2H) == 1 {
			var m map[string]any
			if json.Unmarshal(cp, &m) == nil {
				m["caller_eph_pub"] = o.substClientPK
				if mod, err := json.Marshal(m); err == nil {
					return mod, false
				}
			}
		}
		if o.dropCounterC2H != 0 && !o.droppedCounter {
			if hdr, err := tunnel.ParseWireFrameHeader(cp); err == nil && hdr.Version == 1 && hdr.Counter == o.dropCounterC2H {
				o.droppedCounter = true
				return nil, true
			}
		}
		if o.tamperHeader && len(cp) > 22 {
			if hdr, err := tunnel.ParseWireFrameHeader(cp); err == nil && hdr.Version == 1 && hdr.Counter >= 1 {
				cp[21] ^= 0x01
				return cp, false
			}
		}
		if o.tamperCiphertext && len(cp) > 40 {
			if hdr, err := tunnel.ParseWireFrameHeader(cp); err == nil && hdr.Version == 1 && hdr.Counter >= 1 {
				// Flip the last byte of the GCM authentication tag without touching the header.
				cp[len(cp)-1] ^= 0x80
				return cp, false
			}
		}
		if o.replayOnce && !o.replayed && len(o.capturedC2H) >= 5 {
			for _, prev := range o.capturedC2H[:len(o.capturedC2H)-1] {
				if hdr, err := tunnel.ParseWireFrameHeader(prev); err == nil && hdr.Version == 1 && hdr.Counter >= 1 {
					o.replayed = true
					return append([]byte(nil), prev...), false
				}
			}
		}
	} else {
		o.capturedH2C = append(o.capturedH2C, cp)
		if o.substHostPK != nil && len(o.capturedH2C) == 1 {
			var m map[string]any
			if json.Unmarshal(cp, &m) == nil {
				m["host_eph_pub"] = o.substHostPK
				if mod, err := json.Marshal(m); err == nil {
					return mod, false
				}
			}
		}
	}
	return nil, false
}

func (o *faultObserver) OnControlRoute(string, *relayproto.ControlMessage) {}

// TestTunnelDroppedFrameRejectedBeforeEOF verifies S1-02: dropping an
// intermediate frame before CloseWrite causes the receiver to fail with an
// error and expose ZERO post-gap plaintext rather than silently returning
// "one three" + nil.
func TestTunnelDroppedFrameRejectedBeforeEOF(t *testing.T) {
	obs := &faultObserver{dropCounterC2H: 2}
	_, brokerURL, _ := startSharedPortBrokerProxy(t, obs)
	hostPub, hostPriv, alicePub, alicePriv := makePairKeys(t)
	hostEph, _ := tunnel.GenerateX25519Keypair()
	now := time.Now()
	grantSum := sha256.Sum256([]byte("gap-test"))
	tk := &tunnel.Ticket{
		LeaseID:       "sl-gap-1",
		HostID:        "mac-host-1",
		Slot:          "mac-host-1/DEV-1",
		Serial:        "DEV-1",
		Fence:         1,
		Principal:     "alice",
		CallerLabel:   "alice",
		Executor:      "isolated-ws",
		TrustMode:     "isolated_network",
		Capabilities:  tunnel.Capabilities{Profile: adbproto.ProfileFull},
		HostEphPubKey: hostEph.PublicKey().Bytes(),
		CallerPubKey:  alicePub,
		GrantDigest:   grantSum[:],
		IssuedAtUnix:  now.Unix() - 1,
		ExpiresAtUnix: now.Add(time.Minute).Unix(),
	}
	_ = tunnel.SignTicket(tk, hostPriv)

	dialer, _ := tunnel.NewBrokerDataDialer(brokerURL, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	type hRes struct {
		conn *tunnel.EncryptedConn
		err  error
	}
	hCh := make(chan hRes, 1)
	go func() {
		ws, derr := dialer(ctx, tk.LeaseID, "gap-ch", "host")
		if derr != nil {
			hCh <- hRes{nil, derr}
			return
		}
		enc, herr := tunnel.HandshakeHost(ctx, ws, tunnel.HostAuth{
			Ticket:      tk,
			HostPriv:    hostPriv,
			HostEphPriv: hostEph,
		}, "gap-ch", 1)
		hCh <- hRes{enc, herr}
	}()
	wsC, err := dialer(ctx, tk.LeaseID, "gap-ch", "caller")
	if err != nil {
		t.Fatal(err)
	}
	cEnc, err := tunnel.HandshakeCaller(ctx, wsC, tk, tunnel.CallerAuth{
		Ed25519Priv:     alicePriv,
		ExpectedHostPub: hostPub,
	}, "gap-ch", 1, now)
	if err != nil {
		t.Fatalf("HandshakeCaller: %v", err)
	}
	defer cEnc.Close()
	hr := <-hCh
	if hr.err != nil {
		t.Fatalf("HandshakeHost: %v", hr.err)
	}
	defer hr.conn.Close()

	// Send three separate frames ("one", "two", "three") + CloseWrite.
	// Broker observer drops counter=2 ("two").
	go func() {
		_, _ = cEnc.Write([]byte("one "))
		_, _ = cEnc.Write([]byte("two "))
		_, _ = cEnc.Write([]byte("three"))
		_ = cEnc.CloseWrite()
	}()

	got, readErr := io.ReadAll(hr.conn)
	if readErr == nil {
		t.Fatalf("dropped intermediate frame succeeded with %q and nil error (S1-02)", string(got))
	}
	if strings.Contains(string(got), "three") {
		t.Fatalf("receiver exposed post-gap plaintext %q after dropped counter 2", string(got))
	}
	if !obs.droppedCounter {
		t.Fatal("observer never dropped counter 2")
	}
}

// TestTunnelMissingHostPinRefused verifies S1-03: caller verification and
// handshake fail closed whenever ExpectedHostPub is missing or empty.
func TestTunnelMissingHostPinRefused(t *testing.T) {
	_, brokerURL, _ := startSharedPortBrokerProxy(t, nil)
	_, roguePriv, alicePub, alicePriv := makePairKeys(t)
	rogueEph, _ := tunnel.GenerateX25519Keypair()
	now := time.Now()
	grantSum := sha256.Sum256([]byte("no-pin"))
	tk := &tunnel.Ticket{
		LeaseID:       "sl-nopin",
		HostID:        "mac-host-1",
		Slot:          "mac-host-1/DEV-1",
		Serial:        "DEV-1",
		Fence:         1,
		Principal:     "alice",
		CallerLabel:   "alice",
		Executor:      "isolated-ws",
		TrustMode:     "isolated_network",
		Capabilities:  tunnel.Capabilities{Profile: adbproto.ProfileFull},
		HostEphPubKey: rogueEph.PublicKey().Bytes(),
		CallerPubKey:  alicePub,
		GrantDigest:   grantSum[:],
		IssuedAtUnix:  now.Unix() - 1,
		ExpiresAtUnix: now.Add(time.Minute).Unix(),
	}
	_ = tunnel.SignTicket(tk, roguePriv)

	if err := tunnel.VerifyTicket(tk, nil, now); err == nil || envelope.As(err).Code != envelope.CodeTicketInvalid {
		t.Fatalf("VerifyTicket with nil expectedHostPub = %v, want ticket_invalid (S1-03)", err)
	}

	dialer, _ := tunnel.NewBrokerDataDialer(brokerURL, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		ws, derr := dialer(ctx, tk.LeaseID, "np-ch", "host")
		if derr == nil {
			defer ws.CloseNow()
			_, _ = tunnel.HandshakeHost(ctx, ws, tunnel.HostAuth{
				Ticket:      tk,
				HostPriv:    roguePriv,
				HostEphPriv: rogueEph,
			}, "np-ch", 0)
		}
	}()
	wsC, err := dialer(ctx, tk.LeaseID, "np-ch", "caller")
	if err != nil {
		t.Fatal(err)
	}
	defer wsC.CloseNow()
	if _, err := tunnel.HandshakeCaller(ctx, wsC, tk, tunnel.CallerAuth{
		Ed25519Priv:     alicePriv,
		ExpectedHostPub: nil, // missing pin MUST fail closed!
	}, "np-ch", 0, now); err == nil || envelope.As(err).Code != envelope.CodeTicketInvalid {
		t.Fatalf("HandshakeCaller with empty ExpectedHostPub = %v, want ticket_invalid (S1-03)", err)
	}
}

// TestTunnelDisklessHandshakeAndRxBufFenceCheck verifies S1-08 & S1-09:
//   - Diskless X25519 static-DH handshake succeeds with pinned host key and
//     refuses wrong diskless key.
//   - EncryptedConn.Read rechecks live fence BEFORE draining buffered rxBuf bytes.
func TestTunnelDisklessHandshakeAndRxBufFenceCheck(t *testing.T) {
	_, brokerURL, _ := startSharedPortBrokerProxy(t, nil)
	hostPub, hostPriv, _, _ := makePairKeys(t)
	hostEph, _ := tunnel.GenerateX25519Keypair()
	callerDiskless, _ := tunnel.GenerateX25519Keypair()
	wrongDiskless, _ := tunnel.GenerateX25519Keypair()

	now := time.Now()
	grantSum := sha256.Sum256([]byte("diskless-hs"))
	tk := &tunnel.Ticket{
		LeaseID:       "sl-dless-1",
		HostID:        "mac-host-1",
		Slot:          "mac-host-1/DEV-1",
		Serial:        "DEV-1",
		Fence:         7,
		Diskless:      true,
		CallerLabel:   tunnel.UnverifiedDisklessLabel,
		Executor:      "shared-exec",
		TrustMode:     "shared_uid",
		Capabilities:  tunnel.Capabilities{Profile: adbproto.ProfileFull, DenyDevTools: true, NonRenewable: true},
		HostEphPubKey: hostEph.PublicKey().Bytes(),
		CallerPubKey:  callerDiskless.PublicKey().Bytes(),
		GrantDigest:   grantSum[:],
		IssuedAtUnix:  now.Unix() - 1,
		ExpiresAtUnix: now.Add(time.Minute).Unix(),
	}
	if err := tunnel.SignTicket(tk, hostPriv); err != nil {
		t.Fatal(err)
	}

	dialer, _ := tunnel.NewBrokerDataDialer(brokerURL, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Wrong diskless key refused immediately.
	wsBad, _ := dialer(ctx, tk.LeaseID, "dl-bad", "caller")
	if _, err := tunnel.HandshakeCaller(ctx, wsBad, tk, tunnel.CallerAuth{
		DisklessX25519Priv: wrongDiskless,
		ExpectedHostPub:    hostPub,
	}, "dl-bad", 0, now); err == nil || envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
		t.Fatalf("wrong diskless key = %v, want approval_binding_failed", err)
	}
	_ = wsBad.CloseNow()

	// Valid diskless handshake + rxBuf recheck after fence revocation (S1-09).
	var revoked atomic.Bool
	type hRes struct {
		conn *tunnel.EncryptedConn
		err  error
	}
	hCh := make(chan hRes, 1)
	go func() {
		ws, derr := dialer(ctx, tk.LeaseID, "dl-ok", "host")
		if derr != nil {
			hCh <- hRes{nil, derr}
			return
		}
		enc, herr := tunnel.HandshakeHost(ctx, ws, tunnel.HostAuth{
			Ticket:      tk,
			HostPriv:    hostPriv,
			HostEphPriv: hostEph,
			CheckFence: func(lid string, f uint64) error {
				if revoked.Load() {
					return envelope.New(envelope.CodePreempted, "revoked")
				}
				return nil
			},
		}, "dl-ok", 0)
		hCh <- hRes{enc, herr}
	}()
	wsOK, err := dialer(ctx, tk.LeaseID, "dl-ok", "caller")
	if err != nil {
		t.Fatal(err)
	}
	cEnc, err := tunnel.HandshakeCaller(ctx, wsOK, tk, tunnel.CallerAuth{
		DisklessX25519Priv: callerDiskless,
		ExpectedHostPub:    hostPub,
	}, "dl-ok", 0, now)
	if err != nil {
		t.Fatalf("diskless HandshakeCaller: %v", err)
	}
	defer cEnc.Close()
	hr := <-hCh
	if hr.err != nil {
		t.Fatalf("diskless HandshakeHost: %v", hr.err)
	}
	defer hr.conn.Close()

	// Write a 10-byte frame; host reads 1 byte so 9 bytes stay in rxBuf, then
	// fence revokes: next Read MUST fail closed instead of draining rxBuf!
	if _, err := cEnc.Write([]byte("0123456789")); err != nil {
		t.Fatal(err)
	}
	var one [1]byte
	if n, err := hr.conn.Read(one[:]); err != nil || n != 1 || one[0] != '0' {
		t.Fatalf("initial 1B read = (%d, %q, %v)", n, string(one[:]), err)
	}
	revoked.Store(true)
	var rest [9]byte
	if n, err := hr.conn.Read(rest[:]); err == nil || n != 0 {
		t.Fatalf("rxBuf leaked %d bytes (%q) after fence revocation (S1-09)", n, string(rest[:n]))
	}
}

// TestTunnelBarrier verifies DONE WHEN (b) core barrier properties AND S1-06:
// preemption under broker partition, expiry under broker partition, host
// restart, stale-frame replay, and synchronous joining of reverse callbacks
// blocked on a stalled data rendezvous.
func TestTunnelBarrier(t *testing.T) {
	for _, mode := range []tunnel.MuxMode{tunnel.MuxYamux, tunnel.MuxConnPerStream} {
		t.Run("PreemptionUnderBrokerPartition/"+string(mode), func(t *testing.T) {
			_, brokerURL, srv := startSharedPortBrokerProxy(t, nil)
			fake := startFakeUpstreamADB(t, "DEV-BAR-01")
			_, hostPriv, alicePub, alicePriv := makePairKeys(t)

			bridge, hostSess, remoteSess, _ := startTunnelStack(t, brokerURL, mode, fake, "sl-bp-"+string(mode[:3]), 1, 2*time.Minute, hostPriv, alicePub, alicePriv)
			defer remoteSess.Close()
			defer hostSess.Close()

			ctx := context.Background()
			st, err := remoteSess.OpenService(ctx, "shell:sink")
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
			if err := hostSess.Revoke(envelope.CodePreempted); err != nil {
				t.Fatalf("local host Revoke during partition failed: %v", err)
			}
			fake.afterRevoke.Store(true)

			srv.SetPartition(false)
			<-writerDone
			_, _ = st.Write([]byte("POST-PREEMPT-AFTER-HEAL"))
			_, openErr := remoteSess.OpenService(ctx, "shell:echo should-fail")
			if openErr == nil {
				t.Fatal("OpenService succeeded after host preemption")
			}
			time.Sleep(100 * time.Millisecond)

			if n := fake.bytesAfterRev.Load(); n != 0 {
				t.Fatalf("upstream device received %d bytes after preemption barrier, want 0", n)
			}
			_ = bridge
		})

		t.Run("ReverseCallbackBlockedRendezvousJoinedBeforeRevokeReturns/"+string(mode), func(t *testing.T) {
			_, brokerURL, srv := startSharedPortBrokerProxy(t, nil)
			fake := startFakeUpstreamADB(t, "DEV-BAR-REV")
			_, hostPriv, alicePub, alicePriv := makePairKeys(t)

			_, hostSess, remoteSess, _ := startTunnelStack(t, brokerURL, mode, fake, "sl-brev-"+string(mode[:3]), 1, 2*time.Minute, hostPriv, alicePub, alicePriv)
			defer remoteSess.Close()

			if err := remoteSess.OpenReverse(context.Background(), 18222, func(c io.ReadWriteCloser) {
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
				revDone <- hostSess.Revoke(envelope.CodePreempted)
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
	}

	t.Run("ExpiryUnderBrokerPartition", func(t *testing.T) {
		_, brokerURL, srv := startSharedPortBrokerProxy(t, nil)
		fake := startFakeUpstreamADB(t, "DEV-BAR-02")
		_, hostPriv, alicePub, alicePriv := makePairKeys(t)

		bridge, hostSess, remoteSess, _ := startTunnelStack(t, brokerURL, tunnel.MuxYamux, fake, "sl-bar-exp", 1, 1500*time.Millisecond, hostPriv, alicePub, alicePriv)
		defer remoteSess.Close()
		defer hostSess.Close()

		st, err := remoteSess.OpenService(context.Background(), "shell:sink")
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
		hostPub, hostPriv, alicePub, alicePriv := makePairKeys(t)

		f1, err := store.BumpFence(stateDir, fake.serial, 0, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		_, hostSess1, remoteSess1, oldTicket := startTunnelStack(t, brokerURL, tunnel.MuxYamux, fake, "sl-bar-rst1", f1, 2*time.Minute, hostPriv, alicePub, alicePriv)

		st1, err := remoteSess1.OpenService(context.Background(), "shell:echo gen1")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(st1)
		st1.Close()

		_ = hostSess1.Revoke(envelope.CodePreempted)
		fake.afterRevoke.Store(true)

		f2, err := store.BumpFence(stateDir, fake.serial, 0, time.Now())
		if err != nil || f2 <= f1 {
			t.Fatalf("persisted fence after restart = %d (err=%v), want > %d", f2, err, f1)
		}

		bridge2, hostSess2, remoteSess2, _ := startTunnelStack(t, brokerURL, tunnel.MuxYamux, fake, "sl-bar-rst2", f2, 2*time.Minute, hostPriv, alicePub, alicePriv)
		defer remoteSess2.Close()
		defer hostSess2.Revoke(envelope.CodeLeaseExpired)
		defer bridge2.Close()

		if _, err := remoteSess1.OpenService(context.Background(), "shell:echo stale-after-restart"); err == nil {
			t.Fatal("stale session opened service after host restart")
		}
		_ = remoteSess1.Close()

		dialer, _ := tunnel.NewBrokerDataDialer(brokerURL, nil)
		rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer rcancel()
		freshHostEph, _ := tunnel.GenerateX25519Keypair()
		hostErrCh := make(chan error, 1)
		go func() {
			ws, derr := dialer(rctx, oldTicket.LeaseID, "stale-ch", "host")
			if derr != nil {
				hostErrCh <- derr
				return
			}
			defer ws.CloseNow()
			restartedTk := *oldTicket
			restartedTk.Fence = f2
			_, herr := tunnel.HandshakeHost(rctx, ws, tunnel.HostAuth{
				Ticket:      &restartedTk,
				HostPriv:    hostPriv,
				HostEphPriv: freshHostEph,
				CheckFence: func(_ string, fence uint64) error {
					if fence != f2 {
						return envelope.New(envelope.CodeFenceMismatch, "stale fence %d < %d", fence, f2)
					}
					return nil
				},
			}, "stale-ch", 0)
			hostErrCh <- herr
		}()
		wsOld, derr := dialer(rctx, oldTicket.LeaseID, "stale-ch", "caller")
		if derr != nil {
			t.Fatal(derr)
		}
		_, oldErr := tunnel.HandshakeCaller(rctx, wsOld, oldTicket, tunnel.CallerAuth{
			Ed25519Priv:     alicePriv,
			ExpectedHostPub: hostPub,
		}, "stale-ch", 0, time.Now())
		_ = wsOld.CloseNow()
		hostErr := <-hostErrCh
		if oldErr == nil || hostErr == nil {
			t.Fatalf("expected post-restart stale fence handshake failure, got caller=%v host=%v", oldErr, hostErr)
		}
		if n := fake.bytesAfterRev.Load(); n != 0 {
			t.Fatalf("upstream device received %d bytes from old lease after restart, want 0", n)
		}
	})

	t.Run("StaleFrameReplayRejected", func(t *testing.T) {
		obs := &faultObserver{replayOnce: true}
		_, brokerURL, _ := startSharedPortBrokerProxy(t, obs)
		fake := startFakeUpstreamADB(t, "DEV-BAR-04")
		_, hostPriv, alicePub, alicePriv := makePairKeys(t)

		bridge, hostSess, remoteSess, _ := startTunnelStack(t, brokerURL, tunnel.MuxYamux, fake, "sl-bar-replay", 1, 2*time.Minute, hostPriv, alicePub, alicePriv)
		defer remoteSess.Close()
		defer hostSess.Revoke(envelope.CodeLeaseExpired)
		defer bridge.Close()

		var sawDisconnect bool
		for i := 0; i < 8; i++ {
			st, err := remoteSess.OpenService(context.Background(), fmt.Sprintf("shell:echo msg-%d", i))
			if err != nil {
				sawDisconnect = true
				break
			}
			_, rerr := io.ReadAll(st)
			st.Close()
			if rerr != nil {
				sawDisconnect = true
				break
			}
		}
		obs.mu.Lock()
		replayed := obs.replayed
		obs.mu.Unlock()
		if !replayed {
			t.Fatal("observer did not trigger frame replay")
		}
		if !sawDisconnect {
			t.Fatal("expected replayed encrypted frame to fail monotonic counter check and terminate tunnel")
		}
	})
}

// TestBrokerUntrusted verifies DONE WHEN (c): the broker sees only ciphertext,
// cannot forge a grant the host accepts, and cannot substitute an endpoint key
// without the other end refusing the session.
func TestBrokerUntrusted(t *testing.T) {
	t.Run("BrokerSeesOnlyCiphertext", func(t *testing.T) {
		obs := &faultObserver{}
		_, brokerURL, _ := startSharedPortBrokerProxy(t, obs)
		fake := startFakeUpstreamADB(t, "DEV-SEC-01")
		_, hostPriv, alicePub, alicePriv := makePairKeys(t)

		bridge, hostSess, remoteSess, _ := startTunnelStack(t, brokerURL, tunnel.MuxYamux, fake, "sl-sec-ciph", 1, 2*time.Minute, hostPriv, alicePub, alicePriv)
		defer remoteSess.Close()
		defer hostSess.Revoke(envelope.CodeLeaseExpired)
		defer bridge.Close()

		st, err := remoteSess.OpenService(context.Background(), "shell:echo SECRET_SENTINEL_CMD_94821")
		if err != nil {
			t.Fatalf("OpenService: %v", err)
		}
		reply, err := io.ReadAll(st)
		st.Close()
		if err != nil || !strings.Contains(string(reply), "SECRET_SENTINEL_REPLY_73619") {
			t.Fatalf("reply = (%q, %v), want SECRET_SENTINEL_REPLY_73619", string(reply), err)
		}

		obs.mu.Lock()
		all := append([][]byte(nil), obs.capturedC2H...)
		all = append(all, obs.capturedH2C...)
		obs.mu.Unlock()
		if len(all) < 4 {
			t.Fatalf("expected broker to observe handshake + encrypted frames, saw %d", len(all))
		}
		secrets := []string{
			"SECRET_SENTINEL_CMD_94821",
			"SECRET_SENTINEL_REPLY_73619",
			"shell:echo",
			"open_service",
		}
		for i, frame := range all {
			for _, secret := range secrets {
				if bytes.Contains(frame, []byte(secret)) {
					t.Fatalf("broker observed plaintext %q in frame #%d", secret, i)
				}
			}
		}
	})

	t.Run("BrokerCannotForgeOrTamperGrant", func(t *testing.T) {
		hostPub, hostPriv, alicePub, _ := makePairKeys(t)
		_, brokerRoguePriv, _ := tunnel.GenerateEd25519Keypair()
		hostEph, _ := tunnel.GenerateX25519Keypair()
		now := time.Now()
		grantSum := sha256.Sum256([]byte("forge-test"))

		forged := &tunnel.Ticket{
			LeaseID:       "sl-forged",
			HostID:        "mac-host-1",
			Slot:          "mac-host-1/DEV-SEC-01",
			Serial:        "DEV-SEC-01",
			Fence:         99,
			Principal:     "alice",
			CallerLabel:   "alice",
			Executor:      "isolated-ws",
			TrustMode:     "isolated_network",
			Capabilities:  tunnel.Capabilities{Profile: adbproto.ProfileFull},
			HostEphPubKey: hostEph.PublicKey().Bytes(),
			CallerPubKey:  alicePub,
			GrantDigest:   grantSum[:],
			IssuedAtUnix:  now.Unix() - 1,
			ExpiresAtUnix: now.Add(time.Minute).Unix(),
		}
		if err := tunnel.SignTicket(forged, brokerRoguePriv); err != nil {
			t.Fatal(err)
		}
		if err := tunnel.VerifyTicket(forged, hostPub, now); err == nil || envelope.As(err).Code != envelope.CodeTicketInvalid {
			t.Fatalf("broker-forged ticket accepted: %v, want ticket_invalid", err)
		}

		real := *forged
		real.Capabilities.Profile = adbproto.ProfileH5
		if err := tunnel.SignTicket(&real, hostPriv); err != nil {
			t.Fatal(err)
		}
		if err := tunnel.VerifyTicket(&real, hostPub, now); err != nil {
			t.Fatalf("valid host ticket rejected: %v", err)
		}

		tamperedProfile := real
		tamperedProfile.Capabilities.Profile = adbproto.ProfileFull
		if err := tunnel.VerifyTicket(&tamperedProfile, hostPub, now); err == nil {
			t.Fatal("broker-escalated ticket profile (h5->full) was accepted")
		}

		tamperedFence := real
		tamperedFence.Fence++
		if err := tunnel.VerifyTicket(&tamperedFence, hostPub, now); err == nil {
			t.Fatal("broker-modified ticket fence was accepted")
		}

		malloryPub, _, _ := tunnel.GenerateEd25519Keypair()
		tamperedCaller := real
		tamperedCaller.CallerPubKey = malloryPub
		if err := tunnel.VerifyTicket(&tamperedCaller, hostPub, now); err == nil {
			t.Fatal("broker-substituted caller pubkey in ticket was accepted")
		}
	})

	t.Run("BrokerCannotSubstituteCallerKey", func(t *testing.T) {
		malloryEph, _ := tunnel.GenerateX25519Keypair()
		obs := &faultObserver{substClientPK: malloryEph.PublicKey().Bytes()}
		_, brokerURL, _ := startSharedPortBrokerProxy(t, obs)
		hostPub, hostPriv, alicePub, alicePriv := makePairKeys(t)
		hostEph, _ := tunnel.GenerateX25519Keypair()
		now := time.Now()
		grantSum := sha256.Sum256([]byte("mitm-c"))
		tk := &tunnel.Ticket{
			LeaseID:       "sl-mitm-c",
			HostID:        "mac-host-1",
			Slot:          "mac-host-1/DEV-1",
			Serial:        "DEV-1",
			Fence:         1,
			Principal:     "alice",
			CallerLabel:   "alice",
			Executor:      "isolated-ws",
			TrustMode:     "isolated_network",
			Capabilities:  tunnel.Capabilities{Profile: adbproto.ProfileFull},
			HostEphPubKey: hostEph.PublicKey().Bytes(),
			CallerPubKey:  alicePub,
			GrantDigest:   grantSum[:],
			IssuedAtUnix:  now.Unix() - 1,
			ExpiresAtUnix: now.Add(time.Minute).Unix(),
		}
		_ = tunnel.SignTicket(tk, hostPriv)

		dialer, _ := tunnel.NewBrokerDataDialer(brokerURL, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		hostErrCh := make(chan error, 1)
		go func() {
			ws, derr := dialer(ctx, tk.LeaseID, "mux-0", "host")
			if derr != nil {
				hostErrCh <- derr
				return
			}
			defer ws.CloseNow()
			_, herr := tunnel.HandshakeHost(ctx, ws, tunnel.HostAuth{
				Ticket:      tk,
				HostPriv:    hostPriv,
				HostEphPriv: hostEph,
			}, "mux-0", 0)
			hostErrCh <- herr
		}()
		wsC, err := dialer(ctx, tk.LeaseID, "mux-0", "caller")
		if err != nil {
			t.Fatal(err)
		}
		_, callerErr := tunnel.HandshakeCaller(ctx, wsC, tk, tunnel.CallerAuth{
			Ed25519Priv:     alicePriv,
			ExpectedHostPub: hostPub,
		}, "mux-0", 0, now)
		_ = wsC.CloseNow()
		hostErr := <-hostErrCh
		if hostErr == nil || callerErr == nil {
			t.Fatalf("MITM caller key substitution not refused: host=%v caller=%v", hostErr, callerErr)
		}
		if envelope.As(hostErr).Code != envelope.CodeApprovalBindingFailed {
			t.Fatalf("host MITM error code = %s, want approval_binding_failed", envelope.As(hostErr).Code)
		}
	})

	t.Run("BrokerCannotSubstituteHostKey", func(t *testing.T) {
		malloryEph, _ := tunnel.GenerateX25519Keypair()
		obs := &faultObserver{substHostPK: malloryEph.PublicKey().Bytes()}
		_, brokerURL, _ := startSharedPortBrokerProxy(t, obs)
		hostPub, hostPriv, alicePub, alicePriv := makePairKeys(t)
		hostEph, _ := tunnel.GenerateX25519Keypair()
		now := time.Now()
		grantSum := sha256.Sum256([]byte("mitm-h"))
		tk := &tunnel.Ticket{
			LeaseID:       "sl-mitm-h",
			HostID:        "mac-host-1",
			Slot:          "mac-host-1/DEV-1",
			Serial:        "DEV-1",
			Fence:         1,
			Principal:     "alice",
			CallerLabel:   "alice",
			Executor:      "isolated-ws",
			TrustMode:     "isolated_network",
			Capabilities:  tunnel.Capabilities{Profile: adbproto.ProfileFull},
			HostEphPubKey: hostEph.PublicKey().Bytes(),
			CallerPubKey:  alicePub,
			GrantDigest:   grantSum[:],
			IssuedAtUnix:  now.Unix() - 1,
			ExpiresAtUnix: now.Add(time.Minute).Unix(),
		}
		_ = tunnel.SignTicket(tk, hostPriv)

		dialer, _ := tunnel.NewBrokerDataDialer(brokerURL, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		hostErrCh := make(chan error, 1)
		go func() {
			ws, derr := dialer(ctx, tk.LeaseID, "mux-0", "host")
			if derr != nil {
				hostErrCh <- derr
				return
			}
			defer ws.CloseNow()
			_, herr := tunnel.HandshakeHost(ctx, ws, tunnel.HostAuth{
				Ticket:      tk,
				HostPriv:    hostPriv,
				HostEphPriv: hostEph,
			}, "mux-0", 0)
			hostErrCh <- herr
		}()
		wsC, err := dialer(ctx, tk.LeaseID, "mux-0", "caller")
		if err != nil {
			t.Fatal(err)
		}
		_, callerErr := tunnel.HandshakeCaller(ctx, wsC, tk, tunnel.CallerAuth{
			Ed25519Priv:     alicePriv,
			ExpectedHostPub: hostPub,
		}, "mux-0", 0, now)
		_ = wsC.CloseNow()
		hostErr := <-hostErrCh
		if callerErr == nil || hostErr == nil {
			t.Fatalf("MITM host key substitution not refused: caller=%v host=%v", callerErr, hostErr)
		}
		if envelope.As(callerErr).Code != envelope.CodeApprovalBindingFailed {
			t.Fatalf("caller MITM error code = %s, want approval_binding_failed", envelope.As(callerErr).Code)
		}
	})

	t.Run("BrokerCannotTamperHeaderOrAEADCiphertext", func(t *testing.T) {
		// 1. Mutated fence header fails header check before decryption.
		obsHdr := &faultObserver{tamperHeader: true}
		_, brokerURL1, _ := startSharedPortBrokerProxy(t, obsHdr)
		fake1 := startFakeUpstreamADB(t, "DEV-SEC-02")
		_, hostPriv, alicePub, alicePriv := makePairKeys(t)

		bridge1, hostSess1, remoteSess1, _ := startTunnelStack(t, brokerURL1, tunnel.MuxYamux, fake1, "sl-sec-hdr", 1, 2*time.Minute, hostPriv, alicePub, alicePriv)
		st1, err1 := remoteSess1.OpenService(context.Background(), "shell:echo tampered-hdr")
		if err1 == nil {
			_, err1 = io.ReadAll(st1)
			st1.Close()
		}
		_ = remoteSess1.Close()
		_ = hostSess1.Revoke(envelope.CodeLeaseExpired)
		_ = bridge1.Close()
		if err1 == nil {
			t.Fatal("expected header-tampered frame (flipped fence bit) to be rejected")
		}

		// 2. Untouched header + flipped GCM tag/ciphertext bit exercises AEAD.Open directly (S1-08).
		obsTag := &faultObserver{tamperCiphertext: true}
		_, brokerURL2, _ := startSharedPortBrokerProxy(t, obsTag)
		fake2 := startFakeUpstreamADB(t, "DEV-SEC-03")
		bridge2, hostSess2, remoteSess2, _ := startTunnelStack(t, brokerURL2, tunnel.MuxYamux, fake2, "sl-sec-aead", 1, 2*time.Minute, hostPriv, alicePub, alicePriv)
		st2, err2 := remoteSess2.OpenService(context.Background(), "shell:echo tampered-aead")
		if err2 == nil {
			_, err2 = io.ReadAll(st2)
			st2.Close()
		}
		_ = remoteSess2.Close()
		_ = hostSess2.Revoke(envelope.CodeLeaseExpired)
		_ = bridge2.Close()
		if err2 == nil {
			t.Fatal("expected AEAD ciphertext/tag-tampered frame to be rejected")
		}
	})
}
