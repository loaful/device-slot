package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/adbcap"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/execrun"
	"github.com/loaful/device-slot/internal/ioscap"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/p2p"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/screenui"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

func directProviderFor(env *registry.Env) lend.DirectProvider {
	svc := servicesOf(env)
	if svc.directProvider != nil {
		return svc.directProvider
	}
	return p2p.NewProvider()
}

const (
	defaultBorrowDialTimeout   = lend.DefaultRelayDialTimeout
	defaultBorrowReleaseBudget = 1 * time.Second
	maxBorrowReleaseBudget     = 4 * time.Second
	// borrowLeaseReleaseBound is how long `borrow release` waits for the
	// holding process to finish the teardown it runs before it replies.
	borrowLeaseReleaseBound      = borrowControlDialTimeout + maxBorrowReleaseBudget
	borrowControlDialTimeout     = 5 * time.Second
	defaultIOSScreenInitialHello = 90 * time.Second
	// Aligned above the serial Provider cold-start ceiling:
	// 120s simulator boot + 60s WDA startup/verify + 20s CreateSession/WindowSize + 10s margin.
	// The lease DualDeadline stays authoritative if the granted TTL is shorter (S3-1).
	defaultRequiredScreenReadyTimeout = 210 * time.Second
)

// borrowReleaseBudget bounds the wait for the Host's release ack on a path
// of round trip rtt. One lost segment costs a retransmission of a few round
// trips; a release that never arrives holds the device for the Host's whole
// grace. A link without a round trip (0) is reconnecting or not yet
// measured and gets the whole bound. An acknowledged release returns at once
// whatever the budget.
func borrowReleaseBudget(rtt time.Duration) time.Duration {
	if rtt <= 0 {
		return maxBorrowReleaseBudget
	}
	return min(defaultBorrowReleaseBudget+4*rtt, maxBorrowReleaseBudget)
}

func requiredScreenFailureMessage(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "wda_unavailable(startup_timeout)"
	}
	if ae := envelope.As(err); ae != nil {
		if msg := strings.TrimSpace(ae.Message); msg != "" {
			return msg
		}
	}
	return "wda_unavailable(runner_failed)"
}

// The H.264 picture of a borrowed device on the relay and TURN: by default
// screen.DefaultsForPath, up to the ceilings on request.
var (
	relayMaxFPSFlag = registry.Flag{
		Name: "relay-max-fps", Kind: registry.FlagInt, Min: 1, Max: screen.RelayMaxFPS,
		Help: "H.264 max video FPS while the lease runs over the relay or TURN (<= 60, default 20); more is smoother and costs the broker more messages; a direct path keeps its own 60",
	}
	relayBitRateFlag = registry.Flag{
		Name: "relay-bit-rate", Kind: registry.FlagInt, Min: 100000, Max: screen.RelayMaxVideoBitRate,
		Help: "H.264 video bit rate bps while the lease runs over the relay or TURN (<= 2000000, default 1000000); a direct path keeps its own 8000000",
	}
)

// screenAskOf returns the picture that a borrow command asks for.
func screenAskOf(env *registry.Env, in registry.Input) tunnel.ScreenOpenRequest {
	ask := servicesOf(env).screenAsk
	ask.RelayMaxFPS, ask.RelayVideoBitRate = in.Int(relayMaxFPSFlag.Name), in.Int(relayBitRateFlag.Name)
	return ask
}

func borrowGroup() registry.Group {
	return registry.Group{
		Name:    "borrow",
		Summary: "borrow a remote Android or iOS device via a click-to-lend invitation",
	}
}

func borrowVerbs(program string) []*registry.Verb {
	return []*registry.Verb{
		{
			Path:            []string{"borrow", "run"},
			GroupDefault:    true,
			Summary:         "emit a single-use click-to-lend link, wait for owner consent, and run one command or hold a scoped remote device session",
			Mutating:        true,
			PassThroughArgs: true,
			Output:          registry.OutputPassthrough,
			Flags: []registry.Flag{
				{Name: "broker", Kind: registry.FlagString, Input: sanitize.SingleLine, Help: "relay broker URL (https/wss; loopback http/ws for tests; default: the only saved one); used for this borrow and not saved"},
				{Name: "open-origin", Kind: registry.FlagString, Input: sanitize.SingleLine, Help: "origin for the clickable /open# web link (default: broker origin; or DEVICE_SLOT_OPEN_ORIGIN)"},
				{Name: "platform", Kind: registry.FlagString, Input: sanitize.Name, Default: "all", Help: "filter remote devices by platform: all (default), android, or ios"},
				{Name: "kind", Kind: registry.FlagString, Input: sanitize.Name, Default: "any", Help: "filter remote devices by kind class: any (default), physical, or simulator (matches Android emulators and iOS simulators)"},
				{Name: "rights", Kind: registry.FlagString, Input: sanitize.Name, Default: "debug", Help: "explicit lend rights to request: info, view, interact, or debug (default)"},
				{Name: "ttl", Kind: registry.FlagDuration, Default: "15m", MinDur: lend.MinLeaseTTL, MaxDur: lend.MaxLeaseTTL, Help: "requested lend duration (10s..2h, default 15m; never renewed)"},
				{Name: "offer-ttl", Kind: registry.FlagDuration, Default: "10m", MinDur: 10 * time.Second, MaxDur: lend.MaxOfferTTL, Help: "how long the invitation waits for owner consent (10s..10m, default 10m)"},
				{Name: "transport", Kind: registry.FlagString, Input: sanitize.Name, Default: "auto", Help: "data-plane path mode after owner Accept: auto (default, ICE/QUIC direct with relay fallback), direct (fail closed if direct unreachable), or relay (never constructs ICE)"},
				{Name: "direct-timeout", Kind: registry.FlagDuration, Default: "5s", MinDur: lend.MinDirectTimeout, MaxDur: lend.MaxDirectTimeout, Help: "budget for post-Accept ICE/QUIC direct setup before auto fallback or direct failure (1s..30s, default 5s)"},
				{Name: "stun", Kind: registry.FlagString, Input: sanitize.SingleLine, Default: lend.DefaultSTUNURI, Help: "local STUN server URI (stun:host[:port]) for bounded post-Accept srflx gathering; never sent to or accepted from peer"},
				{Name: "no-stun", Kind: registry.FlagBool, Help: "disable STUN gathering and use host candidates only (cannot be combined with --stun)"},
				relayMaxFPSFlag,
				relayBitRateFlag,
				{Name: "hold", Kind: registry.FlagBool, Help: "task mode: print lease endpoints (ADB_SERVER_SOCKET and/or DEVICE_SLOT_SCREEN_SOCKET, ANDROID_SERIAL, DEVICE_SLOT_LEASE) after Grant and hold until borrow release, Ctrl-C, deadline, or owner stop"},
				{Name: "ui", Kind: registry.FlagBool, Help: "open the loopback screen WebUI immediately (waiting for provider grant, then streaming live) and hold the session; implies --hold"},
				{Name: "no-open", Kind: registry.FlagBool, Help: "with --ui: include single-use screen_ui_url in lend_link / output instead of opening the default browser"},
				{Name: "detach", Kind: registry.FlagBool, Help: "print web_url and a request_id, then exit 0 while a detached worker waits for consent and holds the session (implies --hold; follow with borrow wait|status|release --request)"},
				{Name: "dry-run", Kind: registry.FlagBool, Help: "validate flags, broker URL, open origin, and command without contacting the broker or creating files"},
			},
			Guardrails: []string{
				brokerOrder,
				"opens /v1/lend wait BEFORE emitting one JSON lend_link event on stderr with web_url, direct_url, and caller_fingerprint",
				"zero interface enumeration, DNS, UDP, or STUN before Grant/Accept; forced --transport relay never constructs ICE on either side",
				"keeps Csk, I, Xc, session, and ticket strictly in process memory (zero secrets written to disk)",
				"emits one JSON borrow_connected event on stderr strictly after CommitAck reporting the committed path (direct_lan, direct_p2p, turn_udp, or relay) with zero raw candidates, IPs, or STUN/TURN URLs",
				"serves stock adb and/or 0600 screen.sock strictly inside a 0500 per-lease socket directory with no forward, no reverse, DevTools denied, and no renewal",
				"command mode (`borrow -- <cmd>`) injects DEVICE_SLOT_SCREEN_SOCKET (for view/interact/debug) and/or ADB_SERVER_SOCKET (for info/debug), sends authenticated caller_released on child exit, and propagates child status",
				"task mode (`borrow --hold`) prints active socket endpoints, ANDROID_SERIAL, and DEVICE_SLOT_LEASE only after CommitAck; release with `borrow release --lease <id>` (never attaches to latest)",
				"preview mode (`borrow --ui`, implies --hold) binds 127.0.0.1:0 screen WebUI immediately in waiting state before lend_link is emitted, then transitions the open tab to live device control upon CommitAck",
				"a path switch or reconnect keeps the lease, sockets, and preview tab but ends every in-flight ADB stream with EOF and no replay (a running `adb install` fails, a streaming `adb logcat` stops): re-run it; a new open while nothing is serving fails at once as retryable instead of waiting",
				"detached mode (`borrow --detach`) prints web_url (one bearer for the phone owner), offer_expires_at, caller_fingerprint, rights, and request_id once the worker's /v1/lend wait is open; never the rid; refuses -- <cmd>",
			},
			Examples: []string{
				program + " borrow --ui",
				program + " borrow --broker https://relay.example.com/slot --ui",
				program + " borrow -- adb devices",
				program + " borrow --rights info -- adb get-state",
				program + " borrow --hold",
				program + " --json borrow --detach",
			},
			Run:  runBorrow,
			Text: textBorrowPreview,
		},
		borrowClaimVerb(program),
		borrowExecVerb(program),
		borrowWaitVerb(program),
		borrowStatusVerb(program),
		{
			Path:       []string{"borrow", "release"},
			Summary:    "release an active `borrow --hold` task session by explicit lease id, or a `borrow --detach` request in any phase",
			Mutating:   true,
			Idempotent: false,
			Flags: []registry.Flag{
				{Name: "lease", Kind: registry.FlagString, Input: sanitize.ID, Help: "exact lease id of the active borrow --hold session (or DEVICE_SLOT_LEASE; never attaches to latest)"},
				{Name: "request", Kind: registry.FlagString, Input: sanitize.ID, Help: "request id printed by borrow --detach: releases it while pending, connecting, or live"},
				{Name: "dry-run", Kind: registry.FlagBool, Help: "check whether the named borrow --hold control socket exists without releasing"},
			},
			Guardrails: []string{
				"requires explicit --lease <id> or DEVICE_SLOT_LEASE; never attaches to a latest session",
				"communicates only over the holder's owner-private 0600 AF_UNIX control socket; never kills a PID read from a file",
				"--request replies only once the request has ended; a pending request is cancelled, a live one released as with --lease",
			},
			Examples: []string{
				program + " borrow release --lease sl-1234567890ab",
				program + " borrow release --request br-0123456789abcdef",
			},
			Run:  runBorrowRelease,
			Text: textBorrowRelease,
		},
	}
}

// --- borrow control socket helpers (task mode) ---

func borrowControlDir(stateDir string) string {
	return store.BorrowControlDir(stateDir)
}

func borrowControlPointerFile(stateDir, leaseID string) string {
	return store.BorrowControlPointerFile(stateDir, leaseID)
}

func probeBorrowUnixSocketDead(sockPath string) bool {
	c, err := net.DialTimeout("unix", sockPath, 250*time.Millisecond)
	if err == nil {
		_ = c.Close()
		return false
	}
	return errors.Is(err, unix.ECONNREFUSED) || errors.Is(err, unix.ENOENT)
}

func verifyBorrowConnPeerUID(conn net.Conn) error {
	uconn, ok := conn.(*net.UnixConn)
	if !ok {
		return envelope.New(envelope.CodeInvalidInput, "borrow control connection is not AF_UNIX")
	}
	rc, err := uconn.SyscallConn()
	if err != nil {
		return envelope.New(envelope.CodeInternal, "inspect borrow control peer: %v", err)
	}
	var peerErr error
	if cerr := rc.Control(func(fd uintptr) {
		peerErr = store.VerifyUnixPeerUID(int(fd))
	}); cerr != nil {
		return envelope.New(envelope.CodeInternal, "inspect borrow control peer fd: %v", cerr)
	}
	return peerErr
}

func resolveBorrowControlSocket(stateDir, leaseID string) (string, error) {
	if sanitize.Check(sanitize.ID, leaseID) != "" {
		return "", envelope.New(envelope.CodeInvalidInput, "invalid borrow lease id %q", leaseID)
	}
	sockPath, err := store.ResolveBorrowControlSocket(stateDir, leaseID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", envelope.New(envelope.CodeNotFound, "no active borrow --hold session for lease %s", leaseID)
		}
		if errors.Is(err, store.ErrControlSocketMissing) {
			return "", envelope.New(envelope.CodeNotFound, "borrow --hold session %s is no longer running", leaseID)
		}
		return "", err
	}
	return sockPath, nil
}

// borrowControlStatus is the reply to a `status <lease>` request on the
// borrow --hold control socket: the hold deadline and the screen.sock this
// hold serves ("" without screen rights). Its JSON fields stay strictly
// frozen so older CLIs with DisallowUnknownFields() can attach screen UI to
// a newer borrow worker.
type borrowControlStatus struct {
	LeaseID      string      `json:"lease_id"`
	Serial       string      `json:"serial"`
	Rights       lend.Rights `json:"rights,omitempty"`
	ExpiresUnix  int64       `json:"expires_unix"`
	ScreenSocket string      `json:"screen_socket,omitempty"`
	// Link is the lease's live zero-secret link telemetry (v0.9.0 spec
	// §11), read at each status call.
	Link *lend.LinkStatus `json:"link,omitempty"`
	// linkFn reads Link (nil: none); never serialized.
	linkFn func() lend.LinkStatus
	// execEnv and acceptExec serve the separate `exec_env <lease>` op without
	// changing the `status <lease>` wire shape; never serialized.
	execEnv    *borrowControlExecEnv
	acceptExec func() error
}

// borrowControlExecEnv is the reply to an `exec_env <lease>` request on the
// borrow --hold control socket: the complete, typed endpoints needed by
// `borrow exec --lease`.
type borrowControlExecEnv struct {
	LeaseID         string      `json:"lease_id"`
	Platform        string      `json:"platform"`
	DeviceKind      string      `json:"device_kind,omitempty"`
	Serial          string      `json:"serial"`
	Rights          lend.Rights `json:"rights,omitempty"`
	ExpiresUnix     int64       `json:"expires_unix"`
	ADBServerSocket string      `json:"adb_server_socket,omitempty"`
	AndroidSerial   string      `json:"android_serial,omitempty"`
	IOSSocket       string      `json:"ios_socket,omitempty"`
	ScreenSocket    string      `json:"screen_socket,omitempty"`
}

// borrowControlServer serves one-line `<op> <id> [args]` requests on an
// owner-private 0600 AF_UNIX socket under a bctl/<id>.json pointer. A lease
// server (`borrow --hold`) answers status and release; a request server
// (`borrow --detach`) also answers wait.
type borrowControlServer struct {
	sockPath  string
	tmpDir    string
	dirPath   string
	ptrPath   string
	id        string
	idKind    string         // "lease" or "request", for error text
	ops       map[string]int // op -> maximum extra arguments
	handle    func(op string, args []string) string
	ln        net.Listener
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// startBorrowControlServer binds the lease-keyed control socket of a live
// borrow --hold session.
func startBorrowControlServer(stateDir, leaseID string, status borrowControlStatus, onRelease func() bool) (*borrowControlServer, error) {
	if onRelease == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "borrow control server requires stateDir, leaseID, and onRelease")
	}
	return bindBorrowControl(stateDir, leaseID, "lease", map[string]int{"status": 0, "exec_env": 0, "release": 0}, func(op string, _ []string) string {
		switch op {
		case "status":
			st := status
			st.LeaseID = leaseID
			if st.linkFn != nil {
				ls := st.linkFn().Sanitized()
				st.Link = &ls
			}
			raw, _ := json.Marshal(st)
			return "OK " + string(raw)
		case "exec_env":
			if status.acceptExec != nil {
				if err := status.acceptExec(); err != nil {
					ae := envelope.As(err)
					return fmt.Sprintf("ERR %s %s", ae.Code, ae.Message)
				}
			}
			if status.execEnv == nil {
				return fmt.Sprintf("ERR %s borrow session %s does not expose exec endpoints", envelope.CodeCapabilityUnsupported, leaseID)
			}
			ev := *status.execEnv
			ev.LeaseID = leaseID
			raw, _ := json.Marshal(ev)
			return "OK " + string(raw)
		default:
			return fmt.Sprintf("OK confirmed=%v", onRelease())
		}
	})
}

func bindBorrowControl(stateDir, leaseID, idKind string, ops map[string]int, handle func(op string, args []string) string) (*borrowControlServer, error) {
	if stateDir == "" || leaseID == "" || handle == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "borrow control server requires stateDir, leaseID, and onRelease")
	}
	if sanitize.Check(sanitize.ID, leaseID) != "" {
		return nil, envelope.New(envelope.CodeInvalidInput, "invalid borrow %s id %q", idKind, leaseID)
	}
	dir := borrowControlDir(stateDir)
	ptrPath := borrowControlPointerFile(stateDir, leaseID)
	if err := store.PrepareControlPointerBind(dir, ptrPath, leaseID, "", store.BorrowControlTempPrefix, probeBorrowUnixSocketDead); err != nil {
		return nil, err
	}
	tmpDir, err := os.MkdirTemp("/tmp", store.BorrowControlTempPrefix+"*")
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "create borrow control temp dir: %v", err)
	}
	cleanupTmp := func(ln net.Listener, sock string) {
		if ln != nil {
			_ = ln.Close()
		}
		store.CleanupControlTempDir(tmpDir, sock)
	}
	if err := os.Chmod(tmpDir, 0o700); err != nil {
		cleanupTmp(nil, "")
		return nil, envelope.New(envelope.CodeInternal, "chmod borrow control temp dir %s: %v", tmpDir, err)
	}
	if err := store.WriteControlOwnerMarker(tmpDir, store.ControlOwnerTagBorrow(leaseID)); err != nil {
		cleanupTmp(nil, "")
		return nil, err
	}
	sockPath := filepath.Join(tmpDir, store.ControlSocketFilename)
	if len(sockPath) > adbproto.MaxUnixSocketPathBytes {
		cleanupTmp(nil, "")
		return nil, envelope.New(
			envelope.CodeInvalidInput,
			"borrow control unix socket path %q is %d bytes (macOS limit %d)",
			sockPath, len(sockPath), adbproto.MaxUnixSocketPathBytes,
		)
	}
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		cleanupTmp(nil, "")
		return nil, envelope.New(envelope.CodeInternal, "listen borrow control socket %s: %v", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		cleanupTmp(ln, sockPath)
		return nil, envelope.New(envelope.CodeInternal, "chmod borrow control socket %s: %v", sockPath, err)
	}
	if err := store.WriteControlPointerAtomic(dir, filepath.Base(ptrPath), store.ControlPointer{
		Socket:  sockPath,
		LeaseID: leaseID,
	}); err != nil {
		cleanupTmp(ln, sockPath)
		return nil, err
	}
	store.SweepStaleControlPointers(dir, filepath.Base(ptrPath), "", store.BorrowControlTempPrefix, false, probeBorrowUnixSocketDead)
	srv := &borrowControlServer{
		sockPath: sockPath,
		tmpDir:   tmpDir,
		dirPath:  dir,
		ptrPath:  ptrPath,
		id:       leaseID,
		idKind:   idKind,
		ops:      ops,
		handle:   handle,
		ln:       ln,
	}
	srv.wg.Add(1)
	go srv.acceptLoop()
	return srv, nil
}

func (s *borrowControlServer) SocketPath() string { return s.sockPath }

func (s *borrowControlServer) Close() error {
	var err error
	s.closeOnce.Do(func() {
		err = s.ln.Close()
		store.CleanupControlTempDir(s.tmpDir, s.sockPath)
		s.wg.Wait()
		store.RemoveControlPointerIfMatches(s.dirPath, s.ptrPath, s.sockPath)
	})
	return err
}

func (s *borrowControlServer) acceptLoop() {
	defer s.wg.Done()
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func(nc net.Conn) {
			defer s.wg.Done()
			defer nc.Close()
			s.handleConn(nc)
		}(c)
	}
}

func (s *borrowControlServer) handleConn(conn net.Conn) {
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	fields := strings.Fields(strings.TrimSpace(line))
	maxArgs, known := 0, false
	if len(fields) >= 2 {
		maxArgs, known = s.ops[fields[0]]
	}
	if !known || len(fields)-2 > maxArgs {
		_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_, _ = fmt.Fprintf(conn, "ERR invalid_input malformed borrow control request\n")
		return
	}
	if fields[1] != s.id {
		_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_, _ = fmt.Fprintf(conn, "ERR fence_mismatch expected %s %s got %s\n", s.idKind, s.id, fields[1])
		return
	}
	reply := s.handle(fields[0], fields[2:])
	_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_, _ = fmt.Fprintf(conn, "%s\n", reply)
}

// borrowControlCall sends one `<op> <lease>` line to the borrow --hold
// control socket and returns its trimmed reply line and resolved socket path.
func borrowControlCall(ctx context.Context, stateDir, leaseID, op string) (string, string, error) {
	return borrowControlCallWithin(ctx, stateDir, leaseID, borrowControlDialTimeout, op)
}

// borrowControlCallWithin is borrowControlCall with a caller-chosen bound
// for the whole call; a `wait` long-poll needs more than the dial timeout.
func borrowControlCallWithin(ctx context.Context, stateDir, leaseID string, within time.Duration, op string, args ...string) (string, string, error) {
	sockPath, err := resolveBorrowControlSocket(stateDir, leaseID)
	if err != nil {
		return "", "", err
	}

	callCtx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(callCtx, "unix", sockPath)
	if err != nil {
		if errors.Is(err, unix.ECONNREFUSED) || errors.Is(err, unix.ENOENT) {
			return "", sockPath, envelope.New(envelope.CodeNotFound, "borrow --hold session %s is no longer running", leaseID)
		}
		return "", sockPath, envelope.New(envelope.CodeResourceLocked, "connect borrow --hold session %s: %v", leaseID, err)
	}
	defer conn.Close()
	if err := verifyBorrowConnPeerUID(conn); err != nil {
		return "", sockPath, err
	}
	if dl, ok := callCtx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	if _, err := fmt.Fprintf(conn, "%s\n", strings.Join(append([]string{op, leaseID}, args...), " ")); err != nil {
		return "", sockPath, envelope.New(envelope.CodeInternal, "send borrow %s request: %v", op, err)
	}
	reply, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return "", sockPath, envelope.New(envelope.CodeInternal, "wait for borrow %s reply: %v", op, err)
	}
	return strings.TrimSpace(reply), sockPath, nil
}

func borrowControlReplyError(reply string) error {
	if rest, ok := strings.CutPrefix(reply, "ERR "); ok {
		codeStr, msg, _ := strings.Cut(rest, " ")
		return envelope.New(envelope.Code(codeStr), "%s", msg)
	}
	return envelope.New(envelope.CodeInternal, "unexpected borrow control reply %q", reply)
}

// requestBorrowControlStatus reads the deadline and screen.sock of the live
// borrow --hold session for leaseID.
func requestBorrowControlStatus(ctx context.Context, stateDir, leaseID string) (borrowControlStatus, error) {
	reply, _, err := borrowControlCall(ctx, stateDir, leaseID, "status")
	if err != nil {
		return borrowControlStatus{}, err
	}
	raw, ok := strings.CutPrefix(reply, "OK ")
	if !ok {
		return borrowControlStatus{}, borrowControlReplyError(reply)
	}
	var st borrowControlStatus
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&st); err != nil || st.LeaseID != leaseID {
		return borrowControlStatus{}, envelope.New(envelope.CodeInternal, "malformed borrow status reply for lease %s", leaseID)
	}
	return st, nil
}

// requestBorrowControlExecEnv reads typed exec endpoints from a live
// borrow --hold worker via the dedicated `exec_env <lease>` control op.
func requestBorrowControlExecEnv(ctx context.Context, stateDir, leaseID string) (borrowControlExecEnv, error) {
	reply, _, err := borrowControlCall(ctx, stateDir, leaseID, "exec_env")
	if err != nil {
		return borrowControlExecEnv{}, err
	}
	raw, ok := strings.CutPrefix(reply, "OK ")
	if !ok {
		if isLegacyUnsupportedControlOp(reply) {
			return borrowControlExecEnv{}, legacyBorrowExecError(leaseID)
		}
		return borrowControlExecEnv{}, borrowControlReplyError(reply)
	}
	var ev borrowControlExecEnv
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ev); err != nil || ev.LeaseID != leaseID {
		return borrowControlExecEnv{}, envelope.New(envelope.CodeInternal, "malformed borrow exec_env reply for lease %s", leaseID)
	}
	return ev, nil
}

func isLegacyUnsupportedControlOp(reply string) bool {
	return reply == "ERR invalid_input malformed borrow control request"
}

func legacyBorrowExecError(leaseID string) *envelope.Error {
	return envelope.New(
		envelope.CodeCapabilityUnsupported,
		"borrow --hold session %s was started by an older device-slot version that does not support `borrow exec --lease`",
		leaseID,
	).WithHint("restart the foreground borrow session with the updated device-slot binary, or use `device-slot borrow exec --request <id> -- <cmd...>` for detached borrows")
}

func requestBorrowControlRelease(ctx context.Context, stateDir, leaseID string) (bool, error) {
	confirmed, _, err := requestBorrowControlReleaseWithSocket(ctx, stateDir, leaseID)
	return confirmed, err
}

func requestBorrowControlReleaseWithSocket(ctx context.Context, stateDir, leaseID string) (bool, string, error) {
	reply, sockPath, err := borrowControlCallWithin(ctx, stateDir, leaseID, borrowLeaseReleaseBound, "release")
	if err != nil {
		return false, sockPath, err
	}
	if reply == "OK confirmed=true" {
		return true, sockPath, nil
	}
	if reply == "OK confirmed=false" {
		return false, sockPath, nil
	}
	return false, sockPath, borrowControlReplyError(reply)
}

// --- borrow run ---

func textBorrowPreview(d any) string {
	switch o := d.(type) {
	case borrowDetachOutput:
		return textBorrowDetach(o)
	case borrowClaimDetachOutput:
		return textBorrowClaimDetach(o)
	case claimPreview:
		return fmt.Sprintf("dry-run borrow claim: %s %s rights=%s screen=%v ttl=%ds via %s (claim expires %s)", o.Platform, o.DeviceKind, o.Rights, o.Screen, o.TTLSec, o.Broker, o.ClaimExpiresAt)
	}
	p := d.(map[string]any)
	if hold, _ := p["hold"].(bool); hold {
		return fmt.Sprintf("dry-run borrow --hold via %v (open_origin=%v rights=%v ttl=%vs offer_ttl=%vs transport=%v direct_timeout=%vs stun=%v)",
			p["broker"], p["open_origin"], p["rights"], p["ttl_sec"], p["offer_ttl_sec"], p["transport"], p["direct_timeout_sec"], p["stun"])
	}
	cmd, _ := p["command"].([]string)
	return fmt.Sprintf("dry-run borrow via %v (open_origin=%v rights=%v ttl=%vs transport=%v direct_timeout=%vs stun=%v): %s",
		p["broker"], p["open_origin"], p["rights"], p["ttl_sec"], p["transport"], p["direct_timeout_sec"], p["stun"], strings.Join(cmd, " "))
}

type lendLinkEvent struct {
	Event             string              `json:"event"`
	WebURL            string              `json:"web_url"`
	DirectURL         string              `json:"direct_url"`
	CallerFingerprint string              `json:"caller_fingerprint"`
	RID               string              `json:"rid"`
	Broker            string              `json:"broker"`
	Rights            lend.Rights         `json:"rights"`
	Platform          lend.PlatformFilter `json:"platform,omitempty"`
	Kind              lend.KindFilter     `json:"kind,omitempty"`
	RequireScreen     bool                `json:"require_screen,omitempty"`
	TTLSec            int                 `json:"ttl_sec"`
	OfferExpiresAt    string              `json:"offer_expires_at"`
	ScreenUIOrigin    string              `json:"screen_ui_origin,omitempty"`
	ScreenUIURL       string              `json:"screen_ui_url,omitempty"`
	ScreenUIOpened    *bool               `json:"screen_ui_opened,omitempty"`
}

type borrowConnectedEvent struct {
	Event          string                  `json:"event"`
	LeaseID        string                  `json:"lease_id"`
	Platform       string                  `json:"platform,omitempty"`
	DeviceKind     string                  `json:"device_kind,omitempty"`
	Serial         string                  `json:"serial"`
	Fence          uint64                  `json:"fence"`
	Rights         lend.Rights             `json:"rights"`
	Path           string                  `json:"path"`
	FallbackReason tunnel.FallbackReason   `json:"fallback_reason,omitempty"`
	Attribution    *tunnel.PathAttribution `json:"attribution,omitempty"`
	ExpiresAt      string                  `json:"expires_at"`
	TTLSec         int                     `json:"ttl_sec"`
	Hint           string                  `json:"hint,omitempty"`
	Warnings       []string                `json:"warnings,omitempty"`
}

type borrowHoldInfo struct {
	LeaseID                string      `json:"lease_id"`
	Platform               string      `json:"platform,omitempty"`
	DeviceKind             string      `json:"device_kind,omitempty"`
	Serial                 string      `json:"serial"`
	Fence                  uint64      `json:"fence"`
	Rights                 lend.Rights `json:"rights"`
	Path                   string      `json:"path,omitempty"`
	ExpiresAt              string      `json:"expires_at"`
	TTLSec                 int         `json:"ttl_sec"`
	ADBServerSocket        string      `json:"adb_server_socket,omitempty"`
	DeviceSlotIOSSocket    string      `json:"device_slot_ios_socket,omitempty"`
	DeviceSlotScreenSocket string      `json:"device_slot_screen_socket,omitempty"`
	DeviceSlotPlatform     string      `json:"device_slot_platform,omitempty"`
	DeviceSlotDeviceKind   string      `json:"device_slot_device_kind,omitempty"`
	AndroidSerial          string      `json:"android_serial,omitempty"`
	DeviceSlotLease        string      `json:"device_slot_lease"`
	ControlSocket          string      `json:"control_socket"`
	ScreenUIOrigin         string      `json:"screen_ui_origin,omitempty"`
	ScreenUIURL            string      `json:"screen_ui_url,omitempty"`
	ScreenUIOpened         *bool       `json:"screen_ui_opened,omitempty"`
}

func textBorrowHold(d any) string {
	info := d.(borrowHoldInfo)
	var lines []string
	if info.Platform == tunnel.PlatformIOS {
		lines = append(lines,
			"DEVICE_SLOT_PLATFORM="+info.Platform,
			"DEVICE_SLOT_DEVICE_KIND="+info.DeviceKind,
		)
		if info.DeviceSlotIOSSocket != "" {
			lines = append(lines, "DEVICE_SLOT_IOS_SOCKET="+info.DeviceSlotIOSSocket)
		}
		if info.DeviceSlotScreenSocket != "" {
			lines = append(lines, "DEVICE_SLOT_SCREEN_SOCKET="+info.DeviceSlotScreenSocket)
		}
		lines = append(lines, "DEVICE_SLOT_LEASE="+info.DeviceSlotLease)
		return strings.Join(append(lines, screenUIFallbackLine(info)...), "\n")
	}
	if info.ADBServerSocket != "" {
		lines = append(lines, "ADB_SERVER_SOCKET="+info.ADBServerSocket)
	}
	if info.DeviceSlotScreenSocket != "" {
		lines = append(lines, "DEVICE_SLOT_SCREEN_SOCKET="+info.DeviceSlotScreenSocket)
	}
	lines = append(lines,
		"ANDROID_SERIAL="+info.AndroidSerial,
		"DEVICE_SLOT_LEASE="+info.DeviceSlotLease,
	)
	return strings.Join(append(lines, screenUIFallbackLine(info)...), "\n")
}

// screenUIFallbackLine prints the WebUI launch URL when no browser opened it
// (--no-open, or a failed open), as a shell comment so the KEY=VALUE lines
// above stay eval-safe.
func screenUIFallbackLine(info borrowHoldInfo) []string {
	if info.ScreenUIURL == "" {
		return nil
	}
	return []string{"# screen ui: open " + info.ScreenUIURL}
}

type borrowRemoteSession interface {
	Done() <-chan struct{}
	TerminalNotice() (tunnel.TerminalNotice, bool)
	Path() tunnel.PathKind
	RecordCause(tunnel.CloseCause, tunnel.ClosePhase)
	CloseReport() tunnel.CloseReport
	NotifyCallerReleased(context.Context, string) error
	Close() error
}

type borrowBootPhaseEvent struct {
	Event   string `json:"event"`
	LeaseID string `json:"lease_id"`
	Phase   string `json:"phase"`
}

type borrowEndedEvent struct {
	Event            string              `json:"event"`
	LeaseID          string              `json:"lease_id"`
	Serial           string              `json:"serial"`
	Fence            uint64              `json:"fence"`
	Path             string              `json:"path,omitempty"`
	Cause            string              `json:"cause"`
	CloseReport      *tunnel.CloseReport `json:"close_report,omitempty"`
	ReleaseConfirmed *bool               `json:"release_confirmed,omitempty"`
	// Governor counts the lease's chosen changes of the route.
	Governor *borrowGovernorSummary `json:"governor,omitempty"`
}

func writeStderrJSONLine(w interface{ Write([]byte) (int, error) }, v any) {
	if w == nil {
		return
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

type borrowUIBridge struct {
	srv      *screenui.Server
	noOpen   bool
	readyCh  chan struct{}
	readyOne sync.Once

	mu        sync.Mutex
	sockPath  string
	sockErr   error
	pending   *screenui.PendingView
	lease     *screenui.Lease
	linkFn    func() lend.LinkStatus
	releaseFn func(context.Context) error
	launched  bool
	opened    bool
	publicURL string
}

func startBorrowUIBridge(env *registry.Env, noOpen bool) (*borrowUIBridge, error) {
	b := &borrowUIBridge{
		noOpen:  noOpen,
		readyCh: make(chan struct{}),
	}
	srv, err := screenui.Start(screenui.Config{
		Now: env.Now,
		ResolveSocket: func(ctx context.Context) (string, error) {
			select {
			case <-b.readyCh:
				b.mu.Lock()
				sp, serr := b.sockPath, b.sockErr
				b.mu.Unlock()
				if serr != nil {
					return "", serr
				}
				return sp, nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		},
		Pending: func() *screenui.PendingView {
			b.mu.Lock()
			defer b.mu.Unlock()
			if b.pending == nil {
				return nil
			}
			cp := *b.pending
			return &cp
		},
		Lease: func() (screenui.Lease, bool) {
			b.mu.Lock()
			defer b.mu.Unlock()
			if b.lease == nil {
				return screenui.Lease{}, false
			}
			l := *b.lease
			if b.linkFn != nil {
				l.Link = screenLinkView(b.linkFn())
			}
			return l, true
		},
		Release: func(ctx context.Context) error {
			b.mu.Lock()
			fn := b.releaseFn
			b.mu.Unlock()
			if fn == nil {
				return envelope.New(envelope.CodeNotFound, "lease is not active yet")
			}
			return fn(ctx)
		},
	})
	if err != nil {
		return nil, err
	}
	b.srv = srv
	return b, nil
}

func (b *borrowUIBridge) setPending(fp string, rights lend.Rights, offerExpires time.Time, webURL string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.pending = &screenui.PendingView{
		Stage:             "waiting_for_provider",
		CallerFingerprint: fp,
		Rights:            string(rights),
		OfferExpiresUnix:  offerExpires.Unix(),
		LendWebURL:        webURL,
	}
	b.mu.Unlock()
}

func (b *borrowUIBridge) launchOnce(env *registry.Env) (origin, publicURL string, opened bool, err error) {
	if b == nil {
		return "", "", false, nil
	}
	b.mu.Lock()
	if b.launched {
		origin, publicURL, opened = b.srv.Origin(), b.publicURL, b.opened
		b.mu.Unlock()
		return origin, publicURL, opened, nil
	}
	b.mu.Unlock()

	launchURL, err := b.srv.MintLaunchURL()
	if err != nil {
		return "", "", false, err
	}
	svc := servicesOf(env)
	if !b.noOpen && svc.mac != nil {
		openCtx, openCancel := context.WithTimeout(context.Background(), 15*time.Second)
		oerr := openLendPageURL(openCtx, svc.mac, launchURL)
		openCancel()
		if oerr == nil {
			opened = true
		} else {
			publicURL = launchURL
		}
	} else {
		publicURL = launchURL
	}

	b.mu.Lock()
	b.launched = true
	b.opened = opened
	b.publicURL = publicURL
	b.mu.Unlock()
	return b.srv.Origin(), publicURL, opened, nil
}

// screenLinkView carries a lease's link telemetry to the screen page.
func screenLinkView(ls lend.LinkStatus) *screenui.LinkView {
	ls = ls.Sanitized()
	return &screenui.LinkView{State: ls.State, Path: ls.Path, Epoch: ls.Epoch, RTTMs: ls.RTTMs, Reconnects: ls.Reconnects, Switches: ls.Switches}
}

func (b *borrowUIBridge) activate(sockPath string, lease screenui.Lease, linkFn func() lend.LinkStatus, releaseFn func(context.Context) error) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.pending = nil
	if sockPath == "" {
		b.sockErr = envelope.New(envelope.CodeCapabilityUnsupported, "granted lease has no screen socket")
	} else {
		b.sockPath = sockPath
		b.lease = &lease
		b.linkFn = linkFn
		b.releaseFn = releaseFn
	}
	b.mu.Unlock()
	b.readyOne.Do(func() { close(b.readyCh) })
}

const defaultScreenUIEndGrace = 3 * time.Second

func (b *borrowUIBridge) fail(err error) {
	if b == nil || err == nil {
		return
	}
	ae := envelope.As(err)
	b.mu.Lock()
	activated := b.sockPath != ""
	opened := b.opened
	if !activated {
		b.pending = nil
		if b.sockErr == nil {
			b.sockErr = ae
		}
	}
	b.mu.Unlock()
	if activated {
		return
	}
	b.srv.SetEnded(string(ae.Code), ae.Message)
	b.readyOne.Do(func() { close(b.readyCh) })
	if opened || b.srv.HasActiveSessions() {
		b.srv.WaitEndedDelivered(context.Background(), defaultScreenUIEndGrace)
	}
}

func (b *borrowUIBridge) close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.pending = nil
	if b.sockPath == "" && b.sockErr == nil {
		b.sockErr = envelope.New(envelope.CodeLeaseExpired, "borrow session ended")
	}
	b.mu.Unlock()
	b.readyOne.Do(func() { close(b.readyCh) })
	_ = b.srv.Close()
}

func runBorrow(env *registry.Env, in registry.Input) (_ registry.Result, runErr error) {
	path := []string{"borrow"}
	ui := in.Bool("ui")
	noOpen := in.Bool("no-open")
	if noOpen && !ui {
		return registry.Result{}, registry.UsageFor(env.Program, path, "--no-open requires --ui")
	}
	detach := in.Bool("detach")
	tail := in.Tail()
	if detach && len(tail) > 0 {
		return registry.Result{}, registry.UsageFor(env.Program, path, "--detach cannot be combined with -- <cmd>")
	}
	hold := in.Bool("hold") || ui || detach
	if ui && len(tail) > 0 {
		return registry.Result{}, registry.UsageFor(env.Program, path, "--ui cannot be combined with -- <cmd>")
	}
	if hold && len(tail) > 0 {
		return registry.Result{}, registry.UsageFor(env.Program, path, "--hold cannot be combined with -- <cmd>")
	}
	if !hold && len(tail) == 0 {
		return registry.Result{}, registry.UsageFor(env.Program, path, "provide --ui, --hold, or -- <cmd> [args...]")
	}

	broker, err := resolveBroker(env, path, in.Str("broker"))
	if err != nil {
		return registry.Result{}, err
	}
	canonBroker, err := lend.NormalizeBrokerURL(broker)
	if err != nil {
		return registry.Result{}, err
	}

	rawOpenOrigin := strings.TrimSpace(in.Str("open-origin"))
	if rawOpenOrigin == "" {
		rawOpenOrigin = strings.TrimSpace(env.Getenv("DEVICE_SLOT_OPEN_ORIGIN"))
	}
	effectiveOpenOrigin := canonBroker
	if rawOpenOrigin != "" {
		effectiveOpenOrigin, err = lend.NormalizeBrokerURL(rawOpenOrigin)
		if err != nil {
			return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "invalid --open-origin: %s", envelope.As(err).Message)
		}
	}

	platformFilter, err := lend.ParsePlatformFilter(in.Str("platform"))
	if err != nil {
		return registry.Result{}, err
	}
	kindFilter, err := lend.ParseKindFilter(in.Str("kind"))
	if err != nil {
		return registry.Result{}, err
	}
	rights := lend.Rights(in.Str("rights"))
	if !rights.Valid() {
		return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "unsupported --rights %q (must be info, view, interact, or debug)", rights)
	}
	if ui && rights == lend.RightsInfo {
		return registry.Result{}, registry.UsageFor(env.Program, path, "--ui requires screen-capable --rights (view, interact, or debug); --rights info has no screen stream")
	}
	requireScreen := ui || rights == lend.RightsView || rights == lend.RightsInteract
	ttl := in.Duration("ttl")
	offerTTL := in.Duration("offer-ttl")

	transportMode, err := lend.ParseTransportMode(in.Str("transport"))
	if err != nil {
		return registry.Result{}, err
	}
	directTimeout := in.Duration("direct-timeout")
	if directTimeout < lend.MinDirectTimeout || directTimeout > lend.MaxDirectTimeout {
		return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "--direct-timeout %s outside [%s, %s]", directTimeout, lend.MinDirectTimeout, lend.MaxDirectTimeout)
	}
	noSTUN := in.Bool("no-stun")
	if noSTUN && in.Given("stun") {
		return registry.Result{}, registry.UsageFor(env.Program, path, "--stun and --no-stun cannot be combined")
	}
	stunURI := ""
	if !noSTUN {
		stunURI, err = lend.ValidateSTUNURI(in.Str("stun"))
		if err != nil {
			return registry.Result{}, err
		}
	}

	var resolvedPath string
	advisoryCmd := "task session (borrow --hold)"
	if !hold {
		resolvedPath, err = execrun.ResolveExecutable(tail[0], env.Cwd, env.Getenv("PATH"))
		if err != nil {
			return registry.Result{}, err
		}
		advisoryCmd = buildAdvisoryCommand(tail)
	}

	svc := servicesOf(env)

	if in.Bool("dry-run") {
		m := map[string]any{
			"broker":             canonBroker,
			"transport":          transportMode,
			"direct_timeout_sec": int(directTimeout / time.Second),
			"stun":               !noSTUN,
			"hold":               hold,
			"dry_run":            true,
		}
		if ui {
			m["ui"] = true
			m["opened"] = !noOpen
		}
		if len(tail) > 0 {
			m["command"] = tail
		}
		if v := in.Int(relayMaxFPSFlag.Name); v > 0 {
			m["relay_max_fps"] = v
		}
		if v := in.Int(relayBitRateFlag.Name); v > 0 {
			m["relay_bit_rate"] = v
		}
		// Validate invitation URL bounds AND full CallerOffer contract on dry-run
		// so dry-run and live runs always agree (S3-2).
		secDry, serr := lend.NewCallerSecret(canonBroker, offerTTL, env.Now())
		if serr != nil {
			return registry.Result{}, serr
		}
		if _, werr := secDry.WebURL(rawOpenOrigin); werr != nil {
			return registry.Result{}, werr
		}
		if _, oerr := lend.NewCallerOffer(secDry, rights, ttl, advisoryCmd, lend.CallerOfferOptions{
			Now:           env.Now,
			NowMono:       svc.nowMono,
			Transport:     transportMode,
			STUNDisabled:  noSTUN,
			Platform:      platformFilter,
			Kind:          kindFilter,
			RequireScreen: requireScreen,
		}); oerr != nil {
			return registry.Result{}, oerr
		}
		m["open_origin"] = effectiveOpenOrigin
		m["platform"] = platformFilter
		m["kind"] = kindFilter
		m["require_screen"] = requireScreen
		m["rights"] = rights
		m["ttl_sec"] = int(ttl / time.Second)
		m["offer_ttl_sec"] = int(offerTTL / time.Second)
		return ok(m)
	}

	stateDir, err := StateDir(env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}

	if detach && svc.detach == nil {
		// Launcher: the worker runs this same borrow, mints every secret,
		// and reports ready once its /v1/lend wait is open.
		raw, publish, err := spawnDetached(env, env.Args, nil, detachStartupBound)
		if err != nil {
			return registry.Result{}, err
		}
		var out borrowDetachOutput
		if err := json.Unmarshal(raw, &out); err != nil || out.RequestID == "" || out.WebURL == "" {
			publish(false)
			return registry.Result{}, envelope.New(envelope.CodeInternal, "detached borrow returned malformed output")
		}
		return registry.Result{Data: out, Warnings: sshDetachWarnings(env, transportMode), Published: publish}, nil
	}

	sigCtx, stopSig := signal.NotifyContext(context.Background(), unix.SIGINT, unix.SIGTERM)
	defer stopSig()
	ctx, cancelRun := context.WithCancel(sigCtx)
	defer cancelRun()

	// Detached worker: the request (record + control socket) exists before
	// anything is printed and reaches ended on every exit below.
	var req *borrowRequest
	if detach {
		req, err = startBorrowRequest(stateDir, os.Getpid(), env.Now, cancelRun)
		if err != nil {
			return registry.Result{}, err
		}
		defer func() { req.finish(runErr, sigCtx.Err() != nil) }()
	}

	var uiBridge *borrowUIBridge
	if ui {
		uiBridge, err = startBorrowUIBridge(env, noOpen)
		if err != nil {
			return registry.Result{}, err
		}
		defer func() {
			if runErr != nil {
				uiBridge.fail(runErr)
			}
			uiBridge.close()
		}()
	}

	var (
		sec     *lend.CallerSecret
		bootRes *lend.BootstrapResult
	)
	// Keep CallerSecret (Csk, I, Xc) strictly in process memory.
	sec, err = lend.NewCallerSecret(canonBroker, offerTTL, env.Now())
	if err != nil {
		return registry.Result{}, err
	}
	webURL, err := sec.WebURL(rawOpenOrigin)
	if err != nil {
		return registry.Result{}, err
	}
	directURL, err := sec.DirectURL()
	if err != nil {
		return registry.Result{}, err
	}

	// Hold an advisory outgoing-offer flock keyed by SHA-256(rid) in this
	// state root BEFORE dialing/exposing the lend link so any `lend accept`
	// in the same state root refuses locally with zero broker dial (D5.2).
	releaseOutgoingLock, err := lend.AcquireOutgoingOfferLock(ctx, stateDir, sec.RID)
	if err != nil {
		return registry.Result{}, err
	}
	defer releaseOutgoingLock()

	var emitOnce sync.Once
	if uiBridge != nil {
		uiBridge.setPending(sec.CallerFingerprint(), rights, sec.ExpiresAt, webURL)
	}
	if req != nil {
		req.setOfferExpires(sec.ExpiresAt)
	}
	offer, err := lend.NewCallerOffer(sec, rights, ttl, advisoryCmd, lend.CallerOfferOptions{
		Now:           env.Now,
		NowMono:       svc.nowMono,
		Transport:     transportMode,
		STUNDisabled:  noSTUN,
		Platform:      platformFilter,
		Kind:          kindFilter,
		RequireScreen: requireScreen,
		OnWaiting: func() {
			// Emit the single JSON lend_link event strictly AFTER /v1/lend wait
			// is open (and at most once across any Cancel re-entry). With --ui,
			// open the local waiting preview page right before emitting lend_link.
			emitOnce.Do(func() {
				evt := lendLinkEvent{
					Event:             "lend_link",
					WebURL:            webURL,
					DirectURL:         directURL,
					CallerFingerprint: sec.CallerFingerprint(),
					RID:               sec.RID,
					Broker:            canonBroker,
					Rights:            rights,
					Platform:          platformFilter,
					Kind:              kindFilter,
					RequireScreen:     requireScreen,
					TTLSec:            int(ttl / time.Second),
					OfferExpiresAt:    sec.ExpiresAt.UTC().Format(time.RFC3339),
				}
				if uiBridge != nil {
					if origin, pubURL, opened, lerr := uiBridge.launchOnce(env); lerr == nil {
						evt.ScreenUIOrigin = origin
						evt.ScreenUIURL = pubURL
						evt.ScreenUIOpened = &opened
					}
				}
				if req == nil {
					writeStderrJSONLine(env.Streams.Err, evt)
					return
				}
				waitArgv, releaseArgv := borrowRequestArgv(env.Program, req.id)
				if svc.detach.ready(borrowDetachOutput{
					RequestID:         req.id,
					WebURL:            evt.WebURL,
					OfferExpiresAt:    evt.OfferExpiresAt,
					CallerFingerprint: evt.CallerFingerprint,
					Rights:            evt.Rights,
					Platform:          evt.Platform,
					Kind:              evt.Kind,
					RequireScreen:     evt.RequireScreen,
					TTLSec:            evt.TTLSec,
					ScreenUIOrigin:    evt.ScreenUIOrigin,
					ScreenUIURL:       evt.ScreenUIURL,
					ScreenUIOpened:    evt.ScreenUIOpened,
					WaitArgv:          waitArgv,
					ReleaseArgv:       releaseArgv,
				}) != nil {
					// Nobody saw the link: withdraw the offer.
					req.markUnpublished()
				}
			})
		},
	})
	if err != nil {
		return registry.Result{}, err
	}

	bootRes, err = offer.WaitForGrantWithSignaling(ctx, nil)
	if err != nil {
		code := envelope.As(err).Code
		if ctx.Err() != nil && code != envelope.CodeLeaseNotApproved && code != envelope.CodeDeviceCodeExpired && code != envelope.CodeCapabilityUnsupported && code != envelope.CodeResourceLocked && code != envelope.CodeNotFound {
			return registry.Result{}, envelope.New(envelope.CodeLeaseNotApproved, "borrow cancelled while waiting for owner consent")
		}
		return registry.Result{}, err
	}
	defer bootRes.Close()

	run := callerGrantedRun{
		command:       "borrow.run",
		boot:          bootRes,
		open:          openLease,
		secret:        sec,
		broker:        canonBroker,
		stunURI:       stunURI,
		noSTUN:        noSTUN,
		directTimeout: directTimeout,
		hold:          hold,
		ui:            ui,
		requireScreen: requireScreen,
		screenAsk:     screenAskOf(env, in),
		tail:          tail,
		resolvedPath:  resolvedPath,
		stateDir:      stateDir,
		uiBridge:      uiBridge,
		stopSignals:   stopSig,
	}
	if req != nil {
		req.connecting()
		run.onLive, run.onEnded = req.live, req.ended
	}
	return runCallerGranted(env, ctx, run)
}

// callerGrantedRun is everything the post-Grant Caller body needs, resolved
// before it runs: `borrow run` reaches it through owner consent and `borrow
// claim` through a claimed offer.
type callerGrantedRun struct {
	command       string // envelope meta command of the hold envelope
	boot          *lend.BootstrapResult
	open          lend.LeaseOpener
	secret        *lend.CallerSecret
	broker        string
	httpClient    *http.Client // of the room; nil in production
	stunURI       string
	noSTUN        bool
	directTimeout time.Duration
	hold          bool // --hold or --ui; otherwise command mode runs tail
	ui            bool
	requireScreen bool
	screenAsk     tunnel.ScreenOpenRequest
	tail          []string
	resolvedPath  string
	stateDir      string
	uiBridge      *borrowUIBridge
	exposeUIURL   bool // print the local screen UI URL in the hold envelope
	// stopSignals ends ctx's signal capture before command mode forwards
	// SIGINT/SIGTERM to its child.
	stopSignals func()
	// onLive, when set, receives the hold endpoints, the release a
	// `borrow release` would run, and an admission check for new `borrow exec`
	// lookups instead of printing the hold envelope (a detached request).
	// onEnded receives the cause the hold ended with.
	onLive  func(info borrowHoldInfo, release func() bool, acceptExec func() error)
	onEnded func(cause tunnel.CloseCause)
}

// runCallerGranted runs a granted Caller session to its end: path
// negotiation, the remote endpoints (scoped ADB, ios.sock, screen.sock),
// bctl, the --ui bridge, and the command or hold lifecycle with release.
func runCallerGranted(env *registry.Env, ctx context.Context, r callerGrantedRun) (registry.Result, error) {
	svc := servicesOf(env)
	bootRes, grant := r.boot, r.boot.Grant
	hold, ui, requireScreen := r.hold, r.ui, r.requireScreen
	tail, resolvedPath, stateDir, uiBridge, stopSig := r.tail, r.resolvedPath, r.stateDir, r.uiBridge, r.stopSignals
	var err error

	// Anchor caller wall+monotonic deadline right after Grant/Accept.
	tk := grant.Ticket
	nowGrant := env.Now().UTC()
	expiresWall := time.Unix(tk.ExpiresAtUnix, 0).UTC()
	grantedDur := expiresWall.Sub(time.Unix(tk.IssuedAtUnix, 0).UTC())
	remainingTTL := expiresWall.Sub(nowGrant.Round(0))
	if remainingTTL <= 0 {
		return registry.Result{}, envelope.New(envelope.CodeLeaseExpired, "granted lend lease %s already expired", tk.LeaseID)
	}
	if grantedDur > 0 && remainingTTL > grantedDur {
		remainingTTL = grantedDur
	}
	leaseDL := tunnel.NewDualDeadline(tk.LeaseID, expiresWall, remainingTTL, env.Now, svc.nowMono)
	ctlDL := leaseDL.WithGrace(tunnel.DefaultCtlTerminalGrace)

	paths := newPathReporter()
	bootPhases := make(chan string, 16)
	neg, err := lend.Negotiate(ctx, lend.NegotiateParams{
		Boot:             bootRes,
		Key:              r.secret.CallerPriv,
		Broker:           r.broker,
		HTTPClient:       r.httpClient,
		Open:             r.open,
		Direct:           directProviderFor(env),
		STUNURI:          r.stunURI,
		DisableSTUN:      r.noSTUN,
		DirectTimeout:    r.directTimeout,
		RelayAfter:       svc.relayAfter,
		RelayDialTimeout: defaultBorrowDialTimeout,
		LeaseDL:          leaseDL,
		CtlDL:            ctlDL,
		Now:              env.Now,
		OnLink:           paths.onLink,
		OnBootPhase: func(phase string) {
			select {
			case bootPhases <- phase:
			default:
			}
		},
	})
	if err != nil {
		return registry.Result{}, err
	}
	lease := neg.Lease

	// Never expose raw iOS UDIDs to the Caller in events, exports, or UI (spec §4.1).
	displaySerial := lend.RedactedDeviceID(tk.Platform, tk.Serial)

	var stderrMu sync.Mutex
	emitStderr := func(v any) {
		stderrMu.Lock()
		defer stderrMu.Unlock()
		writeStderrJSONLine(env.Streams.Err, v)
	}

	// Emit borrow_connected on stderr strictly AFTER the commit (spec §4 rule 8;
	// zero raw candidates, IPs, STUN URLs, raw iOS UDIDs, or peer error text).
	connEv := borrowConnectedEvent{
		Event:          "borrow_connected",
		LeaseID:        tk.LeaseID,
		Platform:       tk.Platform,
		DeviceKind:     tk.DeviceKind,
		Serial:         displaySerial,
		Fence:          tk.Fence,
		Rights:         lend.Rights(tk.Rights),
		Path:           string(lease.Path()),
		FallbackReason: neg.FallbackReason,
		Attribution:    lease.LocalAttribution(),
		ExpiresAt:      expiresWall.Format(time.RFC3339),
		TTLSec:         int(grantedDur / time.Second),
	}
	var holdWarnings []string
	if diagWarn := fallbackDiagnosticWarning(neg.FallbackReason); diagWarn != "" {
		connEv.Hint = diagWarn
		connEv.Warnings = []string{diagWarn}
		holdWarnings = []string{diagWarn}
	}
	emitStderr(connEv)

	go paths.run(tk.LeaseID, string(lease.Path()), emitStderr, lease.Done())

	// Boot phases follow borrow_connected, however early they came.
	var (
		screenProxyPtr atomic.Pointer[screen.RemoteProxy]
		bootPhaseMu    sync.Mutex
		lastBootPhase  string
	)
	onBootPhase := func(phase string) {
		if !tunnel.ValidBootPhase(phase) {
			return
		}
		bootPhaseMu.Lock()
		if phase == lastBootPhase {
			bootPhaseMu.Unlock()
			return
		}
		lastBootPhase = phase
		bootPhaseMu.Unlock()
		emitStderr(borrowBootPhaseEvent{Event: "borrow_boot_phase", LeaseID: tk.LeaseID, Phase: phase})
		if proxy := screenProxyPtr.Load(); proxy != nil {
			proxy.SendBootPhase(phase)
		}
	}
	go func() {
		for {
			select {
			case phase := <-bootPhases:
				onBootPhase(phase)
			case <-lease.Done():
				return
			}
		}
	}()

	ownerRevokedCh := make(chan tunnel.TerminalNotice, 1)
	onOwnerRevoked := func(n tunnel.TerminalNotice) {
		select {
		case ownerRevokedCh <- n:
		default:
		}
	}
	var (
		remoteSess    borrowRemoteSession
		adbRemoteSess *adbcap.RemoteSession
		iosRemoteSess *ioscap.RemoteSession
	)
	if tk.Platform == tunnel.PlatformIOS {
		iosRemoteSess = ioscap.NewRemoteSession(tk, lease, ioscap.RemoteSessionOptions{
			OnOwnerRevoked: onOwnerRevoked,
		})
		remoteSess = iosRemoteSess
	} else {
		adbRemoteSess = adbcap.NewRemoteSession(tk, lease, adbcap.RemoteSessionOptions{
			Now:            env.Now,
			OnOwnerRevoked: onOwnerRevoked,
		})
		remoteSess = adbRemoteSess
	}

	// Ephemeral short root in /tmp ensures the 0500 per-lease adapter directory
	// always satisfies macOS's 103-byte AF_UNIX path limit and keeps adapter
	// sockets out of HOME or DEVICE_SLOT_STATE_DIR.
	sockRoot, err := os.MkdirTemp("/tmp", "ds-brw-*")
	if err != nil {
		_ = remoteSess.Close()
		_ = lease.Close()
		return registry.Result{}, envelope.New(envelope.CodeInternal, "create ephemeral borrow adapter root: %v", err)
	}
	if err := os.Chmod(sockRoot, 0o700); err != nil {
		_ = os.RemoveAll(sockRoot)
		_ = remoteSess.Close()
		_ = lease.Close()
		return registry.Result{}, envelope.New(envelope.CodeInternal, "chmod ephemeral borrow adapter root: %v", err)
	}

	grantedRights := lend.Rights(tk.Rights)
	wdaFatalCh := make(chan screen.EndMessage, 1)
	var (
		adapterSrv  *adbadapter.Server
		iosSockSrv  *ioscap.LocalServer
		screenProxy *screen.RemoteProxy
	)
	borrowSvc := servicesOf(env)
	iosHelloTimeout := defaultIOSScreenInitialHello
	if borrowSvc.screenInitialHelloTimeout > 0 {
		iosHelloTimeout = borrowSvc.screenInitialHelloTimeout
	}
	requiredReadyTimeout := defaultRequiredScreenReadyTimeout
	if borrowSvc.requiredScreenReadyTimeout > 0 {
		requiredReadyTimeout = borrowSvc.requiredScreenReadyTimeout
	}

	// What the Caller asks of its screen is the same on every platform.
	pcfg := screen.RemoteProxyConfig{OpenRequest: r.screenAsk, Now: env.Now}
	if tk.Platform == tunnel.PlatformIOS {
		var beforeLock func(string) error
		if tk.Capabilities.AllowScreen {
			beforeLock = func(leaseDir string) error {
				pcfg.Session, pcfg.ExplicitSocketPath = iosRemoteSess, filepath.Join(leaseDir, "screen.sock")
				pcfg.InitialHelloTimeout = iosHelloTimeout
				if requireScreen {
					// Spec §7: post-Commit WDA verification failure ends the screen
					// with capability_unsupported (wda_unavailable); under
					// require_screen=true the Caller treats that End as terminal,
					// releases the lease, and exits capability_unsupported (exit 5).
					pcfg.OnTerminalEnd = func(end screen.EndMessage) {
						if end.Code == envelope.CodeCapabilityUnsupported {
							select {
							case wdaFatalCh <- end:
							default:
							}
						}
					}
				}
				var serr error
				screenProxy, serr = screen.StartRemoteProxy(pcfg)
				return serr
			}
		}
		iosSockSrv, err = ioscap.StartLocalServer(ioscap.LocalServerConfig{
			Session:       iosRemoteSess,
			StateDir:      sockRoot,
			LeaseID:       tk.LeaseID,
			BeforeLockDir: beforeLock,
		})
	} else if grantedRights.AllowsADB() {
		var beforeLock func(string) error
		if tk.Capabilities.AllowScreen {
			beforeLock = func(leaseDir string) error {
				var serr error
				pcfg.Session, pcfg.ExplicitSocketPath = adbRemoteSess, filepath.Join(leaseDir, "screen.sock")
				screenProxy, serr = screen.StartRemoteProxy(pcfg)
				return serr
			}
		}
		diagSink := newAsyncStderrSink(emitStderr, 8)
		defer diagSink.close()
		adapterSrv, err = adbadapter.Start(adbadapter.Config{
			Session:       adbRemoteSess,
			Policy:        adbcap.PolicyFor(tk.Capabilities),
			StateDir:      sockRoot,
			BeforeLockDir: beforeLock,
			OnInstallUserRestricted: func(_ string) {
				diagSink.emit(map[string]any{
					"event":       string(envelope.CodeDevicePromptRequired),
					"code":        envelope.CodeDevicePromptRequired,
					"retryable":   false,
					"lease_id":    tk.LeaseID,
					"serial":      displaySerial,
					"hint":        adbproto.InstallUserRestrictedHint,
					"next_action": env.Program + " screen shot -o /tmp/prompt.png",
				})
			},
		})
	} else if tk.Capabilities.AllowScreen {
		pcfg.Session, pcfg.StateDir, pcfg.LeaseID = adbRemoteSess, sockRoot, tk.LeaseID
		screenProxy, err = screen.StartRemoteProxy(pcfg)
	}
	if err != nil {
		closeBorrowEndpoints(adapterSrv, iosSockSrv, screenProxy)
		_ = os.RemoveAll(sockRoot)
		_ = remoteSess.Close()
		_ = lease.Close()
		return registry.Result{}, err
	}

	ensureCtx, cancelEnsure := context.WithCancel(ctx)
	defer cancelEnsure()
	if screenProxy != nil {
		proxy := screenProxy
		screenProxyPtr.Store(proxy)
		// Replay any cold-boot phase received on ctl before screenProxy existed (S2-7).
		bootPhaseMu.Lock()
		phase := lastBootPhase
		bootPhaseMu.Unlock()
		if phase != "" && phase != screen.BootPhaseReady {
			proxy.SendBootPhase(phase)
		}
		if ui && tk.Platform != tunnel.PlatformIOS {
			go func() {
				rctx, rcancel := context.WithTimeout(ensureCtx, lend.DefaultRelayDialTimeout)
				defer rcancel()
				_ = proxy.EnsureReady(rctx)
			}()
		}
		if tk.Platform == tunnel.PlatformIOS && requireScreen && hold {
			// Proactively observe required-screen readiness across startup and
			// transient open failures under a bounded deadline aligned with the
			// Provider so post-Commit WDA failures or startup exhaustion release
			// the lease and exit capability_unsupported (exit 5) even when no
			// local viewer has dialed screen.sock yet (spec §7, S3-1).
			go func() {
				rctx, rcancel := context.WithTimeout(ensureCtx, requiredReadyTimeout)
				rerr := proxy.EnsureReady(rctx)
				rcancel()
				if rerr == nil || ensureCtx.Err() != nil {
					return
				}
				select {
				case <-remoteSess.Done():
					return
				default:
				}
				if leaseDL.IsExpired() {
					return
				}
				if ae := envelope.As(rerr); ae != nil {
					if ae.Code == envelope.CodeScreenBudgetExhausted || ae.Code == envelope.CodePreempted || ae.Code == envelope.CodeLeaseExpired {
						return
					}
				}
				select {
				case wdaFatalCh <- screen.EndMessage{
					Code:    envelope.CodeCapabilityUnsupported,
					Message: requiredScreenFailureMessage(rerr),
				}:
				default:
				}
			}()
		}
	}

	var (
		teardownOnce     sync.Once
		releaseConfirmed atomic.Bool
	)
	teardown := func(sendRelease bool, cause tunnel.CloseCause, reason string) (bool, tunnel.CloseReport) {
		teardownOnce.Do(func() {
			// Order (spec §5.3):
			//  1. Close local scoped adapter and screen.sock so no new ops start.
			//  2. Record explicit terminal cause (if any) and send authenticated
			//     caller_released on independent ctl lane BEFORE closing the transport
			//     (bounded; EOF/timeout = release unconfirmed).
			//  3. Close tunnel session + transport.
			//  4. Remove ephemeral 0500 socket root cleanly.
			cancelEnsure()
			closeBorrowEndpoints(adapterSrv, iosSockSrv, screenProxy)
			if cause.Valid() {
				remoteSess.RecordCause(cause, tunnel.PhaseTeardown)
			}
			if sendRelease {
				rctx, rcancel := context.WithTimeout(context.Background(), borrowReleaseBudget(lease.RTT()))
				if rerr := remoteSess.NotifyCallerReleased(rctx, reason); rerr == nil {
					releaseConfirmed.Store(true)
				}
				rcancel()
			}
			_ = remoteSess.Close()
			_ = lease.Close()
			_ = os.RemoveAll(sockRoot)
		})
		return releaseConfirmed.Load(), remoteSess.CloseReport()
	}

	// Command mode (`borrow -- <cmd>`): run child with scoped lease env, release
	// on child exit, and propagate exact child exit code.
	if !hold {
		emitCmdEnded := func(rep tunnel.CloseReport, unconfirmed bool) {
			ev := borrowEndedEvent{
				Event:       "borrow_ended",
				LeaseID:     tk.LeaseID,
				Serial:      displaySerial,
				Fence:       tk.Fence,
				Path:        string(rep.Path),
				Cause:       string(rep.Cause),
				CloseReport: &rep,
				Governor:    paths.summary(),
			}
			if unconfirmed {
				f := false
				ev.ReleaseConfirmed = &f
			}
			emitStderr(ev)
		}
		if tk.Platform == tunnel.PlatformIOS && requireScreen && screenProxy != nil {
			// S3-3: Resolve required-screen startup before launching the child
			// command so a post-Commit WDA failure never leaves a long-running
			// child holding the Provider reserved.
			readyResCh := make(chan error, 1)
			go func() {
				rctx, rcancel := context.WithTimeout(ensureCtx, requiredReadyTimeout)
				rerr := screenProxy.EnsureReady(rctx)
				rcancel()
				readyResCh <- rerr
			}()
			readyTicker := time.NewTicker(100 * time.Millisecond)
			readyOK := false
			for !readyOK {
				if leaseDL.IsExpired() {
					readyTicker.Stop()
					_, rep := teardown(false, tunnel.CauseExpired, lend.CauseExpired)
					emitCmdEnded(rep, false)
					return registry.Result{}, envelope.New(envelope.CodeLeaseExpired, "remote lease expired while waiting for iOS screen readiness")
				}
				select {
				case rerr := <-readyResCh:
					readyTicker.Stop()
					if rerr == nil {
						readyOK = true
						break
					}
					if notice, revoked := remoteSess.TerminalNotice(); revoked {
						cause := tunnel.CloseCause(notice.Cause)
						if !cause.Valid() {
							cause = tunnel.CauseOwnerRevoked
						}
						_, rep := teardown(false, cause, string(cause))
						emitCmdEnded(rep, false)
						return registry.Result{}, envelope.New(envelope.CodePreempted, "remote lease revoked while waiting for iOS screen readiness")
					}
					if ctx.Err() != nil {
						confirmed, rep := teardown(true, tunnel.CauseInterrupted, string(tunnel.CauseInterrupted))
						if !confirmed {
							emitCmdEnded(rep, true)
						}
						exitCode := 130
						return registry.Result{RawExit: &exitCode}, nil
					}
					confirmed, rep := teardown(true, tunnel.CauseCallerReleased, "wda_unavailable")
					if !confirmed {
						emitCmdEnded(rep, true)
					}
					return registry.Result{}, envelope.New(envelope.CodeCapabilityUnsupported, "%s", requiredScreenFailureMessage(rerr))
				case wdaEnd := <-wdaFatalCh:
					readyTicker.Stop()
					confirmed, rep := teardown(true, tunnel.CauseCallerReleased, "wda_unavailable")
					if !confirmed {
						emitCmdEnded(rep, true)
					}
					msg := strings.TrimSpace(wdaEnd.Message)
					if msg == "" {
						msg = "wda_unavailable"
					}
					return registry.Result{}, envelope.New(envelope.CodeCapabilityUnsupported, "%s", msg)
				case notice := <-ownerRevokedCh:
					readyTicker.Stop()
					cause := tunnel.CloseCause(notice.Cause)
					if !cause.Valid() {
						cause = tunnel.CauseOwnerRevoked
					}
					_, rep := teardown(false, cause, string(cause))
					emitCmdEnded(rep, false)
					return registry.Result{}, envelope.New(envelope.CodePreempted, "remote lease revoked while waiting for iOS screen readiness")
				case <-remoteSess.Done():
					readyTicker.Stop()
					_, rep := teardown(false, "", "")
					emitCmdEnded(rep, true)
					return registry.Result{}, envelope.New(envelope.CodeSlotOffline, "remote session closed while waiting for iOS screen readiness")
				case <-ctx.Done():
					readyTicker.Stop()
					confirmed, rep := teardown(true, tunnel.CauseInterrupted, string(tunnel.CauseInterrupted))
					if !confirmed {
						emitCmdEnded(rep, true)
					}
					exitCode := 130
					return registry.Result{RawExit: &exitCode}, nil
				case <-readyTicker.C:
				}
			}
		}

		stopSig()
		cmdSigCh := make(chan os.Signal, 2)
		signal.Notify(cmdSigCh, unix.SIGINT, unix.SIGTERM)
		defer signal.Stop(cmdSigCh)
		var wdaFatalCmd atomic.Pointer[screen.EndMessage]
		watchDone := make(chan struct{})
		watchStop := make(chan struct{})
		go func() {
			defer close(watchDone)
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			for {
				if leaseDL.IsExpired() {
					remoteSess.RecordCause(tunnel.CauseExpired, tunnel.PhaseActive)
					closeBorrowEndpoints(adapterSrv, iosSockSrv, screenProxy)
					_ = remoteSess.Close()
					_ = lease.Close()
					return
				}
				select {
				case <-watchStop:
					return
				case wdaEnd := <-wdaFatalCh:
					cp := wdaEnd
					wdaFatalCmd.Store(&cp)
					closeBorrowEndpoints(adapterSrv, iosSockSrv, screenProxy)
					// S3-3: Signal the running child so a late terminal WDA failure
					// tears down within execrun.SignalGrace instead of holding the
					// Provider reserved until child exit or expiry.
					select {
					case cmdSigCh <- unix.SIGTERM:
					default:
					}
					return
				case <-ownerRevokedCh:
					closeBorrowEndpoints(adapterSrv, iosSockSrv, screenProxy)
					return
				case <-remoteSess.Done():
					closeBorrowEndpoints(adapterSrv, iosSockSrv, screenProxy)
					return
				case <-ticker.C:
				}
			}
		}()

		var inject map[string]string
		if tk.Platform == tunnel.PlatformIOS {
			// Spec §4.1: export platform/kind/ios.sock/lease (and screen.sock
			// when cap/screen granted), never raw UDID or ANDROID_SERIAL.
			inject = map[string]string{
				"DEVICE_SLOT_LEASE":       tk.LeaseID,
				"DEVICE_SLOT_PLATFORM":    tk.Platform,
				"DEVICE_SLOT_DEVICE_KIND": tk.DeviceKind,
			}
			if iosSockSrv != nil {
				inject["DEVICE_SLOT_IOS_SOCKET"] = iosSockSrv.SocketPath()
			}
			if screenProxy != nil {
				inject["DEVICE_SLOT_SCREEN_SOCKET"] = screenProxy.SocketPath()
			}
		} else {
			inject = map[string]string{
				"ANDROID_SERIAL":    tk.Serial,
				"DEVICE_SLOT_LEASE": tk.LeaseID,
			}
			if adapterSrv != nil {
				inject["ADB_SERVER_SOCKET"] = adapterSrv.ADBServerSocketEnv()
			}
			if screenProxy != nil {
				inject["DEVICE_SLOT_SCREEN_SOCKET"] = screenProxy.SocketPath()
			}
		}
		strip := make([]string, 0, len(allLeaseEnvKeys))
		for _, k := range allLeaseEnvKeys {
			if _, keep := inject[k]; !keep {
				strip = append(strip, k)
			}
		}

		childExit, runErr := execrun.Run(resolvedPath, execrun.Request{
			Command:   tail,
			BaseEnv:   env.Environ(),
			PathEnv:   env.Getenv("PATH"),
			Cwd:       env.Cwd,
			InjectEnv: inject,
			StripEnv:  strip,
			Streams:   env.Streams,
			Signals:   cmdSigCh,
		}, func() error {
			close(watchStop)
			<-watchDone
			emitEnded := emitCmdEnded
			handleNotice := func() bool {
				notice, revoked := remoteSess.TerminalNotice()
				if !revoked {
					return false
				}
				cause := tunnel.CloseCause(notice.Cause)
				if !cause.Valid() {
					cause = tunnel.CauseOwnerRevoked
				}
				_, rep := teardown(false, cause, string(cause))
				emitEnded(rep, false)
				return true
			}
			switch {
			case leaseDL.IsExpired():
				_, rep := teardown(false, tunnel.CauseExpired, lend.CauseExpired)
				emitEnded(rep, false)
			default:
				if handleNotice() {
					return nil
				}
				select {
				case <-remoteSess.Done():
					if handleNotice() {
						return nil
					}
					_, rep := teardown(false, "", "")
					emitEnded(rep, true)
					return nil
				default:
				}
				relReason := "command_complete"
				if wdaFatalCmd.Load() != nil {
					relReason = "wda_unavailable"
				}
				confirmed, rep := teardown(true, tunnel.CauseCallerReleased, relReason)
				if !confirmed {
					emitEnded(rep, true)
				}
			}
			return nil
		})
		if runErr != nil {
			select {
			case <-watchStop:
			default:
				close(watchStop)
			}
			<-watchDone
			teardown(true, tunnel.CauseCallerReleased, "exec_failed")
			return registry.Result{}, runErr
		}
		if wdaEnd := wdaFatalCmd.Load(); wdaEnd != nil {
			msg := strings.TrimSpace(wdaEnd.Message)
			if msg == "" {
				msg = "wda_unavailable"
			}
			return registry.Result{}, envelope.New(envelope.CodeCapabilityUnsupported, "%s", msg)
		}
		return registry.Result{RawExit: &childExit}, nil
	}

	// Task mode (`borrow --hold`): bind owner-private 0600 control socket BEFORE
	// printing ADB_SERVER_SOCKET/ANDROID_SERIAL/DEVICE_SLOT_LEASE, then serve
	// separate stock adb invocations until borrow release, Ctrl-C, deadline, or
	// owner_revoked/disconnect.
	holdStopCh := make(chan struct{}, 1)
	teardownDone := make(chan struct{})
	var holdClosing atomic.Bool
	acceptExec := func() error {
		if holdClosing.Load() {
			return envelope.New(envelope.CodeLeaseExpired, "borrow session %s is ending", tk.LeaseID)
		}
		if leaseDL.IsExpired() {
			return envelope.New(envelope.CodeLeaseExpired, "borrow lease %s has expired", tk.LeaseID)
		}
		if _, revoked := remoteSess.TerminalNotice(); revoked {
			return envelope.New(envelope.CodePreempted, "borrow session %s was revoked", tk.LeaseID)
		}
		select {
		case <-remoteSess.Done():
			return envelope.New(envelope.CodeLeaseExpired, "borrow session %s has ended", tk.LeaseID)
		default:
		}
		return nil
	}
	linkNow := lease.LinkStatus
	execEnv := &borrowControlExecEnv{
		LeaseID:     tk.LeaseID,
		Platform:    tk.Platform,
		DeviceKind:  tk.DeviceKind,
		Serial:      displaySerial,
		Rights:      grantedRights,
		ExpiresUnix: expiresWall.Unix(),
	}
	if tk.Platform == tunnel.PlatformIOS {
		if iosSockSrv != nil {
			execEnv.IOSSocket = iosSockSrv.SocketPath()
		}
	} else {
		execEnv.AndroidSerial = tk.Serial
		if adapterSrv != nil {
			execEnv.ADBServerSocket = adapterSrv.ADBServerSocketEnv()
		}
	}
	if screenProxy != nil {
		execEnv.ScreenSocket = screenProxy.SocketPath()
	}
	bctlStatus := borrowControlStatus{
		Serial:      displaySerial,
		Rights:      grantedRights,
		ExpiresUnix: expiresWall.Unix(),
		linkFn:      linkNow,
		execEnv:     execEnv,
		acceptExec:  acceptExec,
	}
	if screenProxy != nil {
		bctlStatus.ScreenSocket = screenProxy.SocketPath()
	}
	releaseHold := func() bool {
		holdClosing.Store(true)
		select {
		case holdStopCh <- struct{}{}:
		default:
		}
		<-teardownDone
		return releaseConfirmed.Load()
	}
	bctlSrv, err := startBorrowControlServer(stateDir, tk.LeaseID, bctlStatus, releaseHold)
	if err != nil {
		teardown(true, tunnel.CauseCallerReleased, "control_bind_failed")
		return registry.Result{}, err
	}

	holdInfo := borrowHoldInfo{
		LeaseID:         tk.LeaseID,
		Platform:        tk.Platform,
		DeviceKind:      tk.DeviceKind,
		Serial:          displaySerial,
		Fence:           tk.Fence,
		Rights:          lend.Rights(tk.Rights),
		Path:            string(remoteSess.Path()),
		ExpiresAt:       expiresWall.Format(time.RFC3339),
		TTLSec:          int(grantedDur / time.Second),
		DeviceSlotLease: tk.LeaseID,
		ControlSocket:   bctlSrv.SocketPath(),
	}
	if tk.Platform == tunnel.PlatformIOS {
		holdInfo.DeviceSlotPlatform = tk.Platform
		holdInfo.DeviceSlotDeviceKind = tk.DeviceKind
		if iosSockSrv != nil {
			holdInfo.DeviceSlotIOSSocket = iosSockSrv.SocketPath()
		}
	} else {
		holdInfo.AndroidSerial = tk.Serial
		if adapterSrv != nil {
			holdInfo.ADBServerSocket = adapterSrv.ADBServerSocketEnv()
		}
	}
	if screenProxy != nil {
		holdInfo.DeviceSlotScreenSocket = screenProxy.SocketPath()
	}
	if uiBridge != nil {
		sockForUI := ""
		if screenProxy != nil {
			sockForUI = screenProxy.SocketPath()
		}
		uiBridge.activate(
			sockForUI,
			screenui.Lease{LeaseID: tk.LeaseID, Serial: displaySerial, ExpiresAt: expiresWall},
			linkNow,
			func(rctx context.Context) error {
				holdClosing.Store(true)
				select {
				case holdStopCh <- struct{}{}:
				default:
				}
				select {
				case <-teardownDone:
					return nil
				case <-rctx.Done():
					return rctx.Err()
				}
			},
		)
		if origin, pubURL, opened, lerr := uiBridge.launchOnce(env); lerr == nil {
			holdInfo.ScreenUIOrigin = origin
			holdInfo.ScreenUIOpened = &opened
			if r.exposeUIURL && pubURL != "" {
				holdInfo.ScreenUIURL = pubURL
			}
		}
	}
	if r.onLive != nil {
		r.onLive(holdInfo, releaseHold, acceptExec)
	} else {
		meta := envelope.MetaFor(r.command, env.Now(), true)
		meta.TraceID = env.TraceID
		envelope.Write(env.Streams, env.Format, envelope.Response{Data: holdInfo, Meta: meta, Warnings: holdWarnings}, textBorrowHold)
	}

	var (
		endCause    tunnel.CloseCause
		sendRelease bool
		wdaFatalEnd *screen.EndMessage
	)
	ticker := time.NewTicker(100 * time.Millisecond)
	for endCause == "" {
		if leaseDL.IsExpired() {
			endCause = tunnel.CauseExpired
			sendRelease = false
			break
		}
		select {
		case wdaEnd := <-wdaFatalCh:
			cp := wdaEnd
			wdaFatalEnd = &cp
			endCause = tunnel.CauseCallerReleased
			sendRelease = true
		case <-holdStopCh:
			endCause = tunnel.CauseCallerReleased
			sendRelease = true
		case <-ctx.Done():
			endCause = tunnel.CauseInterrupted
			sendRelease = true
		case notice := <-ownerRevokedCh:
			c := tunnel.CloseCause(notice.Cause)
			if !c.Valid() {
				c = tunnel.CauseOwnerRevoked
			}
			endCause = c
			sendRelease = false
		case <-remoteSess.Done():
			if notice, ok := remoteSess.TerminalNotice(); ok {
				c := tunnel.CloseCause(notice.Cause)
				if !c.Valid() {
					c = tunnel.CauseOwnerRevoked
				}
				endCause = c
			} else if leaseDL.IsExpired() {
				endCause = tunnel.CauseExpired
			} else {
				endCause = remoteSess.CloseReport().Cause
			}
			sendRelease = false
		case <-ticker.C:
		}
	}
	ticker.Stop()
	// Refuse new `borrow exec` lookups immediately before teardown starts.
	holdClosing.Store(true)

	releaseDetail := string(endCause)
	if wdaFatalEnd != nil {
		releaseDetail = "wda_unavailable"
	}
	confirmed, rep := teardown(sendRelease, endCause, releaseDetail)
	// Unblock any waiting `borrow release` handler BEFORE joining bctlSrv.Close().
	close(teardownDone)
	_ = bctlSrv.Close()

	ev := borrowEndedEvent{
		Event:       "borrow_ended",
		LeaseID:     tk.LeaseID,
		Serial:      displaySerial,
		Fence:       tk.Fence,
		Path:        string(rep.Path),
		Cause:       string(rep.Cause),
		CloseReport: &rep,
		Governor:    paths.summary(),
	}
	if sendRelease {
		ev.ReleaseConfirmed = &confirmed
	}
	if r.onEnded != nil {
		r.onEnded(rep.Cause)
	}
	emitStderr(ev)

	if wdaFatalEnd != nil {
		msg := strings.TrimSpace(wdaFatalEnd.Message)
		if msg == "" {
			msg = "wda_unavailable"
		}
		return registry.Result{}, envelope.New(envelope.CodeCapabilityUnsupported, "%s", msg)
	}

	exitZero := 0
	return registry.Result{RawExit: &exitZero}, nil
}

// buildAdvisoryCommand produces a minimal, safe, single-line UTF-8 hint for the
// optional Request.AdvisoryCommand field without copying arbitrary child
// arguments (which may contain multiline scripts, invalid UTF-8, or private
// flags) and without ever rejecting valid child argv (S3-2).
func buildAdvisoryCommand(tail []string) string {
	if len(tail) == 0 {
		return ""
	}
	base := sanitizeSingleLineUTF8(filepath.Base(tail[0]), 200)
	if base == "" {
		return ""
	}
	hint := base
	if n := len(tail) - 1; n == 1 {
		hint = base + " (1 arg)"
	} else if n > 1 {
		hint = fmt.Sprintf("%s (%d args)", base, n)
	}
	if sanitize.CheckSingleLine(hint, 512) != "" {
		return ""
	}
	return hint
}

func sanitizeSingleLineUTF8(raw string, maxBytes int) string {
	stripped := sanitize.Strip(raw)
	var b strings.Builder
	b.Grow(min(len(stripped), maxBytes))
	prevSpace := true
	for i := 0; i < len(stripped); {
		r, size := utf8.DecodeRuneInString(stripped[i:])
		if r == utf8.RuneError && size == 1 {
			i++
			continue
		}
		i += size
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) || unicode.IsSpace(r) {
			if !prevSpace {
				if b.Len()+1 > maxBytes {
					break
				}
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		if b.Len()+size > maxBytes {
			break
		}
		b.WriteRune(r)
		prevSpace = false
	}
	return strings.TrimSpace(b.String())
}

// --- borrow release ---

type borrowReleaseOutput struct {
	Released      bool   `json:"released"`
	Confirmed     bool   `json:"confirmed"`
	DryRun        bool   `json:"dry_run"`
	LeaseID       string `json:"lease_id"`
	ControlSocket string `json:"control_socket"`
	// Set only by `borrow release --request`.
	RequestID string `json:"request_id,omitempty"`
	Outcome   string `json:"outcome,omitempty"`
}

// asyncStderrSink decouples optional diagnostic stderr events (such as
// OnInstallUserRestricted) from live ADB stream I/O and adapter teardown.
// When stderr is blocked or undrained, optional events drop instead of stalling
// ADB replies or deadlocking adbadapter.Server.Close.
type asyncStderrSink struct {
	mu     sync.Mutex
	closed bool
	ch     chan map[string]any
}

func newAsyncStderrSink(emit func(any), cap int) *asyncStderrSink {
	if cap <= 0 {
		cap = 8
	}
	s := &asyncStderrSink{ch: make(chan map[string]any, cap)}
	go func() {
		for ev := range s.ch {
			emit(ev)
		}
	}()
	return s
}

func (s *asyncStderrSink) emit(ev map[string]any) {
	s.mu.Lock()
	if !s.closed {
		select {
		case s.ch <- ev:
		default:
		}
	}
	s.mu.Unlock()
}

func (s *asyncStderrSink) close() {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.ch)
	}
	s.mu.Unlock()
}

func closeBorrowEndpoints(adapterSrv *adbadapter.Server, iosSockSrv *ioscap.LocalServer, screenProxy *screen.RemoteProxy) {
	if screenProxy != nil {
		_ = screenProxy.Close()
	}
	if iosSockSrv != nil {
		_ = iosSockSrv.Close()
	}
	if adapterSrv != nil {
		_ = adapterSrv.Close()
	}
}

func runBorrowRelease(env *registry.Env, in registry.Input) (registry.Result, error) {
	path := []string{"borrow", "release"}
	if in.Given("request") {
		if in.Given("lease") {
			return registry.Result{}, registry.UsageFor(env.Program, path, "choose one of --lease and --request")
		}
		id, err := borrowRequestArg(env, in, path)
		if err != nil {
			return registry.Result{}, err
		}
		stateDir, err := StateDir(env.Getenv, env.Home)
		if err != nil {
			return registry.Result{}, err
		}
		if in.Bool("dry-run") {
			st, err := queryBorrowRequest(context.Background(), stateDir, id, "status", 0)
			if err != nil {
				return registry.Result{}, err
			}
			return ok(borrowReleaseOutput{DryRun: true, RequestID: id, LeaseID: st.LeaseID, Outcome: st.Outcome})
		}
		out, err := releaseBorrowRequest(stateDir, id)
		if err != nil {
			return registry.Result{}, err
		}
		return ok(out)
	}
	leaseID := strings.TrimSpace(in.Str("lease"))
	if leaseID == "" {
		leaseID = strings.TrimSpace(env.Getenv("DEVICE_SLOT_LEASE"))
	}
	if leaseID == "" {
		return registry.Result{}, registry.UsageFor(
			env.Program, path,
			"--lease <lease-id> (or DEVICE_SLOT_LEASE) is required; borrow release never attaches to latest",
		)
	}
	if why := sanitize.Check(sanitize.ID, leaseID); why != "" {
		return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "lease %q %s", leaseID, why)
	}
	stateDir, err := StateDir(env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	if in.Bool("dry-run") {
		sockPath, serr := resolveBorrowControlSocket(stateDir, leaseID)
		if serr != nil {
			return registry.Result{}, serr
		}
		return ok(borrowReleaseOutput{
			Released:      false,
			Confirmed:     false,
			DryRun:        true,
			LeaseID:       leaseID,
			ControlSocket: sockPath,
		})
	}

	confirmed, sockPath, err := requestBorrowControlReleaseWithSocket(context.Background(), stateDir, leaseID)
	if err != nil {
		return registry.Result{}, err
	}
	return ok(borrowReleaseOutput{
		Released:      true,
		Confirmed:     confirmed,
		DryRun:        false,
		LeaseID:       leaseID,
		ControlSocket: sockPath,
	})
}

func textBorrowRelease(d any) string {
	o := d.(borrowReleaseOutput)
	if o.RequestID != "" {
		if o.DryRun {
			return fmt.Sprintf("dry-run: would release borrow request %s", o.RequestID)
		}
		return fmt.Sprintf("released borrow request %s (%s, confirmed=%v)", o.RequestID, o.Outcome, o.Confirmed)
	}
	if o.DryRun {
		return fmt.Sprintf("dry-run: would release borrow --hold session %s (%s)", o.LeaseID, o.ControlSocket)
	}
	if o.Confirmed {
		return fmt.Sprintf("released borrow session %s (confirmed by host)", o.LeaseID)
	}
	return fmt.Sprintf("released borrow session %s (release unconfirmed; local session closed)", o.LeaseID)
}
