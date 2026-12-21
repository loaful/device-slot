package cli

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/screenui"
	"github.com/loaful/device-slot/internal/slot"
	"github.com/loaful/device-slot/internal/store"
)

// screenUISocketPoll is how often `screen ui` checks that its screen.sock
// still exists; the screen session removes the socket when it ends.
const screenUISocketPoll = 500 * time.Millisecond

func screenUIVerb(program string) *registry.Verb {
	return &registry.Verb{
		Path:     []string{"screen", "ui"},
		Summary:  "open an embedded loopback WebUI to watch and control a local Android or iOS device in one command or attach to an existing screen.sock",
		Mutating: true,
		Flags: screenClientFlags(
			registry.Flag{Name: "no-open", Kind: registry.FlagBool, Help: "print the single-use launch URL instead of opening the default browser"},
			registry.Flag{Name: "owner", Kind: registry.FlagString, Input: sanitize.ID, Help: "lease owner identifier for one-command local launch or attach-mode release authorization"},
			registry.Flag{Name: "platform", Kind: registry.FlagString, Input: sanitize.Platform, Help: "one-command local launch: select slot platform (android or ios)"},
			registry.Flag{Name: "phone", Kind: registry.FlagBool, Help: "one-command local launch: select phone role slot"},
			registry.Flag{Name: "fold", Kind: registry.FlagBool, Help: "one-command local launch: select Android fold role slot"},
			registry.Flag{Name: "tablet", Kind: registry.FlagBool, Help: "one-command local launch: select tablet role slot (e.g. iPad simulator)"},
			registry.Flag{Name: "emulator", Kind: registry.FlagBool, Help: "one-command local launch: select Android emulator slot"},
			registry.Flag{Name: "simulator", Kind: registry.FlagBool, Help: "one-command local launch: select iOS simulator slot"},
			registry.Flag{Name: "physical", Kind: registry.FlagBool, Help: "one-command local launch: select physical device slot (Android USB or iOS)"},
			registry.Flag{Name: "device-set", Kind: registry.FlagString, Input: sanitize.Path, Help: "one-command local launch: CoreSimulator device set directory passed to xcrun simctl --set <dir>"},
			registry.Flag{Name: "ttl", Kind: registry.FlagDuration, Default: "30m", MinDur: slot.MinTTL, MaxDur: slot.MaxTTL, Help: "one-command local launch: lease TTL (1s..4h)"},
			registry.Flag{Name: "wait", Kind: registry.FlagDuration, Default: "0s", MinDur: 0, MaxDur: slot.MaxWait, Help: "one-command local launch: bounded wait for a free slot"},
			registry.Flag{Name: "rights", Kind: registry.FlagString, Input: sanitize.Name, Default: string(screen.RightsInteract), Help: "one-command local launch: rights (view, interact, or debug)"},
			registry.Flag{Name: "max-size", Kind: registry.FlagInt, Min: 1, Max: 1920, Help: "one-command local launch: Android H.264 max video dimension (<= 1920)"},
			registry.Flag{Name: "max-fps", Kind: registry.FlagInt, Min: 1, Max: 60, Help: "one-command local launch: Android H.264 max video FPS (<= 60)"},
			registry.Flag{Name: "bit-rate", Kind: registry.FlagInt, Min: 100000, Max: 8000000, Help: "one-command local launch: Android H.264 video bit rate bps (<= 8000000)"},
		),
		Guardrails: []string{
			"binds only tcp4 127.0.0.1:0 for this process; a single-use #boot= fragment (never in argv) becomes an in-memory session token",
			"exact Host/Origin on every request and WebSocket upgrade; no cookies or CORS; CSP frame-ancestors 'none'",
			"view-rights sessions are read-only: the bridge refuses every input record and the page shows no controls",
			"one-command local mode (--platform/--phone/--fold/--tablet/--emulator/--simulator/--physical/--device-set, or --serial/--slot without an existing screen.sock) leases the slot, runs pinned scrcpy-server (Android) or verified WDA (iOS), opens the WebUI, and releases cleanly on browser Release or Ctrl-C",
			"attach mode (--socket/--lease, env DEVICE_SLOT_SCREEN_SOCKET/DEVICE_SLOT_LEASE, or --serial/--slot with an active screen.sock) keeps the page bound to the existing session until Ctrl-C or screen.sock ends",
		},
		Examples: []string{
			program + " screen ui --phone",
			program + " screen ui --platform ios --simulator",
			program + " screen ui --serial emulator-5554",
			program + " screen ui --socket \"$DEVICE_SLOT_SCREEN_SOCKET\" --no-open",
		},
		Run:  runScreenUI,
		Text: textScreenUI,
	}
}

type screenUIInfo struct {
	Socket         string         `json:"socket,omitempty"`
	Serial         string         `json:"serial,omitempty"`
	Slot           string         `json:"slot,omitempty"`
	Platform       string         `json:"platform,omitempty"`
	Codec          string         `json:"codec,omitempty"`
	WDAEligibility string         `json:"wda_eligibility,omitempty"`
	WDAReady       *bool          `json:"wda_ready,omitempty"`
	LeaseID        string         `json:"lease_id,omitempty"`
	Fence          uint64         `json:"fence,omitempty"`
	Origin         string         `json:"origin,omitempty"`
	URL            string         `json:"url,omitempty"`
	Opened         bool           `json:"opened"`
	SelfHosted     bool           `json:"self_hosted,omitempty"`
	Rights         screen.Rights  `json:"rights,omitempty"`
	BootPhase      string         `json:"boot_phase,omitempty"`
	Width          uint32         `json:"width,omitempty"`
	Height         uint32         `json:"height,omitempty"`
	DeviceName     string         `json:"device_name,omitempty"`
	Lease          *screenUILease `json:"lease,omitempty"`
	DryRun         bool           `json:"dry_run,omitempty"`
}

func textScreenUI(d any) string {
	info := d.(screenUIInfo)
	if info.DryRun {
		if info.SelfHosted {
			return fmt.Sprintf("dry-run screen ui serial=%s rights=%s open=%v", info.Serial, info.Rights, info.Opened)
		}
		return fmt.Sprintf("dry-run screen ui socket=%s open=%v", info.Socket, info.Opened)
	}
	if info.BootPhase != "" && info.Width == 0 {
		if info.URL != "" {
			return fmt.Sprintf("screen ui ready (booting: %s): open %s", info.BootPhase, info.URL)
		}
		return fmt.Sprintf("screen ui opened in the default browser (booting: %s) at %s; press Ctrl-C to stop", info.BootPhase, info.Origin)
	}
	if info.URL != "" {
		return fmt.Sprintf("screen ui ready (%s, %dx%d): open %s", info.Rights, info.Width, info.Height, info.URL)
	}
	return fmt.Sprintf("screen ui opened in the default browser (%s, %dx%d) at %s; press Ctrl-C to stop", info.Rights, info.Width, info.Height, info.Origin)
}

func screenUIShouldSelfHost(env *registry.Env, in registry.Input, verbPath []string) (bool, error) {
	hasServeSelectors := in.Bool("phone") || in.Bool("fold") || in.Bool("tablet") ||
		in.Bool("emulator") || in.Bool("simulator") || in.Bool("physical") ||
		in.Str("platform") != "" || in.Str("device-set") != ""
	hasServeOptions := in.Given("ttl") || in.Given("wait") || in.Given("rights") ||
		in.Given("max-size") || in.Given("max-fps") || in.Given("bit-rate")
	hasExplicitAttach := in.Str("socket") != "" || in.Str("lease") != ""

	if hasExplicitAttach && (hasServeSelectors || hasServeOptions) {
		return false, registry.UsageFor(
			env.Program,
			verbPath,
			"cannot combine --socket or --lease with one-command local launch flags (--platform/--phone/--fold/--tablet/--emulator/--simulator/--physical/--device-set/--ttl/--wait/--rights/--max-size/--max-fps/--bit-rate)",
		)
	}
	if hasExplicitAttach {
		return false, nil
	}
	if hasServeSelectors || hasServeOptions {
		return true, nil
	}

	serial := in.Str("serial")
	if s2 := in.Str("slot"); s2 != "" {
		if serial != "" {
			return false, registry.UsageFor(env.Program, verbPath, "choose at most one of --serial and --slot")
		}
		serial = s2
	}
	if serial != "" {
		// Attach when this serial already has a live screen.sock; otherwise
		// launch a self-hosted local session in one command.
		if sockPath, err := resolveScreenUISocket(env, in, verbPath); err == nil {
			if _, serr := os.Lstat(sockPath); serr == nil {
				return false, nil
			}
		}
		return true, nil
	}

	if strings.TrimSpace(env.Getenv("DEVICE_SLOT_SCREEN_SOCKET")) != "" ||
		strings.TrimSpace(env.Getenv("DEVICE_SLOT_LEASE")) != "" {
		return false, nil
	}
	return false, nil
}

func selfHostedScreenUILease(ls *localScreenSession) *screenUILease {
	leaseID := ls.leaseRes.LeaseID
	serial := ls.leaseRes.Serial
	fence := ls.leaseRes.Fence
	owner := ls.owner
	stateDir := ls.rt.StateDir

	lease := &screenUILease{
		Kind:    screenUILeaseLocal,
		LeaseID: leaseID,
		Serial:  serial,
	}
	lease.read = func() (screenui.Lease, bool) {
		cur, ok, err := store.ReadLeaseRaw(stateDir, serial)
		if err != nil || !ok || cur.LeaseID != leaseID || cur.Fence != fence {
			return screenui.Lease{}, false
		}
		out := screenui.Lease{LeaseID: leaseID, Serial: serial, Note: lease.Note}
		if cur.ExpiresEpoch > 0 {
			out.ExpiresAt = time.Unix(cur.ExpiresEpoch, 0)
		}
		return out, true
	}
	if ls.rights == screen.RightsView {
		lease.Note = "view-only session: stop `screen ui` with Ctrl-C or release from the CLI"
		return lease
	}
	lease.release = func(ctx context.Context) error {
		res, err := ls.mgr.Release(ctx, ls.rt, slot.ReleaseOptions{
			Serial:  serial,
			Owner:   owner,
			LeaseID: leaseID,
			Fence:   fence,
		})
		if err != nil {
			return err
		}
		if !res.Released {
			return envelope.New(envelope.CodeFenceMismatch, "lease %s is no longer the current lease of %s", leaseID, serial)
		}
		return nil
	}
	return lease
}

func openScreenUIURL(ctx context.Context, env *registry.Env, noOpen bool, launchURL string) (urlOut string, opened bool, warnings []string) {
	if noOpen {
		return launchURL, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	svc := servicesOf(env)
	openCtx, openCancel := context.WithTimeout(ctx, 15*time.Second)
	var oerr error
	if svc.mac == nil {
		oerr = envelope.New(envelope.CodeCapabilityUnsupported, "opening a browser is supported only on macOS")
	} else {
		oerr = openLendPageURL(openCtx, svc.mac, launchURL)
	}
	openCancel()
	if oerr != nil {
		// The URL is single-use and only reaches this process's own stdout,
		// so hand it to the user rather than failing.
		return launchURL, false, []string{
			"could not open the default browser (" + envelope.As(oerr).Message + "); open the url yourself",
		}
	}
	return "", true, nil
}

// localScreenUI is the loopback WebUI bound to a local session this process
// serves: Release goes through the serve's own owner and generation.
type localScreenUI struct {
	srv      *screenui.Server
	lease    *screenUILease
	url      string // the single-use launch URL, set only when no browser opened it
	opened   bool
	warnings []string
}

// startLocalScreenUI starts the WebUI for ls and opens the default browser
// through the stdin launch path unless noOpen.
func startLocalScreenUI(ctx context.Context, env *registry.Env, ls *localScreenSession, noOpen bool) (*localScreenUI, error) {
	lease := selfHostedScreenUILease(ls)
	srv, err := screenui.Start(screenui.Config{
		SocketPath: ls.socketPath(),
		Now:        env.Now,
		Lease:      lease.read,
		Release:    lease.release,
	})
	if err != nil {
		return nil, err
	}
	launchURL, err := srv.MintLaunchURL()
	if err != nil {
		_ = srv.Close()
		return nil, err
	}
	urlOut, opened, warnings := openScreenUIURL(ctx, env, noOpen, launchURL)
	return &localScreenUI{srv: srv, lease: lease, url: urlOut, opened: opened, warnings: warnings}, nil
}

func runScreenUISelfHosted(env *registry.Env, in registry.Input, path []string) (registry.Result, error) {
	noOpen := in.Bool("no-open")
	runCtx, sigExit, stopSig := signalContext()
	defer stopSig()

	ls, serveInfo, serveWarnings, err := startLocalScreenSession(runCtx, env, in, path)
	if err != nil {
		if code, interrupted := sigExit(); interrupted {
			return registry.Result{RawExit: &code}, nil
		}
		return registry.Result{}, err
	}
	if serveInfo.DryRun {
		return registry.Result{
			Data: screenUIInfo{
				Serial:         serveInfo.Serial,
				Slot:           serveInfo.Slot,
				Platform:       serveInfo.Platform,
				Codec:          serveInfo.Codec,
				WDAEligibility: serveInfo.WDAEligibility,
				WDAReady:       serveInfo.WDAReady,
				Rights:         serveInfo.Rights,
				Opened:         !noOpen,
				SelfHosted:     true,
				DryRun:         true,
			},
			Warnings: serveWarnings,
		}, nil
	}
	defer ls.close(envelope.CodeLeaseExpired)

	ui, err := startLocalScreenUI(runCtx, env, ls, noOpen)
	if err != nil {
		return registry.Result{}, err
	}
	defer ui.srv.Close()
	if code, interrupted := sigExit(); interrupted {
		_ = ui.srv.Close()
		ls.close(envelope.CodeLeaseExpired)
		return registry.Result{RawExit: &code}, nil
	}

	info := screenUIInfo{
		Socket:     serveInfo.Socket,
		Serial:     serveInfo.Serial,
		Slot:       serveInfo.Slot,
		Platform:   serveInfo.Platform,
		Codec:      serveInfo.Codec,
		LeaseID:    serveInfo.LeaseID,
		Fence:      serveInfo.Fence,
		Origin:     ui.srv.Origin(),
		URL:        ui.url,
		Opened:     ui.opened,
		SelfHosted: true,
		Rights:     serveInfo.Rights,
		Width:      serveInfo.Width,
		Height:     serveInfo.Height,
		DeviceName: serveInfo.DeviceName,
		Lease:      ui.lease,
	}

	meta := envelope.MetaFor("screen.ui", env.Now(), true)
	meta.TraceID = env.TraceID
	envelope.Write(env.Streams, env.Format, envelope.Response{Data: info, Meta: meta, Warnings: append(serveWarnings, ui.warnings...)}, textScreenUI)

	exitCode := 0
	select {
	case <-runCtx.Done():
		if code, ok := sigExit(); ok {
			exitCode = code
		}
	case <-ls.sessDone():
	case <-ls.bridgeDone():
	}

	_ = ui.srv.Close()
	ls.close(envelope.CodeLeaseExpired)
	return registry.Result{RawExit: &exitCode}, nil
}

func runScreenUI(env *registry.Env, in registry.Input) (registry.Result, error) {
	path := []string{"screen", "ui"}
	selfHost, err := screenUIShouldSelfHost(env, in, path)
	if err != nil {
		return registry.Result{}, err
	}
	if selfHost {
		return runScreenUISelfHosted(env, in, path)
	}

	sockPath, err := resolveScreenUISocket(env, in, path)
	if err != nil {
		return registry.Result{}, err
	}
	noOpen := in.Bool("no-open")
	if in.Bool("dry-run") {
		return ok(screenUIInfo{Socket: sockPath, Opened: !noOpen, DryRun: true})
	}

	// Fail fast, before binding any listener, when no screen session serves
	// the socket. Probe returns immediately on either RecordHello or a
	// pre-Hello RecordStatus(booting) so standalone `screen ui` opens during
	// cold simulator boot instead of timing out before Hello arrives (S2-7).
	probeCtx, probeCancel := context.WithTimeout(context.Background(), 10*time.Second)
	probeRes, err := screen.Probe(probeCtx, sockPath)
	probeCancel()
	if err != nil {
		return registry.Result{}, err
	}
	var probedRights screen.Rights
	if probeRes.HasHello {
		probedRights = probeRes.Hello.Rights
	}

	lease := resolveScreenUILease(env, in, sockPath, probedRights)
	cfg := screenui.Config{SocketPath: sockPath, Now: env.Now}
	if lease != nil {
		cfg.Lease = lease.read
		cfg.Release = lease.release
	}
	srv, err := screenui.Start(cfg)
	if err != nil {
		return registry.Result{}, err
	}
	defer srv.Close()

	runCtx, sigExit, stopSig := signalContext()
	defer stopSig()

	launchURL, err := srv.MintLaunchURL()
	if err != nil {
		return registry.Result{}, err
	}
	urlOut, opened, warnings := openScreenUIURL(runCtx, env, noOpen, launchURL)
	if code, interrupted := sigExit(); interrupted {
		_ = srv.Close()
		return registry.Result{RawExit: &code}, nil
	}
	info := screenUIInfo{
		Socket: sockPath,
		Origin: srv.Origin(),
		URL:    urlOut,
		Opened: opened,
		Lease:  lease,
	}
	if probeRes.HasHello {
		info.Rights = probeRes.Hello.Rights
		info.Width = probeRes.Hello.Width
		info.Height = probeRes.Hello.Height
		info.DeviceName = probeRes.Hello.DeviceName
	} else if probeRes.Booting {
		info.BootPhase = probeRes.BootPhase
	}

	meta := envelope.MetaFor("screen.ui", env.Now(), true)
	meta.TraceID = env.TraceID
	envelope.Write(env.Streams, env.Format, envelope.Response{Data: info, Meta: meta, Warnings: warnings}, textScreenUI)

	ticker := time.NewTicker(screenUISocketPoll)
	defer ticker.Stop()
	exitCode := 0
	for {
		select {
		case <-runCtx.Done():
			if code, ok := sigExit(); ok {
				exitCode = code
			}
		case <-ticker.C:
			if _, serr := os.Stat(sockPath); serr == nil {
				continue
			}
		}
		break
	}
	_ = srv.Close()
	return registry.Result{RawExit: &exitCode}, nil
}
