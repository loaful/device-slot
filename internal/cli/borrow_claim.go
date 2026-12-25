package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/execrun"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/sanitize"
)

func borrowClaimVerb(program string) *registry.Verb {
	return &registry.Verb{
		Path:            []string{"borrow", "claim"},
		Summary:         "claim a device a Provider pre-authorized with `lend offer`: read its claim link on stdin and run one command or hold the session",
		Mutating:        true,
		PassThroughArgs: true,
		Output:          registry.OutputPassthrough,
		Flags: []registry.Flag{
			{Name: "gui", Kind: registry.FlagBool, Help: "applet path (the /open claim button): no terminal; open the screen WebUI and report a pre-network failure in a native dialog"},
			{Name: "ui", Kind: registry.FlagBool, Help: "open the loopback screen WebUI (connecting, then live) and hold the session; implies --hold"},
			{Name: "no-open", Kind: registry.FlagBool, Help: "with --ui: print the single-use screen_ui_url instead of opening the default browser"},
			{Name: "hold", Kind: registry.FlagBool, Help: "task mode: print lease endpoints after Grant and hold until borrow release, Ctrl-C, deadline, or owner stop"},
			{Name: "detach", Kind: registry.FlagBool, Help: "exit 0 with a request_id once a detached worker claimed the offer; follow with borrow wait|status|release --request (implies --hold)"},
			{Name: "transport", Kind: registry.FlagString, Input: sanitize.Name, Help: "data-plane path mode: auto, direct, or relay (default: this Mac's lend setup transport, auto when unset)"},
			{Name: "direct-timeout", Kind: registry.FlagDuration, Default: "5s", MinDur: lend.MinDirectTimeout, MaxDur: lend.MaxDirectTimeout, Help: "budget for direct ICE/QUIC setup before auto fallback or direct failure (1s..30s, default 5s)"},
			{Name: "stun", Kind: registry.FlagString, Input: sanitize.SingleLine, Default: lend.DefaultSTUNURI, Help: "local STUN server URI (stun:host[:port]) for bounded srflx gathering; never sent to or accepted from peer"},
			{Name: "no-stun", Kind: registry.FlagBool, Help: "disable STUN gathering and use host candidates only (cannot be combined with --stun)"},
			relayMaxFPSFlag,
			relayBitRateFlag,
			{Name: "dry-run", Kind: registry.FlagBool, Help: "read and check the link (grammar, clock, trusted broker) and print its terms without contacting the broker"},
		},
		Guardrails: []string{
			"reads the claim link on stdin only (a hidden-input terminal line or a pipe), never argv or env",
			"refuses before any DNS, dial, listener, or browser launch when the link's broker is not in `lend setup --broker`, when it expired, or when --gui meets a no-screen (info) offer",
			"has no rights, ttl, platform, or kind flags: the Provider froze them in the offer; one link claims once",
			"after Grant it runs the same session as `borrow run`: --hold prints endpoints, --ui streams the screen, `-- <cmd>` runs one command with the lease env",
			"never prints the screen WebUI #boot= URL unless --no-open or the browser could not be opened",
			"--detach runs every check above in the launcher, hands the link to the worker over its private readiness socket, and prints the request handle only after the claim succeeded",
		},
		Examples: []string{
			"printf '%s\\n' \"$CLAIM_URL\" | " + program + " --json borrow claim --ui",
			"printf '%s\\n' \"$CLAIM_URL\" | " + program + " --json borrow claim --hold",
			"printf '%s\\n' \"$CLAIM_URL\" | " + program + " borrow claim -- adb devices",
			"printf '%s\\n' \"$CLAIM_URL\" | " + program + " --json borrow claim --detach",
		},
		Run:  runBorrowClaim,
		Text: textBorrowPreview,
	}
}

// claimPreview is the --dry-run output: the frozen terms, no secret.
type claimPreview struct {
	DryRun         bool        `json:"dry_run"`
	Broker         string      `json:"broker"`
	Platform       string      `json:"platform"`
	DeviceKind     string      `json:"device_kind"`
	Rights         lend.Rights `json:"rights"`
	Screen         bool        `json:"screen"`
	TTLSec         int         `json:"ttl_sec"`
	ClaimExpiresAt string      `json:"claim_expires_at"`
	Transport      string      `json:"transport"`
	Hold           bool        `json:"hold"`
	UI             bool        `json:"ui,omitempty"`
	Command        []string    `json:"command,omitempty"`
	RelayMaxFPS    int         `json:"relay_max_fps,omitempty"`
	RelayBitRate   int         `json:"relay_bit_rate,omitempty"`
}

func runBorrowClaim(env *registry.Env, in registry.Input) (_ registry.Result, runErr error) {
	path := []string{"borrow", "claim"}
	usage := func(f string, a ...any) error { return registry.UsageFor(env.Program, path, f, a...) }
	svc := servicesOf(env)
	gui := in.Bool("gui")
	ui := in.Bool("ui") || gui
	noOpen := in.Bool("no-open")
	detach := in.Bool("detach")
	tail := in.Tail()
	switch {
	case detach && gui:
		return registry.Result{}, usage("--gui cannot be combined with --detach")
	case detach && len(tail) > 0:
		return registry.Result{}, usage("--detach cannot be combined with -- <cmd>")
	case noOpen && !ui:
		return registry.Result{}, usage("--no-open requires --ui")
	case gui && noOpen:
		return registry.Result{}, usage("--gui opens the browser; it cannot be combined with --no-open")
	case ui && len(tail) > 0:
		return registry.Result{}, usage("--ui cannot be combined with -- <cmd>")
	case in.Bool("hold") && len(tail) > 0:
		return registry.Result{}, usage("--hold cannot be combined with -- <cmd>")
	case !ui && !in.Bool("hold") && !detach && len(tail) == 0:
		return registry.Result{}, usage("provide --ui, --hold, --detach, or -- <cmd> [args...]")
	}
	hold := in.Bool("hold") || ui || detach
	noSTUN := in.Bool("no-stun")
	if noSTUN && in.Given("stun") {
		return registry.Result{}, usage("--stun and --no-stun cannot be combined")
	}
	stunURI := ""
	if !noSTUN {
		var err error
		if stunURI, err = lend.ValidateSTUNURI(in.Str("stun")); err != nil {
			return registry.Result{}, err
		}
	}
	directTimeout := in.Duration("direct-timeout")
	var resolvedPath string
	if len(tail) > 0 {
		var err error
		if resolvedPath, err = execrun.ResolveExecutable(tail[0], env.Cwd, env.Getenv("PATH")); err != nil {
			return registry.Result{}, err
		}
	}

	// A pre-network failure on the applet path is reported in a dialog;
	// nothing below dials, listens, or opens a browser before the checks.
	fail := func(untrustedBroker bool, err error) (registry.Result, error) {
		if gui {
			showClaimPrecheckFailureDialog(svc.mac, env.Program, untrustedBroker, err)
		}
		return registry.Result{}, err
	}
	stateDir, err := StateDir(env.Getenv, env.Home)
	if err != nil {
		return fail(false, err)
	}
	cfg, _, err := lend.LoadConfig(stateDir)
	if err != nil {
		return fail(false, err)
	}
	transportMode := cfg.EffectiveTransport()
	if in.Given("transport") {
		if transportMode, err = lend.ParseTransportMode(in.Str("transport")); err != nil {
			return fail(false, err)
		}
	}

	sigCtx, stopSig := signal.NotifyContext(context.Background(), unix.SIGINT, unix.SIGTERM)
	defer stopSig()
	ctx, cancelRun := context.WithCancel(sigCtx)
	defer cancelRun()

	raw, err := readClaimLink(ctx, env, gui)
	if err != nil {
		return fail(false, err)
	}
	o, err := lend.ParseClaimURL(raw)
	if err != nil {
		// Never echo the link or its seed.
		return fail(false, envelope.New(envelope.CodeInvalidInput, "invalid claim link: %s", envelope.As(err).Message))
	}
	if env.Now().Unix() >= o.ExpiresAtUnix {
		return fail(false, envelope.New(envelope.CodeDeviceCodeExpired, "claim link expired").
			WithHint("ask the Provider to run `lend offer` again"))
	}
	broker, err := lend.MatchConfiguredBroker(o.BrokerURL, cfg.Brokers)
	if err != nil {
		return fail(true, envelope.As(err).WithNextAction(env.Program+" lend setup --broker <team-broker-url>"))
	}
	if !o.HasScreen() {
		if gui {
			return fail(false, envelope.New(envelope.CodeCapabilityUnsupported, "this offer has no screen (info rights); claim it in Terminal").
				WithNextAction(fmt.Sprintf("printf '%%s\\n' \"$CLAIM_URL\" | %s --json borrow claim --hold", env.Program)))
		}
		if ui {
			return registry.Result{}, usage("--ui needs a screen; this offer has none (info rights): use --hold or -- <cmd>")
		}
	}

	if in.Bool("dry-run") {
		return ok(claimPreview{
			DryRun: true, Broker: broker, Platform: o.Platform, DeviceKind: o.DeviceKind, Rights: o.Rights,
			Screen: o.HasScreen(), TTLSec: o.TTLSec, ClaimExpiresAt: time.Unix(o.ExpiresAtUnix, 0).UTC().Format(time.RFC3339),
			Transport: string(transportMode), Hold: hold, UI: ui, Command: tail,
			RelayMaxFPS: in.Int(relayMaxFPSFlag.Name), RelayBitRate: in.Int(relayBitRateFlag.Name),
		})
	}

	if detach && svc.detach == nil {
		// Launcher: every check above ran here, with no spawn on a refusal.
		// The worker gets the link over its readiness socket, re-checks it,
		// and reports ready once the claim succeeded.
		rawOut, publish, err := spawnDetached(env, env.Args, []byte(raw+"\n"), detachStartupBound)
		if err != nil {
			return registry.Result{}, err
		}
		var out borrowClaimDetachOutput
		if err := json.Unmarshal(rawOut, &out); err != nil || out.RequestID == "" {
			publish(false)
			return registry.Result{}, envelope.New(envelope.CodeInternal, "detached borrow claim returned malformed output")
		}
		return registry.Result{Data: out, Warnings: sshDetachWarnings(env, transportMode), Published: publish}, nil
	}

	// One claim per link in this state root: a second open of the same link
	// reports already-open and never claims twice.
	releaseClaimLock, err := lend.AcquireOutgoingOfferLock(ctx, stateDir, o.RID)
	if err != nil {
		return fail(false, envelope.New(envelope.CodeAlreadyLeased, "this claim link is already open on this machine"))
	}
	defer releaseClaimLock()

	var req *borrowRequest
	if detach {
		if req, err = startBorrowRequest(stateDir, os.Getpid(), env.Now, cancelRun); err != nil {
			return registry.Result{}, err
		}
		defer func() { req.finish(runErr, sigCtx.Err() != nil) }()
	}

	var uiBridge *borrowUIBridge
	var uiOrigin, uiURL string
	var uiOpened *bool
	if ui {
		if uiBridge, err = startBorrowUIBridge(env, noOpen); err != nil {
			return registry.Result{}, err
		}
		defer uiBridge.close()
		// The page shows connecting (and boot phases) until the session is
		// live; it never reports success early.
		origin, pubURL, opened, lerr := uiBridge.launchOnce(env)
		if lerr == nil {
			uiOrigin, uiURL, uiOpened = origin, pubURL, &opened
		}
		if gui && (lerr != nil || !opened) {
			// The applet has no terminal, so a page nobody sees would hold
			// an invisible lease: fail before the link is used.
			showClaimBrowserFailureDialog(svc.mac, env.Program)
			return registry.Result{}, envelope.New(envelope.CodeInternal, "could not open the screen WebUI in the default browser; the claim link was not used")
		}
	}

	cr, sec, err := lend.NewClaimRequest(o, transportMode, !noSTUN, env.Now())
	if err != nil {
		return registry.Result{}, err
	}
	open := openLease
	if transportMode == lend.TransportRelay {
		var drop func()
		open, drop = svc.relayOpener()(o.BrokerURL)
		defer drop()
	}
	ws, err := lend.DialClaim(ctx, o, cfg.Brokers, env.Now(), svc.brokerHTTPClient)
	if err != nil {
		return registry.Result{}, err
	}
	bootRes, err := lend.RunClaimBootstrap(ctx, lend.WSToNetConn(ctx, ws), o, cr, lend.ClaimBootstrapOptions{
		Now: env.Now, OpenLease: open, Key: sec.CallerPriv, HTTPClient: svc.brokerHTTPClient,
	})
	if err != nil {
		_ = ws.CloseNow()
		if ctx.Err() != nil {
			return registry.Result{}, envelope.New(envelope.CodeLeaseNotApproved, "borrow claim cancelled")
		}
		return registry.Result{}, err
	}
	defer bootRes.Close()
	defer ws.CloseNow()
	run := callerGrantedRun{
		command:       "borrow.claim",
		boot:          bootRes,
		open:          open,
		secret:        sec,
		broker:        broker,
		httpClient:    svc.brokerHTTPClient,
		stunURI:       stunURI,
		noSTUN:        noSTUN,
		directTimeout: directTimeout,
		hold:          hold,
		ui:            ui,
		requireScreen: o.RequireScreen,
		screenAsk:     screenAskOf(env, in),
		tail:          tail,
		resolvedPath:  resolvedPath,
		stateDir:      stateDir,
		uiBridge:      uiBridge,
		exposeUIURL:   true,
		stopSignals:   stopSig,
	}
	if req != nil {
		req.connecting()
		waitArgv, releaseArgv := borrowRequestArgv(env.Program, req.id)
		if err := svc.detach.ready(borrowClaimDetachOutput{
			RequestID: req.id, Platform: o.Platform, DeviceKind: o.DeviceKind, Rights: o.Rights,
			Screen: o.HasScreen(), TTLSec: o.TTLSec, ScreenUIOrigin: uiOrigin, ScreenUIURL: uiURL, ScreenUIOpened: uiOpened,
			WaitArgv: waitArgv, ReleaseArgv: releaseArgv,
		}); err != nil {
			// Nobody saw the request: end the claimed session.
			req.markUnpublished()
			return registry.Result{}, err
		}
		run.onLive, run.onEnded = req.live, req.ended
	}
	return runCallerGranted(env, ctx, run)
}

// borrowClaimDetachOutput is what `borrow claim --detach` prints once the
// claim succeeded: the frozen terms and the request handle, no secret.
type borrowClaimDetachOutput struct {
	RequestID      string      `json:"request_id"`
	Platform       string      `json:"platform"`
	DeviceKind     string      `json:"device_kind"`
	Rights         lend.Rights `json:"rights"`
	Screen         bool        `json:"screen"`
	TTLSec         int         `json:"ttl_sec"`
	ScreenUIOrigin string      `json:"screen_ui_origin,omitempty"`
	ScreenUIURL    string      `json:"screen_ui_url,omitempty"`
	ScreenUIOpened *bool       `json:"screen_ui_opened,omitempty"`
	WaitArgv       []string    `json:"wait_argv"`
	ReleaseArgv    []string    `json:"release_argv"`
}

func textBorrowClaimDetach(o borrowClaimDetachOutput) string {
	lines := []string{fmt.Sprintf("claimed %s %s (rights=%s): request %s", o.Platform, o.DeviceKind, o.Rights, o.RequestID)}
	if o.ScreenUIURL != "" {
		lines = append(lines, "screen ui: open "+o.ScreenUIURL)
	}
	lines = append(lines, "wait: "+strings.Join(o.WaitArgv, " "), "release: "+strings.Join(o.ReleaseArgv, " "))
	return strings.Join(lines, "\n")
}

// readClaimLink reads the claim link from stdin: one line from a pipe (the
// applet path and scripts), or a hidden-input line from a terminal.
func readClaimLink(ctx context.Context, env *registry.Env, gui bool) (string, error) {
	svc := servicesOf(env)
	if gui || !env.Streams.InTTY {
		return readSingleStdinLine(env.Streams.In)
	}
	if !env.Streams.ErrTTY || env.NoInput {
		return "", envelope.New(envelope.CodeUsageError, "pipe the claim link on stdin: printf '%%s\\n' \"$CLAIM_URL\" | %s borrow claim ...", env.Program)
	}
	restoreEcho := func() {}
	if fdProvider, isFile := env.Streams.In.(interface{ Fd() uintptr }); isFile {
		var hidden bool
		if restoreEcho, hidden = disableTTYEcho(int(fdProvider.Fd())); !hidden {
			return "", envelope.New(envelope.CodeCapabilityUnsupported, "cannot suppress terminal echo; pipe the claim link on stdin instead")
		}
	} else if !svc.allowSyntheticTTY {
		return "", envelope.New(envelope.CodeCapabilityUnsupported, "cannot suppress terminal echo on non-file stdin; pipe the claim link instead")
	}
	defer restoreEcho()
	fmt.Fprintf(env.Streams.Err, "Paste the claim link (input hidden, or press Enter to cancel): ")
	line, got := newLineReader(env.Streams.In).nextCtx(ctx)
	restoreEcho()
	fmt.Fprintf(env.Streams.Err, "\n")
	line = strings.TrimSpace(line)
	if !got || line == "" {
		return "", envelope.New(envelope.CodeLeaseNotApproved, "borrow claim cancelled before the claim link")
	}
	return line, nil
}

// showClaimBrowserFailureDialog reports, on the applet path, a browser that
// would not open before the claim link was used; it never shows a #boot= URL.
func showClaimBrowserFailureDialog(mac MacTools, program string) {
	if mac == nil {
		return
	}
	body := fmt.Sprintf("The browser could not be opened, so the claim link was not used and nothing was reserved. Claim it in Terminal instead:\nprintf '%%s\\n' \"$CLAIM_URL\" | %s --json borrow claim --ui", program)
	dctx, dcancel := context.WithTimeout(context.Background(), 10*time.Second)
	_ = showInfoDialog(dctx, mac, "device-slot", body)
	dcancel()
}

// showClaimPrecheckFailureDialog reports a claim refused before any network
// I/O on the applet path; it never copies the link's broker URL.
func showClaimPrecheckFailureDialog(mac MacTools, program string, untrustedBroker bool, err error) {
	if mac == nil || err == nil {
		return
	}
	ae := envelope.As(err)
	var body string
	switch {
	case untrustedBroker:
		body = fmt.Sprintf("This claim link points to a broker that is not configured on this Mac, so nothing was contacted.\n\nObtain the exact broker URL from your team's setup instructions (never from an unexpected link), then run in Terminal:\n%s lend setup --broker <team-broker-url>", program)
	case ae.Code == envelope.CodeDeviceCodeExpired:
		body = "This claim link has expired. Ask the Provider for a new one."
	case ae.Code == envelope.CodeCapabilityUnsupported:
		body = fmt.Sprintf("This offer has no screen (info rights), so there is nothing to open in the browser. Claim it in Terminal:\nprintf '%%s\\n' \"$CLAIM_URL\" | %s --json borrow claim --hold", program)
	case ae.Code == envelope.CodeAlreadyLeased:
		body = "This claim link is already open on this Mac."
	default:
		body = "This claim link is invalid or cannot be opened. Ask the Provider for a new one."
	}
	dctx, dcancel := context.WithTimeout(context.Background(), 10*time.Second)
	_ = showInfoDialog(dctx, mac, "device-slot", body)
	dcancel()
}
