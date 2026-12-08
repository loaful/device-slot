package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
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
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/execrun"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/tunnel"
)

const (
	defaultBorrowPingInterval  = 15 * time.Second
	defaultBorrowPingGrace     = 5 * time.Second
	defaultBorrowDialTimeout   = 15 * time.Second
	defaultBorrowReleaseBudget = 1 * time.Second
	borrowControlDialTimeout   = 5 * time.Second
)

func borrowGroup() registry.Group {
	return registry.Group{
		Name:    "borrow",
		Summary: "borrow a remote physical Android phone via a click-to-lend invitation",
	}
}

func borrowVerbs(program string) []*registry.Verb {
	return []*registry.Verb{
		{
			Path:            []string{"borrow", "run"},
			GroupDefault:    true,
			Summary:         "emit a single-use click-to-lend link, wait for owner consent, and run one command or hold a scoped ADB session",
			Mutating:        true,
			PassThroughArgs: true,
			Output:          registry.OutputPassthrough,
			Flags: []registry.Flag{
				{Name: "broker", Kind: registry.FlagString, Input: sanitize.SingleLine, Help: "relay broker URL (https/wss; loopback http/ws for tests; or DEVICE_SLOT_BROKER)"},
				{Name: "open-origin", Kind: registry.FlagString, Input: sanitize.SingleLine, Help: "origin for the clickable /open# web link (default: broker origin; or DEVICE_SLOT_OPEN_ORIGIN)"},
				{Name: "rights", Kind: registry.FlagString, Input: sanitize.Name, Default: "debug", Help: "explicit lend rights to request: debug (default) or info"},
				{Name: "ttl", Kind: registry.FlagDuration, Default: "15m", MinDur: lend.MinLeaseTTL, MaxDur: lend.MaxLeaseTTL, Help: "requested lend duration (10s..2h, default 15m; never renewed)"},
				{Name: "offer-ttl", Kind: registry.FlagDuration, Default: "10m", MinDur: 10 * time.Second, MaxDur: lend.MaxOfferTTL, Help: "how long the invitation waits for owner consent (10s..10m, default 10m)"},
				{Name: "hold", Kind: registry.FlagBool, Help: "task mode: print ADB_SERVER_SOCKET, ANDROID_SERIAL, and DEVICE_SLOT_LEASE after Grant and hold until borrow release, Ctrl-C, deadline, or owner stop"},
				{Name: "dry-run", Kind: registry.FlagBool, Help: "validate flags, broker URL, open origin, and command without contacting the broker or creating files"},
			},
			Guardrails: []string{
				"opens /v1/lend wait BEFORE emitting one JSON lend_link event on stderr with web_url, direct_url, and caller_fingerprint",
				"keeps Csk, I, Xc, session, and ticket strictly in process memory (zero secrets written to disk)",
				"serves stock adb strictly over a 0500 per-lease adapter socket directory with no forward, no reverse, DevTools denied, and no renewal",
				"command mode (`borrow -- <cmd>`) sends authenticated caller_released on the still-open tunnel on child exit and propagates child status",
				"task mode (`borrow --hold`) prints ADB_SERVER_SOCKET, ANDROID_SERIAL, and DEVICE_SLOT_LEASE only after Grant; release with `borrow release --lease <id>` (never attaches to latest)",
			},
			Examples: []string{
				program + " borrow --broker https://relay.example.com/slot -- adb devices",
				program + " borrow --broker https://relay.example.com/slot --rights info -- adb get-state",
				program + " borrow --broker https://relay.example.com/slot --hold",
			},
			Run:  runBorrow,
			Text: textBorrowPreview,
		},
		{
			Path:       []string{"borrow", "release"},
			Summary:    "release an active `borrow --hold` task session by explicit lease id",
			Mutating:   true,
			Idempotent: false,
			Flags: []registry.Flag{
				{Name: "lease", Kind: registry.FlagString, Input: sanitize.ID, Help: "exact lease id of the active borrow --hold session (or DEVICE_SLOT_LEASE; never attaches to latest)"},
				{Name: "dry-run", Kind: registry.FlagBool, Help: "check whether the named borrow --hold control socket exists without releasing"},
			},
			Guardrails: []string{
				"requires explicit --lease <id> or DEVICE_SLOT_LEASE; never attaches to a latest session",
				"communicates only over the holder's owner-private 0600 AF_UNIX control socket; never kills a PID read from a file",
			},
			Examples: []string{
				program + " borrow release --lease sl-1234567890ab",
			},
			Run:  runBorrowRelease,
			Text: textBorrowRelease,
		},
	}
}

// --- borrow control socket helpers (task mode) ---

func borrowControlDir(stateDir string) string {
	return filepath.Join(stateDir, "bctl")
}

func borrowControlSocket(stateDir, leaseID string) string {
	return filepath.Join(borrowControlDir(stateDir), leaseID+".sock")
}

type borrowControlServer struct {
	sockPath  string
	dirPath   string
	leaseID   string
	onRelease func() (confirmed bool)
	ln        net.Listener
	closeOnce sync.Once
	wg        sync.WaitGroup
}

func startBorrowControlServer(stateDir, leaseID string, onRelease func() bool) (*borrowControlServer, error) {
	if stateDir == "" || leaseID == "" || onRelease == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "borrow control server requires stateDir, leaseID, and onRelease")
	}
	if sanitize.Check(sanitize.ID, leaseID) != "" {
		return nil, envelope.New(envelope.CodeInvalidInput, "invalid borrow lease id %q", leaseID)
	}
	dir := borrowControlDir(stateDir)
	sockPath := borrowControlSocket(stateDir, leaseID)
	if len(sockPath) > adbproto.MaxUnixSocketPathBytes {
		return nil, envelope.New(
			envelope.CodeInvalidInput,
			"borrow control unix socket path %q is %d bytes (macOS limit %d); set a shorter DEVICE_SLOT_STATE_DIR",
			sockPath, len(sockPath), adbproto.MaxUnixSocketPathBytes,
		)
	}
	if fi, lerr := os.Lstat(dir); lerr == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return nil, envelope.New(envelope.CodeInvalidInput, "borrow control dir %s must be a real directory", dir)
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return nil, envelope.New(envelope.CodeInternal, "stat borrow control dir %s: %v", dir, lerr)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "create borrow control dir %s: %v", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "chmod borrow control dir %s: %v", dir, err)
	}
	if fi, lerr := os.Lstat(sockPath); lerr == nil {
		if fi.Mode()&os.ModeSymlink != 0 || fi.Mode()&os.ModeSocket == 0 {
			return nil, envelope.New(envelope.CodeInvalidInput, "borrow control path %s is not a unix socket", sockPath)
		}
		if probe, derr := net.DialTimeout("unix", sockPath, 250*time.Millisecond); derr == nil {
			_ = probe.Close()
			return nil, envelope.New(envelope.CodeResourceLocked, "borrow control socket %s is already active", sockPath)
		}
		if err := os.Remove(sockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, envelope.New(envelope.CodeInternal, "remove stale borrow control socket %s: %v", sockPath, err)
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return nil, envelope.New(envelope.CodeInternal, "stat borrow control socket %s: %v", sockPath, lerr)
	}
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "listen borrow control socket %s: %v", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return nil, envelope.New(envelope.CodeInternal, "chmod borrow control socket %s: %v", sockPath, err)
	}
	srv := &borrowControlServer{
		sockPath:  sockPath,
		dirPath:   dir,
		leaseID:   leaseID,
		onRelease: onRelease,
		ln:        ln,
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
		_ = os.Remove(s.sockPath)
		s.wg.Wait()
		// Remove empty bctl/ dir so zero leftover artifacts remain.
		_ = os.Remove(s.dirPath)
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
	if len(fields) != 2 || fields[0] != "release" {
		_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_, _ = fmt.Fprintf(conn, "ERR invalid_input malformed borrow control request\n")
		return
	}
	if fields[1] != s.leaseID {
		_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_, _ = fmt.Fprintf(conn, "ERR fence_mismatch expected lease %s got %s\n", s.leaseID, fields[1])
		return
	}
	confirmed := s.onRelease()
	_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	if confirmed {
		_, _ = fmt.Fprintf(conn, "OK confirmed=true\n")
	} else {
		_, _ = fmt.Fprintf(conn, "OK confirmed=false\n")
	}
}

func requestBorrowControlRelease(ctx context.Context, stateDir, leaseID string) (bool, error) {
	if sanitize.Check(sanitize.ID, leaseID) != "" {
		return false, envelope.New(envelope.CodeInvalidInput, "invalid borrow lease id %q", leaseID)
	}
	sockPath := borrowControlSocket(stateDir, leaseID)
	fi, err := os.Lstat(sockPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, envelope.New(envelope.CodeNotFound, "no active borrow --hold session for lease %s", leaseID)
	}
	if err != nil {
		return false, envelope.New(envelope.CodeInternal, "stat borrow control socket %s: %v", sockPath, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || fi.Mode()&os.ModeSocket == 0 {
		return false, envelope.New(envelope.CodeInvalidInput, "borrow control path %s is not a unix socket", sockPath)
	}

	callCtx, cancel := context.WithTimeout(ctx, borrowControlDialTimeout)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(callCtx, "unix", sockPath)
	if err != nil {
		if errors.Is(err, unix.ECONNREFUSED) || errors.Is(err, unix.ENOENT) {
			return false, envelope.New(envelope.CodeNotFound, "borrow --hold session %s is no longer running", leaseID)
		}
		return false, envelope.New(envelope.CodeResourceLocked, "connect borrow --hold session %s: %v", leaseID, err)
	}
	defer conn.Close()
	if dl, ok := callCtx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	if _, err := fmt.Fprintf(conn, "release %s\n", leaseID); err != nil {
		return false, envelope.New(envelope.CodeInternal, "send borrow release request: %v", err)
	}
	reply, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return false, envelope.New(envelope.CodeInternal, "wait for borrow release acknowledgement: %v", err)
	}
	reply = strings.TrimSpace(reply)
	if reply == "OK confirmed=true" {
		return true, nil
	}
	if reply == "OK confirmed=false" {
		return false, nil
	}
	if rest, ok := strings.CutPrefix(reply, "ERR "); ok {
		codeStr, msg, _ := strings.Cut(rest, " ")
		return false, envelope.New(envelope.Code(codeStr), "%s", msg)
	}
	return false, envelope.New(envelope.CodeInternal, "unexpected borrow control reply %q", reply)
}

// --- borrow run ---

type borrowPreview struct {
	Broker      string      `json:"broker"`
	OpenOrigin  string      `json:"open_origin"`
	Rights      lend.Rights `json:"rights"`
	TTLSec      int         `json:"ttl_sec"`
	OfferTTLSec int         `json:"offer_ttl_sec"`
	Hold        bool        `json:"hold"`
	Command     []string    `json:"command,omitempty"`
	DryRun      bool        `json:"dry_run"`
}

func textBorrowPreview(d any) string {
	p := d.(borrowPreview)
	if p.Hold {
		return fmt.Sprintf("dry-run borrow --hold via %s (open_origin=%s rights=%s ttl=%ds offer_ttl=%ds)",
			p.Broker, p.OpenOrigin, p.Rights, p.TTLSec, p.OfferTTLSec)
	}
	return fmt.Sprintf("dry-run borrow via %s (open_origin=%s rights=%s ttl=%ds): %s",
		p.Broker, p.OpenOrigin, p.Rights, p.TTLSec, strings.Join(p.Command, " "))
}

type lendLinkEvent struct {
	Event             string      `json:"event"`
	WebURL            string      `json:"web_url"`
	DirectURL         string      `json:"direct_url"`
	CallerFingerprint string      `json:"caller_fingerprint"`
	RID               string      `json:"rid"`
	Broker            string      `json:"broker"`
	Rights            lend.Rights `json:"rights"`
	TTLSec            int         `json:"ttl_sec"`
	OfferExpiresAt    string      `json:"offer_expires_at"`
}

type borrowHoldInfo struct {
	LeaseID         string      `json:"lease_id"`
	Serial          string      `json:"serial"`
	Fence           uint64      `json:"fence"`
	Rights          lend.Rights `json:"rights"`
	ExpiresAt       string      `json:"expires_at"`
	TTLSec          int         `json:"ttl_sec"`
	ADBServerSocket string      `json:"adb_server_socket"`
	AndroidSerial   string      `json:"android_serial"`
	DeviceSlotLease string      `json:"device_slot_lease"`
	ControlSocket   string      `json:"control_socket"`
}

func textBorrowHold(d any) string {
	info := d.(borrowHoldInfo)
	return fmt.Sprintf("ADB_SERVER_SOCKET=%s\nANDROID_SERIAL=%s\nDEVICE_SLOT_LEASE=%s",
		info.ADBServerSocket, info.AndroidSerial, info.DeviceSlotLease)
}

type borrowEndedEvent struct {
	Event            string `json:"event"`
	LeaseID          string `json:"lease_id"`
	Serial           string `json:"serial"`
	Fence            uint64 `json:"fence"`
	Cause            string `json:"cause"`
	ReleaseConfirmed *bool  `json:"release_confirmed,omitempty"`
}

func writeStderrJSONLine(w interface{ Write([]byte) (int, error) }, v any) {
	if w == nil {
		return
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func runBorrow(env *registry.Env, in registry.Input) (registry.Result, error) {
	path := []string{"borrow"}
	hold := in.Bool("hold")
	tail := in.Tail()
	if hold && len(tail) > 0 {
		return registry.Result{}, registry.UsageFor(env.Program, path, "--hold cannot be combined with -- <cmd>")
	}
	if !hold && len(tail) == 0 {
		return registry.Result{}, registry.UsageFor(env.Program, path, "provide either --hold or -- <cmd> [args...]")
	}

	rawBroker := strings.TrimSpace(in.Str("broker"))
	if rawBroker == "" {
		rawBroker = strings.TrimSpace(env.Getenv("DEVICE_SLOT_BROKER"))
	}
	if rawBroker == "" {
		return registry.Result{}, registry.UsageFor(env.Program, path, "--broker <url> (or DEVICE_SLOT_BROKER) is required")
	}
	canonBroker, err := lend.NormalizeBrokerURL(rawBroker)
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

	rights := lend.Rights(in.Str("rights"))
	if !rights.Valid() {
		return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "unsupported --rights %q (must be debug or info)", rights)
	}
	ttl := in.Duration("ttl")
	offerTTL := in.Duration("offer-ttl")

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
			Now:     env.Now,
			NowMono: svc.nowMono,
		}); oerr != nil {
			return registry.Result{}, oerr
		}
		return ok(borrowPreview{
			Broker:      canonBroker,
			OpenOrigin:  effectiveOpenOrigin,
			Rights:      rights,
			TTLSec:      int(ttl / time.Second),
			OfferTTLSec: int(offerTTL / time.Second),
			Hold:        hold,
			Command:     tail,
			DryRun:      true,
		})
	}

	var stateDir string
	if hold {
		stateDir, err = StateDir(env.Legacy, env.Getenv, env.Home)
		if err != nil {
			return registry.Result{}, err
		}
	}

	// Keep CallerSecret (Csk, I, Xc) strictly in process memory.
	sec, err := lend.NewCallerSecret(canonBroker, offerTTL, env.Now())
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

	var emitOnce sync.Once
	offer, err := lend.NewCallerOffer(sec, rights, ttl, advisoryCmd, lend.CallerOfferOptions{
		Now:     env.Now,
		NowMono: svc.nowMono,
		OnWaiting: func() {
			// Emit the single JSON lend_link event strictly AFTER /v1/lend wait
			// is open (and at most once across any Cancel re-entry).
			emitOnce.Do(func() {
				writeStderrJSONLine(env.Streams.Err, lendLinkEvent{
					Event:             "lend_link",
					WebURL:            webURL,
					DirectURL:         directURL,
					CallerFingerprint: sec.CallerFingerprint(),
					RID:               sec.RID,
					Broker:            canonBroker,
					Rights:            rights,
					TTLSec:            int(ttl / time.Second),
					OfferExpiresAt:    sec.ExpiresAt.UTC().Format(time.RFC3339),
				})
			})
		},
	})
	if err != nil {
		return registry.Result{}, err
	}

	ctx, stopSig := signal.NotifyContext(context.Background(), unix.SIGINT, unix.SIGTERM)
	defer stopSig()

	grant, err := offer.WaitForGrant(ctx, nil)
	if err != nil {
		if ctx.Err() != nil && envelope.As(err).Code != envelope.CodeLeaseNotApproved && envelope.As(err).Code != envelope.CodeDeviceCodeExpired {
			return registry.Result{}, envelope.New(envelope.CodeLeaseNotApproved, "borrow cancelled while waiting for owner consent")
		}
		return registry.Result{}, err
	}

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

	dataDialer, err := lend.NewLendDataDialer(canonBroker, grant.DataRouteID, nil)
	if err != nil {
		return registry.Result{}, err
	}
	dialCtx, cancelDial := context.WithTimeout(ctx, defaultBorrowDialTimeout)
	callerTr, err := tunnel.DialCallerTransport(dialCtx, tk, tunnel.CallerAuth{
		ExpectedHostPub:    grant.HostPubKey,
		DisklessX25519Priv: sec.CallerDataPriv,
		CheckDeadline:      leaseDL.Check,
	}, tunnel.MuxConfig{
		Mode:          tunnel.MuxYamux,
		DialData:      dataDialer,
		Now:           env.Now,
		PingInterval:  defaultBorrowPingInterval,
		PingGrace:     defaultBorrowPingGrace,
		CheckDeadline: leaseDL.Check,
	})
	cancelDial()
	if err != nil {
		return registry.Result{}, err
	}

	ownerRevokedCh := make(chan tunnel.TerminalNotice, 1)
	remoteSess := tunnel.NewRemoteSessionWithOptions(tk, callerTr, tunnel.RemoteSessionOptions{
		OnOwnerRevoked: func(n tunnel.TerminalNotice) {
			select {
			case ownerRevokedCh <- n:
			default:
			}
		},
	})

	// Ephemeral short root in /tmp ensures the 0500 per-lease adapter directory
	// always satisfies macOS's 103-byte AF_UNIX path limit and command mode
	// never writes into HOME or DEVICE_SLOT_STATE_DIR.
	sockRoot, err := os.MkdirTemp("/tmp", "ds-brw-*")
	if err != nil {
		_ = remoteSess.Close()
		_ = callerTr.Close()
		return registry.Result{}, envelope.New(envelope.CodeInternal, "create ephemeral borrow adapter root: %v", err)
	}
	if err := os.Chmod(sockRoot, 0o700); err != nil {
		_ = os.RemoveAll(sockRoot)
		_ = remoteSess.Close()
		_ = callerTr.Close()
		return registry.Result{}, envelope.New(envelope.CodeInternal, "chmod ephemeral borrow adapter root: %v", err)
	}

	adapterSrv, err := adbadapter.Start(adbadapter.Config{
		Session:  remoteSess,
		Policy:   tk.Capabilities.ToPolicy(),
		StateDir: sockRoot,
	})
	if err != nil {
		_ = os.RemoveAll(sockRoot)
		_ = remoteSess.Close()
		_ = callerTr.Close()
		return registry.Result{}, err
	}

	var (
		teardownOnce     sync.Once
		releaseConfirmed atomic.Bool
	)
	teardown := func(sendRelease bool, reason string) bool {
		teardownOnce.Do(func() {
			// Order (spec §5):
			//  1. Close local scoped adapter so no new adb commands start.
			//  2. Send authenticated caller_released on STILL-OPEN tunnel before
			//     closing transport (bounded; EOF/timeout = release unconfirmed).
			//  3. Close tunnel session + transport.
			//  4. Remove ephemeral 0500 socket root cleanly.
			_ = adapterSrv.Close()
			if sendRelease {
				rctx, rcancel := context.WithTimeout(context.Background(), defaultBorrowReleaseBudget)
				if rerr := remoteSess.NotifyCallerReleased(rctx, reason); rerr == nil {
					releaseConfirmed.Store(true)
				}
				rcancel()
			}
			_ = remoteSess.Close()
			_ = callerTr.Close()
			_ = os.RemoveAll(sockRoot)
		})
		return releaseConfirmed.Load()
	}

	// Command mode (`borrow -- <cmd>`): run child with scoped ADB env, release
	// on child exit, and propagate exact child exit code.
	if !hold {
		stopSig()
		watchDone := make(chan struct{})
		watchStop := make(chan struct{})
		go func() {
			defer close(watchDone)
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			for {
				if leaseDL.IsExpired() {
					_ = adapterSrv.Close()
					_ = remoteSess.Close()
					_ = callerTr.Close()
					return
				}
				select {
				case <-watchStop:
					return
				case <-ownerRevokedCh:
					_ = adapterSrv.Close()
					return
				case <-remoteSess.Done():
					_ = adapterSrv.Close()
					return
				case <-ticker.C:
				}
			}
		}()

		inject := map[string]string{
			"ADB_SERVER_SOCKET": adapterSrv.ADBServerSocketEnv(),
			"ANDROID_SERIAL":    tk.Serial,
			"DEVICE_SLOT_LEASE": tk.LeaseID,
		}
		strip := make([]string, 0, len(allLeaseEnvKeys)+len(sensitiveExecEnvKeys))
		for _, k := range allLeaseEnvKeys {
			if _, keep := inject[k]; !keep {
				strip = append(strip, k)
			}
		}
		strip = append(strip, sensitiveExecEnvKeys...)

		childExit, runErr := execrun.Run(resolvedPath, execrun.Request{
			Command:   tail,
			BaseEnv:   env.Environ(),
			PathEnv:   env.Getenv("PATH"),
			Cwd:       env.Cwd,
			InjectEnv: inject,
			StripEnv:  strip,
			Streams:   env.Streams,
		}, func() error {
			close(watchStop)
			<-watchDone
			switch {
			case leaseDL.IsExpired():
				teardown(false, lend.CauseExpired)
				writeStderrJSONLine(env.Streams.Err, borrowEndedEvent{
					Event:   "borrow_ended",
					LeaseID: tk.LeaseID,
					Serial:  tk.Serial,
					Fence:   tk.Fence,
					Cause:   lend.CauseExpired,
				})
			default:
				if notice, revoked := remoteSess.TerminalNotice(); revoked {
					cause := notice.Cause
					if cause == "" {
						cause = lend.CauseOwnerRevoked
					}
					teardown(false, cause)
					writeStderrJSONLine(env.Streams.Err, borrowEndedEvent{
						Event:   "borrow_ended",
						LeaseID: tk.LeaseID,
						Serial:  tk.Serial,
						Fence:   tk.Fence,
						Cause:   cause,
					})
					return nil
				}
				select {
				case <-remoteSess.Done():
					// Re-check TerminalNotice now that RemoteSession.Done()
					// has drained accepted terminal handlers (S3-1/S3-4).
					if notice, revoked := remoteSess.TerminalNotice(); revoked {
						cause := notice.Cause
						if cause == "" {
							cause = lend.CauseOwnerRevoked
						}
						teardown(false, cause)
						writeStderrJSONLine(env.Streams.Err, borrowEndedEvent{
							Event:   "borrow_ended",
							LeaseID: tk.LeaseID,
							Serial:  tk.Serial,
							Fence:   tk.Fence,
							Cause:   cause,
						})
						return nil
					}
					teardown(false, lend.CauseDisconnected)
					unconfirmed := false
					writeStderrJSONLine(env.Streams.Err, borrowEndedEvent{
						Event:            "borrow_ended",
						LeaseID:          tk.LeaseID,
						Serial:           tk.Serial,
						Fence:            tk.Fence,
						Cause:            lend.CauseDisconnected,
						ReleaseConfirmed: &unconfirmed,
					})
					return nil
				default:
				}
				confirmed := teardown(true, "command_complete")
				if !confirmed {
					unconfirmed := false
					writeStderrJSONLine(env.Streams.Err, borrowEndedEvent{
						Event:            "borrow_ended",
						LeaseID:          tk.LeaseID,
						Serial:           tk.Serial,
						Fence:            tk.Fence,
						Cause:            lend.CauseCallerReleased,
						ReleaseConfirmed: &unconfirmed,
					})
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
			teardown(true, "exec_failed")
			return registry.Result{}, runErr
		}
		return registry.Result{RawExit: &childExit}, nil
	}

	// Task mode (`borrow --hold`): bind owner-private 0600 control socket BEFORE
	// printing ADB_SERVER_SOCKET/ANDROID_SERIAL/DEVICE_SLOT_LEASE, then serve
	// separate stock adb invocations until borrow release, Ctrl-C, deadline, or
	// owner_revoked/disconnect.
	holdStopCh := make(chan struct{}, 1)
	teardownDone := make(chan struct{})
	bctlSrv, err := startBorrowControlServer(stateDir, tk.LeaseID, func() bool {
		select {
		case holdStopCh <- struct{}{}:
		default:
		}
		<-teardownDone
		return releaseConfirmed.Load()
	})
	if err != nil {
		teardown(true, "control_bind_failed")
		return registry.Result{}, err
	}

	holdInfo := borrowHoldInfo{
		LeaseID:         tk.LeaseID,
		Serial:          tk.Serial,
		Fence:           tk.Fence,
		Rights:          lend.Rights(tk.Rights),
		ExpiresAt:       expiresWall.Format(time.RFC3339),
		TTLSec:          int(grantedDur / time.Second),
		ADBServerSocket: adapterSrv.ADBServerSocketEnv(),
		AndroidSerial:   tk.Serial,
		DeviceSlotLease: tk.LeaseID,
		ControlSocket:   bctlSrv.SocketPath(),
	}
	meta := envelope.MetaFor("borrow.run", env.Now(), true)
	meta.TraceID = env.TraceID
	envelope.Write(env.Streams, env.Format, envelope.Response{Data: holdInfo, Meta: meta}, textBorrowHold)

	var (
		endCause    string
		sendRelease bool
	)
	ticker := time.NewTicker(100 * time.Millisecond)
	for endCause == "" {
		if leaseDL.IsExpired() {
			endCause = lend.CauseExpired
			sendRelease = false
			break
		}
		select {
		case <-holdStopCh:
			endCause = lend.CauseCallerReleased
			sendRelease = true
		case <-ctx.Done():
			endCause = lend.CauseCallerReleased
			sendRelease = true
		case notice := <-ownerRevokedCh:
			endCause = notice.Cause
			if endCause == "" {
				endCause = lend.CauseOwnerRevoked
			}
			sendRelease = false
		case <-remoteSess.Done():
			// RemoteSession drains accepted owner_revoked handlers BEFORE closing
			// Done(), so TerminalNotice() deterministically distinguishes a healthy
			// owner stop from a genuine disconnect (S3-1).
			if notice, ok := remoteSess.TerminalNotice(); ok {
				endCause = notice.Cause
				if endCause == "" {
					endCause = lend.CauseOwnerRevoked
				}
			} else if leaseDL.IsExpired() {
				endCause = lend.CauseExpired
			} else {
				endCause = lend.CauseDisconnected
			}
			sendRelease = false
		case <-ticker.C:
		}
	}
	ticker.Stop()

	confirmed := teardown(sendRelease, endCause)
	// Unblock any waiting `borrow release` handler BEFORE joining bctlSrv.Close().
	close(teardownDone)
	_ = bctlSrv.Close()

	ev := borrowEndedEvent{
		Event:   "borrow_ended",
		LeaseID: tk.LeaseID,
		Serial:  tk.Serial,
		Fence:   tk.Fence,
		Cause:   endCause,
	}
	if sendRelease {
		ev.ReleaseConfirmed = &confirmed
	}
	writeStderrJSONLine(env.Streams.Err, ev)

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
}

func runBorrowRelease(env *registry.Env, in registry.Input) (registry.Result, error) {
	path := []string{"borrow", "release"}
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
	stateDir, err := StateDir(env.Legacy, env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	sockPath := borrowControlSocket(stateDir, leaseID)

	if in.Bool("dry-run") {
		fi, serr := os.Lstat(sockPath)
		if errors.Is(serr, os.ErrNotExist) {
			return registry.Result{}, envelope.New(envelope.CodeNotFound, "no active borrow --hold session for lease %s", leaseID)
		}
		if serr != nil {
			return registry.Result{}, envelope.New(envelope.CodeInternal, "stat borrow control socket %s: %v", sockPath, serr)
		}
		if fi.Mode()&os.ModeSymlink != 0 || fi.Mode()&os.ModeSocket == 0 {
			return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "borrow control path %s is not a unix socket", sockPath)
		}
		return ok(borrowReleaseOutput{
			Released:      false,
			Confirmed:     false,
			DryRun:        true,
			LeaseID:       leaseID,
			ControlSocket: sockPath,
		})
	}

	confirmed, err := requestBorrowControlRelease(context.Background(), stateDir, leaseID)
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
	if o.DryRun {
		return fmt.Sprintf("dry-run: would release borrow --hold session %s (%s)", o.LeaseID, o.ControlSocket)
	}
	if o.Confirmed {
		return fmt.Sprintf("released borrow session %s (confirmed by host)", o.LeaseID)
	}
	return fmt.Sprintf("released borrow session %s (release unconfirmed; local session closed)", o.LeaseID)
}
