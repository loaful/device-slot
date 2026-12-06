package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/slot"
	"github.com/loaful/device-slot/internal/store"
)

func devtoolsVerb(program string) *registry.Verb {
	return &registry.Verb{
		Path:       []string{"devtools"},
		Summary:    "expose Android WebView or Chrome DevTools (CDP) on a caller-side loopback endpoint under an exclusive lease; closes with the lease",
		Mutating:   true,
		Idempotent: false,
		Flags: []registry.Flag{
			{Name: "phone", Kind: registry.FlagBool, Help: "select an Android phone role slot"},
			{Name: "fold", Kind: registry.FlagBool, Help: "select an Android foldable/resizable role slot"},
			{Name: "tablet", Kind: registry.FlagBool, Help: "select an Android tablet role slot"},
			{Name: "emulator", Kind: registry.FlagBool, Help: "select an Android emulator slot"},
			{Name: "physical", Kind: registry.FlagBool, Help: "select a physical Android USB device slot"},
			{Name: "serial", Kind: registry.FlagString, Input: sanitize.ID, Help: "select an explicit Android slot serial"},
			{Name: "slot", Kind: registry.FlagString, Input: sanitize.ID, Help: "select an explicit slot id (alias for --serial)"},
			{Name: "app", Kind: registry.FlagString, Input: sanitize.ID, Help: "Android package name whose debuggable WebView DevTools socket to expose"},
			{Name: "pid", Kind: registry.FlagInt, Min: 1, Help: "explicit debuggable WebView PID whose DevTools socket to expose"},
			{Name: "chrome", Kind: registry.FlagBool, Help: "expose Chrome DevTools (localabstract:chrome_devtools_remote)"},
			{Name: "profile", Kind: registry.FlagString, Input: sanitize.Profile, Default: string(slot.ProfileFull), Help: "lease capability profile: full or h5"},
			{Name: "enrolled-pkg", Kind: registry.FlagString, Input: sanitize.Packages, Help: "comma-separated enrolled Android package names authorized under --profile h5"},
			{Name: "chrome-devtools", Kind: registry.FlagBool, Help: "allow Chrome DevTools socket under --profile h5"},
			{Name: "listen-port", Kind: registry.FlagInt, Min: 0, Max: 65535, Default: "0", Help: "caller-side 127.0.0.1 TCP port for CDP proxy (0 picks an ephemeral port)"},
			{Name: "owner", Kind: registry.FlagString, Input: sanitize.ID, Help: "explicit lease owner/principal identifier"},
			{Name: "ttl", Kind: registry.FlagDuration, Default: "30m", MinDur: slot.MinTTL, MaxDur: slot.MaxTTL, Help: "lease deadline time-to-live (1s..4h)"},
			{Name: "wait", Kind: registry.FlagDuration, Default: "0s", MinDur: 0, MaxDur: slot.MaxWait, Help: "bounded wait for a free slot (0s..10m)"},
			{Name: "dry-run", Kind: registry.FlagBool, Help: "preview slot and DevTools policy resolution without acquiring a lease or opening a socket"},
		},
		Guardrails: []string{
			"choose at most one target selector (--app, --pid, or --chrome); omitting all selects the sole authorized target or fails if ambiguous",
			"opens the device DevTools abstract socket directly over the scoped bridge with zero host adb forward",
			"under --profile h5, WebView targets require enrollment via --enrolled-pkg and Chrome requires --chrome-devtools",
			"prints the caller-side CDP endpoint immediately and stays open until SIGINT, SIGTERM, or lease expiry, then tears down the proxy and releases only its own lease generation",
		},
		Examples: []string{
			program + " devtools --app com.example.app",
			program + " devtools --pid 12345 --ttl 15m",
			program + " devtools --profile h5 --enrolled-pkg com.example.app --app com.example.app",
			program + " devtools --chrome --dry-run",
		},
		Run:  runDevTools,
		Text: textDevTools,
	}
}

// DevToolsResult is emitted by `device-slot devtools` (both --dry-run preview
// and live startup announcement before blocking until signal or lease expiry).
type DevToolsResult struct {
	Serial           string                    `json:"serial"`
	Slot             string                    `json:"slot"`
	LeaseID          string                    `json:"lease_id"`
	Fence            uint64                    `json:"fence"`
	Owner            string                    `json:"owner"`
	Profile          string                    `json:"profile"`
	ExpiresAt        string                    `json:"expires_at"`
	Endpoint         string                    `json:"endpoint,omitempty"`
	BaseURL          string                    `json:"base_url,omitempty"`
	Target           *adbbridge.DevToolsTarget `json:"target,omitempty"`
	Selector         string                    `json:"selector"`
	EnrolledPackages []string                  `json:"enrolled_packages,omitempty"`
	ChromeDevTools   bool                      `json:"chrome_devtools,omitempty"`
	Changed          bool                      `json:"changed"`
	DryRun           bool                      `json:"dry_run"`
}

func runDevTools(env *registry.Env, in registry.Input) (registry.Result, error) {
	sel, err := parseSlotSelectors(env, []string{"devtools"}, in)
	if err != nil {
		return registry.Result{}, err
	}
	sel.platform = slot.PlatformAndroid

	app := in.Str("app")
	pid := 0
	if in.Given("pid") {
		pid = in.Int("pid")
	}
	chrome := in.Bool("chrome")
	targetCount := 0
	if app != "" {
		targetCount++
	}
	if pid > 0 {
		targetCount++
	}
	if chrome {
		targetCount++
	}
	if targetCount > 1 {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"devtools"}, "choose at most one of --app, --pid, or --chrome")
	}

	profile := slot.Profile(in.Str("profile"))
	var enrolledPkgs []string
	if raw := in.Str("enrolled-pkg"); raw != "" {
		enrolledPkgs = strings.Split(raw, ",")
	}
	chromeDevTools := in.Bool("chrome-devtools")
	listenPort := in.Int("listen-port")
	dryRun := in.Bool("dry-run")

	selectorDesc := "auto"
	switch {
	case app != "":
		selectorDesc = "app:" + app
	case pid > 0:
		selectorDesc = fmt.Sprintf("pid:%d", pid)
	case chrome:
		selectorDesc = "chrome"
	}

	if profile == slot.ProfileH5 && chrome && !chromeDevTools {
		return registry.Result{}, envelope.New(
			envelope.CodeCapabilityUnsupported,
			"Chrome DevTools requires --chrome-devtools under --profile h5",
		).WithNextAction(env.Program + " devtools --help")
	}

	mgr, rt, err := managerFor(env)
	if err != nil {
		return registry.Result{}, err
	}
	adbPort, err := adb.Port(rt.Legacy, rt.Getenv)
	if err != nil {
		return registry.Result{}, err
	}

	selfPID := mgr.Proc.SelfPID()
	owner := in.Str("owner")
	if owner == "" {
		owner = ephemeralExecOwner(selfPID)
	}
	ttl := in.Duration("ttl")
	if ttl <= 0 {
		ttl = slot.DefaultTTL
	}

	leaseRes, err := mgr.Acquire(context.Background(), rt, slot.AcquireOptions{
		Platform:        slot.PlatformAndroid,
		Role:            sel.role,
		Kind:            sel.kind,
		Serial:          sel.serial,
		Transport:       string(slot.TransportLocal),
		Profile:         profile,
		ProfileExplicit: in.Given("profile"),
		Owner:           owner,
		BindPID:         &selfPID,
		TTL:             ttl,
		Wait:            in.Duration("wait"),
		DryRun:          dryRun,
		ExclusiveNew:    true,
		AllowScopedH5:   true,
		Scoped:          true,
	})
	if err != nil {
		return registry.Result{}, err
	}
	if dryRun {
		return ok(DevToolsResult{
			Serial:           leaseRes.Serial,
			Slot:             leaseRes.Slot,
			LeaseID:          leaseRes.LeaseID,
			Fence:            leaseRes.Fence,
			Owner:            leaseRes.Owner,
			Profile:          leaseRes.Profile,
			ExpiresAt:        leaseRes.ExpiresAt,
			Selector:         selectorDesc,
			EnrolledPackages: enrolledPkgs,
			ChromeDevTools:   chromeDevTools,
			Changed:          false,
			DryRun:           true,
		})
	}

	policy := policyForProfile(slot.Profile(leaseRes.Profile), chromeDevTools)
	expiresAt := time.Unix(leaseRes.ExpiresEpoch, 0).UTC()
	bridge, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID:          leaseRes.LeaseID,
			Slot:             leaseRes.Serial,
			Serial:           leaseRes.Serial,
			Fence:            leaseRes.Fence,
			TransportID:      1,
			Profile:          policy.Profile,
			ExpiresAt:        expiresAt,
			EnrolledPackages: enrolledPkgs,
		},
		Policy:        policy,
		DialUpstream:  adbbridge.DefaultUpstreamDialer(adbPort),
		RevSocketRoot: store.RevSocketDir(rt.StateDir),
		OnCleanupPending: func(serial, detail string) error {
			return mgr.MarkCleanupPendingForLease(context.Background(), rt.StateDir, serial, leaseRes.LeaseID, leaseRes.Fence, detail)
		},
	})
	if err != nil {
		_ = mgr.ReleaseGeneration(context.Background(), rt.StateDir, leaseRes.Serial, leaseRes.LeaseID, leaseRes.Fence)
		return registry.Result{}, err
	}

	var (
		proxyPtr atomic.Pointer[adbadapter.DevToolsProxy]
		ctlSrv   *adbadapter.ControlServer
	)
	teardown := func() {
		if p := proxyPtr.Load(); p != nil {
			_ = p.Close()
		}
		_ = bridge.Revoke(envelope.CodeLeaseExpired)
		if ctlSrv != nil {
			_ = ctlSrv.Close()
		}
		_ = mgr.ReleaseGeneration(context.Background(), rt.StateDir, leaseRes.Serial, leaseRes.LeaseID, leaseRes.Fence)
	}

	ctlSrv, err = adbadapter.StartControlServer(rt.StateDir, leaseRes.LeaseID, leaseRes.Fence, func(reason envelope.Code) error {
		if p := proxyPtr.Load(); p != nil {
			_ = p.Close()
		}
		return bridge.Revoke(reason)
	})
	if err != nil {
		teardown()
		return registry.Result{}, err
	}

	inspectCtx, cancelInspect := context.WithTimeout(context.Background(), 5*time.Second)
	targets, err := bridge.ListDevToolsTargets(inspectCtx)
	cancelInspect()
	if err != nil {
		teardown()
		return registry.Result{}, err
	}
	target, err := adbbridge.ResolveDevToolsTarget(targets, app, pid, chrome)
	if err != nil {
		teardown()
		return registry.Result{}, err
	}

	proxy, err := adbadapter.StartDevToolsProxy(bridge, target, uint16(listenPort))
	if err != nil {
		teardown()
		return registry.Result{}, err
	}
	proxyPtr.Store(proxy)
	if bridge.IsRevoked() {
		teardown()
		return registry.Result{}, envelope.New(envelope.CodePreempted, "lease %s was revoked while starting devtools proxy", leaseRes.LeaseID)
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, unix.SIGINT, unix.SIGTERM)
	defer signal.Stop(sigCh)

	out := DevToolsResult{
		Serial:           leaseRes.Serial,
		Slot:             leaseRes.Slot,
		LeaseID:          leaseRes.LeaseID,
		Fence:            leaseRes.Fence,
		Owner:            leaseRes.Owner,
		Profile:          leaseRes.Profile,
		ExpiresAt:        leaseRes.ExpiresAt,
		Endpoint:         proxy.Addr(),
		BaseURL:          proxy.BaseURL(),
		Target:           &target,
		Selector:         selectorDesc,
		EnrolledPackages: enrolledPkgs,
		ChromeDevTools:   chromeDevTools,
		Changed:          true,
		DryRun:           false,
	}
	meta := envelope.MetaFor("devtools", env.Now(), true)
	meta.TraceID = env.TraceID
	envelope.Write(env.Streams, env.Format, envelope.Response{Data: out, Meta: meta}, textDevTools)

	exitCode := 0
	select {
	case <-bridge.Done():
	case <-sigCh:
	}
	teardown()
	return registry.Result{RawExit: &exitCode}, nil
}

func textDevTools(d any) string {
	r := d.(DevToolsResult)
	if r.DryRun {
		return fmt.Sprintf("dry-run devtools on %s (fence=%d, profile=%s, selector=%s)", r.Serial, r.Fence, r.Profile, r.Selector)
	}
	targetDesc := r.Selector
	if r.Target != nil {
		if r.Target.Package != "" {
			targetDesc = fmt.Sprintf("%s (pid=%d, %s)", r.Target.Package, r.Target.PID, r.Target.Service)
		} else {
			targetDesc = r.Target.Service
		}
	}
	return fmt.Sprintf("devtools %s on %s [%s] lease=%s fence=%d expires=%s", r.BaseURL, r.Serial, targetDesc, r.LeaseID, r.Fence, r.ExpiresAt)
}
