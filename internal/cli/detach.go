package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/execrun"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/store"
)

// Detach primitive (spec §4.7). A detachable verb's launcher spawns the
// trusted executable as a detached worker (own session, /dev/null stdio, no
// inherited descriptors) and talks to it over one 0600 AF_UNIX socket in a
// 0700 /tmp/ds-rdy-* directory it owns, after checking the peer's UID:
//
//	launcher -> worker  request   {v, type:"request", args}
//	worker -> launcher  ready     {v, type:"ready", data | error}
//	launcher -> worker  published {v, type:"published"}  (after stdout was written)
//
// The worker serves nothing that depends on the printed output before
// `published`; EOF or a timeout instead means the launcher could not print
// it, and the worker rolls back. Contested point C1 is settled for this
// shape: an inherited readiness descriptor needs os.NewFile outside
// envelope.Process, which TestStdoutSingleWriter refuses.
const (
	// detachWorkerArg is the private worker entry (argv[1]); Execute
	// dispatches it before the registry parses anything.
	detachWorkerArg = "__device-slot-detached-worker"
	detachVersion   = 1
	readyTempPrefix = "ds-rdy-"
	readySocketName = store.ControlSocketFilename

	detachMaxRequest = 64 << 10
	detachMaxStdin   = 16 << 10
	detachMaxReady   = 256 << 10

	// detachStartupBound bounds a launcher's wait for `ready`: discovery,
	// pool.lock, the broker dial, and the handoff (spec §4.7).
	detachStartupBound = 20 * time.Second
	// detachPublishBound bounds the worker's wait for `published`.
	detachPublishBound = 20 * time.Second
	detachJoinGrace    = 2 * time.Second
)

type detachMsg struct {
	V    int      `json:"v"`
	Type string   `json:"type"`
	Args []string `json:"args,omitempty"`
	// Stdin is the worker's whole stdin (bounded by detachMaxStdin), for a
	// verb whose input is a secret that must never reach argv or env.
	Stdin string          `json:"stdin,omitempty"`
	Data  json.RawMessage `json:"data,omitempty"`
	Error *envelope.Error `json:"error,omitempty"`
}

// detachHandoff is how a verb running as a detached worker reports
// readiness. ready returns nil once the launcher confirmed it printed data;
// any error means the output never reached the caller and the verb must roll
// back what it reserved.
type detachHandoff struct {
	ready func(data any) error
	fail  func(err error)
	sent  bool
}

// detachedVerbs lists the verbs a detached worker may run.
var detachedVerbs = map[string]bool{
	"lend.offer":   true,
	"screen.serve": true,
	"borrow.run":   true,
	"borrow.claim": true,
}

// spawnDetached runs the launcher side for the current invocation: it spawns
// the worker with the same argv (and stdin, when not nil), waits for `ready`
// within startup, and returns the ready data plus a publish func Execute
// calls after writing stdout (true: written).
func spawnDetached(env *registry.Env, args []string, stdin []byte, startup time.Duration) (json.RawMessage, func(bool), error) {
	if len(stdin) > detachMaxStdin {
		return nil, nil, envelope.New(envelope.CodeInvalidInput, "detached worker input exceeds %d bytes", detachMaxStdin)
	}
	svc := servicesOf(env)
	if svc.executable == nil {
		return nil, nil, envelope.New(envelope.CodeCapabilityUnsupported, "detached workers require the device-slot executable")
	}
	exe, err := svc.executable()
	if err != nil {
		return nil, nil, envelope.New(envelope.CodeInternal, "resolve executable: %v", err)
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return nil, nil, envelope.New(envelope.CodeInternal, "resolve executable: %v", err)
	}
	dir, err := os.MkdirTemp("/tmp", readyTempPrefix)
	if err != nil {
		return nil, nil, envelope.New(envelope.CodeInternal, "create readiness dir: %v", err)
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	if err := os.Chmod(dir, 0o700); err != nil {
		cleanup()
		return nil, nil, envelope.New(envelope.CodeInternal, "secure readiness dir: %v", err)
	}
	sock := filepath.Join(dir, readySocketName)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		cleanup()
		return nil, nil, envelope.New(envelope.CodeInternal, "listen readiness socket: %v", err)
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		_ = ln.Close()
		cleanup()
		return nil, nil, envelope.New(envelope.CodeInternal, "secure readiness socket: %v", err)
	}
	environ := env.Environ()
	if environ == nil {
		environ = []string{}
	}
	child, err := execrun.SpawnDetached(exe, []string{exe, detachWorkerArg, sock}, environ)
	if err != nil {
		_ = ln.Close()
		cleanup()
		return nil, nil, err
	}
	// From here a failure joins (or kills) the worker before returning.
	abandon := func(cause error) (json.RawMessage, func(bool), error) {
		_ = ln.Close()
		joinOrKill(child)
		cleanup()
		return nil, nil, cause
	}
	deadline := time.Now().Add(startup)
	_ = ln.(*net.UnixListener).SetDeadline(deadline)
	nc, err := ln.Accept()
	_ = ln.Close()
	if err != nil {
		return abandon(envelope.New(envelope.CodeInternal, "detached worker never connected: %v", err))
	}
	conn := nc.(*net.UnixConn)
	if err := verifyUnixPeer(conn); err != nil {
		_ = conn.Close()
		return abandon(err)
	}
	_ = conn.SetDeadline(deadline)
	if err := writeDetachMsg(conn, detachMsg{V: detachVersion, Type: "request", Args: args, Stdin: string(stdin)}); err != nil {
		_ = conn.Close()
		return abandon(envelope.New(envelope.CodeInternal, "send detached request: %v", err))
	}
	msg, err := readDetachMsg(bufio.NewReader(conn), detachMaxReady)
	if err != nil || msg.Type != "ready" {
		_ = conn.Close()
		if err == nil {
			err = errors.New("unexpected message")
		}
		return abandon(envelope.New(envelope.CodeInternal, "detached worker ended before ready: %v", err))
	}
	if msg.Error != nil {
		_ = conn.Close()
		return abandon(msg.Error)
	}
	publish := func(written bool) {
		defer cleanup()
		defer conn.Close()
		if !written {
			// No `published`: the worker rolls back on EOF.
			return
		}
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		if writeDetachMsg(conn, detachMsg{V: detachVersion, Type: "published"}) == nil {
			_ = child.Release()
		}
	}
	return msg.Data, publish, nil
}

// sshDetachWarnings tells an owner or caller on macOS over SSH that the
// detached worker they just started loses LAN access with this session.
// macOS lets a process use the local network on behalf of the live SSH
// session that started it; once that session closes, LAN sends fail with
// EHOSTUNREACH and only relay (or a non-LAN direct path) is left.
func sshDetachWarnings(env *registry.Env, transport lend.TransportMode) []string {
	if runtime.GOOS != "darwin" || transport == lend.TransportRelay || env.Getenv("SSH_CONNECTION") == "" {
		return nil
	}
	return []string{"keep this SSH session open until the lend ends: macOS blocks local-network traffic of a detached worker once the SSH session that started it closes, so a same-LAN peer falls back to relay (--transport direct fails)"}
}

func joinOrKill(child *execrun.Detached) {
	done := make(chan struct{})
	go func() {
		_ = child.Wait()
		close(done)
	}()
	select {
	case <-done:
		return
	case <-time.After(detachJoinGrace):
	}
	child.Kill()
	select {
	case <-done:
	case <-time.After(detachJoinGrace):
	}
}

// runDetachedWorker is the private worker entry: it refuses to run without
// the launcher's handshake, then runs the requested verb with a handoff.
func runDetachedWorker(reg *registry.Registry, p Process, args []string) int {
	// Ignore SIGPIPE: a write to the /dev/null-or-closed stdio must never
	// kill the worker (probe E4). The worker leads its own session.
	signal.Ignore(syscall.SIGPIPE)
	if err := execrun.MarkCloexecAbove3(); err != nil {
		return 1
	}
	if len(args) != 1 {
		return 2
	}
	sock := args[0]
	dir, err := store.ValidateControlTempSocketPath(sock, readyTempPrefix)
	if err != nil {
		return 2
	}
	if err := checkPrivateDir(dir); err != nil {
		return 2
	}
	nc, err := net.DialTimeout("unix", sock, 5*time.Second)
	if err != nil {
		return 1
	}
	conn := nc.(*net.UnixConn)
	defer conn.Close()
	if verifyUnixPeer(conn) != nil {
		return 1
	}
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	br := bufio.NewReader(conn)
	req, err := readDetachMsg(br, detachMaxRequest)
	if err != nil || req.Type != "request" || req.V != detachVersion {
		return 2
	}
	_ = conn.SetDeadline(time.Time{})

	h := &detachHandoff{}
	h.ready = func(data any) error {
		if h.sent {
			return envelope.New(envelope.CodeInternal, "detached ready sent twice")
		}
		h.sent = true
		raw, err := json.Marshal(data)
		if err != nil {
			return envelope.New(envelope.CodeInternal, "marshal ready data: %v", err)
		}
		_ = conn.SetDeadline(time.Now().Add(detachPublishBound))
		if err := writeDetachMsg(conn, detachMsg{V: detachVersion, Type: "ready", Data: raw}); err != nil {
			return envelope.New(envelope.CodeInternal, "send ready: %v", err)
		}
		msg, err := readDetachMsg(br, 1<<10)
		_ = conn.SetDeadline(time.Time{})
		if err != nil || msg.Type != "published" {
			return envelope.New(envelope.CodeInternal, "launcher did not publish the output")
		}
		return nil
	}
	h.fail = func(err error) {
		if h.sent {
			return
		}
		h.sent = true
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		_ = writeDetachMsg(conn, detachMsg{V: detachVersion, Type: "ready", Error: envelope.As(err)})
	}

	inv, err := reg.Parse(req.Args)
	if err != nil || inv.Verb == nil || !detachedVerbs[inv.Verb.ID()] {
		if err == nil {
			err = envelope.New(envelope.CodeInternal, "verb cannot run detached")
		}
		h.fail(err)
		return 2
	}
	if len(req.Stdin) > detachMaxStdin {
		h.fail(envelope.New(envelope.CodeInvalidInput, "detached worker input exceeds %d bytes", detachMaxStdin))
		return 2
	}
	p.Args = req.Args
	p.Streams.In = strings.NewReader(req.Stdin)
	p.detach = h
	code := Execute(reg, p)
	if !h.sent {
		h.fail(envelope.New(envelope.CodeInternal, "detached worker ended before ready"))
	}
	return code
}

// checkPrivateDir requires a real 0700 directory owned by this user.
func checkPrivateDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() || !ok || int(st.Uid) != os.Geteuid() || fi.Mode().Perm() != 0o700 {
		return envelope.New(envelope.CodeInvalidInput, "readiness dir is not owner-private")
	}
	return nil
}

func verifyUnixPeer(conn *net.UnixConn) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return envelope.New(envelope.CodeInternal, "readiness socket: %v", err)
	}
	var verr error
	if cerr := raw.Control(func(fd uintptr) { verr = store.VerifyUnixPeerUID(int(fd)) }); cerr != nil {
		return envelope.New(envelope.CodeInternal, "readiness socket: %v", cerr)
	}
	return verr
}

func writeDetachMsg(conn net.Conn, m detachMsg) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = conn.Write(append(raw, '\n'))
	return err
}

func readDetachMsg(br *bufio.Reader, limit int) (detachMsg, error) {
	var line []byte
	for {
		chunk, isPrefix, err := br.ReadLine()
		if err != nil {
			return detachMsg{}, err
		}
		line = append(line, chunk...)
		if len(line) > limit {
			return detachMsg{}, errors.New("message too large")
		}
		if !isPrefix {
			break
		}
	}
	var m detachMsg
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return detachMsg{}, err
	}
	if m.V != detachVersion {
		return detachMsg{}, errors.New("unsupported detach protocol version")
	}
	return m, nil
}
