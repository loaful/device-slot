package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/loaful/device-slot/internal/androidhost"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/lock"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/store"
)

func shareVerb(program string) *registry.Verb {
	return &registry.Verb{
		Path:     []string{"share"},
		Summary:  "issue one single-lease, outbound-only remote share grant from stdin JSON (opt-in)",
		Mutating: true,
		Output:   registry.OutputPassthrough,
		Flags: []registry.Flag{
			{Name: "dry-run", Kind: registry.FlagBool, Help: "validate host config, lend-setup guard, stdin grant JSON, and device attachment without leasing or dialing"},
		},
		Guardrails: []string{
			"disabled by default: fails closed with share_disabled unless share_enabled is true in <stateDir>/lend/config.json",
			"reads one strict JSON grant line from stdin (never argv secrets); binds exact serial, transport_id, rights, TTL, and Caller public keys",
			"rights tiers: view (screen video only), interact (video + allowlisted input), debug (video + input + full ADB shell under shared_uid ceiling; debug can push/run its own jar)",
			"when lend setup state exists on this host, refuses physical devices and permits emulator-* serials only",
			"single lease, new monotonic fence, mandatory audit.jsonl, outbound broker dial only; stdin EOF or SIGINT/SIGTERM revokes and releases",
		},
		Examples: []string{
			program + " share --dry-run --json < grant.json",
			program + " share --json",
		},
		Run:  runShare,
		Text: textShareGrant,
	}
}

func textShareGrant(d any) string {
	switch v := d.(type) {
	case map[string]any:
		return fmt.Sprintf("dry-run share %v (transport_id=%v rights=%v ttl=%vs transport=%v stun=%v caller_fp=%v)",
			v["serial"], v["transport_id"], v["rights"], v["ttl_sec"], v["effective_transport"], v["effective_stun"], v["caller_fingerprint"])
	case *lend.Grant:
		if v == nil || v.Ticket == nil {
			return "share grant issued"
		}
		return fmt.Sprintf("share granted %s (lease=%s fence=%d rights=%s transport=%s expires_at=%s)",
			v.Ticket.Serial, v.Ticket.LeaseID, v.Ticket.Fence, v.Ticket.Rights, v.EffectiveTransport,
			time.Unix(v.Ticket.ExpiresAtUnix, 0).UTC().Format(time.RFC3339))
	default:
		return fmt.Sprint(d)
	}
}

// hasLendSetupState reports whether interactive click-to-lend setup state
// exists on this host (persisted lend/config.json lend settings or the macOS
// Approver.app bundle).
func hasLendSetupState(env *registry.Env, cfg lend.Config) bool {
	if cfg.HasLendSetupConfig() {
		return true
	}
	if env.Home != "" {
		bundle := filepath.Join(env.Home, "Applications", approverAppName)
		if _, err := os.Lstat(bundle); err == nil || !errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	return false
}

// readBoundedJSONLine reads one newline- or EOF-terminated line up to
// lend.MaxMessageBytes bytes without draining past the newline.
//
//go:noinline
func readBoundedJSONLine(r io.Reader) ([]byte, *bufio.Reader, bool, error) {
	if r == nil {
		return nil, nil, true, envelope.New(envelope.CodeInvalidInput, "stdin is required")
	}
	br := bufio.NewReaderSize(r, 4096)
	var buf []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(buf)+len(frag) > lend.MaxMessageBytes+1 {
			return nil, br, false, envelope.New(envelope.CodeInvalidInput, "stdin JSON line exceeds %d bytes", lend.MaxMessageBytes)
		}
		buf = append(buf, frag...)
		if err == nil {
			return bytes.TrimSpace(buf), br, false, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			return bytes.TrimSpace(buf), br, true, nil
		}
		return nil, br, false, envelope.New(envelope.CodeInvalidInput, "read stdin JSON: %v", err)
	}
}

func startControlAdapter(dir, leaseID string, fence uint64, onRevoke func(envelope.Code) error) (lend.ControlHandle, error) {
	return adbadapter.StartControlServer(dir, leaseID, fence, onRevoke)
}

func runShare(env *registry.Env, in registry.Input) (registry.Result, error) {
	stateDir, err := StateDir(env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	cfg, _, err := lend.LoadConfig(stateDir)
	if err != nil {
		return registry.Result{}, err
	}
	if !cfg.ShareEnabled {
		return registry.Result{}, envelope.New(
			envelope.CodeShareDisabled,
			"device-slot share is disabled by default on this host",
		).WithHint("opt in explicitly by setting \"share_enabled\": true in " + lend.ConfigPath(stateDir))
	}

	line, br, hitEOF, err := readBoundedJSONLine(env.Streams.In)
	if err != nil {
		return registry.Result{}, err
	}
	if br != nil && br.Buffered() > 0 {
		if peeked, _ := br.Peek(br.Buffered()); len(bytes.TrimSpace(peeked)) > 0 {
			return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "trailing data after share grant JSON on stdin")
		}
	}
	req, err := lend.ParseShareRequest(line)
	if err != nil {
		return registry.Result{}, err
	}

	lendSetupPresent := hasLendSetupState(env, cfg)
	if lendSetupPresent && !strings.HasPrefix(req.Serial, "emulator-") {
		return registry.Result{}, envelope.New(
			envelope.CodeGuardRefused,
			"share refuses physical device %s while lend setup state exists on this host (only emulator-* serials are permitted)",
			req.Serial,
		).WithHint("use click-to-lend (`lend accept`) for physical phones on a lend-configured host, or target an emulator-* serial")
	}
	adbPort, err := adb.Port(env.Getenv)
	if err != nil {
		return registry.Result{}, err
	}
	svc := servicesOf(env)
	mgr, _, err := managerFor(env)
	if err != nil {
		return registry.Result{}, err
	}
	discover := func(dctx context.Context) ([]lend.DeviceOption, error) {
		return discoverLendAndroidDevices(dctx, env, cfg, adbPort)
	}
	if in.Bool("dry-run") {
		if len(cfg.ShareBrokers) > 0 {
			if _, err := lend.MatchConfiguredBroker(req.Broker, cfg.ShareBrokers); err != nil {
				return registry.Result{}, err
			}
		}
		if ttl := time.Duration(req.TTLSec) * time.Second; ttl > cfg.EffectiveMaxTTL() {
			return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "share ttl %s exceeds host max_ttl %s", ttl, cfg.EffectiveMaxTTL())
		}
		effTransport, err := lend.IntersectTransport(req.Transport, cfg.EffectiveTransport())
		if err != nil {
			return registry.Result{}, err
		}
		effSTUN := lend.IntersectSTUN(req.EffectiveSTUN(), cfg.EffectiveSTUN())
		devs, derr := discover(context.Background())
		if derr != nil {
			return registry.Result{}, derr
		}
		var found *lend.DeviceOption
		for i := range devs {
			if devs[i].Serial == req.Serial {
				found = &devs[i]
				break
			}
		}
		if found == nil {
			return registry.Result{}, envelope.New(envelope.CodeNotFound, "Android device %s is not attached", req.Serial)
		}
		if found.State != "device" {
			return registry.Result{}, envelope.New(envelope.CodeSlotOffline, "Android device %s is %s (must be device)", req.Serial, found.State)
		}
		if tid := found.EffectiveTransportID(); tid != req.TransportID {
			return registry.Result{}, envelope.New(envelope.CodeSlotOffline, "Android device %s adb transport_id mismatch (want %d, got %d)", req.Serial, req.TransportID, tid)
		}
		h, lerr := lock.AcquireIfExists(context.Background(), stateDir, lock.DefaultTimeout)
		if lerr != nil {
			return registry.Result{}, lerr
		}
		defer h.Release()

		now := env.Now().UTC()
		effCleanup, err := store.ReadEffectiveCleanupPending(stateDir, now, mgr.Proc.Alive)
		if err != nil {
			return registry.Result{}, err
		}
		if cp, parked := effCleanup[req.Serial]; parked {
			return registry.Result{}, envelope.New(envelope.CodeCleanupPending, "slot %s is parked as cleanup_pending (%s)", req.Serial, cp.Detail)
		}
		expScoped, err := store.ReadExpiredLiveScopedLeases(stateDir, now, mgr.Proc.Alive)
		if err != nil {
			return registry.Result{}, err
		}
		for _, rec := range expScoped {
			if rec.Serial == req.Serial {
				return registry.Result{}, envelope.New(envelope.CodeResourceLocked, "slot %s expired scoped lease %s (fence %d) has not completed revocation barrier", req.Serial, rec.LeaseID, rec.Fence)
			}
		}
		live, err := store.ReadAndReapLeases(stateDir, now, mgr.Proc.Alive, false)
		if err != nil {
			return registry.Result{}, err
		}
		if cur, busy := live[req.Serial]; busy {
			return registry.Result{}, envelope.New(envelope.CodeHeldByOther, "slot %s is currently leased by %s (lease %s, fence %d)", req.Serial, cur.Owner, cur.LeaseID, cur.Fence)
		}
		if blocked, _ := lend.CheckVirtualDeviceMutex(req.Serial, found.EffectiveDeviceKind(), live, effCleanup, expScoped); blocked {
			return registry.Result{}, lend.VirtualMutexError()
		}
		return ok(map[string]any{
			"serial":              req.Serial,
			"transport_id":        req.TransportID,
			"rights":              req.Rights,
			"ttl_sec":             req.TTLSec,
			"broker":              req.Broker,
			"effective_transport": effTransport,
			"effective_stun":      effSTUN,
			"caller_fingerprint":  req.CallerFingerprint(),
			"lend_setup_present":  lendSetupPresent,
			"dry_run":             true,
		})
	}

	eofCh := make(chan struct{})
	var stdinJunk atomic.Bool
	if hitEOF {
		close(eofCh)
	} else {
		go func() {
			defer close(eofCh)
			var scratch [256]byte
			for {
				n, rerr := br.Read(scratch[:])
				if n > 0 && len(bytes.TrimSpace(scratch[:n])) > 0 {
					stdinJunk.Store(true)
					return
				}
				if rerr != nil {
					return
				}
			}
		}()
	}

	ctx, stopSig := signal.NotifyContext(context.Background(), unix.SIGINT, unix.SIGTERM)
	defer stopSig()

	upstreamDialer := svc.upstreamDialer
	if upstreamDialer == nil {
		upstreamDialer = adbbridge.DefaultUpstreamDialer(adbPort)
	}
	ownerSTUN := cfg.EffectiveSTUN()
	turnURI, turnCred := ownerTURNProviderFor(cfg)
	// outState: 0=idle, 1=writing grant, 2=aborted before write, 3=grant written.
	var outState atomic.Int32
	outFile, hasOutFile := env.Streams.Out.(*os.File)
	outWatchDone := make(chan struct{})
	if hasOutFile {
		go func() {
			select {
			case <-outWatchDone:
				return
			case <-eofCh:
			case <-ctx.Done():
			}
			_ = outFile.SetWriteDeadline(time.Unix(1, 0))
		}()
	}

	res, runErr := lend.RunShare(ctx, req, lend.WorkerConfig{
		HostDriver:        androidhost.Driver{},
		StateDir:          stateDir,
		ConfiguredBrokers: cfg.ShareBrokers,
		MaxTTL:            cfg.EffectiveMaxTTL(),
		Transport:         cfg.EffectiveTransport(),
		STUN:              &ownerSTUN,
		STUNURI:           cfg.EffectiveSTUNURI(),
		TURNURI:           turnURI,
		TURNCredential:    turnCred,
		Direct:            directProviderFor(env),
		DiscoverDevices:   discover,
		DialUpstream:      upstreamDialer,
		StartControl:      startControlAdapter,
		Now:               env.Now,
		NowMono:           svc.nowMono,
		SelfPID:           mgr.Proc.SelfPID(),
		PIDAlive:          mgr.Proc.Alive,
		CancelCh:          eofCh,
		OnGrantIssued: func(grant *lend.Grant, _ lend.ActiveLendInfo) error {
			if !outState.CompareAndSwap(0, 1) {
				return envelope.New(envelope.CodePreempted, "share cancelled before grant write")
			}
			meta := envelope.MetaFor("share", env.Now(), true)
			meta.TraceID = env.TraceID
			if code := envelope.Write(env.Streams, env.Format, envelope.Response{Data: grant, Meta: meta}, textShareGrant); code != 0 {
				return envelope.New(envelope.CodeInternal, "write share grant envelope")
			}
			outState.Store(3)
			return nil
		},
	})
	if hasOutFile && outState.Load() != 3 {
		_ = outFile.SetWriteDeadline(time.Unix(1, 0))
	}
	close(outWatchDone)
	if outState.CompareAndSwap(0, 2) {
		return registry.Result{}, runErr
	}
	ev := map[string]any{
		"event":    "share_ended",
		"lease_id": res.LeaseID,
		"serial":   res.Serial,
		"fence":    res.Fence,
		"cause":    res.TerminalCause,
	}
	if stdinJunk.Load() {
		ev["cause"] = "invalid_input"
		ev["stdin_error"] = "unexpected trailing data on stdin"
	}
	if res.Path != "" {
		ev["path"] = res.Path
	}
	if res.CloseReport != nil {
		ev["close_report"] = res.CloseReport
	}
	if res.OwnerAttribution != nil {
		ev["owner_attribution"] = res.OwnerAttribution
	}
	if res.CallerAttribution != nil {
		ev["caller_attribution"] = res.CallerAttribution
	}
	if res.CleanupError != "" {
		ev["cleanup_error"] = res.CleanupError
	}
	if errFile, ok := env.Streams.Err.(*os.File); ok {
		_ = errFile.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
	}
	errDone := make(chan struct{})
	go func() {
		writeStderrJSONLine(env.Streams.Err, ev)
		close(errDone)
	}()
	select {
	case <-errDone:
	case <-time.After(200 * time.Millisecond):
	}
	exitCode := 0
	if runErr != nil {
		exitCode = envelope.As(runErr).ExitStatus()
	} else if stdinJunk.Load() {
		exitCode = envelope.ExitCode(envelope.CodeInvalidInput)
	} else if outState.Load() != 3 {
		exitCode = envelope.ExitCode(envelope.CodePreempted)
	}
	return registry.Result{RawExit: &exitCode}, nil
}
