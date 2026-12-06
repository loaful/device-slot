package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/execrun"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/slot"
	"github.com/loaful/device-slot/internal/store"
)

var allLeaseEnvKeys = []string{
	"ANDROID_SERIAL",
	"ADB_SLOT_LEASE",
	"ADB_SERVER_SOCKET",
	"DEVICE_SLOT_LEASE",
	"SIMULATOR_UDID",
	"SIMULATOR_DEVICE_SET",
	"IOS_DEVICE_ID",
	"IOS_DEVICE_UDID",
}

// sensitiveExecEnvKeys are stripped from every exec child environment so
// caller credentials never leak to untrusted child commands (Goal 05 S6).
var sensitiveExecEnvKeys = []string{
	"DEVICE_SLOT_TSNET_AUTH_KEY",
	"TS_AUTHKEY",
}

func execVerb(program string) *registry.Verb {
	flags := []registry.Flag{
		{Name: "platform", Kind: registry.FlagString, Input: sanitize.Platform, Help: "select a slot platform: android or ios"},
		{Name: "phone", Kind: registry.FlagBool, Help: "select a phone role slot"},
		{Name: "fold", Kind: registry.FlagBool, Help: "select a foldable/resizable role slot (Android)"},
		{Name: "tablet", Kind: registry.FlagBool, Help: "select a tablet role slot (e.g. iPad simulator)"},
		{Name: "emulator", Kind: registry.FlagBool, Help: "select an Android emulator slot"},
		{Name: "simulator", Kind: registry.FlagBool, Help: "select an iOS simulator slot"},
		{Name: "physical", Kind: registry.FlagBool, Help: "select a physical device slot (Android USB or iOS devicectl)"},
		{Name: "serial", Kind: registry.FlagString, Input: sanitize.ID, Help: "select an explicit slot serial, simulator UDID, or devicectl identifier"},
		{Name: "slot", Kind: registry.FlagString, Input: sanitize.ID, Help: "select an explicit slot id (alias for --serial)"},
		{Name: "device-set", Kind: registry.FlagString, Input: sanitize.Path, Help: "CoreSimulator device set directory passed to xcrun simctl --set <dir>"},
		{Name: "transport", Kind: registry.FlagString, Input: sanitize.Transport, Default: string(slot.TransportLocal), Help: "lease transport mode: local, auto, p2p, or relay (remote iOS and remote emulators fail closed with capability_unsupported)"},
		{Name: "broker", Kind: registry.FlagString, Input: sanitize.URL, Help: "relay broker URL for remote Android exec (or set DEVICE_SLOT_BROKER)"},
		{Name: "host", Kind: registry.FlagString, Input: sanitize.ID, Help: "target device-host identifier for remote exec"},
		{Name: "host-pub", Kind: registry.FlagString, Input: sanitize.Base64, Help: "pinned base64 32-byte Ed25519 host public key (or DEVICE_SLOT_HOST_PUB; required for remote exec and --device-code)"},
		{Name: "executor", Kind: registry.FlagString, Input: sanitize.ID, Help: "host-enrolled executor profile name for remote exec"},
		{Name: "mux", Kind: registry.FlagString, Input: sanitize.Mux, Help: "remote tunnel multiplexer override: yamux or conn-per-stream"},
		{Name: "direct-discovery-timeout", Kind: registry.FlagDuration, Default: "5s", MinDur: 100 * time.Millisecond, MaxDur: 30 * time.Second, Help: "bounded wait for a direct UDP underlay path before failing (p2p) or falling back to wss relay (auto)"},
		{Name: "tsnet-control-url", Kind: registry.FlagString, Input: sanitize.URL, Help: "optional Tailscale control plane URL for caller direct transport (or DEVICE_SLOT_TSNET_CONTROL_URL)"},
		{Name: "tsnet-state-dir", Kind: registry.FlagString, Input: sanitize.Path, Help: "persistent caller tsnet node state directory (omitted for diskless/ephemeral callers)"},
		{Name: "tsnet-ephemeral", Kind: registry.FlagBool, Help: "join tailnet with in-memory ephemeral node state only (enrolled callers; leaves zero node state on disk after exit)"},
		{Name: "transport-report", Kind: registry.FlagString, Input: sanitize.PathOrDash, Help: "optional file path (or '-' for stderr) to emit final JSON transport evidence (meta.transport) after child exit without altering child stdout or exit code"},
		{Name: "device-code", Kind: registry.FlagBool, Help: "request host owner device-code approval (memory-only ticket; off TTY requires explicit --wait)"},
		{Name: "replace-lease", Kind: registry.FlagString, Input: sanitize.ID, Help: "incumbent lease_id for host-owner-approved replacement (--device-code only)"},
		{Name: "replace-fence", Kind: registry.FlagUint64, Min: 1, Help: "incumbent fence generation paired with --replace-lease (--device-code only)"},
		{Name: "profile", Kind: registry.FlagString, Input: sanitize.Profile, Default: string(slot.ProfileFull), Help: "lease capability profile: full or h5 (h5 requires --scoped)"},
		{Name: "scoped", Kind: registry.FlagBool, Help: "run Android child against a per-lease scoped ADB adapter socket (sets ADB_SERVER_SOCKET, enforces allowlist and lease deadline)"},
		{Name: "enrolled-pkg", Kind: registry.FlagString, Input: sanitize.Packages, Help: "comma-separated Android package names authorized for --profile h5 WebView DevTools (requires --scoped)"},
		{Name: "chrome-devtools", Kind: registry.FlagBool, Help: "allow Chrome DevTools socket under --profile h5 (requires --scoped)"},
		{Name: "owner", Kind: registry.FlagString, Input: sanitize.ID, Help: "explicit lease owner/principal identifier"},
		{Name: "ttl", Kind: registry.FlagDuration, Default: "30m", MinDur: slot.MinTTL, MaxDur: slot.MaxTTL, Help: "lease deadline time-to-live (1s..4h)"},
		{Name: "wait", Kind: registry.FlagDuration, Default: "0s", MinDur: 0, MaxDur: slot.MaxWait, Help: "bounded wait for a free slot (0s..10m)"},
		{Name: "dry-run", Kind: registry.FlagBool, Help: "resolve command and preview slot selection without acquiring a lease or running the command"},
	}
	guardrails := []string{
		"always acquires its own exclusive lease; never attaches to an existing lease (spec §8.2)",
		"injects platform-appropriate identifiers into the child environment only (ANDROID_SERIAL/ADB_SLOT_LEASE, plus ADB_SERVER_SOCKET when --scoped, or SIMULATOR_UDID/SIMULATOR_DEVICE_SET/DEVICE_SLOT_LEASE, or IOS_DEVICE_ID/IOS_DEVICE_UDID/DEVICE_SLOT_LEASE) and strips cross-platform lease env",
		"with --scoped, binds a 0600 AF_UNIX smart socket inside a 0500 per-lease directory before starting the child, leaks no listener/upstream FDs, and revokes all device I/O at the lease deadline",
		"returns the child's exact exit status; pre-launch lease/usage failures exit per schema errors",
		"orderly exit closes accepted streams, removes the 0500 socket directory, and releases only its own generation while keeping the persisted per-slot fence",
	}
	examples := []string{
		program + " exec -- adb shell getprop ro.build.version.release",
		program + " exec --scoped -- adb devices",
		program + " exec --scoped --profile h5 --enrolled-pkg com.example.app -- adb reverse tcp:8080 tcp:3000",
		program + " exec --simulator -- sh -c 'xcrun simctl --set \"$SIMULATOR_DEVICE_SET\" getenv \"$SIMULATOR_UDID\" HOME'",
		program + " exec --platform ios --physical -- sh -c 'xcrun devicectl device info details --device \"$IOS_DEVICE_ID\"'",
		program + " exec --dry-run -- true",
	}
	if program == registry.LegacyProgram {
		flags = []registry.Flag{
			{Name: "phone", Kind: registry.FlagBool, Help: "select a phone role slot"},
			{Name: "fold", Kind: registry.FlagBool, Help: "select a foldable/resizable role slot"},
			{Name: "emulator", Kind: registry.FlagBool, Help: "select an emulator slot"},
			{Name: "physical", Kind: registry.FlagBool, Help: "select a physical USB device slot"},
			{Name: "serial", Kind: registry.FlagString, Input: sanitize.ID, Help: "select an explicit slot serial"},
			{Name: "slot", Kind: registry.FlagString, Input: sanitize.ID, Help: "select an explicit slot id (alias for --serial)"},
			{Name: "profile", Kind: registry.FlagString, Input: sanitize.Profile, Default: string(slot.ProfileFull), Help: "lease capability profile: full or h5"},
			{Name: "owner", Kind: registry.FlagString, Input: sanitize.ID, Help: "explicit lease owner/principal identifier"},
			{Name: "ttl", Kind: registry.FlagDuration, Default: "30m", MinDur: slot.MinTTL, MaxDur: slot.MaxTTL, Help: "lease deadline time-to-live (1s..4h)"},
			{Name: "wait", Kind: registry.FlagDuration, Default: "0s", MinDur: 0, MaxDur: slot.MaxWait, Help: "bounded wait for a free slot (0s..10m)"},
			{Name: "dry-run", Kind: registry.FlagBool, Help: "resolve command and preview slot selection without acquiring a lease or running the command"},
		}
		guardrails = []string{
			"always acquires its own exclusive lease; never attaches to an existing lease (spec §8.2)",
			"injects ANDROID_SERIAL and ADB_SLOT_LEASE into the child environment only (no ADB_SERVER_SOCKET for local leases)",
			"returns the child's exact exit status; pre-launch lease/usage failures exit per schema errors",
			"orderly exit removes any owned socket directory and releases only its own generation while keeping the persisted per-slot fence",
		}
		examples = []string{
			program + " exec -- adb shell getprop ro.build.version.release",
			program + " exec --slot emulator-5554 --ttl 10m -- ./gradlew :app:installDebug",
			program + " exec --dry-run -- true",
		}
	}
	return &registry.Verb{
		Path:            []string{"exec"},
		Summary:         "acquire a dedicated one-shot lease, run a command with lease env injected into that child only, and release on exit",
		Mutating:        true,
		Idempotent:      false,
		PassThroughArgs: true,
		Output:          registry.OutputPassthrough,
		Flags:           flags,
		Guardrails:      guardrails,
		Examples:        examples,
		Run:             runExec,
		Text:            textExecPreview,
	}
}

// ExecPreview is returned by `device-slot exec --dry-run -- <cmd...>`.
type ExecPreview struct {
	slot.LeaseResult
	Command          []string `json:"command"`
	Scoped           bool     `json:"scoped,omitempty"`
	EnrolledPackages []string `json:"enrolled_packages,omitempty"`
	ChromeDevTools   bool     `json:"chrome_devtools,omitempty"`
}

func runExec(env *registry.Env, in registry.Input) (registry.Result, error) {
	tail := in.Tail()
	if len(tail) == 0 {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"exec"}, "missing command after '--'; usage: %s exec [flags] -- <cmd...>", env.Program)
	}

	sel, err := parseSlotSelectors(env, []string{"exec"}, in)
	if err != nil {
		return registry.Result{}, err
	}

	scoped := !env.Legacy && in.Bool("scoped")
	enrolledRaw := ""
	chromeDevTools := false
	if !env.Legacy {
		enrolledRaw = in.Str("enrolled-pkg")
		chromeDevTools = in.Bool("chrome-devtools")
	}
	if !scoped && (enrolledRaw != "" || chromeDevTools) {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"exec"}, "--enrolled-pkg and --chrome-devtools require --scoped")
	}
	if scoped {
		if sel.platform == slot.PlatformIOS || sel.kind == string(slot.KindSimulator) || sel.deviceSet != "" {
			return registry.Result{}, envelope.New(
				envelope.CodeCapabilityUnsupported,
				"--scoped ADB adapter is only supported for Android slots, not iOS",
			).WithNextAction(env.Program + " exec --help")
		}
		sel.platform = slot.PlatformAndroid
	}

	var enrolledPkgs []string
	if enrolledRaw != "" {
		enrolledPkgs = strings.Split(enrolledRaw, ",")
	}

	if !env.Legacy {
		isRemote := in.Bool("device-code") ||
			in.Str("broker") != "" ||
			((sel.transport == "relay" || sel.transport == "p2p" || sel.transport == "auto" || sel.transport == string(slot.TransportRemote)) && resolveBrokerURL(env, "") != "")
		if isRemote {
			return runExecRemote(env, in, sel, tail, enrolledPkgs, chromeDevTools)
		}
	}

	resolvedPath, err := execrun.ResolveExecutable(tail[0], env.Cwd, env.Getenv("PATH"))
	if err != nil {
		return registry.Result{}, err
	}

	mgr, rt, err := managerFor(env)
	if err != nil {
		return registry.Result{}, err
	}

	var adbPort string
	if scoped {
		adbPort, err = adb.Port(rt.Legacy, rt.Getenv)
		if err != nil {
			return registry.Result{}, err
		}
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
		Platform:        sel.platform,
		Role:            sel.role,
		Kind:            sel.kind,
		Serial:          sel.serial,
		DeviceSet:       sel.deviceSet,
		Transport:       sel.transport,
		Profile:         slot.Profile(in.Str("profile")),
		ProfileExplicit: in.Given("profile"),
		Owner:           owner,
		BindPID:         &selfPID,
		TTL:             ttl,
		Wait:            in.Duration("wait"),
		DryRun:          dryRun,
		ExclusiveNew:    true,
		AllowScopedH5:   scoped,
		Scoped:          scoped,
	})
	if err != nil {
		return registry.Result{}, err
	}
	if dryRun {
		leaseRes.Changed = false
		return ok(ExecPreview{
			LeaseResult:      leaseRes,
			Command:          tail,
			Scoped:           scoped,
			EnrolledPackages: enrolledPkgs,
			ChromeDevTools:   chromeDevTools,
		})
	}

	inject := leaseExportsFor(leaseRes)

	var (
		bridge     *adbbridge.HostBridge
		adapterSrv *adbadapter.Server
		ctlSrv     *adbadapter.ControlServer
	)
	if scoped {
		if leaseRes.Platform != string(slot.PlatformAndroid) {
			_ = mgr.ReleaseGeneration(context.Background(), rt.StateDir, leaseRes.Serial, leaseRes.LeaseID, leaseRes.Fence)
			return registry.Result{}, envelope.New(
				envelope.CodeCapabilityUnsupported,
				"--scoped ADB adapter requires an Android slot, got %q",
				leaseRes.Platform,
			)
		}
		policy := policyForProfile(slot.Profile(leaseRes.Profile), chromeDevTools)
		// Share the exact authoritative persisted deadline between the pool
		// record and HostBridge so the pool can never reap/re-grant while the
		// old bridge still accepts I/O (S2).
		expiresAt := time.Unix(leaseRes.ExpiresEpoch, 0).UTC()
		bridge, err = adbbridge.New(adbbridge.Config{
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
			OnBeforeReverseAdd: func(serial, leaseID string, fence uint64, devicePort uint16, sockPath string) error {
				return mgr.RecordReverseTarget(context.Background(), rt.StateDir, serial, leaseID, fence, store.ReverseTargetRecord{
					Port:     devicePort,
					SockPath: sockPath,
				})
			},
			OnAfterReverseClean: func(serial, leaseID string, fence uint64, devicePort uint16) error {
				return mgr.RemoveReverseTarget(context.Background(), rt.StateDir, serial, leaseID, fence, devicePort)
			},
			OnCleanupPending: func(serial, detail string) error {
				return mgr.MarkCleanupPendingForLease(context.Background(), rt.StateDir, serial, leaseRes.LeaseID, leaseRes.Fence, detail)
			},
		})
		if err != nil {
			_ = mgr.ReleaseGeneration(context.Background(), rt.StateDir, leaseRes.Serial, leaseRes.LeaseID, leaseRes.Fence)
			return registry.Result{}, err
		}
		// Bind and lock the 0500 per-lease adapter socket directory BEFORE
		// launching the child process (spec §5, §8.2, DONE WHEN (e)).
		adapterSrv, err = adbadapter.Start(adbadapter.Config{
			Session:  bridge,
			Policy:   policy,
			StateDir: rt.StateDir,
		})
		if err != nil {
			_ = bridge.Close()
			_ = mgr.ReleaseGeneration(context.Background(), rt.StateDir, leaseRes.Serial, leaseRes.LeaseID, leaseRes.Fence)
			return registry.Result{}, err
		}
		// Expose the owner-private 0600 control socket BEFORE child launch so
		// takeover, release, and post-expiry reuse synchronously complete this
		// generation's access barrier and reverse cleanup before fence N+1 (S1, S2).
		ctlSrv, err = adbadapter.StartControlServer(rt.StateDir, leaseRes.LeaseID, leaseRes.Fence, func(reason envelope.Code) error {
			_ = adapterSrv.Close()
			return bridge.Revoke(reason)
		})
		if err != nil {
			_ = adapterSrv.Close()
			_ = bridge.Close()
			_ = mgr.ReleaseGeneration(context.Background(), rt.StateDir, leaseRes.Serial, leaseRes.LeaseID, leaseRes.Fence)
			return registry.Result{}, err
		}
		inject["ADB_SERVER_SOCKET"] = adapterSrv.ADBServerSocketEnv()
	}

	cleaned := false
	defer func() {
		// If execrun skipped cleanup (e.g. unkillable child), still close the
		// adapter, revoke the bridge, and close the control socket so zero
		// further device I/O can occur.
		if !cleaned {
			if adapterSrv != nil {
				_ = adapterSrv.Close()
			}
			if bridge != nil {
				_ = bridge.Revoke(envelope.CodeLeaseExpired)
			}
			if ctlSrv != nil {
				_ = ctlSrv.Close()
			}
		}
	}()

	cleanup := func() error {
		cleaned = true
		var (
			adapterErr error
			revokeErr  error
			persistErr error
		)
		// Spec §8.2 teardown order:
		//  1. Close adapter listener & accepted streams, remove 0500 socket dir.
		//  2. Revoke host bridge (access barrier + reverse cleanup + cleanup_pending).
		//  3. Close control socket after barrier finishes so any concurrent
		//     takeover/release receives its reply cleanly.
		//  4. Release strictly this lease's own generation under pool.lock without
		//     reloading config or adb/xcrun state, keeping the persisted fence.
		//     If device cleanup failed AND persisting cleanup_pending/ failed,
		//     preserve the lease record so its durable obligation survives exit (S4).
		if adapterSrv != nil {
			adapterErr = adapterSrv.Close()
		}
		if bridge != nil {
			revokeErr = bridge.Revoke(envelope.CodeLeaseExpired)
			persistErr = bridge.CleanupPersistError()
		}
		if ctlSrv != nil {
			_ = ctlSrv.Close()
		}
		preserveLease := false
		if revokeErr != nil && envelope.As(revokeErr).Code == envelope.CodeCleanupPending {
			if persistErr != nil {
				preserveLease = true
			} else if _, statErr := os.Stat(store.CleanupPendingFile(rt.StateDir, leaseRes.Serial)); statErr != nil {
				preserveLease = true
				persistErr = statErr
			}
		}
		relErr := mgr.ReleaseGenerationWithOptions(context.Background(), rt.StateDir, leaseRes.Serial, leaseRes.LeaseID, leaseRes.Fence, preserveLease)

		var parts []string
		if adapterErr != nil {
			parts = append(parts, "adapter_close: "+adapterErr.Error())
		}
		if revokeErr != nil {
			parts = append(parts, "device_cleanup: "+revokeErr.Error())
		}
		if persistErr != nil {
			parts = append(parts, "cleanup_pending_persist: "+persistErr.Error())
		}
		if relErr != nil {
			parts = append(parts, "lease_release: "+relErr.Error())
		}
		if len(parts) > 0 {
			return fmt.Errorf("%s", strings.Join(parts, "; "))
		}
		return nil
	}

	strip := make([]string, 0, len(allLeaseEnvKeys)+len(sensitiveExecEnvKeys))
	for _, k := range allLeaseEnvKeys {
		if _, keep := inject[k]; !keep {
			strip = append(strip, k)
		}
	}
	strip = append(strip, sensitiveExecEnvKeys...)

	childExit, err := execrun.Run(resolvedPath, execrun.Request{
		Command:   tail,
		BaseEnv:   env.Environ(),
		PathEnv:   env.Getenv("PATH"),
		Cwd:       env.Cwd,
		InjectEnv: inject,
		StripEnv:  strip,
		Streams:   env.Streams,
	}, cleanup)
	if err != nil {
		return registry.Result{}, err
	}
	return registry.Result{RawExit: &childExit}, nil
}

func policyForProfile(profile slot.Profile, chromeDevTools bool) adbproto.Policy {
	if profile == slot.ProfileH5 {
		return adbproto.H5Policy(nil, chromeDevTools)
	}
	return adbproto.FullPolicy()
}

func textExecPreview(d any) string {
	p := d.(ExecPreview)
	return fmt.Sprintf("dry-run exec on %s (%s, fence=%d, owner=%s): %s", p.Serial, p.Platform, p.Fence, p.Owner, strings.Join(p.Command, " "))
}

func ephemeralExecOwner(pid int) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("exec-%d-%s", pid, hex.EncodeToString(b[:]))
}
