package cli

import (
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/execrun"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/slot"
	"github.com/loaful/device-slot/internal/store"
)

func screenGroup() registry.Group {
	return registry.Group{
		Name:    "screen",
		Summary: "stream Android screen video and inject typed input over a leased screen session",
	}
}

func screenClientTargetFlags() []registry.Flag {
	return []registry.Flag{
		{Name: "socket", Kind: registry.FlagString, Input: sanitize.Path, Help: "explicit AF_UNIX screen.sock path (or set DEVICE_SLOT_SCREEN_SOCKET)"},
		{Name: "serial", Kind: registry.FlagString, Input: sanitize.ID, Help: "resolve screen.sock from the active local lease for this Android serial"},
		{Name: "slot", Kind: registry.FlagString, Input: sanitize.ID, Help: "alias for --serial"},
		{Name: "lease", Kind: registry.FlagString, Input: sanitize.ID, Help: "resolve screen.sock from an explicit lease id (or DEVICE_SLOT_LEASE / ADB_SLOT_LEASE)"},
		{Name: "dry-run", Kind: registry.FlagBool, Help: "validate arguments and target socket resolution without sending input or reading video"},
	}
}

func screenVerbs(program string) []*registry.Verb {
	return []*registry.Verb{
		{
			Path:       []string{"screen", "serve"},
			Summary:    "acquire a local Android lease, start the pinned scrcpy-server v5.0.1 session, and serve screen.sock",
			Mutating:   true,
			Idempotent: false,
			Flags: []registry.Flag{
				{Name: "phone", Kind: registry.FlagBool, Help: "select an Android phone role slot"},
				{Name: "fold", Kind: registry.FlagBool, Help: "select an Android foldable/resizable role slot"},
				{Name: "emulator", Kind: registry.FlagBool, Help: "select an Android emulator slot"},
				{Name: "physical", Kind: registry.FlagBool, Help: "select a physical USB Android device slot"},
				{Name: "serial", Kind: registry.FlagString, Input: sanitize.ID, Help: "select an explicit Android slot serial"},
				{Name: "slot", Kind: registry.FlagString, Input: sanitize.ID, Help: "alias for --serial"},
				{Name: "owner", Kind: registry.FlagString, Input: sanitize.ID, Help: "explicit lease owner/principal identifier"},
				{Name: "ttl", Kind: registry.FlagDuration, Default: "30m", MinDur: slot.MinTTL, MaxDur: slot.MaxTTL, Help: "lease time-to-live (1s..4h)"},
				{Name: "wait", Kind: registry.FlagDuration, Default: "0s", MinDur: 0, MaxDur: slot.MaxWait, Help: "bounded wait for a free slot (0s..10m)"},
				{Name: "rights", Kind: registry.FlagString, Input: sanitize.Name, Default: string(screen.RightsInteract), Help: "screen session rights: view, interact (default), or debug"},
				{Name: "max-size", Kind: registry.FlagInt, Min: 1, Max: 1920, Help: "optional video max dimension (clamped <= 1920)"},
				{Name: "max-fps", Kind: registry.FlagInt, Min: 1, Max: 60, Help: "optional video max frame rate (clamped <= 60)"},
				{Name: "bit-rate", Kind: registry.FlagInt, Min: 100000, Max: 8000000, Help: "optional video bit rate in bps (clamped <= 8000000)"},
				{Name: "dry-run", Kind: registry.FlagBool, Help: "preview slot selection and encoder bounds without acquiring a lease or touching the device"},
			},
			Guardrails: []string{
				"Android-only (physical phones and emulators); iOS slots fail closed with capability_unsupported",
				"persists a write-ahead screen journal before any device side effect and verifies embedded scrcpy-server v5.0.1 SHA-256 on push read-back",
				"binds 0600 screen.sock inside a 0500 per-lease directory (zero TCP/UDP/HTTP listeners) and revokes cleanly inside RevokeDataBarrier on exit, expiry, or control revoke",
				"refuses new screen sessions while cleanup_pending or an unreconciled screen journal exists on the slot",
			},
			Examples: []string{
				program + " screen serve --serial emulator-5554",
				program + " screen serve --physical --rights view --max-size 1280 --max-fps 30",
				program + " screen serve --dry-run",
			},
			Run:  runScreenServe,
			Text: textScreenServe,
		},
		{
			Path:       []string{"screen", "tap"},
			Summary:    "inject a touch down+up tap at (x, y) over screen.sock and return after the host control-socket write ack",
			Mutating:   true,
			Idempotent: false,
			Args: []registry.Arg{
				{Name: "x", Kind: sanitize.ID, Required: true, Help: "non-negative horizontal screen coordinate in pixels"},
				{Name: "y", Kind: sanitize.ID, Required: true, Help: "non-negative vertical screen coordinate in pixels"},
			},
			Flags: append([]registry.Flag{
				{Name: "hold-ms", Kind: registry.FlagInt, Default: "30", Min: 0, Max: 10000, Help: "dwell time between down and up in milliseconds (default 30)"},
			}, screenClientTargetFlags()...),
			Guardrails: []string{
				"returns after the host writes the scrcpy control message to the control socket (never spawns adb shell input)",
				"requires interact or debug rights on the screen session; view rights fail with service_not_allowed",
			},
			Examples: []string{
				program + " screen tap 540 1200",
				program + " screen tap 540 1200 --serial emulator-5554",
			},
			Run:  runScreenTap,
			Text: textScreenInput,
		},
		{
			Path:       []string{"screen", "swipe"},
			Summary:    "inject a touch swipe from (x1, y1) to (x2, y2) over screen.sock and return after the host control-socket write ack",
			Mutating:   true,
			Idempotent: false,
			Args: []registry.Arg{
				{Name: "x1", Kind: sanitize.ID, Required: true, Help: "start X coordinate in pixels"},
				{Name: "y1", Kind: sanitize.ID, Required: true, Help: "start Y coordinate in pixels"},
				{Name: "x2", Kind: sanitize.ID, Required: true, Help: "end X coordinate in pixels"},
				{Name: "y2", Kind: sanitize.ID, Required: true, Help: "end Y coordinate in pixels"},
			},
			Flags: append([]registry.Flag{
				{Name: "ms", Kind: registry.FlagInt, Default: "300", Min: 1, Max: 30000, Help: "swipe duration in milliseconds (default 300)"},
				{Name: "steps", Kind: registry.FlagInt, Default: "10", Min: 1, Max: 200, Help: "intermediate move steps (default 10)"},
			}, screenClientTargetFlags()...),
			Guardrails: []string{
				"returns after the host writes the final UP event to the control socket (never spawns adb shell input)",
				"requires interact or debug rights on the screen session",
			},
			Examples: []string{
				program + " screen swipe 540 1800 540 600 --ms 300",
			},
			Run:  runScreenSwipe,
			Text: textScreenInput,
		},
		{
			Path:       []string{"screen", "key"},
			Summary:    "inject an Android keycode down+up over screen.sock and return after the host control-socket write ack",
			Mutating:   true,
			Idempotent: false,
			Args: []registry.Arg{
				{Name: "code", Kind: sanitize.ID, Required: true, Help: "Android integer keycode or symbolic name (e.g. BACK, HOME, ENTER, POWER, DEL, 4)"},
			},
			Flags: append([]registry.Flag{
				{Name: "meta", Kind: registry.FlagInt, Default: "0", Min: 0, Help: "Android KeyEvent metastate bitmask (default 0)"},
			}, screenClientTargetFlags()...),
			Guardrails: []string{
				"returns after the host writes the key events to the control socket",
				"requires interact or debug rights on the screen session",
			},
			Examples: []string{
				program + " screen key BACK",
				program + " screen key 66",
			},
			Run:  runScreenKey,
			Text: textScreenInput,
		},
		{
			Path:       []string{"screen", "text"},
			Summary:    "inject UTF-8 text over screen.sock and return after the host control-socket write ack",
			Mutating:   true,
			Idempotent: false,
			Args: []registry.Arg{
				{Name: "text", Kind: sanitize.SingleLine, Required: true, Help: "UTF-8 text string to inject (1..300 bytes)"},
			},
			Flags: screenClientTargetFlags(),
			Guardrails: []string{
				"returns after the host writes INJECT_TEXT to the control socket (never uses clipboard)",
				"requires interact or debug rights on the screen session",
			},
			Examples: []string{
				program + " screen text 'hello world'",
			},
			Run:  runScreenText,
			Text: textScreenInput,
		},
		{
			Path:       []string{"screen", "shot"},
			Summary:    "capture a screenshot from the cached current-epoch GOP (or --fresh epoch) as PNG or raw H.264",
			Mutating:   true,
			Idempotent: true,
			Flags: append([]registry.Flag{
				{Name: "out", Short: "o", Kind: registry.FlagString, Input: sanitize.Path, Help: "destination output file path (required)"},
				{Name: "format", Kind: registry.FlagString, Input: sanitize.Name, Default: "png", Help: "output format: png (default, via PATH-resolved ffmpeg) or h264 (raw Annex-B fallback)"},
				{Name: "fresh", Kind: registry.FlagBool, Help: "request a fresh encoder epoch via rate-limited RESET_VIDEO before capturing"},
			}, screenClientTargetFlags()...),
			Guardrails: []string{
				"decodes the cached current-epoch config+GOP via fixed-argv PATH-resolved ffmpeg and reports seq and capture_age_ms as the last observed image",
				"returns dependency_missing with a --format h264 hint when ffmpeg is absent from PATH",
				"neither cached nor --fresh proves visibility after a given input; run --fresh after an input ack when post-input state is needed",
			},
			Examples: []string{
				program + " screen shot -o screen.png",
				program + " screen shot -o screen.png --fresh",
				program + " screen shot -o screen.h264 --format h264",
			},
			Run:  runScreenShot,
			Text: textScreenShot,
		},
		{
			Path:       []string{"screen", "watch"},
			Summary:    "stream the framed device-slot-screen/1 wire stream (or raw H.264) to stdout or a file",
			Mutating:   false,
			Idempotent: true,
			Output:     registry.OutputPassthrough,
			Flags: append([]registry.Flag{
				{Name: "out", Short: "o", Kind: registry.FlagString, Input: sanitize.Path, Help: "output file path (omit to write binary stream directly to stdout)"},
				{Name: "format", Kind: registry.FlagString, Input: sanitize.Name, Default: "wire", Help: "stream format: wire (device-slot-screen/1 framed records, default) or h264 (raw Annex-B)"},
				{Name: "frames", Kind: registry.FlagInt, Min: 0, Help: "stop after N video frames (0 = stream until EOF or SIGINT)"},
				{Name: "duration", Kind: registry.FlagDuration, Default: "0s", MinDur: 0, MaxDur: slot.MaxTTL, Help: "optional maximum watch duration (0s = unbounded)"},
			}, screenClientTargetFlags()...),
			Guardrails: []string{
				"writes device-slot-screen/1 length-prefixed records (or raw Annex-B with --format h264) to stdout or --out",
				"returns cumulative video credits at most 4 times per second to stay within relay message budgets",
			},
			Examples: []string{
				program + " screen watch --out capture.dsscreen --frames 60",
				program + " screen watch --format h264 --frames 10 --out clip.h264",
			},
			Run:  runScreenWatch,
			Text: textScreenWatch,
		},
	}
}

type screenServeInfo struct {
	Serial       string        `json:"serial"`
	Slot         string        `json:"slot"`
	LeaseID      string        `json:"lease_id,omitempty"`
	Fence        uint64        `json:"fence,omitempty"`
	Socket       string        `json:"socket,omitempty"`
	Rights       screen.Rights `json:"rights"`
	Codec        string        `json:"codec"`
	Epoch        uint32        `json:"epoch,omitempty"`
	Width        uint32        `json:"width,omitempty"`
	Height       uint32        `json:"height,omitempty"`
	DeviceName   string        `json:"device_name,omitempty"`
	MaxSize      int           `json:"max_size"`
	MaxFPS       int           `json:"max_fps"`
	VideoBitRate int           `json:"video_bit_rate"`
	DryRun       bool          `json:"dry_run,omitempty"`
	Changed      bool          `json:"changed"`
}

func runScreenServe(env *registry.Env, in registry.Input) (registry.Result, error) {
	sel, err := parseSlotSelectors(env, []string{"screen", "serve"}, in)
	if err != nil {
		return registry.Result{}, err
	}
	sel.platform = slot.PlatformAndroid

	rights := screen.Rights(in.Str("rights"))
	if !screen.ValidRights(rights) {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"screen", "serve"}, "--rights must be view, interact, or debug; got %q", rights)
	}
	enc, err := screen.ResolveEncoderOptions(screen.PathDirect, screen.EncoderOptions{
		MaxSize:      in.Int("max-size"),
		MaxFPS:       in.Int("max-fps"),
		VideoBitRate: in.Int("bit-rate"),
	})
	if err != nil {
		return registry.Result{}, err
	}

	mgr, rt, err := managerFor(env)
	if err != nil {
		return registry.Result{}, err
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

	leaseRes, err := mgr.Acquire(context.Background(), rt, slot.AcquireOptions{
		Platform:     slot.PlatformAndroid,
		Role:         sel.role,
		Kind:         sel.kind,
		Serial:       sel.serial,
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
		return registry.Result{}, err
	}
	if leaseRes.Platform != "" && leaseRes.Platform != string(slot.PlatformAndroid) {
		if !dryRun {
			_ = mgr.ReleaseGeneration(context.Background(), rt.StateDir, leaseRes.Serial, leaseRes.LeaseID, leaseRes.Fence)
		}
		return registry.Result{}, envelope.New(envelope.CodeCapabilityUnsupported, "screen serve requires an Android slot, got %q", leaseRes.Platform)
	}

	if dryRun {
		return ok(screenServeInfo{
			Serial:       leaseRes.Serial,
			Slot:         leaseRes.Serial,
			Rights:       rights,
			Codec:        "h264",
			MaxSize:      enc.MaxSize,
			MaxFPS:       enc.MaxFPS,
			VideoBitRate: enc.VideoBitRate,
			DryRun:       true,
			Changed:      false,
		})
	}

	releaseLease := func(preserve bool) {
		if !preserve {
			_ = mgr.ReleaseGeneration(context.Background(), rt.StateDir, leaseRes.Serial, leaseRes.LeaseID, leaseRes.Fence)
		}
	}

	dialer, err := upstreamDialerFor(env, rt)
	if err != nil {
		releaseLease(false)
		return registry.Result{}, err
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
		return registry.Result{}, err
	}

	sess, err := screen.StartSession(context.Background(), screen.SessionConfig{
		Bridge:   bridge,
		StateDir: rt.StateDir,
		Rights:   rights,
		Path:     screen.PathDirect,
		Encoder:  enc,
		Now:      env.Now,
	})
	if err != nil {
		_ = bridge.Revoke(envelope.CodeLeaseExpired)
		preserve := envelope.As(err).Code == envelope.CodeCleanupPending || bridge.CleanupPending()
		releaseLease(preserve)
		return registry.Result{}, err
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
		return registry.Result{}, err
	}

	ctlSrv, err := adbadapter.StartControlServer(rt.StateDir, leaseRes.LeaseID, leaseRes.Fence, func(reason envelope.Code) error {
		sess.RevokeDataBarrier(reason, "lease revoked via control socket")
		_ = sockSrv.Close()
		sErr := sess.Close()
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
		return registry.Result{}, err
	}

	hello := sess.Info()
	info := screenServeInfo{
		Serial:       leaseRes.Serial,
		Slot:         leaseRes.Serial,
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
	meta := envelope.MetaFor("screen.serve", env.Now(), true)
	meta.TraceID = env.TraceID
	envelope.Write(env.Streams, env.Format, envelope.Response{Data: info, Meta: meta}, textScreenServe)

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, unix.SIGINT, unix.SIGTERM)
	defer signal.Stop(sigCh)

	exitCode := 0
	select {
	case sig := <-sigCh:
		if sig == unix.SIGINT {
			exitCode = 130
		} else {
			exitCode = 143
		}
	case <-sess.Done():
	case <-bridge.Done():
	}

	_ = sockSrv.Close()
	sessCloseErr := sess.Close()
	bridgeRevokeErr := bridge.Revoke(envelope.CodeLeaseExpired)
	_ = ctlSrv.Close()

	preserve := false
	if (sessCloseErr != nil && envelope.As(sessCloseErr).Code == envelope.CodeCleanupPending) ||
		(bridgeRevokeErr != nil && envelope.As(bridgeRevokeErr).Code == envelope.CodeCleanupPending) ||
		bridge.CleanupPending() {
		preserve = true
	}
	releaseLease(preserve)
	return registry.Result{RawExit: &exitCode}, nil
}

func textScreenServe(d any) string {
	info := d.(screenServeInfo)
	if info.DryRun {
		return fmt.Sprintf("dry-run screen serve serial=%s rights=%s max=%dx%dfps@%d", info.Serial, info.Rights, info.MaxSize, info.MaxFPS, info.VideoBitRate)
	}
	return fmt.Sprintf("screen serving serial=%s lease=%s socket=%s rights=%s %dx%d", info.Serial, info.LeaseID, info.Socket, info.Rights, info.Width, info.Height)
}

func upstreamDialerFor(env *registry.Env, rt slot.RuntimeEnv) (adbbridge.UpstreamDialer, error) {
	if svc := servicesOf(env); svc.upstreamDialer != nil {
		return svc.upstreamDialer, nil
	}
	adbPort, err := adb.Port(rt.Legacy, rt.Getenv)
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
			return filepath.Clean(envSock), nil
		}
	}

	stateDir, err := StateDir(env.Legacy, env.Getenv, env.Home)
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
		for _, k := range []string{"DEVICE_SLOT_LEASE", "ADB_SLOT_LEASE"} {
			if v := strings.TrimSpace(env.Getenv(k)); v != "" {
				if why := sanitize.Check(sanitize.ID, v); why != "" {
					return "", envelope.New(envelope.CodeInvalidInput, "%s %s", k, why)
				}
				leaseID = v
				break
			}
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

func runScreenTap(env *registry.Env, in registry.Input) (registry.Result, error) {
	x, err := parseCoordArg("x", in.Arg("x"))
	if err != nil {
		return registry.Result{}, err
	}
	y, err := parseCoordArg("y", in.Arg("y"))
	if err != nil {
		return registry.Result{}, err
	}
	holdMs := in.Int("hold-ms")
	if !in.Given("hold-ms") {
		holdMs = 30
	}
	sockPath, err := resolveScreenSocket(env, in, []string{"screen", "tap"})
	if err != nil {
		return registry.Result{}, err
	}
	if in.Bool("dry-run") {
		return ok(screenInputResult{Op: "tap", Socket: sockPath, X: x, Y: y, Ms: holdMs, DryRun: true})
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cl, err := screen.Dial(ctx, sockPath)
	if err != nil {
		return registry.Result{}, err
	}
	defer cl.Close()

	h := cl.Hello()
	ackDown, err := cl.SendInput(ctx, screen.InputMessage{
		ID:        1,
		Epoch:     h.Epoch,
		Op:        "touch",
		Action:    "down",
		PointerID: 1,
		X:         x,
		Y:         y,
		Width:     uint16(h.Width),
		Height:    uint16(h.Height),
		Pressure:  1.0,
	})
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
	ackUp, err := cl.SendInput(ctx, screen.InputMessage{
		ID:        2,
		Epoch:     h.Epoch,
		Op:        "touch",
		Action:    "up",
		PointerID: 1,
		X:         x,
		Y:         y,
		Width:     uint16(h.Width),
		Height:    uint16(h.Height),
		Pressure:  0,
	})
	if err != nil {
		return registry.Result{}, err
	}
	return ok(screenInputResult{
		Op:     "tap",
		Socket: sockPath,
		Epoch:  h.Epoch,
		X:      x,
		Y:      y,
		Ms:     holdMs,
		DownID: ackDown.ID,
		UpID:   ackUp.ID,
		LastID: ackUp.ID,
		Acked:  true,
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
	ms := in.Int("ms")
	if !in.Given("ms") {
		ms = 300
	}
	steps := in.Int("steps")
	if !in.Given("steps") {
		steps = 10
	}
	sockPath, err := resolveScreenSocket(env, in, []string{"screen", "swipe"})
	if err != nil {
		return registry.Result{}, err
	}
	if in.Bool("dry-run") {
		return ok(screenInputResult{Op: "swipe", Socket: sockPath, X1: x1, Y1: y1, X2: x2, Y2: y2, Ms: ms, Steps: steps, DryRun: true})
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(ms)*time.Millisecond+15*time.Second)
	defer cancel()
	cl, err := screen.Dial(ctx, sockPath)
	if err != nil {
		return registry.Result{}, err
	}
	defer cl.Close()

	h := cl.Hello()
	var id uint64 = 1
	if _, err := cl.SendInput(ctx, screen.InputMessage{
		ID:        id,
		Epoch:     h.Epoch,
		Op:        "touch",
		Action:    "down",
		PointerID: 1,
		X:         x1,
		Y:         y1,
		Width:     uint16(h.Width),
		Height:    uint16(h.Height),
		Pressure:  1.0,
	}); err != nil {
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
		if _, err := cl.SendInput(ctx, screen.InputMessage{
			ID:        id,
			Epoch:     h.Epoch,
			Op:        "touch",
			Action:    "move",
			PointerID: 1,
			X:         cx,
			Y:         cy,
			Width:     uint16(h.Width),
			Height:    uint16(h.Height),
			Pressure:  1.0,
		}); err != nil {
			return registry.Result{}, err
		}
	}

	id++
	ackUp, err := cl.SendInput(ctx, screen.InputMessage{
		ID:        id,
		Epoch:     h.Epoch,
		Op:        "touch",
		Action:    "up",
		PointerID: 1,
		X:         x2,
		Y:         y2,
		Width:     uint16(h.Width),
		Height:    uint16(h.Height),
		Pressure:  0,
	})
	if err != nil {
		return registry.Result{}, err
	}
	return ok(screenInputResult{
		Op:     "swipe",
		Socket: sockPath,
		Epoch:  h.Epoch,
		X1:     x1,
		Y1:     y1,
		X2:     x2,
		Y2:     y2,
		Ms:     ms,
		Steps:  steps,
		DownID: 1,
		UpID:   ackUp.ID,
		LastID: ackUp.ID,
		Acked:  true,
	})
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

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cl, err := screen.Dial(ctx, sockPath)
	if err != nil {
		return registry.Result{}, err
	}
	defer cl.Close()

	h := cl.Hello()
	ackDown, err := cl.SendInput(ctx, screen.InputMessage{
		ID:        1,
		Epoch:     h.Epoch,
		Op:        "key",
		Action:    "down",
		Keycode:   kc,
		MetaState: metaState,
	})
	if err != nil {
		return registry.Result{}, err
	}
	ackUp, err := cl.SendInput(ctx, screen.InputMessage{
		ID:        2,
		Epoch:     h.Epoch,
		Op:        "key",
		Action:    "up",
		Keycode:   kc,
		MetaState: metaState,
	})
	if err != nil {
		return registry.Result{}, err
	}
	return ok(screenInputResult{
		Op:      "key",
		Socket:  sockPath,
		Epoch:   h.Epoch,
		Key:     rawKey,
		Keycode: kc,
		DownID:  ackDown.ID,
		UpID:    ackUp.ID,
		LastID:  ackUp.ID,
		Acked:   true,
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

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cl, err := screen.Dial(ctx, sockPath)
	if err != nil {
		return registry.Result{}, err
	}
	defer cl.Close()

	h := cl.Hello()
	ack, err := cl.SendInput(ctx, screen.InputMessage{
		ID:    1,
		Epoch: h.Epoch,
		Op:    "text",
		Text:  txt,
	})
	if err != nil {
		return registry.Result{}, err
	}
	return ok(screenInputResult{
		Op:     "text",
		Socket: sockPath,
		Epoch:  h.Epoch,
		Length: len(txt),
		LastID: ack.ID,
		Acked:  true,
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
	return fmt.Sprintf("saved %s (%s, %d bytes, %dx%d, epoch=%d, seq=%d, age=%dms)", r.Path, r.Format, r.Bytes, r.Width, r.Height, r.Epoch, r.Seq, r.CaptureAgeMs)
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
	if format != "png" && format != "h264" {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"screen", "shot"}, "--format must be png or h264, got %q", format)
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

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cl, err := screen.Dial(ctx, sockPath)
	if err != nil {
		return registry.Result{}, err
	}
	defer cl.Close()

	shot, err := cl.Shot(ctx, fresh)
	if err != nil {
		return registry.Result{}, err
	}

	var payload []byte
	if format == "h264" {
		payload = shot.AnnexB
	} else {
		payload, err = execrun.DecodeH264ToPNG(ctx, env.Getenv("PATH"), env.Cwd, shot.AnnexB)
		if err != nil {
			return registry.Result{}, err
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
		Fresh:        fresh,
		LastObserved: true,
		Socket:       sockPath,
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
	if outPath == "" {
		// Stream directly to stdout without envelope wrapper.
		if _, err := cl.Watch(ctx, env.Streams.Out, rawH264, maxFrames); err != nil {
			return registry.Result{}, err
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
	if _, err := io.Copy(tmp, strings.NewReader(string(data))); err != nil {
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
