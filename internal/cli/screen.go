package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/execrun"
	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/ioshost"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/slot"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
	"github.com/loaful/device-slot/internal/wda"
)

func screenGroup() registry.Group {
	return registry.Group{
		Name:    "screen",
		Summary: "stream Android or iOS screen video (H.264, or MJPEG of an iOS device without an encoder) and inject typed input over a leased screen session",
	}
}

var screenTargetFlags = []registry.Flag{
	{Name: "socket", Kind: registry.FlagString, Input: sanitize.Path, Help: "explicit screen.sock path (or DEVICE_SLOT_SCREEN_SOCKET)"},
	{Name: "serial", Kind: registry.FlagString, Input: sanitize.ID, Help: "resolve screen.sock from the active lease for this serial"},
	{Name: "slot", Kind: registry.FlagString, Input: sanitize.ID, Help: "alias for --serial"},
	{Name: "lease", Kind: registry.FlagString, Input: sanitize.ID, Help: "resolve screen.sock from lease id (or DEVICE_SLOT_LEASE)"},
	{Name: "dry-run", Kind: registry.FlagBool, Help: "validate arguments and target socket without I/O"},
}

//go:noinline
func screenClientFlags(extra ...registry.Flag) []registry.Flag {
	return append(extra, screenTargetFlags...)
}

func screenVerbs(program string) []*registry.Verb {
	return []*registry.Verb{
		{
			Path:     []string{"screen", "serve"},
			Summary:  "lease a local Android or iOS slot, run pinned scrcpy-server (Android) or verified WDA (iOS), and serve screen.sock",
			Mutating: true,
			Flags: []registry.Flag{
				{Name: "platform", Kind: registry.FlagString, Input: sanitize.Platform, Help: "select a slot platform: android or ios"},
				{Name: "phone", Kind: registry.FlagBool, Help: "select a phone role slot"},
				{Name: "fold", Kind: registry.FlagBool, Help: "select an Android foldable/resizable role slot"},
				{Name: "tablet", Kind: registry.FlagBool, Help: "select a tablet role slot (e.g. iPad simulator)"},
				{Name: "emulator", Kind: registry.FlagBool, Help: "select an Android emulator slot"},
				{Name: "simulator", Kind: registry.FlagBool, Help: "select an iOS simulator slot"},
				{Name: "physical", Kind: registry.FlagBool, Help: "select a physical device slot (Android USB or iOS)"},
				{Name: "serial", Kind: registry.FlagString, Input: sanitize.ID, Help: "explicit slot serial, simulator UDID, or devicectl identifier"},
				{Name: "slot", Kind: registry.FlagString, Input: sanitize.ID, Help: "alias for --serial"},
				{Name: "device-set", Kind: registry.FlagString, Input: sanitize.Path, Help: "CoreSimulator device set directory passed to xcrun simctl --set <dir>"},
				{Name: "owner", Kind: registry.FlagString, Input: sanitize.ID, Help: "lease owner identifier"},
				{Name: "ttl", Kind: registry.FlagDuration, Default: "30m", MinDur: slot.MinTTL, MaxDur: slot.MaxTTL, Help: "lease TTL (1s..4h)"},
				{Name: "wait", Kind: registry.FlagDuration, Default: "0s", MinDur: 0, MaxDur: slot.MaxWait, Help: "bounded wait for a free slot"},
				{Name: "rights", Kind: registry.FlagString, Input: sanitize.Name, Default: string(screen.RightsInteract), Help: "rights: view, interact, or debug"},
				{Name: "max-size", Kind: registry.FlagInt, Min: 1, Max: 1920, Help: "H.264 max video dimension (<= 1920)"},
				{Name: "max-fps", Kind: registry.FlagInt, Min: 1, Max: 60, Help: "H.264 max video FPS (<= 60)"},
				{Name: "bit-rate", Kind: registry.FlagInt, Min: 100000, Max: 8000000, Help: "H.264 video bit rate bps (<= 8000000)"},
				{Name: "ui", Kind: registry.FlagBool, Help: "also serve the loopback screen WebUI for this lease and open it in the default browser"},
				{Name: "no-open", Kind: registry.FlagBool, Help: "with --ui: put the single-use screen_ui_url in the output instead of opening a browser"},
				{Name: "detach", Kind: registry.FlagBool, Help: "exit 0 once a detached worker holds the lease and serves screen.sock (and the WebUI with --ui)"},
				{Name: "dry-run", Kind: registry.FlagBool, Help: "preview slot, codec, and readiness without mutating"},
			},
			Guardrails: []string{
				"Android: write-ahead journal + SHA-256 read-back before launch; iOS: verified WDA build (lend setup --ios) + /usr/sbin/lsof loopback-only gate; 0600 screen.sock in 0500 lease dir",
				"refuses new sessions while cleanup_pending or unreconciled screen/WDA journals exist",
				"--ui binds only tcp4 127.0.0.1:0; its Release button ends this lease under the serve's own owner, and view rights show no Release button",
				"--no-open prints a single-use #boot= URL for the local human only; never relay it",
				"--detach prints the envelope (owner, expires_at, stop_argv) only after the worker holds the lease, screen.sock, the control socket, and the UI; the parent waits up to --wait + 20s",
				"stop a detached serve with its stop_argv, the UI Release button, or the lease TTL",
			},
			Examples: []string{
				program + " screen serve --serial emulator-5554",
				program + " --json screen serve --serial emulator-5554 --ui --detach",
				program + " --json screen serve --platform ios --simulator --ui --detach",
			},
			Run:  runScreenServe,
			Text: textScreenServe,
		},
		{
			Path:     []string{"screen", "tap"},
			Summary:  "inject a touch tap at (x, y) over screen.sock",
			Mutating: true,
			Args: []registry.Arg{
				{Name: "x", Kind: sanitize.ID, Required: true, Help: "X pixel coordinate"},
				{Name: "y", Kind: sanitize.ID, Required: true, Help: "Y pixel coordinate"},
			},
			Flags: screenClientFlags(
				registry.Flag{Name: "hold-ms", Kind: registry.FlagInt, Default: "30", Min: 0, Max: 10000, Help: "down-to-up dwell ms"},
			),
			Guardrails: []string{"returns after host control-socket write ack; requires interact or debug rights"},
			Examples:   []string{program + " screen tap 540 1200"},
			Run:        runScreenTap,
			Text:       textScreenInput,
		},
		{
			Path:     []string{"screen", "swipe"},
			Summary:  "inject a touch swipe from (x1, y1) to (x2, y2) over screen.sock",
			Mutating: true,
			Args: []registry.Arg{
				{Name: "x1", Kind: sanitize.ID, Required: true, Help: "start X"},
				{Name: "y1", Kind: sanitize.ID, Required: true, Help: "start Y"},
				{Name: "x2", Kind: sanitize.ID, Required: true, Help: "end X"},
				{Name: "y2", Kind: sanitize.ID, Required: true, Help: "end Y"},
			},
			Flags: screenClientFlags(
				registry.Flag{Name: "ms", Kind: registry.FlagInt, Default: "300", Min: 1, Max: 30000, Help: "swipe duration ms"},
				registry.Flag{Name: "steps", Kind: registry.FlagInt, Default: "10", Min: 1, Max: 200, Help: "move steps"},
			),
			Guardrails: []string{"returns after host control-socket write ack; requires interact or debug rights"},
			Examples:   []string{program + " screen swipe 540 1800 540 600 --ms 300"},
			Run:        runScreenSwipe,
			Text:       textScreenInput,
		},
		{
			Path:     []string{"screen", "key"},
			Summary:  "inject an Android keycode down+up over screen.sock",
			Mutating: true,
			Args: []registry.Arg{
				{Name: "code", Kind: sanitize.ID, Required: true, Help: "Android keycode integer or name (e.g. BACK, HOME, ENTER)"},
			},
			Flags: screenClientFlags(
				registry.Flag{Name: "meta", Kind: registry.FlagInt, Default: "0", Min: 0, Help: "Android KeyEvent metastate"},
			),
			Guardrails: []string{"returns after host control-socket write ack; requires interact or debug rights"},
			Examples:   []string{program + " screen key BACK"},
			Run:        runScreenKey,
			Text:       textScreenInput,
		},
		{
			Path:     []string{"screen", "text"},
			Summary:  "inject UTF-8 text (1..300 bytes) over screen.sock",
			Mutating: true,
			Args: []registry.Arg{
				{Name: "text", Kind: sanitize.SingleLine, Required: true, Help: "UTF-8 text to inject"},
			},
			Flags:      screenClientFlags(),
			Guardrails: []string{"returns after host control-socket write ack; never touches clipboard"},
			Examples:   []string{program + " screen text hello"},
			Run:        runScreenText,
			Text:       textScreenInput,
		},
		{
			Path:       []string{"screen", "shot"},
			Summary:    "capture the current screen frame as PNG (pure-Go for MJPEG, ffmpeg for H.264), raw JPEG, or raw H.264",
			Mutating:   true,
			Idempotent: true,
			Flags: screenClientFlags(
				registry.Flag{Name: "out", Short: "o", Kind: registry.FlagString, Input: sanitize.Path, Help: "output file path (required)"},
				registry.Flag{Name: "format", Kind: registry.FlagString, Input: sanitize.Name, Default: "png", Help: "output format: png (pure-Go for MJPEG, ffmpeg for H.264), jpeg (MJPEG), or h264 (H.264)"},
				registry.Flag{Name: "fresh", Kind: registry.FlagBool, Help: "force a fresh encoder epoch or next MJPEG frame first"},
			),
			Guardrails: []string{"MJPEG decodes JPEG->PNG in pure Go (zero ffmpeg); H.264 uses PATH-resolved ffmpeg (dependency_missing with --format h264 hint when absent)"},
			Examples:   []string{program + " screen shot -o screen.png"},
			Run:        runScreenShot,
			Text:       textScreenShot,
		},
		{
			Path:       []string{"screen", "watch"},
			Summary:    "stream device-slot-screen/2 framed records (or raw H.264) to stdout or a file",
			Idempotent: true,
			Output:     registry.OutputPassthrough,
			Flags: screenClientFlags(
				registry.Flag{Name: "out", Short: "o", Kind: registry.FlagString, Input: sanitize.Path, Help: "output file path (omit for stdout)"},
				registry.Flag{Name: "format", Kind: registry.FlagString, Input: sanitize.Name, Default: "wire", Help: "stream format: wire or h264"},
				registry.Flag{Name: "frames", Kind: registry.FlagInt, Min: 0, Help: "stop after N video frames (0 = unbounded)"},
				registry.Flag{Name: "duration", Kind: registry.FlagDuration, Default: "0s", MinDur: 0, MaxDur: slot.MaxTTL, Help: "optional max duration"},
			),
			Guardrails: []string{"returns cumulative credits <= 4/s; mid-stream stdout errors print to stderr"},
			Examples:   []string{program + " screen watch -o stream.bin --frames 60"},
			Run:        runScreenWatch,
			Text:       textScreenWatch,
		},
		screenUIVerb(program),
	}
}

type screenServeInfo struct {
	Serial         string        `json:"serial"`
	Slot           string        `json:"slot"`
	Platform       string        `json:"platform,omitempty"`
	LeaseID        string        `json:"lease_id,omitempty"`
	Fence          uint64        `json:"fence,omitempty"`
	Socket         string        `json:"socket,omitempty"`
	Rights         screen.Rights `json:"rights"`
	Codec          string        `json:"codec"`
	Fallback       string        `json:"fallback,omitempty"` // why an iOS screen is not H.264
	Epoch          uint32        `json:"epoch,omitempty"`
	Width          uint32        `json:"width,omitempty"`
	Height         uint32        `json:"height,omitempty"`
	DeviceName     string        `json:"device_name,omitempty"`
	MaxSize        int           `json:"max_size,omitempty"`
	MaxFPS         int           `json:"max_fps,omitempty"`
	VideoBitRate   int           `json:"video_bit_rate,omitempty"`
	WDAEligibility string        `json:"wda_eligibility,omitempty"`
	WDAReady       *bool         `json:"wda_ready,omitempty"`
	DryRun         bool          `json:"dry_run,omitempty"`
	Changed        bool          `json:"changed"`

	// Set only under --ui or --detach; foreground `screen serve` without
	// them prints exactly the fields above.
	Owner          string   `json:"owner,omitempty"`
	ExpiresAt      string   `json:"expires_at,omitempty"`
	ScreenUIOpened *bool    `json:"screen_ui_opened,omitempty"`
	ScreenUIURL    string   `json:"screen_ui_url,omitempty"`
	StopArgv       []string `json:"stop_argv,omitempty"`
}

type localScreenSession struct {
	mgr       *slot.Manager
	rt        slot.RuntimeEnv
	leaseRes  slot.LeaseResult
	owner     string
	rights    screen.Rights
	enc       screen.EncoderOptions
	bridge    *adbbridge.HostBridge
	sess      *screen.Session
	sockSrv   *screen.SocketServer
	iosScreen *ioshost.LocalScreen
	ctlSrv    *adbadapter.ControlServer

	closeOnce sync.Once
}

func (ls *localScreenSession) socketPath() string {
	if ls.iosScreen != nil {
		return ls.iosScreen.SocketPath()
	}
	return ls.sockSrv.SocketPath()
}

func (ls *localScreenSession) sessDone() <-chan struct{} {
	if ls.iosScreen != nil {
		return ls.iosScreen.Done()
	}
	return ls.sess.Done()
}

func (ls *localScreenSession) bridgeDone() <-chan struct{} {
	if ls.bridge != nil {
		return ls.bridge.Done()
	}
	return nil
}

func (ls *localScreenSession) close(reason envelope.Code) {
	ls.closeOnce.Do(func() {
		if ls.iosScreen != nil {
			iosCloseErr := ls.iosScreen.Close(reason)
			_ = ls.ctlSrv.Close()

			preserve := false
			if (iosCloseErr != nil && envelope.As(iosCloseErr).Code == envelope.CodeCleanupPending) ||
				ls.iosScreen.CleanupPending() {
				detail := store.WDACleanupDetailPrefix + "WDA runner teardown unconfirmed"
				if iosCloseErr != nil {
					msg := envelope.As(iosCloseErr).Message
					if strings.HasPrefix(msg, store.WDACleanupDetailPrefix) {
						detail = msg
					} else if msg != "" {
						detail = store.WDACleanupDetailPrefix + msg
					}
				}
				// Once cleanup_pending/<serial>.json is durably persisted, delete
				// the finished lease record so `unpark` can recover immediately
				// without racing process exit; retain the lease record only as an
				// S4 fallback if persisting the marker file failed.
				if markErr := ls.mgr.MarkCleanupPendingForLease(context.Background(), ls.rt.StateDir, ls.leaseRes.Serial, ls.leaseRes.LeaseID, ls.leaseRes.Fence, detail); markErr != nil {
					preserve = true
				}
			}
			_ = ls.mgr.ReleaseGenerationWithOptions(context.Background(), ls.rt.StateDir, ls.leaseRes.Serial, ls.leaseRes.LeaseID, ls.leaseRes.Fence, preserve)
			return
		}

		sessCloseErr := ls.sess.CloseWithReason(reason)
		bridgeRevokeErr := ls.bridge.Revoke(reason)
		ls.sockSrv.WaitDrain(250 * time.Millisecond)
		_ = ls.sockSrv.Close()
		_ = ls.ctlSrv.Close()

		preserve := false
		if (sessCloseErr != nil && envelope.As(sessCloseErr).Code == envelope.CodeCleanupPending) ||
			(bridgeRevokeErr != nil && envelope.As(bridgeRevokeErr).Code == envelope.CodeCleanupPending) ||
			ls.bridge.CleanupPending() {
			preserve = true
		}
		if !preserve {
			_ = ls.mgr.ReleaseGeneration(context.Background(), ls.rt.StateDir, ls.leaseRes.Serial, ls.leaseRes.LeaseID, ls.leaseRes.Fence)
		}
	})
}

// signalContext catches SIGINT/SIGTERM before any lease acquisition so Ctrl-C
// during startup or browser launch cleanly cancels in-flight work, runs
// generation-specific rollback, and preserves the standard signal exit code.
func signalContext() (ctx context.Context, exitCode func() (int, bool), stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, unix.SIGINT, unix.SIGTERM)
	var code atomic.Int32
	done := make(chan struct{})
	go func() {
		select {
		case sig := <-sigCh:
			if sig == unix.SIGINT {
				code.Store(130)
			} else {
				code.Store(143)
			}
			cancel()
		case <-done:
		}
	}()
	stop = func() {
		signal.Stop(sigCh)
		close(done)
		cancel()
	}
	exitCode = func() (int, bool) {
		v := code.Load()
		if v == 0 {
			return 0, false
		}
		return int(v), true
	}
	return ctx, exitCode, stop
}

func startLocalScreenSession(ctx context.Context, env *registry.Env, in registry.Input, verbPath []string) (*localScreenSession, screenServeInfo, []string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	sel, err := parseSlotSelectors(env, verbPath, in)
	if err != nil {
		return nil, screenServeInfo{}, nil, err
	}

	rights := screen.Rights(in.Str("rights"))
	if rights == "" {
		rights = screen.RightsInteract
	}
	if !screen.ValidRights(rights) {
		return nil, screenServeInfo{}, nil, registry.UsageFor(env.Program, verbPath, "--rights must be view, interact, or debug; got %q", rights)
	}
	ask := tunnel.ScreenOpenRequest{
		MaxSize:      in.Int("max-size"),
		MaxFPS:       in.Int("max-fps"),
		VideoBitRate: in.Int("bit-rate"),
	}
	enc, err := screen.ResolveEncoderOptions(screen.PathDirect, ask)
	if err != nil {
		return nil, screenServeInfo{}, nil, err
	}

	mgr, rt, err := managerFor(env)
	if err != nil {
		return nil, screenServeInfo{}, nil, err
	}

	selfPID := mgr.Proc.SelfPID()
	owner := in.Str("owner")
	if owner == "" {
		owner = ephemeralExecOwner(selfPID)
	}
	dryRun := in.Bool("dry-run")
	ttl := in.Duration("ttl")
	if ttl <= 0 {
		ttl = slot.DefaultTTL
	}

	leaseRes, err := mgr.Acquire(ctx, rt, slot.AcquireOptions{
		Platform:     sel.platform,
		Role:         sel.role,
		Kind:         sel.kind,
		Serial:       sel.serial,
		DeviceSet:    sel.deviceSet,
		Transport:    string(slot.TransportLocal),
		Profile:      slot.ProfileFull,
		Owner:        owner,
		BindPID:      &selfPID,
		TTL:          ttl,
		Wait:         in.Duration("wait"),
		DryRun:       dryRun,
		ExclusiveNew: true,
		Scoped:       true,
	})
	if err != nil {
		return nil, screenServeInfo{}, nil, err
	}

	isIOS := leaseRes.Platform == string(slot.PlatformIOS)
	if isIOS {
		return startLocalIOSScreenSession(ctx, env, mgr, rt, leaseRes, owner, rights, ask, dryRun)
	}
	if leaseRes.Platform != "" && leaseRes.Platform != string(slot.PlatformAndroid) {
		if !dryRun {
			_ = mgr.ReleaseGeneration(context.Background(), rt.StateDir, leaseRes.Serial, leaseRes.LeaseID, leaseRes.Fence)
		}
		return nil, screenServeInfo{}, nil, envelope.New(envelope.CodeCapabilityUnsupported, "%s requires an Android or iOS slot, got %q", strings.Join(verbPath, " "), leaseRes.Platform)
	}

	if dryRun {
		return nil, screenServeInfo{
			Serial:       leaseRes.Serial,
			Slot:         leaseRes.Serial,
			Platform:     string(slot.PlatformAndroid),
			Rights:       rights,
			Codec:        "h264",
			MaxSize:      enc.MaxSize,
			MaxFPS:       enc.MaxFPS,
			VideoBitRate: enc.VideoBitRate,
			DryRun:       true,
			Changed:      false,
		}, nil, nil
	}

	releaseLease := func(preserve bool) {
		if !preserve {
			_ = mgr.ReleaseGeneration(context.Background(), rt.StateDir, leaseRes.Serial, leaseRes.LeaseID, leaseRes.Fence)
		}
	}

	if err := ctx.Err(); err != nil {
		releaseLease(false)
		return nil, screenServeInfo{}, nil, err
	}

	dialer, err := upstreamDialerFor(env, rt)
	if err != nil {
		releaseLease(false)
		return nil, screenServeInfo{}, nil, err
	}

	expiresAt := time.Unix(leaseRes.ExpiresEpoch, 0).UTC()
	bridge, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID:     leaseRes.LeaseID,
			Slot:        leaseRes.Serial,
			Serial:      leaseRes.Serial,
			Fence:       leaseRes.Fence,
			TransportID: 1,
			Profile:     adbproto.ProfileFull,
			ExpiresAt:   expiresAt,
		},
		Policy:        adbproto.FullPolicy(),
		DialUpstream:  dialer,
		RevSocketRoot: store.RevSocketDir(rt.StateDir),
		OnCleanupPending: func(serial, detail string) error {
			return mgr.MarkCleanupPendingForLease(context.Background(), rt.StateDir, serial, leaseRes.LeaseID, leaseRes.Fence, detail)
		},
	})
	if err != nil {
		releaseLease(false)
		return nil, screenServeInfo{}, nil, err
	}

	sess, err := screen.StartSession(ctx, screen.SessionConfig{
		Bridge:   bridge,
		StateDir: rt.StateDir,
		Rights:   rights,
		Path:     screen.PathDirect,
		Encoder:  ask,
		Now:      env.Now,
	})
	if err != nil {
		_ = bridge.Revoke(envelope.CodeLeaseExpired)
		preserve := envelope.As(err).Code == envelope.CodeCleanupPending || bridge.CleanupPending()
		releaseLease(preserve)
		return nil, screenServeInfo{}, nil, enrichScreenCleanupDiagHint(err, rt.StateDir, leaseRes.Serial)
	}

	if err := ctx.Err(); err != nil {
		cleanErr := sess.Close()
		_ = bridge.Revoke(envelope.CodeLeaseExpired)
		preserve := (cleanErr != nil && envelope.As(cleanErr).Code == envelope.CodeCleanupPending) || bridge.CleanupPending()
		releaseLease(preserve)
		return nil, screenServeInfo{}, nil, err
	}

	sockSrv, err := screen.StartSocketServer(screen.SocketServerConfig{
		Session:  sess,
		StateDir: rt.StateDir,
		LeaseID:  leaseRes.LeaseID,
	})
	if err != nil {
		cleanErr := sess.Close()
		_ = bridge.Revoke(envelope.CodeLeaseExpired)
		preserve := (cleanErr != nil && envelope.As(cleanErr).Code == envelope.CodeCleanupPending) || bridge.CleanupPending()
		releaseLease(preserve)
		return nil, screenServeInfo{}, nil, err
	}

	ctlSrv, err := adbadapter.StartControlServer(rt.StateDir, leaseRes.LeaseID, leaseRes.Fence, func(reason envelope.Code) error {
		// CloseWithReason releases pressed pointers/keys while the lease
		// generation is still active, then runs RevokeDataBarrier + teardown.
		sErr := sess.CloseWithReason(reason)
		sockSrv.WaitDrain(250 * time.Millisecond)
		_ = sockSrv.Close()
		bErr := bridge.Revoke(reason)
		if sErr != nil {
			return sErr
		}
		return bErr
	})
	if err != nil {
		_ = sockSrv.Close()
		cleanErr := sess.Close()
		_ = bridge.Revoke(envelope.CodeLeaseExpired)
		preserve := (cleanErr != nil && envelope.As(cleanErr).Code == envelope.CodeCleanupPending) || bridge.CleanupPending()
		releaseLease(preserve)
		return nil, screenServeInfo{}, nil, err
	}

	hello := sess.Info()
	info := screenServeInfo{
		Serial:       leaseRes.Serial,
		Slot:         leaseRes.Serial,
		Platform:     string(slot.PlatformAndroid),
		LeaseID:      leaseRes.LeaseID,
		Fence:        leaseRes.Fence,
		Socket:       sockSrv.SocketPath(),
		Rights:       rights,
		Codec:        hello.Codec,
		Epoch:        hello.Epoch,
		Width:        hello.Width,
		Height:       hello.Height,
		DeviceName:   hello.DeviceName,
		MaxSize:      enc.MaxSize,
		MaxFPS:       enc.MaxFPS,
		VideoBitRate: enc.VideoBitRate,
		Changed:      true,
	}
	return &localScreenSession{
		mgr:      mgr,
		rt:       rt,
		leaseRes: leaseRes,
		owner:    owner,
		rights:   rights,
		enc:      enc,
		bridge:   bridge,
		sess:     sess,
		sockSrv:  sockSrv,
		ctlSrv:   ctlSrv,
	}, info, nil, nil
}

func startLocalIOSScreenSession(
	ctx context.Context,
	env *registry.Env,
	mgr *slot.Manager,
	rt slot.RuntimeEnv,
	leaseRes slot.LeaseResult,
	owner string,
	rights screen.Rights,
	ask tunnel.ScreenOpenRequest,
	dryRun bool,
) (*localScreenSession, screenServeInfo, []string, error) {
	releaseLease := func(preserve bool) {
		if !dryRun {
			_ = mgr.ReleaseGenerationWithOptions(context.Background(), rt.StateDir, leaseRes.Serial, leaseRes.LeaseID, leaseRes.Fence, preserve)
		}
	}

	lendCfg, _, err := lend.LoadConfig(rt.StateDir)
	if err != nil {
		releaseLease(false)
		return nil, screenServeInfo{}, nil, err
	}
	wdaCfg := iosWDAConfigFromLend(rt.StateDir, lendCfg)

	devKind := tunnel.DeviceKindPhysical
	devName := "iOS Device"
	if leaseRes.Kind == string(slot.KindSimulator) {
		devKind = tunnel.DeviceKindSimulator
		if leaseRes.Role == string(slot.RoleTablet) {
			devName = "iPad Simulator"
		} else {
			devName = "iOS Simulator"
		}
	}

	if dryRun {
		elig := ioshost.LiveWDAEligibility(wdaCfg)(hostcap.DiscoveredDevice{
			Platform:   tunnel.PlatformIOS,
			DeviceKind: devKind,
		})
		ready := elig == hostcap.WDAEligible
		var warnings []string
		if !ready {
			if leaseRes.Kind == string(slot.KindSimulator) {
				warnings = append(warnings, "WebDriverAgent is not built ("+string(elig)+"); run `device-slot lend setup --ios` before serving")
			} else {
				warnings = append(warnings, "WebDriverAgent is not ready ("+string(elig)+"); run `device-slot lend setup --ios --apple-team-id <TEAM_ID>` before serving")
			}
		}
		codec, fallback := ioshost.ScreenCodec(rt.StateDir, env.Getenv, leaseRes.Kind == string(slot.KindSimulator))
		if ready && fallback != "" {
			warnings = append(warnings, "the picture will be MJPEG ("+fallback+"); run `device-slot lend setup --ios` for H.264")
		}
		return nil, screenServeInfo{
			Serial:         leaseRes.Serial,
			Slot:           leaseRes.Serial,
			Platform:       string(slot.PlatformIOS),
			Rights:         rights,
			Codec:          codec,
			Fallback:       fallback,
			DeviceName:     devName,
			WDAEligibility: string(elig),
			WDAReady:       &ready,
			DryRun:         true,
			Changed:        false,
		}, warnings, nil
	}

	if err := ctx.Err(); err != nil {
		releaseLease(false)
		return nil, screenServeInfo{}, nil, err
	}

	target := ios.Target{
		IsSimulator: leaseRes.Kind == string(slot.KindSimulator),
		UDID:        leaseRes.Serial,
		DeviceSet:   leaseRes.DeviceSet,
	}
	if !target.IsSimulator {
		target.CoreDeviceID = leaseRes.Serial
		if leaseRes.UDID != "" {
			target.UDID = leaseRes.UDID
		}
	}
	if target.IsSimulator && target.DeviceSet == "" {
		devSet, derr := ios.ResolveDeviceSet("", env.Getenv, env.Home, env.Cwd)
		if derr != nil {
			releaseLease(false)
			return nil, screenServeInfo{}, nil, derr
		}
		target.DeviceSet = devSet
	}

	var expiresAt time.Time
	if leaseRes.ExpiresEpoch > 0 {
		expiresAt = time.Unix(leaseRes.ExpiresEpoch, 0).UTC()
	}

	iosScreen, err := ioshost.StartLocalScreen(ctx, ioshost.LocalScreenConfig{
		Target:     target,
		StateDir:   rt.StateDir,
		LeaseID:    leaseRes.LeaseID,
		Fence:      leaseRes.Fence,
		Rights:     rights,
		Asked:      ask,
		DeviceName: devName,
		ExpiresAt:  expiresAt,
		WDA:        wdaCfg,
		Getenv:     env.Getenv,
		Environ:    env.Environ(),
		PIDAlive:   mgr.Proc.Alive,
		Now:        env.Now,
	})
	if err != nil {
		preserve := false
		if envelope.As(err).Code == envelope.CodeCleanupPending {
			if markErr := mgr.MarkCleanupPendingForLease(context.Background(), rt.StateDir, leaseRes.Serial, leaseRes.LeaseID, leaseRes.Fence, envelope.As(err).Message); markErr != nil {
				preserve = true
			}
		}
		releaseLease(preserve)
		return nil, screenServeInfo{}, nil, enrichScreenCleanupDiagHint(err, rt.StateDir, leaseRes.Serial)
	}

	parkIfUnconfirmed := func(cleanErr error) bool {
		if (cleanErr != nil && envelope.As(cleanErr).Code == envelope.CodeCleanupPending) || iosScreen.CleanupPending() {
			detail := store.WDACleanupDetailPrefix + "WDA runner teardown unconfirmed"
			if cleanErr != nil {
				msg := envelope.As(cleanErr).Message
				if strings.HasPrefix(msg, store.WDACleanupDetailPrefix) {
					detail = msg
				} else if msg != "" {
					detail = store.WDACleanupDetailPrefix + msg
				}
			}
			return mgr.MarkCleanupPendingForLease(context.Background(), rt.StateDir, leaseRes.Serial, leaseRes.LeaseID, leaseRes.Fence, detail) != nil
		}
		return false
	}

	if err := ctx.Err(); err != nil {
		cleanErr := iosScreen.Close(envelope.CodeLeaseExpired)
		releaseLease(parkIfUnconfirmed(cleanErr))
		return nil, screenServeInfo{}, nil, err
	}

	ctlSrv, err := adbadapter.StartControlServer(rt.StateDir, leaseRes.LeaseID, leaseRes.Fence, func(reason envelope.Code) error {
		return iosScreen.Revoke(reason)
	})
	if err != nil {
		cleanErr := iosScreen.Close(envelope.CodeLeaseExpired)
		releaseLease(parkIfUnconfirmed(cleanErr))
		return nil, screenServeInfo{}, nil, err
	}

	hello := iosScreen.Info()
	info := screenServeInfo{
		Serial:     leaseRes.Serial,
		Slot:       leaseRes.Serial,
		Platform:   string(slot.PlatformIOS),
		LeaseID:    leaseRes.LeaseID,
		Fence:      leaseRes.Fence,
		Socket:     iosScreen.SocketPath(),
		Rights:     rights,
		Codec:      hello.Codec,
		Fallback:   hello.Fallback,
		Epoch:      hello.Epoch,
		Width:      hello.Width,
		Height:     hello.Height,
		DeviceName: hello.DeviceName,
		Changed:    true,
	}
	return &localScreenSession{
		mgr:       mgr,
		rt:        rt,
		leaseRes:  leaseRes,
		owner:     owner,
		rights:    rights,
		iosScreen: iosScreen,
		ctlSrv:    ctlSrv,
	}, info, nil, nil
}

func runScreenServe(env *registry.Env, in registry.Input) (registry.Result, error) {
	path := []string{"screen", "serve"}
	withUI, noOpen, detach := in.Bool("ui"), in.Bool("no-open"), in.Bool("detach")
	if noOpen && !withUI {
		return registry.Result{}, registry.UsageFor(env.Program, path, "--no-open requires --ui")
	}
	svc := servicesOf(env)
	if detach && svc.detach == nil && !in.Bool("dry-run") {
		// Launcher: the worker is `screen serve` itself (BindPID = the
		// worker). Readiness is local, so the bound is the slot wait plus
		// the detach startup bound; --wait is never truncated.
		raw, publish, err := spawnDetached(env, env.Args, nil, in.Duration("wait")+detachStartupBound)
		if err != nil {
			return registry.Result{}, err
		}
		var info screenServeInfo
		if err := json.Unmarshal(raw, &info); err != nil || info.LeaseID == "" || info.Socket == "" {
			publish(false)
			return registry.Result{}, envelope.New(envelope.CodeInternal, "detached screen serve returned malformed output")
		}
		return registry.Result{Data: info, Published: publish}, nil
	}

	runCtx, sigExit, stopSig := signalContext()
	defer stopSig()

	ls, info, warnings, err := startLocalScreenSession(runCtx, env, in, path)
	if err != nil {
		if code, interrupted := sigExit(); interrupted {
			return registry.Result{RawExit: &code}, nil
		}
		return registry.Result{}, err
	}
	if info.DryRun {
		return registry.Result{Data: info, Warnings: warnings}, nil
	}
	defer ls.close(envelope.CodeLeaseExpired)

	if withUI {
		ui, err := startLocalScreenUI(runCtx, env, ls, noOpen)
		if err != nil {
			return registry.Result{}, err
		}
		defer ui.srv.Close()
		info.ScreenUIOpened = &ui.opened
		info.ScreenUIURL = ui.url
		warnings = append(warnings, ui.warnings...)
	}
	if code, interrupted := sigExit(); interrupted {
		return registry.Result{RawExit: &code}, nil
	}
	if withUI || detach {
		info.Owner = ls.owner
		info.ExpiresAt = time.Unix(ls.leaseRes.ExpiresEpoch, 0).UTC().Format(time.RFC3339)
	}
	if detach {
		info.StopArgv = []string{env.Program, "release", ls.leaseRes.Serial, "--owner", ls.owner,
			"--lease", ls.leaseRes.LeaseID, "--fence", strconv.FormatUint(ls.leaseRes.Fence, 10)}
		if err := svc.detach.ready(info); err != nil {
			// The launcher never printed the envelope: roll back the lease
			// (the deferred close keeps the fence).
			exitCode := 1
			return registry.Result{RawExit: &exitCode}, nil
		}
	} else {
		meta := envelope.MetaFor("screen.serve", env.Now(), true)
		meta.TraceID = env.TraceID
		envelope.Write(env.Streams, env.Format, envelope.Response{Data: info, Meta: meta, Warnings: warnings}, textScreenServe)
	}

	exitCode := 0
	select {
	case <-runCtx.Done():
		if code, ok := sigExit(); ok {
			exitCode = code
		}
	case <-ls.sessDone():
	case <-ls.bridgeDone():
	}

	ls.close(envelope.CodeLeaseExpired)
	return registry.Result{RawExit: &exitCode}, nil
}

func textScreenServe(d any) string {
	info := d.(screenServeInfo)
	if info.DryRun {
		if info.Platform == string(slot.PlatformIOS) {
			return fmt.Sprintf("dry-run screen serve serial=%s platform=ios codec=%s rights=%s wda=%s", info.Serial, info.Codec, info.Rights, info.WDAEligibility)
		}
		return fmt.Sprintf("dry-run screen serve serial=%s rights=%s max=%dx%dfps@%d", info.Serial, info.Rights, info.MaxSize, info.MaxFPS, info.VideoBitRate)
	}
	line := fmt.Sprintf("screen serving serial=%s lease=%s socket=%s rights=%s %dx%d", info.Serial, info.LeaseID, info.Socket, info.Rights, info.Width, info.Height)
	if info.ScreenUIURL != "" {
		line += "\nscreen ui: open " + info.ScreenUIURL
	} else if info.ScreenUIOpened != nil && *info.ScreenUIOpened {
		line += "\nscreen ui opened in the default browser"
	}
	if len(info.StopArgv) > 0 {
		line += "\nstop: " + strings.Join(info.StopArgv, " ")
	}
	return line
}

func upstreamDialerFor(env *registry.Env, rt slot.RuntimeEnv) (adbbridge.UpstreamDialer, error) {
	if svc := servicesOf(env); svc.upstreamDialer != nil {
		return svc.upstreamDialer, nil
	}
	adbPort, err := adb.Port(rt.Getenv)
	if err != nil {
		return nil, err
	}
	return adbbridge.DefaultUpstreamDialer(adbPort), nil
}

func resolveScreenSocket(env *registry.Env, in registry.Input, verbPath []string) (string, error) {
	if sock := in.Str("socket"); sock != "" {
		if !filepath.IsAbs(sock) && env.Cwd != "" {
			sock = filepath.Join(env.Cwd, sock)
		}
		return filepath.Clean(sock), nil
	}
	serial := in.Str("serial")
	if s2 := in.Str("slot"); s2 != "" {
		if serial != "" {
			return "", registry.UsageFor(env.Program, verbPath, "choose at most one of --serial and --slot")
		}
		serial = s2
	}
	leaseID := in.Str("lease")

	if serial == "" && leaseID == "" {
		if envSock := strings.TrimSpace(env.Getenv("DEVICE_SLOT_SCREEN_SOCKET")); envSock != "" {
			if why := sanitize.Check(sanitize.Path, envSock); why != "" {
				return "", envelope.New(envelope.CodeInvalidInput, "DEVICE_SLOT_SCREEN_SOCKET %s", why)
			}
			if !filepath.IsAbs(envSock) && env.Cwd != "" {
				envSock = filepath.Join(env.Cwd, envSock)
			}
			return filepath.Clean(envSock), nil
		}
	}

	stateDir, err := StateDir(env.Getenv, env.Home)
	if err != nil {
		return "", err
	}

	if leaseID == "" && serial != "" {
		rec, ok, rerr := store.ReadLeaseRaw(stateDir, serial)
		if rerr != nil {
			return "", rerr
		}
		if !ok || rec.LeaseID == "" {
			return "", envelope.New(envelope.CodeNotFound, "no active lease found for serial %q", serial).
				WithHint("start one with `device-slot screen serve --serial " + serial + "`")
		}
		leaseID = rec.LeaseID
	}

	if leaseID == "" {
		const k = "DEVICE_SLOT_LEASE"
		if v := strings.TrimSpace(env.Getenv(k)); v != "" {
			if why := sanitize.Check(sanitize.ID, v); why != "" {
				return "", envelope.New(envelope.CodeInvalidInput, "%s %s", k, why)
			}
			leaseID = v
		}
	}

	if leaseID != "" {
		return filepath.Join(store.LeaseSocketDir(stateDir, leaseID), "screen.sock"), nil
	}

	return "", envelope.New(
		envelope.CodeNotFound,
		"no screen socket specified; pass --socket, --serial/--slot, --lease, or set DEVICE_SLOT_SCREEN_SOCKET / DEVICE_SLOT_LEASE",
	).WithHint("start a local screen session with `device-slot screen serve --serial <serial>`")
}

func parseCoordArg(name, raw string) (int32, error) {
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 32)
	if err != nil || v < 0 || v > screen.ScrcpyMaxDimension {
		return 0, envelope.New(envelope.CodeInvalidInput, "coordinate %s=%q must be an integer in 0..%d", name, raw, screen.ScrcpyMaxDimension)
	}
	return int32(v), nil
}

type screenInputResult struct {
	Op      string `json:"op"`
	Socket  string `json:"socket,omitempty"`
	Epoch   uint32 `json:"epoch,omitempty"`
	X       int32  `json:"x,omitempty"`
	Y       int32  `json:"y,omitempty"`
	X1      int32  `json:"x1,omitempty"`
	Y1      int32  `json:"y1,omitempty"`
	X2      int32  `json:"x2,omitempty"`
	Y2      int32  `json:"y2,omitempty"`
	Ms      int    `json:"ms,omitempty"`
	Steps   int    `json:"steps,omitempty"`
	Key     string `json:"key,omitempty"`
	Keycode int32  `json:"keycode,omitempty"`
	Length  int    `json:"length,omitempty"`
	DownID  uint64 `json:"down_id,omitempty"`
	UpID    uint64 `json:"up_id,omitempty"`
	LastID  uint64 `json:"last_id,omitempty"`
	Acked   bool   `json:"acked"`
	DryRun  bool   `json:"dry_run,omitempty"`
}

func textScreenInput(d any) string {
	r := d.(screenInputResult)
	if r.DryRun {
		return fmt.Sprintf("dry-run screen %s socket=%s", r.Op, r.Socket)
	}
	return fmt.Sprintf("screen %s acked epoch=%d id=%d", r.Op, r.Epoch, r.LastID)
}

//go:noinline
func touchInput(id uint64, h screen.HelloMessage, action string, x, y int32, pressure float32) screen.InputMessage {
	return screen.InputMessage{
		ID:        id,
		Epoch:     h.Epoch,
		Op:        "touch",
		Action:    action,
		PointerID: 1,
		X:         x,
		Y:         y,
		Width:     uint16(h.Width),
		Height:    uint16(h.Height),
		Pressure:  pressure,
	}
}

func runScreenTap(env *registry.Env, in registry.Input) (registry.Result, error) {
	x, err := parseCoordArg("x", in.Arg("x"))
	if err != nil {
		return registry.Result{}, err
	}
	y, err := parseCoordArg("y", in.Arg("y"))
	if err != nil {
		return registry.Result{}, err
	}
	holdMs := 30
	if in.Given("hold-ms") {
		holdMs = in.Int("hold-ms")
	}
	sockPath, err := resolveScreenSocket(env, in, []string{"screen", "tap"})
	if err != nil {
		return registry.Result{}, err
	}
	if in.Bool("dry-run") {
		return ok(screenInputResult{Op: "tap", Socket: sockPath, X: x, Y: y, Ms: holdMs, DryRun: true})
	}
	return withScreenClient(sockPath, 15*time.Second, func(ctx context.Context, cl *screen.Client) (registry.Result, error) {
		h := cl.Hello()
		ackDown, err := cl.SendInput(ctx, touchInput(1, h, "down", x, y, 1.0))
		if err != nil {
			return registry.Result{}, err
		}
		if holdMs > 0 {
			select {
			case <-time.After(time.Duration(holdMs) * time.Millisecond):
			case <-ctx.Done():
				return registry.Result{}, envelope.New(envelope.CodeInternal, "tap cancelled")
			}
		}
		ackUp, err := cl.SendInput(ctx, touchInput(2, h, "up", x, y, 0))
		if err != nil {
			return registry.Result{}, err
		}
		return ok(screenInputResult{Op: "tap", Socket: sockPath, Epoch: h.Epoch, X: x, Y: y, Ms: holdMs, DownID: ackDown.ID, UpID: ackUp.ID, LastID: ackUp.ID, Acked: true})
	})
}

func runScreenSwipe(env *registry.Env, in registry.Input) (registry.Result, error) {
	x1, err := parseCoordArg("x1", in.Arg("x1"))
	if err != nil {
		return registry.Result{}, err
	}
	y1, err := parseCoordArg("y1", in.Arg("y1"))
	if err != nil {
		return registry.Result{}, err
	}
	x2, err := parseCoordArg("x2", in.Arg("x2"))
	if err != nil {
		return registry.Result{}, err
	}
	y2, err := parseCoordArg("y2", in.Arg("y2"))
	if err != nil {
		return registry.Result{}, err
	}
	ms, steps := 300, 10
	if in.Given("ms") {
		ms = in.Int("ms")
	}
	if in.Given("steps") {
		steps = in.Int("steps")
	}
	sockPath, err := resolveScreenSocket(env, in, []string{"screen", "swipe"})
	if err != nil {
		return registry.Result{}, err
	}
	if in.Bool("dry-run") {
		return ok(screenInputResult{Op: "swipe", Socket: sockPath, X1: x1, Y1: y1, X2: x2, Y2: y2, Ms: ms, Steps: steps, DryRun: true})
	}
	return withScreenClient(sockPath, time.Duration(ms)*time.Millisecond+15*time.Second, func(ctx context.Context, cl *screen.Client) (registry.Result, error) {
		h := cl.Hello()
		var id uint64 = 1
		if _, err := cl.SendInput(ctx, touchInput(id, h, "down", x1, y1, 1.0)); err != nil {
			return registry.Result{}, err
		}
		stepDur := time.Duration(ms) * time.Millisecond / time.Duration(steps)
		for i := 1; i <= steps; i++ {
			if stepDur > 0 {
				select {
				case <-time.After(stepDur):
				case <-ctx.Done():
					return registry.Result{}, envelope.New(envelope.CodeInternal, "swipe cancelled")
				}
			}
			frac := float64(i) / float64(steps)
			cx := int32(math.Round(float64(x1) + frac*float64(x2-x1)))
			cy := int32(math.Round(float64(y1) + frac*float64(y2-y1)))
			id++
			if _, err := cl.SendInput(ctx, touchInput(id, h, "move", cx, cy, 1.0)); err != nil {
				return registry.Result{}, err
			}
		}
		id++
		ackUp, err := cl.SendInput(ctx, touchInput(id, h, "up", x2, y2, 0))
		if err != nil {
			return registry.Result{}, err
		}
		return ok(screenInputResult{Op: "swipe", Socket: sockPath, Epoch: h.Epoch, X1: x1, Y1: y1, X2: x2, Y2: y2, Ms: ms, Steps: steps, DownID: 1, UpID: ackUp.ID, LastID: ackUp.ID, Acked: true})
	})
}

func withScreenClient(sockPath string, timeout time.Duration, fn func(context.Context, *screen.Client) (registry.Result, error)) (registry.Result, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cl, err := screen.Dial(ctx, sockPath)
	if err != nil {
		return registry.Result{}, err
	}
	defer cl.Close()
	return fn(ctx, cl)
}

func runScreenKey(env *registry.Env, in registry.Input) (registry.Result, error) {
	rawKey := in.Arg("code")
	kc, err := screen.ParseKeycode(rawKey)
	if err != nil {
		return registry.Result{}, err
	}
	metaState := int32(in.Int("meta"))
	sockPath, err := resolveScreenSocket(env, in, []string{"screen", "key"})
	if err != nil {
		return registry.Result{}, err
	}
	if in.Bool("dry-run") {
		return ok(screenInputResult{Op: "key", Socket: sockPath, Key: rawKey, Keycode: kc, DryRun: true})
	}
	return withScreenClient(sockPath, 15*time.Second, func(ctx context.Context, cl *screen.Client) (registry.Result, error) {
		h := cl.Hello()
		ackDown, err := cl.SendInput(ctx, screen.InputMessage{ID: 1, Epoch: h.Epoch, Op: "key", Action: "down", Keycode: kc, MetaState: metaState})
		if err != nil {
			return registry.Result{}, err
		}
		ackUp, err := cl.SendInput(ctx, screen.InputMessage{ID: 2, Epoch: h.Epoch, Op: "key", Action: "up", Keycode: kc, MetaState: metaState})
		if err != nil {
			return registry.Result{}, err
		}
		return ok(screenInputResult{Op: "key", Socket: sockPath, Epoch: h.Epoch, Key: rawKey, Keycode: kc, DownID: ackDown.ID, UpID: ackUp.ID, LastID: ackUp.ID, Acked: true})
	})
}

func runScreenText(env *registry.Env, in registry.Input) (registry.Result, error) {
	txt := in.Arg("text")
	if len(txt) == 0 || len(txt) > screen.ScrcpyMaxTextBytes {
		return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "text length must be 1..%d bytes", screen.ScrcpyMaxTextBytes)
	}
	sockPath, err := resolveScreenSocket(env, in, []string{"screen", "text"})
	if err != nil {
		return registry.Result{}, err
	}
	if in.Bool("dry-run") {
		return ok(screenInputResult{Op: "text", Socket: sockPath, Length: len(txt), DryRun: true})
	}
	return withScreenClient(sockPath, 15*time.Second, func(ctx context.Context, cl *screen.Client) (registry.Result, error) {
		h := cl.Hello()
		ack, err := cl.SendInput(ctx, screen.InputMessage{ID: 1, Epoch: h.Epoch, Op: "text", Text: txt})
		if err != nil {
			return registry.Result{}, err
		}
		return ok(screenInputResult{Op: "text", Socket: sockPath, Epoch: h.Epoch, Length: len(txt), LastID: ack.ID, Acked: true})
	})
}

type screenShotResult struct {
	Path         string `json:"path"`
	Format       string `json:"format"`
	Bytes        int    `json:"bytes,omitempty"`
	Epoch        uint32 `json:"epoch,omitempty"`
	Seq          uint64 `json:"seq,omitempty"`
	CaptureAgeMs uint32 `json:"capture_age_ms"`
	Width        uint32 `json:"width,omitempty"`
	Height       uint32 `json:"height,omitempty"`
	// Effective display pixel dimensions oriented to match Width x Height
	// (Android `wm size` Override/Physical size; iOS simulator main display
	// pixels; omitted when unknown).
	DeviceWidth  uint32 `json:"device_width,omitempty"`
	DeviceHeight uint32 `json:"device_height,omitempty"`
	Fresh        bool   `json:"fresh"`
	LastObserved bool   `json:"last_observed"`
	Socket       string `json:"socket,omitempty"`
	DryRun       bool   `json:"dry_run,omitempty"`
}

func textScreenShot(d any) string {
	r := d.(screenShotResult)
	if r.DryRun {
		return fmt.Sprintf("dry-run screen shot out=%s format=%s fresh=%v socket=%s", r.Path, r.Format, r.Fresh, r.Socket)
	}
	dims := fmt.Sprintf("%dx%d", r.Width, r.Height)
	if r.DeviceWidth > 0 && r.DeviceHeight > 0 {
		dims += fmt.Sprintf(", device %dx%d", r.DeviceWidth, r.DeviceHeight)
	}
	return fmt.Sprintf("saved %s (%s, %d bytes, %s, epoch=%d, seq=%d, age=%dms)", r.Path, r.Format, r.Bytes, dims, r.Epoch, r.Seq, r.CaptureAgeMs)
}

func runScreenShot(env *registry.Env, in registry.Input) (registry.Result, error) {
	outPath := in.Str("out")
	if outPath == "" {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"screen", "shot"}, "--out / -o <file> is required")
	}
	if !filepath.IsAbs(outPath) && env.Cwd != "" {
		outPath = filepath.Join(env.Cwd, outPath)
	}
	outPath = filepath.Clean(outPath)

	format := in.Str("format")
	if format == "" {
		format = "png"
	}
	if format != "png" && format != "jpeg" && format != "h264" {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"screen", "shot"}, "--format must be png, jpeg, or h264, got %q", format)
	}
	fresh := in.Bool("fresh")
	sockPath, err := resolveScreenSocket(env, in, []string{"screen", "shot"})
	if err != nil {
		return registry.Result{}, err
	}
	if in.Bool("dry-run") {
		return ok(screenShotResult{
			Path:         outPath,
			Format:       format,
			Fresh:        fresh,
			LastObserved: true,
			Socket:       sockPath,
			DryRun:       true,
		})
	}

	return withScreenClient(sockPath, 20*time.Second, func(ctx context.Context, cl *screen.Client) (registry.Result, error) {
		shot, err := cl.Shot(ctx, fresh)
		if err != nil {
			return registry.Result{}, err
		}
		var payload []byte
		switch shot.Codec {
		case screen.CodecMJPEG:
			switch format {
			case "png":
				payload, err = decodeJPEGToPNG(shot.AnnexB)
				if err != nil {
					return registry.Result{}, err
				}
			case "jpeg":
				if len(shot.AnnexB) < 4 || shot.AnnexB[0] != 0xFF || shot.AnnexB[1] != 0xD8 {
					return registry.Result{}, envelope.New(envelope.CodeInternal, "MJPEG snapshot frame is not a valid JPEG")
				}
				payload = shot.AnnexB
			default:
				return registry.Result{}, envelope.New(envelope.CodeCapabilityUnsupported, "cannot export --format %s from an MJPEG screen session; use --format png or --format jpeg", format)
			}
		default: // h264
			switch format {
			case "h264":
				payload = shot.AnnexB
			case "png":
				payload, err = execrun.DecodeH264ToPNG(ctx, env.Getenv("PATH"), env.Cwd, shot.AnnexB)
				if err != nil {
					return registry.Result{}, err
				}
			default:
				return registry.Result{}, envelope.New(envelope.CodeCapabilityUnsupported, "cannot export --format %s from an H.264 screen session; use --format png or --format h264", format)
			}
		}
		if err := writeFileAtomic(outPath, payload, 0o644); err != nil {
			return registry.Result{}, envelope.New(envelope.CodeInternal, "write snapshot %s: %v", outPath, err)
		}
		return ok(screenShotResult{
			Path:         outPath,
			Format:       format,
			Bytes:        len(payload),
			Epoch:        shot.Epoch,
			Seq:          shot.Seq,
			CaptureAgeMs: shot.CaptureAgeMs,
			Width:        shot.Width,
			Height:       shot.Height,
			DeviceWidth:  shot.DeviceWidth,
			DeviceHeight: shot.DeviceHeight,
			Fresh:        fresh,
			LastObserved: true,
			Socket:       sockPath,
		})
	})
}

type screenWatchResult struct {
	Output  string `json:"output"`
	Format  string `json:"format"`
	Frames  int    `json:"frames"`
	Bytes   int64  `json:"bytes"`
	Epoch   uint32 `json:"epoch,omitempty"`
	Width   uint32 `json:"width,omitempty"`
	Height  uint32 `json:"height,omitempty"`
	LastSeq uint64 `json:"last_seq,omitempty"`
	Socket  string `json:"socket,omitempty"`
	DryRun  bool   `json:"dry_run,omitempty"`
}

func textScreenWatch(d any) string {
	r := d.(screenWatchResult)
	if r.DryRun {
		return fmt.Sprintf("dry-run screen watch out=%s format=%s socket=%s", r.Output, r.Format, r.Socket)
	}
	return fmt.Sprintf("watched %d frames (%d bytes, %dx%d, epoch=%d) to %s", r.Frames, r.Bytes, r.Width, r.Height, r.Epoch, r.Output)
}

func runScreenWatch(env *registry.Env, in registry.Input) (registry.Result, error) {
	outPath := in.Str("out")
	format := in.Str("format")
	if format == "" {
		format = "wire"
	}
	if format != "wire" && format != "h264" {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"screen", "watch"}, "--format must be wire or h264, got %q", format)
	}
	maxFrames := in.Int("frames")
	dur := in.Duration("duration")

	sockPath, err := resolveScreenSocket(env, in, []string{"screen", "watch"})
	if err != nil {
		return registry.Result{}, err
	}
	if outPath != "" && !filepath.IsAbs(outPath) && env.Cwd != "" {
		outPath = filepath.Join(env.Cwd, outPath)
	}
	if outPath != "" {
		outPath = filepath.Clean(outPath)
	}

	if in.Bool("dry-run") {
		target := outPath
		if target == "" {
			target = "stdout"
		}
		return ok(screenWatchResult{
			Output: target,
			Format: format,
			Socket: sockPath,
			DryRun: true,
		})
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if dur > 0 {
		ctx, cancel = context.WithTimeout(ctx, dur)
		defer cancel()
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, unix.SIGINT, unix.SIGTERM)
	defer signal.Stop(sigCh)
	go func() {
		select {
		case <-sigCh:
			cancel()
		case <-ctx.Done():
		}
	}()

	cl, err := screen.Dial(ctx, sockPath)
	if err != nil {
		return registry.Result{}, err
	}
	defer cl.Close()

	rawH264 := format == "h264"
	if rawH264 && cl.Hello().Codec == screen.CodecMJPEG {
		return registry.Result{}, envelope.New(envelope.CodeCapabilityUnsupported, "cannot stream --format h264 from an MJPEG screen session; use --format wire")
	}
	if outPath == "" {
		// Stream directly to stdout without envelope wrapper; if a mid-stream
		// failure occurs after binary bytes were written to stdout, report the
		// diagnostic on stderr and exit non-zero rather than appending JSON to
		// the binary stream.
		stats, werr := cl.Watch(ctx, env.Streams.Out, rawH264, maxFrames)
		if werr != nil {
			if stats.Bytes > 0 || !rawH264 {
				ae := envelope.As(werr)
				if env.Streams.Err != nil {
					_, _ = fmt.Fprintf(env.Streams.Err, "error [%s]: %s\n", ae.Code, ae.Message)
				}
				code := ae.ExitStatus()
				return registry.Result{RawExit: &code}, nil
			}
			return registry.Result{}, werr
		}
		code := 0
		return registry.Result{RawExit: &code}, nil
	}

	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return registry.Result{}, envelope.New(envelope.CodeInternal, "create output dir for %s: %v", outPath, err)
	}
	f, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return registry.Result{}, envelope.New(envelope.CodeInternal, "open watch output %s: %v", outPath, err)
	}
	stats, werr := cl.Watch(ctx, f, rawH264, maxFrames)
	cerr := f.Close()
	if werr != nil {
		return registry.Result{}, werr
	}
	if cerr != nil {
		return registry.Result{}, envelope.New(envelope.CodeInternal, "close watch output %s: %v", outPath, cerr)
	}
	return ok(screenWatchResult{
		Output:  outPath,
		Format:  format,
		Frames:  stats.Frames,
		Bytes:   stats.Bytes,
		Epoch:   stats.Epoch,
		Width:   stats.Width,
		Height:  stats.Height,
		LastSeq: stats.LastSeq,
		Socket:  sockPath,
	})
}

// decodeJPEGToPNG decodes a single JPEG frame into PNG bytes in pure Go
// (zero ffmpeg, zero CGO; v1.0.0 spec §6).
func decodeJPEGToPNG(jpegBytes []byte) ([]byte, error) {
	img, err := jpeg.Decode(bytes.NewReader(jpegBytes))
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "decode MJPEG frame: %v", err)
	}
	var out bytes.Buffer
	if err := png.Encode(&out, turnedUpright(img, wda.JPEGOrientation(jpegBytes))); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "encode PNG snapshot: %v", err)
	}
	return out.Bytes(), nil
}

// turnedUpright shows a picture as its EXIF orientation says, 1 to 8. PNG readers
// do not look for one.
func turnedUpright(img image.Image, orientation int) image.Image {
	if orientation == 1 {
		return img
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if orientation > 4 {
		w, h = h, w
	}
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			// Where the picture has what is shown at x, y.
			sx, sy := x, y
			if orientation > 4 {
				sx, sy = y, x
			}
			switch orientation {
			case 2, 3, 7, 8:
				sx = b.Dx() - 1 - sx
			}
			switch orientation {
			case 3, 4, 6, 7:
				sy = b.Dy() - 1 - sy
			}
			out.Set(x, y, img.At(b.Min.X+sx, b.Min.Y+sy))
		}
	}
	return out
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".ds-shot-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
