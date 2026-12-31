package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os/signal"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/slot"
	"github.com/loaful/device-slot/internal/tunnel"
)

const (
	defaultOfferLeaseTTL = 15 * time.Minute
)

func lendOfferVerb(program string) *registry.Verb {
	return &registry.Verb{
		Path:       []string{"lend", "offer"},
		Summary:    "pre-authorize one device for one claimer: print a single-use claim_url and exit while a detached worker waits for the claim",
		Mutating:   true,
		Idempotent: false,
		Flags: []registry.Flag{
			{Name: "broker", Kind: registry.FlagString, Input: sanitize.SingleLine, Help: "relay broker URL (default: the only saved one); must be one of `lend setup --broker` when any are saved"},
			{Name: "device", Kind: registry.FlagString, Input: sanitize.ID, Help: "exact device serial, or the redacted iOS id a --dry-run printed"},
			{Name: "lease", Kind: registry.FlagString, Input: sanitize.ID, Help: "attach a screen-only remote watch-along (--rights view|interact) to an active local lease you own"},
			{Name: "owner", Kind: registry.FlagString, Input: sanitize.ID, Help: "principal owner matching --lease (defaults to current session owner)"},
			{Name: "platform", Kind: registry.FlagString, Input: sanitize.Name, Help: "android or ios (default: any)"},
			{Name: "kind", Kind: registry.FlagString, Input: sanitize.Name, Default: string(lend.KindFilterAny), Help: "any (default), physical, or simulator (Android emulators and iOS simulators)"},
			{Name: "rights", Kind: registry.FlagString, Input: sanitize.Name, Default: string(lend.RightsInteract), Help: "view, interact (default), debug, or info (info requires --no-screen)"},
			{Name: "no-screen", Kind: registry.FlagBool, Help: "offer no screen; only with --rights info"},
			{Name: "ttl", Kind: registry.FlagDuration, MinDur: lend.MinLeaseTTL, MaxDur: lend.MaxLeaseTTL, Default: defaultOfferLeaseTTL.String(), Help: "lease duration once claimed (default 15m, at most the owner max-ttl, hard cap 2h)"},
			{Name: "claim-ttl", Kind: registry.FlagDuration, MinDur: lend.MinClaimWindow, MaxDur: lend.MaxClaimWindow, Default: lend.DefaultClaimWindow.String(), Help: "how long the link stays claimable (default 5m, 10s..10m)"},
			{Name: "transport", Kind: registry.FlagString, Input: sanitize.Name, Help: "narrow the owner transport policy for this offer: auto, direct, or relay"},
			{Name: "stun", Kind: registry.FlagString, Input: sanitize.SingleLine, Help: "local STUN server URI (stun:host[:port]) for this offer's direct path"},
			{Name: "no-stun", Kind: registry.FlagBool, Help: "disable STUN for this offer (cannot be combined with --stun)"},
			{Name: "dry-run", Kind: registry.FlagBool, Help: "preview the device and terms without reserving, spawning, dialing, or minting a link"},
		},
		Guardrails: []string{
			brokerOrder,
			"running `lend offer` is the owner's authorization: whoever opens claim_url first gets the offered device under the printed rights and ttl; relay it 1:1 and never post it to a shared channel",
			"prints exactly one bearer (claim_url) and exits 0 once a detached worker holds the reservation (phase offered, worker PID, new fence), the stop socket, and a broker-acknowledged wait",
			"the link is single-use: the first matching claim seals it; a wrong-key attempt never consumes it; it expires unclaimed after --claim-ttl",
			"stop before or after the claim with the printed stop_argv (`lend stop --lease <id> --fence <n>`); `lend status` shows phase offered|active and never reprints the link",
			"the link never reaches argv, env, disk, history, audit, or status; no raw iOS UDID appears in any output",
		},
		Examples: []string{
			program + " --json lend offer --platform android --kind simulator",
			program + " --json lend offer --platform ios --kind physical --rights view --ttl 30m",
			program + " --json lend offer --lease sl-01 --rights interact",
			program + " lend offer --platform android --rights info --no-screen --dry-run",
		},
		Run:  runLendOffer,
		Text: textLendOffer,
	}
}

type lendOfferOutput struct {
	DryRun          bool        `json:"dry_run,omitempty"`
	ClaimURL        string      `json:"claim_url,omitempty"`
	ClaimExpiresAt  string      `json:"claim_expires_at,omitempty"`
	Platform        string      `json:"platform"`
	DeviceKind      string      `json:"device_kind"`
	DeviceID        string      `json:"device_id"`
	DeviceName      string      `json:"device_name,omitempty"`
	Rights          lend.Rights `json:"rights"`
	Screen          bool        `json:"screen"`
	TTLSec          int         `json:"ttl_sec"`
	ClaimTTLSec     int         `json:"claim_ttl_sec,omitempty"`
	Broker          string      `json:"broker,omitempty"`
	LeaseID         string      `json:"lease_id,omitempty"`
	Fence           uint64      `json:"fence,omitempty"`
	AttachedLeaseID string      `json:"attached_lease_id,omitempty"`
	StopArgv        []string    `json:"stop_argv,omitempty"`
}

type lendOfferPlan struct {
	stateDir    string
	cfg         lend.Config
	adbPort     string
	broker      string
	selector    lend.OfferSelector
	attachLease *lend.AttachLeaseTarget
	rights      lend.Rights
	screen      bool
	ttl         time.Duration
	window      time.Duration
	transport   lend.TransportMode
	stun        bool
	stunURI     string
}

// planLendOffer validates every flag and the owner config with zero I/O
// beyond reading lend/config.json.
func planLendOffer(env *registry.Env, in registry.Input) (lendOfferPlan, error) {
	path := []string{"lend", "offer"}
	usage := func(f string, a ...any) error { return registry.UsageFor(env.Program, path, f, a...) }
	var pl lendOfferPlan
	pl.rights = lend.Rights(in.Str("rights"))
	if !pl.rights.Valid() {
		return pl, usage("--rights must be view, interact, debug, or info")
	}
	noScreen := in.Bool("no-screen")
	switch {
	case pl.rights == lend.RightsInfo && !noScreen:
		return pl, usage("--rights info carries no screen; add --no-screen")
	case pl.rights != lend.RightsInfo && noScreen:
		return pl, usage("--no-screen is only valid with --rights info")
	}
	pl.screen = !noScreen
	leaseID := in.Str("lease")
	ownerFlag := in.Str("owner")
	if ownerFlag != "" && leaseID == "" {
		return pl, usage("--owner is only valid with --lease")
	}
	if leaseID != "" {
		if noScreen || (pl.rights != lend.RightsView && pl.rights != lend.RightsInteract) {
			return pl, usage("--lease watch-along supports only --rights view or --rights interact")
		}
		mgr, _, err := managerFor(env)
		if err != nil {
			return pl, err
		}
		owner, _, err := slot.ResolveOwnerAndPID(ownerFlag, nil, env.Getenv, mgr.Proc)
		if err != nil {
			return pl, err
		}
		pl.attachLease = &lend.AttachLeaseTarget{LeaseID: leaseID, Owner: owner}
	}
	switch p := in.Str("platform"); p {
	case "", tunnel.PlatformAndroid, tunnel.PlatformIOS:
		pl.selector.Platform = lend.PlatformFilter(p)
	default:
		return pl, usage("--platform must be android or ios")
	}
	kind := lend.KindFilter(in.Str("kind"))
	if !kind.Valid() {
		return pl, usage("--kind must be any, physical, or simulator")
	}
	pl.selector.Kind = kind
	pl.selector.Device = in.Str("device")
	pl.ttl = in.Duration("ttl")
	pl.window = in.Duration("claim-ttl")
	if pl.ttl%time.Second != 0 || pl.window%time.Second != 0 {
		return pl, usage("--ttl and --claim-ttl must be whole seconds")
	}
	if in.Bool("no-stun") && in.Given("stun") {
		return pl, usage("--no-stun cannot be combined with --stun")
	}

	stateDir, err := StateDir(env.Getenv, env.Home)
	if err != nil {
		return pl, err
	}
	cfg, _, err := lend.LoadConfig(stateDir)
	if err != nil {
		return pl, err
	}
	pl.stateDir, pl.cfg = stateDir, cfg
	if pl.ttl > cfg.EffectiveMaxTTL() {
		return pl, usage("--ttl %s exceeds this host's max-ttl %s (`lend setup --max-ttl`)", pl.ttl, cfg.EffectiveMaxTTL())
	}
	if pl.adbPort, err = adb.Port(env.Getenv); err != nil {
		return pl, err
	}

	broker, err := resolveBroker(env, []string{"lend", "offer"}, in.Str("broker"))
	if err != nil {
		return pl, err
	}
	if pl.broker, err = lend.NormalizeBrokerURL(broker); err != nil {
		return pl, err
	}
	if len(cfg.Brokers) > 0 {
		if pl.broker, err = lend.MatchConfiguredBroker(pl.broker, cfg.Brokers); err != nil {
			return pl, err
		}
	}

	pl.transport = cfg.EffectiveTransport()
	if in.Given("transport") {
		t, err := lend.ParseTransportMode(in.Str("transport"))
		if err != nil {
			return pl, err
		}
		if pl.transport, err = lend.IntersectTransport(t, pl.transport); err != nil {
			return pl, usage("--transport %s is outside this host's transport policy %s", t, cfg.EffectiveTransport())
		}
	}
	pl.stun = cfg.EffectiveSTUN() && !in.Bool("no-stun")
	pl.stunURI = cfg.EffectiveSTUNURI()
	if in.Given("stun") {
		if !cfg.EffectiveSTUN() {
			return pl, usage("--stun: STUN is disabled on this host (`lend setup --no-stun`)")
		}
		if pl.stunURI, err = lend.ValidateSTUNURI(in.Str("stun")); err != nil {
			return pl, err
		}
	}
	return pl, nil
}

func (pl lendOfferPlan) workerConfig(env *registry.Env) (lend.OfferWorkerConfig, error) {
	mgr, _, err := managerFor(env)
	if err != nil {
		return lend.OfferWorkerConfig{}, err
	}
	wc := hostLendWorkerConfig(env, pl.stateDir, pl.cfg, pl.adbPort, mgr)
	wc.Transport = pl.transport
	stun := pl.stun
	wc.STUN = &stun
	wc.STUNURI = pl.stunURI
	return lend.OfferWorkerConfig{
		WorkerConfig:  wc,
		BrokerURL:     pl.broker,
		ClaimWindow:   pl.window,
		Selector:      pl.selector,
		Rights:        pl.rights,
		RequireScreen: pl.screen,
		TTL:           pl.ttl,
		AttachLease:   pl.attachLease,
	}, nil
}

func runLendOffer(env *registry.Env, in registry.Input) (registry.Result, error) {
	pl, err := planLendOffer(env, in)
	if err != nil {
		return registry.Result{}, err
	}
	svc := servicesOf(env)

	if in.Bool("dry-run") {
		oc, err := pl.workerConfig(env)
		if err != nil {
			return registry.Result{}, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if pl.attachLease != nil {
			d, effWin, effTTL, err := lend.PreviewWatchOfferDevice(ctx, oc.WorkerConfig, *pl.attachLease, pl.selector, pl.rights, pl.screen, pl.window, pl.ttl)
			if err != nil {
				return registry.Result{}, err
			}
			return ok(lendOfferOutput{
				DryRun: true, Platform: d.EffectivePlatform(), DeviceKind: d.EffectiveDeviceKind(),
				DeviceID: lend.RedactedDeviceID(d.EffectivePlatform(), d.Serial), DeviceName: sanitize.Strip(d.DisplayName()),
				Rights: pl.rights, Screen: pl.screen, TTLSec: int(effTTL / time.Second),
				ClaimTTLSec: int(effWin / time.Second), Broker: pl.broker,
				AttachedLeaseID: pl.attachLease.LeaseID,
			})
		}
		d, err := lend.PreviewOfferDevice(ctx, oc.WorkerConfig, pl.selector, pl.rights, pl.screen)
		if err != nil {
			return registry.Result{}, err
		}
		return ok(lendOfferOutput{
			DryRun: true, Platform: d.EffectivePlatform(), DeviceKind: d.EffectiveDeviceKind(),
			DeviceID: lend.RedactedDeviceID(d.EffectivePlatform(), d.Serial), DeviceName: sanitize.Strip(d.DisplayName()),
			Rights: pl.rights, Screen: pl.screen, TTLSec: int(pl.ttl / time.Second),
			ClaimTTLSec: int(pl.window / time.Second), Broker: pl.broker,
		})
	}

	if svc.detach == nil {
		// Launcher: everything that needs the device or the broker runs in
		// the detached worker; print its output once it is ready. Forward the
		// resolved local-lease owner when --lease is used so Setsid in the
		// detached child preserves exact principal matching.
		childArgs := append([]string(nil), env.Args...)
		if pl.attachLease != nil && !in.Given("owner") {
			childArgs = append(childArgs, "--owner", pl.attachLease.Owner)
		}
		raw, publish, err := spawnDetached(env, childArgs, nil, detachStartupBound)
		if err != nil {
			return registry.Result{}, err
		}
		var out lendOfferOutput
		if err := json.Unmarshal(raw, &out); err != nil || out.ClaimURL == "" {
			publish(false)
			return registry.Result{}, envelope.New(envelope.CodeInternal, "detached lend offer returned malformed output")
		}
		return registry.Result{Data: out, Warnings: sshDetachWarnings(env, pl.transport), Published: publish}, nil
	}

	// Detached worker.
	oc, err := pl.workerConfig(env)
	if err != nil {
		return registry.Result{}, err
	}
	ctx, stop := signal.NotifyContext(context.Background(), unix.SIGINT, unix.SIGTERM)
	defer stop()
	res, err := lend.RunOfferWorker(ctx, oc, func(r lend.OfferReady) error {
		return svc.detach.ready(lendOfferOutput{
			ClaimURL: r.ClaimURL, ClaimExpiresAt: r.ClaimExpiresAt.UTC().Format(time.RFC3339),
			Platform: r.Platform, DeviceKind: r.DeviceKind, DeviceID: r.DeviceID, DeviceName: sanitize.Strip(r.Model),
			Rights: r.Rights, Screen: r.RequireScreen, TTLSec: r.TTLSec, LeaseID: r.LeaseID, Fence: r.Fence,
			AttachedLeaseID: r.AttachedLeaseID,
			StopArgv:        []string{env.Program, "lend", "stop", "--lease", r.LeaseID, "--fence", strconv.FormatUint(r.Fence, 10)},
		})
	})
	if err != nil {
		return registry.Result{}, err
	}
	return ok(res)
}

func textLendOffer(d any) string {
	o, _ := d.(lendOfferOutput)
	screen := "screen"
	if !o.Screen {
		screen = "no screen"
	}
	terms := fmt.Sprintf("%s %s %s (%s), %s rights, %s, lease %ds", o.Platform, o.DeviceKind, o.DeviceID, o.DeviceName, o.Rights, screen, o.TTLSec)
	if o.AttachedLeaseID != "" {
		terms += ", attached_lease=" + o.AttachedLeaseID
	}
	if o.DryRun {
		return fmt.Sprintf("Would offer: %s\nClaim window: %ds via %s\n(dry run: nothing reserved, spawned, or dialed)\n", terms, o.ClaimTTLSec, o.Broker)
	}
	return fmt.Sprintf("Claim link (single use, send it to one person only; expires %s):\n%s\n\nOffered: %s\nStop: %s\n",
		o.ClaimExpiresAt, o.ClaimURL, terms, strings.Join(o.StopArgv, " "))
}
