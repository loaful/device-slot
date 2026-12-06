package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/store"
)

func requireRealADBBinary(t *testing.T) string {
	t.Helper()
	home, _ := os.UserHomeDir()
	p, err := (adb.Runner{}).FindBinary(os.Getenv, home)
	if err != nil {
		t.Fatalf("real adb binary is required by Goal 03 boundaries (never skip): %v", err)
	}
	return p
}

func shortCLIStateDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

type scopedFakeADBServer struct {
	ln       net.Listener
	port     string
	mu       sync.Mutex
	reverses map[uint16]string
	killFail bool
}

func startScopedFakeADBServer(t *testing.T) *scopedFakeADBServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	f := &scopedFakeADBServer{
		ln:       ln,
		port:     port,
		reverses: map[uint16]string{},
	}
	t.Cleanup(func() { _ = ln.Close() })
	go f.serve()
	return f
}

func (f *scopedFakeADBServer) serve() {
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		go f.handleConn(c)
	}
}

func (f *scopedFakeADBServer) handleConn(conn net.Conn) {
	defer conn.Close()
	selected := ""
	for {
		req, err := adbproto.ReadMessage(conn)
		if err != nil {
			return
		}
		if selected == "" {
			switch {
			case req == "host:version":
				_ = adbproto.WriteOKAYData(conn, adbproto.ProtocolVersion)
				return
			case req == "host:devices":
				_ = adbproto.WriteOKAYData(conn, "LEASED01\tdevice\nOTHER99\tdevice\n")
				return
			case req == "host:devices-l":
				_ = adbproto.WriteOKAYData(conn,
					"LEASED01               device product:test model:Pixel_Test device:test transport_id:1\n"+
						"OTHER99                device product:test model:Other_Phone device:other transport_id:2\n")
				return
			case req == "host-serial:LEASED01:features":
				_ = adbproto.WriteOKAYData(conn, "shell_v2,cmd,stat_v2,ls_v2,fixed_push_mkdir,abb,abb_exec,sendrecv_v2")
				return
			case req == "host:tport:serial:LEASED01":
				_ = adbproto.WriteOKAYTransport(conn, 1)
				selected = "LEASED01"
				continue
			case req == "host:transport:LEASED01":
				_ = adbproto.WriteOKAY(conn)
				selected = "LEASED01"
				continue
			default:
				_ = adbproto.WriteFAIL(conn, "unsupported fake host req: "+req)
				return
			}
		}

		// Stage 2 device services.
		switch {
		case req == "tcp:8080":
			_ = adbproto.WriteOKAY(conn)
			_, _ = io.Copy(conn, conn)
			return

		case strings.HasPrefix(req, "shell,v2,") || strings.HasPrefix(req, "shell,v2:"):
			_, cmd, _ := strings.Cut(req, ":")
			_ = adbproto.WriteOKAY(conn)
			out, exitCode := f.evalShell(cmd)
			writeShellV2Frame(conn, 1, []byte(out))
			writeShellV2Frame(conn, 3, []byte{exitCode})
			return

		case strings.HasPrefix(req, "exec:") || strings.HasPrefix(req, "shell:"):
			_, cmd, _ := strings.Cut(req, ":")
			_ = adbproto.WriteOKAY(conn)
			out, _ := f.evalShell(cmd)
			_, _ = conn.Write([]byte(out))
			return

		case req == "localabstract:webview_devtools_remote_4321":
			_ = adbproto.WriteOKAY(conn)
			f.handleDevToolsHTTP(conn)
			return

		case strings.HasPrefix(req, "reverse:forward:norebind:"):
			rest := strings.TrimPrefix(req, "reverse:forward:norebind:")
			devSpec, localSpec, ok := strings.Cut(rest, ";")
			if !ok {
				_ = adbproto.WriteFAIL(conn, "bad reverse spec")
				return
			}
			var port uint16
			_, _ = fmt.Sscanf(strings.TrimPrefix(devSpec, "tcp:"), "%d", &port)
			f.mu.Lock()
			f.reverses[port] = localSpec
			f.mu.Unlock()
			_ = adbproto.WriteOKAY(conn)
			_ = adbproto.WriteOKAY(conn)
			return

		case strings.HasPrefix(req, "reverse:killforward:tcp:"):
			var port uint16
			_, _ = fmt.Sscanf(strings.TrimPrefix(req, "reverse:killforward:tcp:"), "%d", &port)
			f.mu.Lock()
			killFail := f.killFail
			if !killFail {
				delete(f.reverses, port)
			}
			f.mu.Unlock()
			_ = adbproto.WriteOKAY(conn)
			if killFail {
				_ = adbproto.WriteFAIL(conn, "device offline during killforward")
				return
			}
			_ = adbproto.WriteOKAY(conn)
			return

		case req == "reverse:list-forward":
			f.mu.Lock()
			var b strings.Builder
			for p, loc := range f.reverses {
				fmt.Fprintf(&b, "UsbFfs tcp:%d %s\n", p, loc)
			}
			f.mu.Unlock()
			_ = adbproto.WriteOKAYData(conn, b.String())
			return

		default:
			_ = adbproto.WriteFAIL(conn, "unsupported fake device svc: "+req)
			return
		}
	}
}

func (f *scopedFakeADBServer) evalShell(cmd string) (string, byte) {
	cmd = strings.TrimSpace(cmd)
	switch {
	case cmd == "cat /proc/net/unix":
		return "Num RefCount Protocol Flags Type St Inode Path\n" +
			"0000: 00000002 00000000 00010000 0001 01 100 @webview_devtools_remote_4321\n" +
			"0000: 00000002 00000000 00010000 0001 01 101 @webview_devtools_remote_9999\n" +
			"0000: 00000002 00000000 00010000 0001 01 102 @chrome_devtools_remote\n", 0
	case cmd == "cat /proc/4321/cmdline":
		return "com.example.app\x00", 0
	case cmd == "cat /proc/9999/cmdline":
		return "com.other.app\x00", 0
	case strings.HasPrefix(cmd, "echo "):
		return strings.TrimPrefix(cmd, "echo ") + "\n", 0
	default:
		return "ok:" + cmd + "\n", 0
	}
}

func (f *scopedFakeADBServer) handleDevToolsHTTP(conn net.Conn) {
	br := bufio.NewReader(conn)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	body := `{"Browser":"Chrome/128.0.0.0","Protocol-Version":"1.3","webSocketDebuggerUrl":"ws://127.0.0.1/devtools/browser"}`
	if req.URL.Path == "/json/list" {
		body = `[{"id":"page-1","title":"Demo","type":"page","url":"http://127.0.0.1:18080/"}]`
	}
	fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
}

func writeShellV2Frame(w io.Writer, id byte, data []byte) {
	var hdr [5]byte
	hdr[0] = id
	binary.LittleEndian.PutUint32(hdr[1:], uint32(len(data)))
	_, _ = w.Write(hdr[:])
	_, _ = w.Write(data)
}

func scopedEnv(stateDir, homeDir, realADB, fakePort string) []string {
	return []string{
		"HOME=" + homeDir,
		"XDG_CONFIG_HOME=" + filepath.Join(homeDir, "xdg"),
		"DEVICE_SLOT_STATE_DIR=" + stateDir,
		"ADB_SLOT_STATE_DIR=" + stateDir,
		"DEVICE_SLOT_ADB_PORT=" + fakePort,
		"ADB_SLOT_ADB_PORT=" + fakePort,
		"ADB_PATH=" + realADB,
		"PATH=" + filepath.Dir(realADB) + ":/usr/bin:/bin",
		"ME_UNATTENDED=0",
		"AGY_UNATTENDED=0",
		"OWL_DISPATCH_RUN=0",
		"OWL_DISPATCH_RUN_ID=0",
	}
}

func runRealADBWithSocket(t *testing.T, adbBin, sockEnv, serial string, timeout time.Duration, args ...string) (int, string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, adbBin, args...)
	env := []string{
		"PATH=" + filepath.Dir(adbBin) + ":/usr/bin:/bin",
		"HOME=" + t.TempDir(),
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
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			code = -1
		}
	}
	return code, outBuf.String(), errBuf.String()
}

func waitFileContent(t *testing.T, path string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if raw, err := os.ReadFile(path); err == nil && len(bytes.TrimSpace(raw)) > 0 {
			return strings.TrimSpace(string(raw))
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for file %s", path)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestHelperScopedExecChild runs inside `device-slot exec --scoped` to verify
// listener pre-binding and absence of inherited listener/upstream FDs.
func TestHelperScopedExecChild(t *testing.T) {
	if os.Getenv("GO_WANT_SCOPED_CHILD_HELPER") != "1" {
		return
	}
	sockEnv := os.Getenv("ADB_SERVER_SOCKET")
	leaseID := os.Getenv("ADB_SLOT_LEASE")
	serial := os.Getenv("ANDROID_SERIAL")
	upstreamPort, _ := strconv.Atoi(os.Getenv("HELPER_UPSTREAM_PORT"))
	reportPath := os.Getenv("HELPER_REPORT_FILE")

	if !strings.HasPrefix(sockEnv, "localfilesystem:") {
		fmt.Fprintf(os.Stderr, "bad ADB_SERVER_SOCKET=%q\n", sockEnv)
		os.Exit(21)
	}
	sockPath := strings.TrimPrefix(sockEnv, "localfilesystem:")

	// 1. Socket (0600) and parent dir (0500) must already exist at child start!
	sfi, err := os.Stat(sockPath)
	if err != nil || sfi.Mode().Perm() != 0o600 {
		fmt.Fprintf(os.Stderr, "socket stat (%v, %v)\n", sfi, err)
		os.Exit(22)
	}
	dfi, err := os.Stat(filepath.Dir(sockPath))
	if err != nil || dfi.Mode().Perm() != 0o500 {
		fmt.Fprintf(os.Stderr, "lease dir stat (%v, %v)\n", dfi, err)
		os.Exit(23)
	}

	// 2. Inspect EVERY open FD >= 3 in /dev/fd and fail if ANY socket FD matches
	// the adapter unix listener or the upstream ADB TCP server!
	entries, err := os.ReadDir("/dev/fd")
	if err != nil {
		fmt.Fprintf(os.Stderr, "readdir /dev/fd: %v\n", err)
		os.Exit(24)
	}
	var leaked []string
	for _, e := range entries {
		fd, err := strconv.Atoi(e.Name())
		if err != nil || fd < 3 {
			continue
		}
		if sa, err := unix.Getsockname(fd); err == nil {
			switch v := sa.(type) {
			case *unix.SockaddrUnix:
				if v.Name != "" {
					leaked = append(leaked, fmt.Sprintf("fd=%d unix=%q", fd, v.Name))
				}
			case *unix.SockaddrInet4:
				leaked = append(leaked, fmt.Sprintf("fd=%d tcp4=%d.%d.%d.%d:%d", fd, v.Addr[0], v.Addr[1], v.Addr[2], v.Addr[3], v.Port))
			case *unix.SockaddrInet6:
				leaked = append(leaked, fmt.Sprintf("fd=%d tcp6=port:%d", fd, v.Port))
			}
		}
		if peer, err := unix.Getpeername(fd); err == nil {
			if v, ok := peer.(*unix.SockaddrInet4); ok && v.Port == upstreamPort {
				leaked = append(leaked, fmt.Sprintf("fd=%d peer_upstream=%d", fd, v.Port))
			}
		}
	}
	if len(leaked) > 0 {
		fmt.Fprintf(os.Stderr, "inherited socket FDs leaked to child: %v\n", leaked)
		os.Exit(25)
	}

	// 3. Real stock `adb devices` works immediately against the already-bound socket.
	adbBin := os.Getenv("HELPER_ADB_BIN")
	out, err := exec.Command(adbBin, "devices").CombinedOutput()
	if err != nil || !strings.Contains(string(out), serial+"\tdevice") || strings.Contains(string(out), "OTHER99") {
		fmt.Fprintf(os.Stderr, "stock adb devices failed inside child: err=%v out=%q\n", err, string(out))
		os.Exit(26)
	}
	shellOut, err := exec.Command(adbBin, "shell", "echo", "scoped-hello").CombinedOutput()
	if err != nil || strings.TrimSpace(string(shellOut)) != "scoped-hello" {
		fmt.Fprintf(os.Stderr, "stock adb shell failed inside child: err=%v out=%q\n", err, string(shellOut))
		os.Exit(27)
	}

	report := fmt.Sprintf("%s|%s|%s\n", serial, leaseID, sockPath)
	if err := os.WriteFile(reportPath, []byte(report), 0o600); err != nil {
		os.Exit(28)
	}
	os.Exit(0)
}

func TestExecSocketLifetime(t *testing.T) {
	adbBin := requireRealADBBinary(t)
	deviceSlotBin, _ := testBinaries(t)

	t.Run("listener_bound_before_child_starts_and_no_listener_or_tunnel_fd_inherited", func(t *testing.T) {
		fake := startScopedFakeADBServer(t)
		stateDir := shortCLIStateDir(t, "ds-s3fd-*")
		homeDir := t.TempDir()
		reportFile := filepath.Join(t.TempDir(), "report.txt")

		cmd := exec.Command(
			deviceSlotBin, "exec", "--scoped", "--slot", "LEASED01", "--owner", "s3-fd", "--",
			os.Args[0], "-test.run=^TestHelperScopedExecChild$",
		)
		cmd.Env = append(scopedEnv(stateDir, homeDir, adbBin, fake.port),
			"GO_WANT_SCOPED_CHILD_HELPER=1",
			"HELPER_UPSTREAM_PORT="+fake.port,
			"HELPER_ADB_BIN="+adbBin,
			"HELPER_REPORT_FILE="+reportFile,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("scoped exec child helper failed: err=%v\noutput:\n%s", err, string(out))
		}
		parts := strings.Split(waitFileContent(t, reportFile, time.Second), "|")
		if len(parts) != 3 || parts[0] != "LEASED01" || !strings.HasPrefix(parts[1], "sl-") {
			t.Fatalf("unexpected child report: %v", parts)
		}
		if _, err := os.Stat(store.LeaseSocketDir(stateDir, parts[1])); !os.IsNotExist(err) {
			t.Fatalf("0500 lease socket dir survived orderly exit: %v", err)
		}
	})

	t.Run("orderly_exit_closes_accepted_streams_removes_0500_dir_and_keeps_fence", func(t *testing.T) {
		fake := startScopedFakeADBServer(t)
		stateDir := shortCLIStateDir(t, "ds-s3ord-*")
		homeDir := t.TempDir()
		workDir := t.TempDir()
		readyFile := filepath.Join(workDir, "ready")
		exitGate := filepath.Join(workDir, "go-exit")

		script := fmt.Sprintf(
			`printf '%%s|%%s\n' "$ADB_SLOT_LEASE" "$ADB_SERVER_SOCKET" > %q; while [ ! -f %q ]; do sleep 0.02; done; exit 0`,
			readyFile, exitGate,
		)
		cmd := exec.Command(deviceSlotBin, "exec", "--scoped", "--slot", "LEASED01", "--owner", "s3-ord", "--", "/bin/sh", "-c", script)
		cmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}

		parts := strings.Split(waitFileContent(t, readyFile, 5*time.Second), "|")
		leaseID := parts[0]
		sockPath := strings.TrimPrefix(parts[1], "localfilesystem:")

		// Open an accepted bidirectional stream through the live adapter before exit.
		stream, err := net.DialTimeout("unix", sockPath, 2*time.Second)
		if err != nil {
			t.Fatalf("dial adapter socket: %v", err)
		}
		defer stream.Close()
		if err := adbproto.WriteMessage(stream, "host:tport:serial:LEASED01"); err != nil {
			t.Fatal(err)
		}
		if _, err := adbproto.ReadOKAYTransport(stream); err != nil {
			t.Fatal(err)
		}
		if err := adbproto.SendRequest(stream, "tcp:8080"); err != nil {
			t.Fatal(err)
		}
		if _, err := stream.Write([]byte("ping")); err != nil {
			t.Fatal(err)
		}
		var echoBuf [4]byte
		_ = stream.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := io.ReadFull(stream, echoBuf[:]); err != nil || string(echoBuf[:]) != "ping" {
			t.Fatalf("pre-exit stream echo = (%q, %v), want ping", string(echoBuf[:]), err)
		}

		// Trigger orderly child exit.
		if err := os.WriteFile(exitGate, []byte("go"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatalf("orderly exec failed: %v (out=%q err=%q)", err, outBuf.String(), errBuf.String())
		}

		// Accepted stream MUST close promptly on orderly exit.
		_ = stream.SetReadDeadline(time.Now().Add(2 * time.Second))
		var probe [1]byte
		if n, rerr := stream.Read(probe[:]); rerr == nil || n > 0 {
			t.Fatalf("accepted stream stayed open after orderly exit: n=%d err=%v", n, rerr)
		}

		// 0500 socket dir and active lease file removed, while persisted fence stays at 1.
		if _, err := os.Stat(store.LeaseSocketDir(stateDir, leaseID)); !os.IsNotExist(err) {
			t.Fatalf("0500 dir survived orderly exit: %v", err)
		}
		if _, err := os.Stat(store.LeaseFile(stateDir, "LEASED01")); !os.IsNotExist(err) {
			t.Fatalf("lease file survived orderly exit: %v", err)
		}
		if fence, err := store.ReadFence(stateDir, "LEASED01"); err != nil || fence != 1 {
			t.Fatalf("persisted fence = (%d, %v), want 1", fence, err)
		}
	})

	t.Run("sigkill_leaves_0500_dir_failing_adb_and_reaped_by_next_start", func(t *testing.T) {
		fake := startScopedFakeADBServer(t)
		stateDir := shortCLIStateDir(t, "ds-s3k9-*")
		homeDir := t.TempDir()
		readyFile := filepath.Join(t.TempDir(), "ready")

		cmd := exec.Command(
			deviceSlotBin, "exec", "--scoped", "--slot", "LEASED01", "--owner", "s3-kill9", "--",
			"/bin/sh", "-c", fmt.Sprintf(`printf '%%s|%%s\n' "$ADB_SLOT_LEASE" "$ADB_SERVER_SOCKET" > %q; exec /bin/sleep 30`, readyFile),
		)
		cmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}

		parts := strings.Split(waitFileContent(t, readyFile, 5*time.Second), "|")
		leaseID := parts[0]
		sockEnv := parts[1]
		sockPath := strings.TrimPrefix(sockEnv, "localfilesystem:")
		leaseDir := store.LeaseSocketDir(stateDir, leaseID)

		// Live adapter works with stock adb before SIGKILL.
		code, out, errOut := runRealADBWithSocket(t, adbBin, sockEnv, "LEASED01", 5*time.Second, "devices")
		if code != 0 || !strings.Contains(out, "LEASED01\tdevice") {
			t.Fatalf("live adb devices failed: code=%d out=%q err=%q", code, out, errOut)
		}

		// Hard SIGKILL of the device-slot wrapper leaves 0500 dir + stale socket behind.
		if err := cmd.Process.Signal(unix.SIGKILL); err != nil {
			t.Fatal(err)
		}
		_ = cmd.Wait()

		fi, err := os.Stat(leaseDir)
		if err != nil || fi.Mode().Perm() != 0o500 {
			t.Fatalf("after SIGKILL leaseDir = (%v, %v), want 0500", fi, err)
		}

		// Stock adb against the dead socket MUST FAIL and NOT autostart an unscoped server.
		code, out, errOut = runRealADBWithSocket(t, adbBin, sockEnv, "LEASED01", 5*time.Second, "devices")
		if code == 0 {
			t.Fatalf("stock adb succeeded after SIGKILL (autostarted unscoped server!): out=%q err=%q", out, errOut)
		}
		if c, derr := net.DialTimeout("unix", sockPath, 200*time.Millisecond); derr == nil {
			_ = c.Close()
			t.Fatalf("an unscoped adb server bound %s after SIGKILL!", sockPath)
		}

		// Next device-slot start reaps the stale 0500 directory and advances the fence to 2.
		nextCmd := exec.Command(deviceSlotBin, "exec", "--scoped", "--slot", "LEASED01", "--owner", "s3-next", "--", "/usr/bin/true")
		nextCmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
		if nextOut, err := nextCmd.CombinedOutput(); err != nil {
			t.Fatalf("next scoped exec failed: %v\n%s", err, string(nextOut))
		}
		if _, err := os.Stat(leaseDir); !os.IsNotExist(err) {
			t.Fatalf("stale 0500 dir %s was NOT reaped by next start: %v", leaseDir, err)
		}
		if fence, err := store.ReadFence(stateDir, "LEASED01"); err != nil || fence != 2 {
			t.Fatalf("persisted fence after reap+next = (%d, %v), want 2", fence, err)
		}
	})

	t.Run("lease_deadline_cuts_off_stopped_child_surviving_descendant_and_accepted_connection", func(t *testing.T) {
		fake := startScopedFakeADBServer(t)
		stateDir := shortCLIStateDir(t, "ds-s3ttl-*")
		homeDir := t.TempDir()
		workDir := t.TempDir()

		infoFile := filepath.Join(workDir, "info.txt")
		descPIDFile := filepath.Join(workDir, "desc.pid")
		descTrigger := filepath.Join(workDir, "desc.trigger")
		descResult := filepath.Join(workDir, "desc.result")
		childTrigger := filepath.Join(workDir, "child.trigger")
		childResult := filepath.Join(workDir, "child.result")

		// Direct child spawns a surviving background descendant holding inherited
		// ADB_SERVER_SOCKET & ANDROID_SERIAL, writes both PIDs, then waits for
		// childTrigger (while we SIGSTOP the child across the 2s lease deadline!).
		script := fmt.Sprintf(`
(
  printf '%%d\n' "$$" > %q
  while [ ! -f %q ]; do sleep 0.02; done
  out="$(%q shell echo desc-after 2>&1)"
  rc=$?
  printf '%%d|%%s\n' "$rc" "$out" > %q
) </dev/null >/dev/null 2>&1 &
printf '%%d|%%s|%%s\n' "$$" "$ADB_SLOT_LEASE" "$ADB_SERVER_SOCKET" > %q
while [ ! -f %q ]; do sleep 0.02; done
out="$(%q shell echo child-after 2>&1)"
rc=$?
printf '%%d|%%s\n' "$rc" "$out" > %q
exit 0
`, descPIDFile, descTrigger, adbBin, descResult, infoFile, childTrigger, adbBin, childResult)

		startTime := time.Now()
		cmd := exec.Command(deviceSlotBin, "exec", "--scoped", "--slot", "LEASED01", "--ttl", "2s", "--owner", "s3-ttl", "--", "/bin/sh", "-c", script)
		cmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}

		infoParts := strings.Split(waitFileContent(t, infoFile, 5*time.Second), "|")
		childPID, err := strconv.Atoi(infoParts[0])
		if err != nil || childPID <= 0 {
			t.Fatalf("bad child pid from %v", infoParts)
		}
		leaseID := infoParts[1]
		sockEnv := infoParts[2]
		sockPath := strings.TrimPrefix(sockEnv, "localfilesystem:")

		descPIDStr := waitFileContent(t, descPIDFile, 5*time.Second)
		descPID, err := strconv.Atoi(descPIDStr)
		if err != nil || descPID <= 0 {
			t.Fatalf("bad descendant pid %q", descPIDStr)
		}
		t.Cleanup(func() {
			_ = unix.Kill(childPID, unix.SIGCONT)
			_ = unix.Kill(childPID, unix.SIGKILL)
			_ = unix.Kill(descPID, unix.SIGKILL)
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		})

		// 1. Before deadline: open an already-accepted bidirectional stream and verify live I/O.
		stream, err := net.DialTimeout("unix", sockPath, 2*time.Second)
		if err != nil {
			t.Fatalf("dial adapter before deadline: %v", err)
		}
		defer stream.Close()
		if err := adbproto.WriteMessage(stream, "host:tport:serial:LEASED01"); err != nil {
			t.Fatal(err)
		}
		if _, err := adbproto.ReadOKAYTransport(stream); err != nil {
			t.Fatal(err)
		}
		if err := adbproto.SendRequest(stream, "tcp:8080"); err != nil {
			t.Fatal(err)
		}
		if _, err := stream.Write([]byte("live")); err != nil {
			t.Fatal(err)
		}
		var liveEcho [4]byte
		_ = stream.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := io.ReadFull(stream, liveEcho[:]); err != nil || string(liveEcho[:]) != "live" {
			t.Fatalf("pre-deadline accepted stream echo = (%q, %v)", string(liveEcho[:]), err)
		}

		// 2. Freeze the direct child with SIGSTOP before the 2s lease deadline expires!
		if err := unix.Kill(childPID, unix.SIGSTOP); err != nil {
			t.Fatalf("SIGSTOP child %d: %v", childPID, err)
		}

		// 3. Wait past the persisted authoritative lease deadline (S2).
		rec, ok, rerr := store.ReadLeaseRaw(stateDir, "LEASED01")
		if rerr != nil || !ok {
			t.Fatalf("read persisted lease before deadline: ok=%v err=%v", ok, rerr)
		}
		if rem := time.Until(time.Unix(rec.ExpiresEpoch, 0)) + 250*time.Millisecond; rem > 0 {
			time.Sleep(rem)
		}
		_ = startTime

		// (a) Already-accepted connection MUST have lost device I/O immediately at deadline!
		_ = stream.SetReadDeadline(time.Now().Add(time.Second))
		var afterBuf [4]byte
		_, _ = stream.Write([]byte("late"))
		if n, rerr := stream.Read(afterBuf[:]); rerr == nil && n > 0 {
			t.Fatalf("already-accepted connection still received device I/O after lease deadline: %q", string(afterBuf[:n]))
		}

		// (b) Surviving background descendant running stock `adb shell` MUST fail!
		if err := os.WriteFile(descTrigger, []byte("go"), 0o600); err != nil {
			t.Fatal(err)
		}
		descRes := waitFileContent(t, descResult, 5*time.Second)
		descCodeStr, descOut, _ := strings.Cut(descRes, "|")
		if descCodeStr == "0" || strings.Contains(descOut, "desc-after") {
			t.Fatalf("surviving descendant still had device I/O after deadline: %q", descRes)
		}

		// (c) Stopped child resumed via SIGCONT running stock `adb shell` MUST fail!
		if err := os.WriteFile(childTrigger, []byte("go"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := unix.Kill(childPID, unix.SIGCONT); err != nil {
			t.Fatalf("SIGCONT child %d: %v", childPID, err)
		}
		childRes := waitFileContent(t, childResult, 5*time.Second)
		childCodeStr, childOut, _ := strings.Cut(childRes, "|")
		if childCodeStr == "0" || strings.Contains(childOut, "child-after") {
			t.Fatalf("resumed stopped child still had device I/O after deadline: %q", childRes)
		}

		// Wrapper exits cleanly once child finishes, removing 0500 dir and releasing lease.
		if err := cmd.Wait(); err != nil {
			t.Fatalf("wrapper exit after deadline test: %v (out=%q err=%q)", err, outBuf.String(), errBuf.String())
		}
		if _, err := os.Stat(store.LeaseSocketDir(stateDir, leaseID)); !os.IsNotExist(err) {
			t.Fatalf("0500 socket dir survived wrapper exit: %v", err)
		}
	})
}

func TestExecScopedH5AndCleanupPending(t *testing.T) {
	adbBin := requireRealADBBinary(t)
	deviceSlotBin, _ := testBinaries(t)
	fake := startScopedFakeADBServer(t)
	stateDir := shortCLIStateDir(t, "ds-s3h5-*")
	homeDir := t.TempDir()

	// 1. Under --scoped --profile h5, shell is refused with service_not_allowed while reverse works.
	// Also force killforward to fail on teardown so the slot parks as cleanup_pending!
	fake.mu.Lock()
	fake.killFail = true
	fake.mu.Unlock()

	script := fmt.Sprintf(`
if %q shell echo denied >/dev/null 2>&1; then
  echo "ERROR: shell succeeded under h5" >&2
  exit 41
fi
%q reverse tcp:18095 tcp:3000 || exit 42
exit 0
`, adbBin, adbBin)
	cmd := exec.Command(
		deviceSlotBin, "exec", "--scoped", "--slot", "LEASED01", "--profile", "h5", "--enrolled-pkg", "com.example.app", "--owner", "s3-h5", "--",
		"/bin/sh", "-c", script,
	)
	cmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("scoped h5 exec failed: %v (out=%q err=%q)", err, outBuf.String(), errBuf.String())
	}

	// Teardown failed reverse:killforward -> slot MUST be persisted as cleanup_pending!
	lsCmd := exec.Command(deviceSlotBin, "ls")
	lsCmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
	lsOut, err := lsCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ls after cleanup_pending failed: %v\n%s", err, string(lsOut))
	}
	if !strings.Contains(string(lsOut), `"absent":"cleanup_pending"`) && !strings.Contains(string(lsOut), `"absent": "cleanup_pending"`) {
		t.Fatalf("ls output missing absent=cleanup_pending:\n%s", string(lsOut))
	}

	// Subsequent lease targeting LEASED01 MUST fail with exit 5 cleanup_pending!
	leaseCmd := exec.Command(deviceSlotBin, "lease", "--slot", "LEASED01", "--owner", "next-caller")
	leaseCmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
	leaseOut, leaseErr := leaseCmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(leaseErr, &ee) || ee.ExitCode() != 5 || !strings.Contains(string(leaseOut), `"cleanup_pending"`) {
		t.Fatalf("lease on cleanup_pending slot = (%v, %s), want exit 5 cleanup_pending", leaseErr, string(leaseOut))
	}
}

func TestDevToolsVerb(t *testing.T) {
	adbBin := requireRealADBBinary(t)
	deviceSlotBin, adbSlotBin := testBinaries(t)
	fake := startScopedFakeADBServer(t)
	stateDir := filepath.Join(shortCLIStateDir(t, "ds-s3dt-*"), "st")
	homeDir := t.TempDir()

	// 1. Legacy adb-slot does NOT expose devtools.
	legCmd := exec.Command(adbSlotBin, "devtools", "--dry-run")
	legCmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
	if legOut, legErr := legCmd.CombinedOutput(); legErr == nil {
		t.Fatalf("legacy adb-slot unexpectedly accepted devtools: %s", string(legOut))
	}

	// 2. Dry-run preview creates no state and returns clean JSON envelope.
	dryCmd := exec.Command(deviceSlotBin, "devtools", "--slot", "LEASED01", "--app", "com.example.app", "--dry-run", "--owner", "dt-dry")
	dryCmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
	dryOut, err := dryCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("devtools --dry-run failed: %v\n%s", err, string(dryOut))
	}
	if !strings.Contains(string(dryOut), `"dry_run":true`) && !strings.Contains(string(dryOut), `"dry_run": true`) {
		t.Fatalf("devtools --dry-run missing dry_run:true: %s", string(dryOut))
	}
	if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
		t.Fatalf("devtools --dry-run created stateDir: %v", err)
	}

	// 3. H5 unenrolled app is refused fail-closed.
	denyCmd := exec.Command(deviceSlotBin, "devtools", "--slot", "LEASED01", "--profile", "h5", "--enrolled-pkg", "com.example.app", "--app", "com.other.app", "--owner", "dt-deny")
	denyCmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
	if denyOut, denyErr := denyCmd.CombinedOutput(); denyErr == nil {
		t.Fatalf("h5 devtools unexpectedly allowed unenrolled app: %s", string(denyOut))
	}

	// 4. Live H5 enrolled devtools serves CDP /json/version and closes automatically at lease expiry!
	cmd := exec.Command(
		deviceSlotBin, "devtools",
		"--slot", "LEASED01",
		"--profile", "h5",
		"--enrolled-pkg", "com.example.app",
		"--app", "com.example.app",
		"--ttl", "2s",
		"--owner", "dt-live",
	)
	cmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})

	// Read the startup JSON envelope emitted immediately on stdout.
	scanner := bufio.NewScanner(stdoutPipe)
	if !scanner.Scan() {
		_ = cmd.Wait()
		t.Fatalf("devtools produced no stdout line (stderr=%q)", errBuf.String())
	}
	var envDoc struct {
		OK   bool `json:"ok"`
		Data struct {
			Serial  string `json:"serial"`
			LeaseID string `json:"lease_id"`
			BaseURL string `json:"base_url"`
			Target  struct {
				Service string `json:"service"`
				Package string `json:"package"`
				PID     int    `json:"pid"`
			} `json:"target"`
		} `json:"data"`
	}
	if err := json.Unmarshal(scanner.Bytes(), &envDoc); err != nil {
		t.Fatalf("invalid devtools startup JSON %q: %v", scanner.Text(), err)
	}
	if !envDoc.OK || envDoc.Data.Serial != "LEASED01" || envDoc.Data.BaseURL == "" || envDoc.Data.Target.PID != 4321 || envDoc.Data.Target.Package != "com.example.app" {
		t.Fatalf("unexpected devtools startup payload: %+v", envDoc)
	}

	// Fetch real HTTP GET <base_url>/json/version through the caller-side CDP proxy!
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(envDoc.Data.BaseURL + "/json/version")
	if err != nil {
		t.Fatalf("GET /json/version via devtools proxy: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "Chrome/128.0.0.0") {
		t.Fatalf("CDP /json/version = (%d, %q)", resp.StatusCode, string(body))
	}

	// Wait for the 2s lease expiry to close the devtools command cleanly!
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	select {
	case werr := <-waitDone:
		if werr != nil {
			t.Fatalf("devtools exit after expiry failed: %v (stderr=%q)", werr, errBuf.String())
		}
	case <-time.After(6 * time.Second):
		t.Fatalf("devtools did not exit after 2s TTL expiry!")
	}

	// After expiry, CDP endpoint is closed and lease is released while fence stays persisted.
	if resp2, err2 := client.Get(envDoc.Data.BaseURL + "/json/version"); err2 == nil {
		_ = resp2.Body.Close()
		t.Fatalf("CDP proxy still serving after lease expiry!")
	}
	if _, err := os.Stat(store.LeaseFile(stateDir, "LEASED01")); !os.IsNotExist(err) {
		t.Fatalf("lease file survived devtools expiry: %v", err)
	}
}

func dialEchoStream(t *testing.T, sockPath, serial string) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("unix", sockPath, 2*time.Second)
	if err != nil {
		t.Fatalf("dial adapter %s: %v", sockPath, err)
	}
	if err := adbproto.WriteMessage(c, "host:tport:serial:"+serial); err != nil {
		_ = c.Close()
		t.Fatal(err)
	}
	if _, err := adbproto.ReadOKAYTransport(c); err != nil {
		_ = c.Close()
		t.Fatal(err)
	}
	if err := adbproto.SendRequest(c, "tcp:8080"); err != nil {
		_ = c.Close()
		t.Fatal(err)
	}
	return c
}

func assertEchoWorks(t *testing.T, c net.Conn, payload string) {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Write([]byte(payload)); err != nil {
		t.Fatalf("echo write %q: %v", payload, err)
	}
	buf := make([]byte, len(payload))
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != payload {
		t.Fatalf("echo read = (%q, %v), want %q", string(buf), err, payload)
	}
	_ = c.SetDeadline(time.Time{})
}

func assertStreamFenced(t *testing.T, c net.Conn, payload string) {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(time.Second))
	_, _ = c.Write([]byte(payload))
	buf := make([]byte, len(payload))
	n, err := c.Read(buf)
	if err == nil && n > 0 {
		t.Fatalf("already-accepted old-generation stream still exchanged device bytes: %q", string(buf[:n]))
	}
}

func TestTakeoverFencesAlreadyAcceptedScopedStream(t *testing.T) {
	adbBin := requireRealADBBinary(t)
	deviceSlotBin, _ := testBinaries(t)
	fake := startScopedFakeADBServer(t)
	stateDir := shortCLIStateDir(t, "ds-s1tk-*")
	homeDir := t.TempDir()
	workDir := t.TempDir()
	readyFile := filepath.Join(workDir, "ready")
	exitGate := filepath.Join(workDir, "exit")

	script := fmt.Sprintf(
		`%q reverse tcp:18096 tcp:3000 || exit 41; printf '%%s|%%s\n' "$ADB_SLOT_LEASE" "$ADB_SERVER_SOCKET" > %q; while [ ! -f %q ]; do sleep 0.02; done`,
		adbBin, readyFile, exitGate,
	)
	cmd := exec.Command(deviceSlotBin, "exec", "--scoped", "--slot", "LEASED01", "--ttl", "30s", "--owner", "s1-owner", "--", "/bin/sh", "-c", script)
	cmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(exitGate, []byte("go"), 0o600)
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})

	parts := strings.Split(waitFileContent(t, readyFile, 5*time.Second), "|")
	leaseID := parts[0]
	sockPath := strings.TrimPrefix(parts[1], "localfilesystem:")

	stream := dialEchoStream(t, sockPath, "LEASED01")
	defer stream.Close()
	assertEchoWorks(t, stream, "before-takeover")

	// Principal check still runs first: another principal gets held_by_other and live stream survives.
	otherCmd := exec.Command(deviceSlotBin, "lease", "--takeover", "--slot", "LEASED01", "--replace-lease", leaseID, "--replace-fence", "1", "--owner", "intruder")
	otherCmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
	otherOut, otherErr := otherCmd.CombinedOutput()
	if otherErr == nil || !strings.Contains(string(otherOut), `"held_by_other"`) {
		t.Fatalf("other-principal takeover = (%v, %s), want held_by_other", otherErr, string(otherOut))
	}
	assertEchoWorks(t, stream, "still-alive")

	// Same-owner generation-named takeover synchronously completes barrier & reverse cleanup BEFORE publishing fence 2 (S1).
	tkCmd := exec.Command(deviceSlotBin, "lease", "--takeover", "--slot", "LEASED01", "--replace-lease", leaseID, "--replace-fence", "1", "--owner", "s1-owner")
	tkCmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
	tkOut, err := tkCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("same-owner takeover failed: %v\n%s", err, string(tkOut))
	}
	var doc struct {
		OK   bool `json:"ok"`
		Data struct {
			Fence uint64 `json:"fence"`
		} `json:"data"`
	}
	if err := json.Unmarshal(tkOut, &doc); err != nil || !doc.OK || doc.Data.Fence != 2 {
		t.Fatalf("unexpected takeover response: %s (err=%v)", string(tkOut), err)
	}

	// Reverse rule 18096 must already be removed on the device, and the fence-1 accepted stream must be dead.
	fake.mu.Lock()
	_, revStillPresent := fake.reverses[18096]
	fake.mu.Unlock()
	if revStillPresent {
		t.Fatalf("reverse mapping 18096 was still on device after takeover published fence 2!")
	}
	assertStreamFenced(t, stream, "old-generation-after-ack")

	_ = os.WriteFile(exitGate, []byte("go"), 0o600)
	_ = cmd.Wait()
}

func TestPersistedDeadlineFencesAcceptedScopedStream(t *testing.T) {
	adbBin := requireRealADBBinary(t)
	deviceSlotBin, _ := testBinaries(t)
	fake := startScopedFakeADBServer(t)
	stateDir := shortCLIStateDir(t, "ds-s2dl-*")
	homeDir := t.TempDir()
	workDir := t.TempDir()
	readyFile := filepath.Join(workDir, "ready")
	exitGate := filepath.Join(workDir, "exit")

	script := fmt.Sprintf(
		`printf '%%s|%%s\n' "$ADB_SLOT_LEASE" "$ADB_SERVER_SOCKET" > %q; while [ ! -f %q ]; do sleep 0.02; done`,
		readyFile, exitGate,
	)
	cmd := exec.Command(deviceSlotBin, "exec", "--scoped", "--slot", "LEASED01", "--ttl", "1900ms", "--owner", "s2-owner", "--", "/bin/sh", "-c", script)
	cmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(exitGate, []byte("go"), 0o600)
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})

	parts := strings.Split(waitFileContent(t, readyFile, 5*time.Second), "|")
	sockPath := strings.TrimPrefix(parts[1], "localfilesystem:")

	stream := dialEchoStream(t, sockPath, "LEASED01")
	defer stream.Close()
	assertEchoWorks(t, stream, "before-expiry")

	rec, ok, err := store.ReadLeaseRaw(stateDir, "LEASED01")
	if err != nil || !ok {
		t.Fatalf("ReadLeaseRaw: ok=%v err=%v", ok, err)
	}
	expTime, err := time.Parse(time.RFC3339, rec.ExpiresAt)
	if err != nil {
		t.Fatalf("parse persisted ExpiresAt %q: %v", rec.ExpiresAt, err)
	}
	if rem := time.Until(expTime) + 80*time.Millisecond; rem > 0 {
		time.Sleep(rem)
	}

	// Acquire fence 2 right after persisted ExpiresAt passes; bridge MUST already be fenced (S2).
	nextCmd := exec.Command(deviceSlotBin, "lease", "--slot", "LEASED01", "--owner", "s2-next")
	nextCmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
	nextOut, err := nextCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("post-expiry lease failed: %v\n%s", err, string(nextOut))
	}
	if !strings.Contains(string(nextOut), `"fence":2`) && !strings.Contains(string(nextOut), `"fence": 2`) {
		t.Fatalf("expected fence 2 after persisted expiry, got:\n%s", string(nextOut))
	}
	assertStreamFenced(t, stream, "after-persisted-expiry")

	_ = os.WriteFile(exitGate, []byte("go"), 0o600)
	_ = cmd.Wait()
}

func TestHardKillDoesNotForgetDeviceReverseRule(t *testing.T) {
	adbBin := requireRealADBBinary(t)
	deviceSlotBin, _ := testBinaries(t)
	fake := startScopedFakeADBServer(t)
	stateDir := shortCLIStateDir(t, "ds-s3rk-*")
	homeDir := t.TempDir()
	readyFile := filepath.Join(t.TempDir(), "ready")

	script := fmt.Sprintf(
		`%q reverse tcp:18097 tcp:3000 || exit 41; printf '%%s|%%s\n' "$ADB_SLOT_LEASE" "$ADB_SERVER_SOCKET" > %q; exec /bin/sleep 30`,
		adbBin, readyFile,
	)
	cmd := exec.Command(deviceSlotBin, "exec", "--scoped", "--slot", "LEASED01", "--owner", "s3-revkill", "--", "/bin/sh", "-c", script)
	cmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	parts := strings.Split(waitFileContent(t, readyFile, 5*time.Second), "|")
	leaseID := parts[0]
	sockEnv := parts[1]

	// SIGKILL the wrapper while reverse tcp:18097 is active on the fake device.
	if err := cmd.Process.Signal(unix.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()

	// Hard-kill fail-closed ADB socket behavior is preserved (0500 dir + failing adb).
	fi, err := os.Stat(store.LeaseSocketDir(stateDir, leaseID))
	if err != nil || fi.Mode().Perm() != 0o500 {
		t.Fatalf("after SIGKILL lease dir = (%v, %v), want 0500", fi, err)
	}
	if code, out, errOut := runRealADBWithSocket(t, adbBin, sockEnv, "LEASED01", 5*time.Second, "devices"); code == 0 {
		t.Fatalf("adb unexpectedly succeeded after SIGKILL: out=%q err=%q", out, errOut)
	}

	// Because fake device still holds tcp:18097, next lease MUST fail closed with cleanup_pending (S3).
	lsCmd := exec.Command(deviceSlotBin, "ls")
	lsCmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
	lsOut, err := lsCmd.CombinedOutput()
	if err != nil || !strings.Contains(string(lsOut), `"cleanup_pending"`) {
		t.Fatalf("ls after SIGKILL with active reverse = (%v, %s), want cleanup_pending", err, string(lsOut))
	}
	leaseCmd := exec.Command(deviceSlotBin, "lease", "--slot", "LEASED01", "--owner", "s3-next")
	leaseCmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
	leaseOut, leaseErr := leaseCmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(leaseErr, &ee) || ee.ExitCode() != 5 || !strings.Contains(string(leaseOut), `"cleanup_pending"`) {
		t.Fatalf("lease after SIGKILL with stranded reverse rule = (%v, %s), want exit 5 cleanup_pending", leaseErr, string(leaseOut))
	}
}

func TestCleanupPendingWriteFailureKeepsSlotUnavailable(t *testing.T) {
	adbBin := requireRealADBBinary(t)
	deviceSlotBin, _ := testBinaries(t)
	fake := startScopedFakeADBServer(t)
	stateDir := shortCLIStateDir(t, "ds-s4wf-*")
	homeDir := t.TempDir()

	// Make cleanup_pending/ readable but unwritable (mode 0500) before running!
	cpDir := store.CleanupPendingDir(stateDir)
	if err := os.MkdirAll(cpDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cpDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(cpDir, 0o700) })

	fake.mu.Lock()
	fake.killFail = true
	fake.mu.Unlock()

	script := fmt.Sprintf(`%q reverse tcp:18098 tcp:3000 || exit 41; exit 0`, adbBin)
	cmd := exec.Command(deviceSlotBin, "exec", "--scoped", "--slot", "LEASED01", "--owner", "s4-owner", "--", "/bin/sh", "-c", script)
	cmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("exec child exit failed: %v (err=%q)", err, errBuf.String())
	}

	// Both device cleanup error AND marker persistence error must be surfaced separately on stderr (S4).
	errText := errBuf.String()
	if !strings.Contains(errText, "device_cleanup:") || !strings.Contains(errText, "cleanup_pending_persist:") {
		t.Fatalf("expected separate device_cleanup and cleanup_pending_persist warnings on stderr, got:\n%s", errText)
	}

	// Even though cleanup_pending/ has no marker file, the durable obligation in leases/
	// keeps the slot unavailable across process exit (S4).
	leaseCmd := exec.Command(deviceSlotBin, "lease", "--slot", "LEASED01", "--owner", "s4-next")
	leaseCmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
	leaseOut, leaseErr := leaseCmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(leaseErr, &ee) || ee.ExitCode() != 5 || !strings.Contains(string(leaseOut), `"cleanup_pending"`) {
		t.Fatalf("lease after unwritable cleanup_pending failure = (%v, %s), want exit 5 cleanup_pending", leaseErr, string(leaseOut))
	}
}

func TestReattachRechecksParkedSlotAfterConfirmedCleanDevice(t *testing.T) {
	adbBin := requireRealADBBinary(t)
	deviceSlotBin, _ := testBinaries(t)
	dirtyFake := startScopedFakeADBServer(t)
	stateDir := shortCLIStateDir(t, "ds-s5rc-*")
	homeDir := t.TempDir()

	dirtyFake.mu.Lock()
	dirtyFake.killFail = true
	dirtyFake.mu.Unlock()

	// Park LEASED01 via real CLI exec --scoped with failing killforward.
	script := fmt.Sprintf(`%q reverse tcp:18094 tcp:3000 || exit 41; exit 0`, adbBin)
	cmd := exec.Command(deviceSlotBin, "exec", "--scoped", "--slot", "LEASED01", "--owner", "s5-park", "--", "/bin/sh", "-c", script)
	cmd.Env = scopedEnv(stateDir, homeDir, adbBin, dirtyFake.port)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("initial parking exec failed: %v\n%s", err, string(out))
	}

	// Still refused while dirtyFake still lists tcp:18094.
	denyCmd := exec.Command(deviceSlotBin, "lease", "--slot", "LEASED01", "--owner", "s5-try1")
	denyCmd.Env = scopedEnv(stateDir, homeDir, adbBin, dirtyFake.port)
	if out, err := denyCmd.CombinedOutput(); err == nil || !strings.Contains(string(out), `"cleanup_pending"`) {
		t.Fatalf("expected cleanup_pending on dirty device, got (%v, %s)", err, string(out))
	}

	// Fresh reattached fake device with EMPTY reverse:list-forward!
	cleanFake := startScopedFakeADBServer(t)

	// Doctor MUST stay strictly read-only and NOT clear the marker.
	docCmd := exec.Command(deviceSlotBin, "doctor")
	docCmd.Env = scopedEnv(stateDir, homeDir, adbBin, cleanFake.port)
	docOut, err := docCmd.CombinedOutput()
	if err != nil || !strings.Contains(string(docOut), `"cleanup_pending_slots"`) {
		t.Fatalf("doctor on parked slot = (%v, %s), want cleanup_pending_slots", err, string(docOut))
	}
	if _, err := os.Stat(store.CleanupPendingFile(stateDir, "LEASED01")); err != nil {
		t.Fatalf("read-only doctor cleared cleanup_pending marker: %v", err)
	}

	// Mutating lease verifies reverse:list-forward on exact serial LEASED01, clears marker, and grants fence 2 (S5).
	recCmd := exec.Command(deviceSlotBin, "lease", "--slot", "LEASED01", "--owner", "s5-recovered")
	recCmd.Env = scopedEnv(stateDir, homeDir, adbBin, cleanFake.port)
	recOut, err := recCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("lease recovery on clean reattached device failed: %v\n%s", err, string(recOut))
	}
	if !strings.Contains(string(recOut), `"fence":2`) && !strings.Contains(string(recOut), `"fence": 2`) {
		t.Fatalf("expected recovered fence 2, got:\n%s", string(recOut))
	}
	if _, err := os.Stat(store.CleanupPendingFile(stateDir, "LEASED01")); !os.IsNotExist(err) {
		t.Fatalf("cleanup_pending marker survived confirmed clean recovery: %v", err)
	}
}

func TestParkedLiveLeaseCannotBeReenteredOrRenewedAndLsShowsParked(t *testing.T) {
	adbBin := requireRealADBBinary(t)
	deviceSlotBin, _ := testBinaries(t)
	fake := startScopedFakeADBServer(t)
	stateDir := shortCLIStateDir(t, "ds-s6pl-*")
	homeDir := t.TempDir()
	workDir := t.TempDir()
	readyFile := filepath.Join(workDir, "ready")
	exitGate := filepath.Join(workDir, "exit")

	script := fmt.Sprintf(
		`%q reverse tcp:18099 tcp:3000 || exit 41; printf '%%s|%%s\n' "$ADB_SLOT_LEASE" "$ADB_SERVER_SOCKET" > %q; while [ ! -f %q ]; do sleep 0.02; done`,
		adbBin, readyFile, exitGate,
	)
	cmd := exec.Command(deviceSlotBin, "exec", "--scoped", "--slot", "LEASED01", "--ttl", "30s", "--owner", "s6-owner", "--", "/bin/sh", "-c", script)
	cmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(exitGate, []byte("go"), 0o600)
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})

	parts := strings.Split(waitFileContent(t, readyFile, 5*time.Second), "|")
	leaseID := parts[0]
	sockEnv := parts[1]

	// Induce cleanup_pending from stock `adb reverse --remove` while scoped exec stays LIVE.
	fake.mu.Lock()
	fake.killFail = true
	fake.mu.Unlock()
	if code, out, errOut := runRealADBWithSocket(t, adbBin, sockEnv, "LEASED01", 5*time.Second, "reverse", "--remove", "tcp:18099"); code == 0 || !strings.Contains(out+errOut, "cleanup_pending") {
		t.Fatalf("reverse --remove while killFail=true = (%d, %q, %q), want cleanup_pending", code, out, errOut)
	}

	// 1. `ls --platform android` MUST report state=absent, absent=cleanup_pending while retaining incumbent metadata (S6).
	lsCmd := exec.Command(deviceSlotBin, "ls", "--platform", "android")
	lsCmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
	lsOut, err := lsCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ls failed: %v\n%s", err, string(lsOut))
	}
	var lsDoc struct {
		OK   bool `json:"ok"`
		Data struct {
			Items []map[string]any `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(lsOut, &lsDoc); err != nil || !lsDoc.OK {
		t.Fatalf("parse ls JSON: %v\n%s", err, string(lsOut))
	}
	found := false
	for _, it := range lsDoc.Data.Items {
		if it["serial"] == "LEASED01" {
			found = true
			if it["state"] != "absent" || it["absent"] != "cleanup_pending" || it["owner"] != "s6-owner" || it["lease_id"] != leaseID {
				t.Fatalf("LEASED01 ls item = %+v, want state=absent absent=cleanup_pending owner=s6-owner lease_id=%s", it, leaseID)
			}
		}
	}
	if !found {
		t.Fatalf("LEASED01 missing from ls: %s", string(lsOut))
	}

	// 2. Same-owner `lease --platform android --owner s6-owner` (omitting serial!) MUST fail with cleanup_pending (S6).
	reenterCmd := exec.Command(deviceSlotBin, "lease", "--platform", "android", "--owner", "s6-owner")
	reenterCmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
	reenterOut, reenterErr := reenterCmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(reenterErr, &ee) || ee.ExitCode() != 5 || !strings.Contains(string(reenterOut), `"cleanup_pending"`) {
		t.Fatalf("same-owner re-entry on parked live lease = (%v, %s), want exit 5 cleanup_pending", reenterErr, string(reenterOut))
	}

	// 3. Same-owner `renew --owner s6-owner --ttl 10m` MUST fail with cleanup_pending (S6).
	renewCmd := exec.Command(deviceSlotBin, "renew", "--owner", "s6-owner", "--ttl", "10m")
	renewCmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
	renewOut, renewErr := renewCmd.CombinedOutput()
	if !errors.As(renewErr, &ee) || ee.ExitCode() != 5 || !strings.Contains(string(renewOut), `"cleanup_pending"`) {
		t.Fatalf("renew on parked live lease = (%v, %s), want exit 5 cleanup_pending", renewErr, string(renewOut))
	}

	_ = os.WriteFile(exitGate, []byte("go"), 0o600)
	_ = cmd.Wait()
}

func TestScopedLeaseCannotRebindBridgePIDViaLeaseReentry(t *testing.T) {
	adbBin := requireRealADBBinary(t)
	deviceSlotBin, _ := testBinaries(t)
	fake := startScopedFakeADBServer(t)
	stateDir := shortCLIStateDir(t, "ds-s1rb-*")
	homeDir := t.TempDir()
	workDir := t.TempDir()
	readyFile := filepath.Join(workDir, "ready")
	exitGate := filepath.Join(workDir, "exit")

	script := fmt.Sprintf(
		`printf '%%s|%%s\n' "$ADB_SLOT_LEASE" "$ADB_SERVER_SOCKET" > %q; while [ ! -f %q ]; do sleep 0.02; done`,
		readyFile, exitGate,
	)
	cmd := exec.Command(deviceSlotBin, "exec", "--scoped", "--slot", "LEASED01", "--ttl", "30s", "--owner", "s1-reentry", "--", "/bin/sh", "-c", script)
	cmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(exitGate, []byte("go"), 0o600)
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})

	parts := strings.Split(waitFileContent(t, readyFile, 5*time.Second), "|")
	sockPath := strings.TrimPrefix(parts[1], "localfilesystem:")

	stream := dialEchoStream(t, sockPath, "LEASED01")
	defer stream.Close()
	assertEchoWorks(t, stream, "before-reentry")

	beforeRec, ok, err := store.ReadLeaseRaw(stateDir, "LEASED01")
	if err != nil || !ok || beforeRec.PID == nil {
		t.Fatalf("ReadLeaseRaw before re-entry: rec=%+v ok=%v err=%v", beforeRec, ok, err)
	}

	// Start a short-lived process whose PID we attempt to rebind via same-owner `lease`.
	shortProc := exec.Command("/bin/sleep", "10")
	if err := shortProc.Start(); err != nil {
		t.Fatal(err)
	}
	reentryCmd := exec.Command(deviceSlotBin, "lease", "--slot", "LEASED01", "--owner", "s1-reentry", "--bind-pid", strconv.Itoa(shortProc.Process.Pid), "--ttl", "10s")
	reentryCmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
	reentryOut, reentryErr := reentryCmd.CombinedOutput()
	_ = shortProc.Process.Kill()
	_ = shortProc.Wait()

	var ee *exec.ExitError
	if !errors.As(reentryErr, &ee) || ee.ExitCode() != 5 || !strings.Contains(string(reentryOut), `"already_leased"`) {
		t.Fatalf("same-owner ordinary lease re-entry on live scoped lease = (%v, %s), want exit 5 already_leased", reentryErr, string(reentryOut))
	}

	// Persisted PID and deadline MUST remain unchanged, and another caller MUST NOT reap/grant fence 2!
	afterRec, ok, err := store.ReadLeaseRaw(stateDir, "LEASED01")
	if err != nil || !ok || afterRec.PID == nil || *afterRec.PID != *beforeRec.PID || afterRec.ExpiresEpoch != beforeRec.ExpiresEpoch {
		t.Fatalf("scoped lease mutated by rejected re-entry: before=%+v after=%+v", beforeRec, afterRec)
	}
	otherCmd := exec.Command(deviceSlotBin, "lease", "--slot", "LEASED01", "--owner", "other-caller")
	otherCmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
	if otherOut, otherErr := otherCmd.CombinedOutput(); otherErr == nil {
		t.Fatalf("second caller unexpectedly acquired fence 2 while scoped bridge stayed live: %s", string(otherOut))
	}
	assertEchoWorks(t, stream, "still-owned-by-fence-1")

	_ = os.WriteFile(exitGate, []byte("go"), 0o600)
	_ = cmd.Wait()
}

func TestScopedRenewRefusedAndNeverDivergesBridgeDeadline(t *testing.T) {
	adbBin := requireRealADBBinary(t)
	deviceSlotBin, _ := testBinaries(t)
	fake := startScopedFakeADBServer(t)
	stateDir := shortCLIStateDir(t, "ds-s2rn-*")
	homeDir := t.TempDir()
	workDir := t.TempDir()
	readyFile := filepath.Join(workDir, "ready")
	exitGate := filepath.Join(workDir, "exit")

	script := fmt.Sprintf(
		`printf '%%s|%%s\n' "$ADB_SLOT_LEASE" "$ADB_SERVER_SOCKET" > %q; while [ ! -f %q ]; do sleep 0.02; done`,
		readyFile, exitGate,
	)
	cmd := exec.Command(deviceSlotBin, "exec", "--scoped", "--slot", "LEASED01", "--ttl", "30s", "--owner", "s2-renew", "--", "/bin/sh", "-c", script)
	cmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(exitGate, []byte("go"), 0o600)
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})

	parts := strings.Split(waitFileContent(t, readyFile, 5*time.Second), "|")
	sockPath := strings.TrimPrefix(parts[1], "localfilesystem:")

	stream := dialEchoStream(t, sockPath, "LEASED01")
	defer stream.Close()
	assertEchoWorks(t, stream, "before-renew")

	beforeRec, ok, err := store.ReadLeaseRaw(stateDir, "LEASED01")
	if err != nil || !ok {
		t.Fatalf("ReadLeaseRaw before renew: ok=%v err=%v", ok, err)
	}

	// Both shortening and extending a live scoped one-shot lease via `renew` MUST fail closed (S2).
	for _, ttlArg := range []string{"1s", "1h"} {
		rnCmd := exec.Command(deviceSlotBin, "renew", "LEASED01", "--owner", "s2-renew", "--ttl", ttlArg)
		rnCmd.Env = scopedEnv(stateDir, homeDir, adbBin, fake.port)
		rnOut, rnErr := rnCmd.CombinedOutput()
		var ee *exec.ExitError
		if !errors.As(rnErr, &ee) || ee.ExitCode() != 5 || !strings.Contains(string(rnOut), `"capability_unsupported"`) {
			t.Fatalf("renew --ttl %s on live scoped lease = (%v, %s), want exit 5 capability_unsupported", ttlArg, rnErr, string(rnOut))
		}
	}

	afterRec, ok, err := store.ReadLeaseRaw(stateDir, "LEASED01")
	if err != nil || !ok || afterRec.ExpiresEpoch != beforeRec.ExpiresEpoch || afterRec.ExpiresAt != beforeRec.ExpiresAt {
		t.Fatalf("scoped lease deadline mutated by refused renew: before=%+v after=%+v", beforeRec, afterRec)
	}
	assertEchoWorks(t, stream, "still-valid")

	_ = os.WriteFile(exitGate, []byte("go"), 0o600)
	_ = cmd.Wait()
}
