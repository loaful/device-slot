package cli

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/ioscap"
	"github.com/loaful/device-slot/internal/lock"
	"github.com/loaful/device-slot/internal/proc"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/slot"
	"github.com/loaful/device-slot/internal/store"
)

func iosGroup() registry.Group {
	return registry.Group{
		Name:    "ios",
		Summary: "run iOS operations over a borrowed remote ios.sock or a locally leased iOS simulator/device",
	}
}

var iosSocketFlags = []registry.Flag{
	{Name: "socket", Kind: registry.FlagString, Input: sanitize.Path, Help: "explicit ios.sock path for a borrowed remote lease (or DEVICE_SLOT_IOS_SOCKET)"},
	{Name: "serial", Kind: registry.FlagString, Input: sanitize.ID, Help: "target a locally leased iOS simulator UDID or physical device identifier"},
	{Name: "slot", Kind: registry.FlagString, Input: sanitize.ID, Help: "alias for --serial"},
	{Name: "lease", Kind: registry.FlagString, Input: sanitize.ID, Help: "require active local lease_id to match (or DEVICE_SLOT_LEASE)"},
	{Name: "owner", Kind: registry.FlagString, Input: sanitize.ID, Help: "explicit local lease owner identifier (or DEVICE_SLOT_OWNER)"},
	{Name: "dry-run", Kind: registry.FlagBool, Help: "validate arguments and target without I/O"},
}

func iosFlags(extra ...registry.Flag) []registry.Flag {
	return append(extra, iosSocketFlags...)
}

func iosVerbs(program string) []*registry.Verb {
	return []*registry.Verb{
		{
			Path:       []string{"ios", "info"},
			Summary:    "read zero-secret device info over ios.sock or a locally leased iOS target",
			Idempotent: true,
			Flags:      iosFlags(),
			Guardrails: []string{
				"when --socket or DEVICE_SLOT_IOS_SOCKET is set (without --serial/--slot), speaks strictly to ios.sock (never invokes local xcrun); otherwise verifies an active local iOS lease under pool.lock",
				"allowed under cap/info or cap/ios on remote borrows; returns identical JSON fields locally and remotely",
			},
			Examples: []string{program + " ios info", program + " ios info --serial <udid>"},
			Run:      runIOSInfo,
			Text:     textIOSInfo,
		},
		{
			Path:       []string{"ios", "apps"},
			Summary:    "list installed applications on the borrowed or locally leased iOS target",
			Idempotent: true,
			Flags:      iosFlags(),
			Guardrails: []string{
				"read-only; requires cap/ios (debug rights) on remote borrows or an active owned local iOS lease",
			},
			Examples: []string{program + " ios apps"},
			Run:      runIOSApps,
			Text:     textIOSApps,
		},
		{
			Path:     []string{"ios", "install"},
			Summary:  "install a .app directory, .tar/.tar.gz, or .ipa archive on the borrowed or locally leased iOS target",
			Mutating: true,
			Args: []registry.Arg{
				{Name: "path", Kind: sanitize.Path, Required: true, Help: "local path to a .app directory, .tar/.tar.gz, or .ipa archive"},
			},
			Flags: iosFlags(),
			Guardrails: []string{
				"caps archives at 2 GiB; validates every archive entry type before os.OpenRoot extraction and cleans up on completion or cancel",
				"requires cap/ios (debug rights) on remote borrows or an active owned local iOS lease",
			},
			Examples: []string{program + " ios install ./build/MyApp.app", program + " ios install ./MyApp.ipa"},
			Run:      runIOSInstall,
			Text:     textIOSAction,
		},
		{
			Path:     []string{"ios", "uninstall"},
			Summary:  "uninstall an application bundle on the borrowed or locally leased iOS target",
			Mutating: true,
			Args: []registry.Arg{
				{Name: "bundle-id", Kind: sanitize.ID, Required: true, Help: "reverse-DNS bundle identifier (com.apple.* and WDA bundles denied)"},
			},
			Flags: iosFlags(),
			Guardrails: []string{
				"refuses com.apple.* and WDA runner bundles; requires cap/ios (debug rights) or an active owned local iOS lease",
			},
			Examples: []string{program + " ios uninstall com.example.app"},
			Run:      runIOSUninstall,
			Text:     textIOSAction,
		},
		{
			Path:            []string{"ios", "launch"},
			Summary:         "launch an installed iOS application with optional args, env, and --console streaming",
			Mutating:        true,
			PassThroughArgs: true,
			Args: []registry.Arg{
				{Name: "bundle-id", Kind: sanitize.ID, Required: true, Help: "reverse-DNS bundle identifier (com.apple.* and WDA bundles denied)"},
			},
			Flags: iosFlags(
				registry.Flag{Name: "terminate-existing", Kind: registry.FlagBool, Help: "terminate any existing running copy before launching"},
				registry.Flag{Name: "console", Kind: registry.FlagBool, Help: "stream launched app stdout/stderr until exit or interrupt"},
				registry.Flag{Name: "env", Kind: registry.FlagString, Input: sanitize.SingleLine, Help: "comma-separated KEY=VALUE child env pairs (DYLD_* denied)"},
			),
			Guardrails: []string{
				"passes args as argv list; validates KEY against ^[A-Z_][A-Z0-9_]{0,63}$ and refuses DYLD_*",
				"refuses com.apple.* and WDA runner bundles; requires cap/ios (debug rights) or an active owned local iOS lease",
			},
			Examples: []string{
				program + " ios launch com.example.app",
				program + " ios launch --terminate-existing --console --env FOO=1 com.example.app -- --flag",
			},
			Run:  runIOSLaunch,
			Text: textIOSLaunch,
		},
		{
			Path:     []string{"ios", "terminate"},
			Summary:  "terminate a running iOS application on the borrowed or locally leased target",
			Mutating: true,
			Args: []registry.Arg{
				{Name: "bundle-id", Kind: sanitize.ID, Required: true, Help: "reverse-DNS bundle identifier (com.apple.* and WDA bundles denied)"},
			},
			Flags: iosFlags(),
			Guardrails: []string{
				"on physical iOS devices resolves bundle -> pid and refuses pid <= 1, system paths, and WDA runner",
				"requires cap/ios (debug rights) or an active owned local iOS lease",
			},
			Examples: []string{program + " ios terminate com.example.app"},
			Run:      runIOSTerminate,
			Text:     textIOSAction,
		},
		{
			Path:       []string{"ios", "logs"},
			Summary:    "stream bounded NDJSON logs for a simulator application over ios.sock or a local lease",
			Idempotent: true,
			Output:     registry.OutputPassthrough,
			Args: []registry.Arg{
				{Name: "bundle-id", Kind: sanitize.ID, Required: true, Help: "reverse-DNS bundle identifier to filter simulator logs"},
			},
			Flags: iosFlags(
				registry.Flag{Name: "duration", Kind: registry.FlagDuration, Default: "10s", MinDur: time.Second, MaxDur: 60 * time.Second, Help: "max log stream duration (1s..60s)"},
				registry.Flag{Name: "max-bytes", Kind: registry.FlagInt, Default: "1048576", Min: 1024, Max: int(ioscap.MaxLogsBytes), Help: "max bytes to stream"},
				registry.Flag{Name: "out", Short: "o", Kind: registry.FlagString, Input: sanitize.Path, Help: "write NDJSON log stream to file instead of stdout"},
			),
			Guardrails: []string{
				"simulators only (physical OS syslog returns capability_unsupported; use `ios launch --console`)",
				"builds predicate from validated bundle ID and invokes relative `log`, never raw `simctl spawn`",
			},
			Examples: []string{program + " ios logs com.example.app --duration 5s"},
			Run:      runIOSLogs,
			Text:     textIOSAction,
		},
		{
			Path:       []string{"ios", "screenshot"},
			Summary:    "capture a PNG screenshot from the borrowed or locally leased iOS target",
			Idempotent: true,
			Flags: iosFlags(
				registry.Flag{Name: "out", Short: "o", Kind: registry.FlagString, Input: sanitize.Path, Help: "output PNG file path (omit to return base64 PNG in JSON)"},
			),
			Guardrails: []string{
				"captures to a temporary .png file (never `-`), reads PNG bytes, and unlinks it",
				"requires cap/ios (debug rights) or an active owned local iOS lease",
			},
			Examples: []string{program + " ios screenshot -o screen.png"},
			Run:      runIOSScreenshot,
			Text:     textIOSScreenshot,
		},
		{
			Path:       []string{"ios", "pull"},
			Summary:    "download a file from an iOS app's data container over ios.sock or a local lease",
			Idempotent: true,
			Args: []registry.Arg{
				{Name: "bundle-id", Kind: sanitize.ID, Required: true, Help: "reverse-DNS bundle identifier"},
				{Name: "remote-path", Kind: sanitize.Path, Required: true, Help: "clean relative path inside the app's data container"},
				{Name: "local-path", Kind: sanitize.Path, Required: true, Help: "local destination file path"},
			},
			Flags: iosFlags(),
			Guardrails: []string{
				"confined inside the app's data container; denies com.apple.*, WDA bundles, absolute paths, and '..'",
				"requires cap/ios (debug rights) or an active owned local iOS lease",
			},
			Examples: []string{program + " ios pull com.example.app Documents/state.json ./state.json"},
			Run:      runIOSPull,
			Text:     textIOSFileTransfer,
		},
		{
			Path:     []string{"ios", "push"},
			Summary:  "upload a local file into an iOS app's data container over ios.sock or a local lease",
			Mutating: true,
			Args: []registry.Arg{
				{Name: "bundle-id", Kind: sanitize.ID, Required: true, Help: "reverse-DNS bundle identifier"},
				{Name: "local-path", Kind: sanitize.Path, Required: true, Help: "local source file path"},
				{Name: "remote-path", Kind: sanitize.Path, Required: true, Help: "clean relative path inside the app's data container"},
			},
			Flags: iosFlags(),
			Guardrails: []string{
				"confined inside the app's data container; denies com.apple.*, WDA bundles, absolute paths, and '..'",
				"requires cap/ios (debug rights) or an active owned local iOS lease",
			},
			Examples: []string{program + " ios push com.example.app ./fixture.json Documents/fixture.json"},
			Run:      runIOSPush,
			Text:     textIOSFileTransfer,
		},
	}
}

type iosTarget struct {
	socket    string
	local     bool
	serial    string
	leaseID   string
	owner     string
	kind      string
	deviceSet string
	target    ios.Target
}

func (t iosTarget) dryRunPayload(op string, extra map[string]any) map[string]any {
	out := map[string]any{
		"op":      op,
		"dry_run": true,
	}
	if t.local {
		out["serial"] = t.serial
		out["lease_id"] = t.leaseID
		out["device_kind"] = t.kind
		if t.deviceSet != "" {
			out["device_set"] = t.deviceSet
		}
	} else {
		out["socket"] = t.socket
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func cleanIOSSocketPath(env *registry.Env, sock string) (string, error) {
	if why := sanitize.Check(sanitize.Path, sock); why != "" {
		return "", envelope.New(envelope.CodeInvalidInput, "invalid ios socket path: %s", why)
	}
	if !filepath.IsAbs(sock) {
		if env.Cwd == "" {
			return "", envelope.New(envelope.CodeUsageError, "cannot resolve relative --socket %q without working directory", sock)
		}
		sock = filepath.Join(env.Cwd, sock)
	}
	return filepath.Clean(sock), nil
}

func isIOSLeaseRecord(rec store.LeaseRecord) bool {
	if rec.Platform == string(slot.PlatformIOS) {
		return true
	}
	return rec.Platform == "" && (rec.Kind == string(slot.KindSimulator) || rec.DeviceSet != "")
}

func isRemoteLendLeaseRecord(rec store.LeaseRecord) bool {
	return rec.Lend != nil || rec.Transport == store.LendTransport
}

func resolveIOSTarget(env *registry.Env, in registry.Input) (iosTarget, error) {
	sockFlag := strings.TrimSpace(in.Str("socket"))
	serialFlag := strings.TrimSpace(in.Str("serial"))
	slotFlag := strings.TrimSpace(in.Str("slot"))
	leaseFlag := strings.TrimSpace(in.Str("lease"))
	ownerFlag := strings.TrimSpace(in.Str("owner"))

	if serialFlag != "" && slotFlag != "" {
		return iosTarget{}, envelope.New(envelope.CodeInvalidInput, "choose at most one of --serial or --slot")
	}
	explicitSerial := serialFlag
	if explicitSerial == "" {
		explicitSerial = slotFlag
	}
	if sockFlag != "" && explicitSerial != "" {
		return iosTarget{}, envelope.New(envelope.CodeInvalidInput, "cannot combine --socket with --serial or --slot")
	}

	// Remote precedence: explicit --socket, or DEVICE_SLOT_IOS_SOCKET when
	// neither --serial nor --slot is set, preserves the remote ios.sock path
	// 100% unchanged.
	if sockFlag != "" {
		cleanSock, err := cleanIOSSocketPath(env, sockFlag)
		if err != nil {
			return iosTarget{}, err
		}
		return iosTarget{socket: cleanSock}, nil
	}
	if explicitSerial == "" {
		if envSock := strings.TrimSpace(env.Getenv("DEVICE_SLOT_IOS_SOCKET")); envSock != "" {
			cleanSock, err := cleanIOSSocketPath(env, envSock)
			if err != nil {
				return iosTarget{}, err
			}
			return iosTarget{socket: cleanSock}, nil
		}
	}

	// Local iOS lease dispatch.
	serial := explicitSerial
	if serial == "" {
		simUDID := strings.TrimSpace(env.Getenv("SIMULATOR_UDID"))
		iosDevID := strings.TrimSpace(env.Getenv("IOS_DEVICE_ID"))
		if simUDID != "" && iosDevID != "" {
			return iosTarget{}, envelope.New(envelope.CodeInvalidInput, "both SIMULATOR_UDID and IOS_DEVICE_ID are set; pass --serial to disambiguate")
		}
		if simUDID != "" {
			if why := sanitize.Check(sanitize.ID, simUDID); why != "" {
				return iosTarget{}, envelope.New(envelope.CodeInvalidInput, "SIMULATOR_UDID %s", why)
			}
			serial = simUDID
		} else if iosDevID != "" {
			if why := sanitize.Check(sanitize.ID, iosDevID); why != "" {
				return iosTarget{}, envelope.New(envelope.CodeInvalidInput, "IOS_DEVICE_ID %s", why)
			}
			serial = iosDevID
		}
	}
	if serial != "" && strings.EqualFold(serial, "booted") {
		return iosTarget{}, envelope.New(envelope.CodeInvalidInput, "cannot target 'booted'; specify an explicit simulator UDID or devicectl identifier")
	}

	leaseID := leaseFlag
	if leaseID == "" {
		var err error
		leaseID, err = scopedLeaseFromEnv(env)
		if err != nil {
			return iosTarget{}, err
		}
	}

	stateDir, err := StateDir(env.Getenv, env.Home)
	if err != nil {
		return iosTarget{}, err
	}
	svc := servicesOf(env)
	procInspector := svc.proc
	if procInspector == nil {
		procInspector = proc.OS{PathEnv: env.Getenv("PATH")}
	}
	callerOwner, _, err := slot.ResolveOwnerAndPID(ownerFlag, nil, env.Getenv, procInspector)
	if err != nil {
		return iosTarget{}, err
	}

	h, err := lock.AcquireIfExists(context.Background(), stateDir, lock.DefaultTimeout)
	if err != nil {
		return iosTarget{}, err
	}
	now := env.Now()
	live, liveErr := store.ReadAndReapLeases(stateDir, now, procInspector.Alive, false)
	parked, parkErr := store.ReadEffectiveCleanupPending(stateDir, now, procInspector.Alive)
	_ = h.Release()
	if liveErr != nil {
		return iosTarget{}, liveErr
	}
	if parkErr != nil {
		return iosTarget{}, parkErr
	}

	var rec store.LeaseRecord
	if serial != "" {
		found, ok := live[serial]
		if !ok {
			if cp, isParked := parked[serial]; isParked {
				return iosTarget{}, envelope.New(
					envelope.CodeCleanupPending,
					"slot %s is parked as cleanup_pending (%s)",
					serial, cp.Detail,
				).WithNextAction(env.Program + " unpark " + serial)
			}
			return iosTarget{}, envelope.New(
				envelope.CodeNotFound,
				"no active local iOS lease for %q",
				serial,
			).WithNextAction(env.Program + " ls --platform ios")
		}
		if !isIOSLeaseRecord(found) {
			plat := found.Platform
			if plat == "" {
				plat = "android"
			}
			return iosTarget{}, envelope.New(envelope.CodeInvalidInput, "slot %q is a %s lease, not an iOS lease", serial, plat)
		}
		if isRemoteLendLeaseRecord(found) {
			return iosTarget{}, envelope.New(envelope.CodeHeldByOther, "slot %s is currently held by a remote lend session", serial).
				WithNextAction(env.Program + " lend status")
		}
		if cp, isParked := parked[serial]; isParked {
			return iosTarget{}, envelope.New(
				envelope.CodeCleanupPending,
				"slot %s is parked as cleanup_pending (%s)",
				serial, cp.Detail,
			).WithNextAction(env.Program + " unpark " + serial)
		}
		if found.Owner != callerOwner {
			return iosTarget{}, envelope.New(
				envelope.CodeHeldByOther,
				"slot %s is leased by %q, not %q",
				serial, found.Owner, callerOwner,
			).WithNextAction(env.Program + " ls --platform ios").
				WithDetails(map[string]any{"serial": serial, "owner": found.Owner})
		}
		if leaseID != "" && found.LeaseID != leaseID {
			return iosTarget{}, envelope.New(
				envelope.CodeFenceMismatch,
				"slot %s active lease is %s (fence %d), does not match %s",
				serial, found.LeaseID, found.Fence, leaseID,
			).WithNextAction(env.Program + " ls --platform ios").
				WithDetails(map[string]any{
					"serial":           serial,
					"current_lease_id": found.LeaseID,
					"current_fence":    found.Fence,
				})
		}
		if leaseID == "" && found.ReplacedLeaseID != "" {
			return iosTarget{}, envelope.New(
				envelope.CodeFenceMismatch,
				"slot %s holds a takeover-replaced lease (fence %d); pass --lease or set DEVICE_SLOT_LEASE",
				serial, found.Fence,
			).WithNextAction(env.Program + " ls --platform ios")
		}
		rec = found
	} else {
		serials := make([]string, 0, len(live))
		for s := range live {
			serials = append(serials, s)
		}
		sort.Strings(serials)

		if leaseID != "" {
			matched := false
			for _, s := range serials {
				cand := live[s]
				if cand.LeaseID != leaseID {
					continue
				}
				if !isIOSLeaseRecord(cand) {
					return iosTarget{}, envelope.New(envelope.CodeInvalidInput, "lease %s is on non-iOS slot %q", leaseID, cand.Serial)
				}
				if isRemoteLendLeaseRecord(cand) {
					return iosTarget{}, envelope.New(envelope.CodeHeldByOther, "slot %s is currently held by a remote lend session", cand.Serial).
						WithNextAction(env.Program + " lend status")
				}
				if cp, isParked := parked[cand.Serial]; isParked {
					return iosTarget{}, envelope.New(
						envelope.CodeCleanupPending,
						"slot %s is parked as cleanup_pending (%s)",
						cand.Serial, cp.Detail,
					).WithNextAction(env.Program + " unpark " + cand.Serial)
				}
				if cand.Owner != callerOwner {
					return iosTarget{}, envelope.New(
						envelope.CodeHeldByOther,
						"slot %s is leased by %q, not %q",
						cand.Serial, cand.Owner, callerOwner,
					).WithNextAction(env.Program + " ls --platform ios").
						WithDetails(map[string]any{"serial": cand.Serial, "owner": cand.Owner})
				}
				rec = cand
				matched = true
				break
			}
			if !matched {
				for _, s := range serials {
					cand := live[s]
					if isIOSLeaseRecord(cand) && !isRemoteLendLeaseRecord(cand) && cand.Owner == callerOwner {
						return iosTarget{}, envelope.New(
							envelope.CodeFenceMismatch,
							"slot %s active lease is %s (fence %d), does not match %s",
							cand.Serial, cand.LeaseID, cand.Fence, leaseID,
						).WithNextAction(env.Program + " ls --platform ios").
							WithDetails(map[string]any{
								"serial":           cand.Serial,
								"current_lease_id": cand.LeaseID,
								"current_fence":    cand.Fence,
							})
					}
				}
				return iosTarget{}, envelope.New(
					envelope.CodeNotFound,
					"no active local iOS lease matching %q",
					leaseID,
				).WithNextAction(env.Program + " ls --platform ios")
			}
		} else {
			var owned []store.LeaseRecord
			for _, s := range serials {
				cand := live[s]
				if isIOSLeaseRecord(cand) && !isRemoteLendLeaseRecord(cand) && cand.Owner == callerOwner {
					owned = append(owned, cand)
				}
			}
			switch len(owned) {
			case 1:
				rec = owned[0]
				if cp, isParked := parked[rec.Serial]; isParked {
					return iosTarget{}, envelope.New(
						envelope.CodeCleanupPending,
						"slot %s is parked as cleanup_pending (%s)",
						rec.Serial, cp.Detail,
					).WithNextAction(env.Program + " unpark " + rec.Serial)
				}
				if rec.ReplacedLeaseID != "" {
					return iosTarget{}, envelope.New(
						envelope.CodeFenceMismatch,
						"slot %s holds a takeover-replaced lease (fence %d); pass --lease or set DEVICE_SLOT_LEASE",
						rec.Serial, rec.Fence,
					).WithNextAction(env.Program + " ls --platform ios")
				}
			case 0:
				if ownerFlag != "" {
					return iosTarget{}, envelope.New(
						envelope.CodeNotFound,
						"no active local iOS lease held by owner %q",
						callerOwner,
					).WithNextAction(env.Program + " ls --platform ios")
				}
				// Backwards-compatible error code and hint when neither remote
				// socket nor local iOS lease is present.
				return iosTarget{}, envelope.New(
					envelope.CodeInvalidInput,
					"ios socket path or active local iOS lease is required: set DEVICE_SLOT_IOS_SOCKET (from `borrow --platform ios`), pass --socket, or acquire a local iOS lease (`lease --platform ios`)",
				)
			default:
				return iosTarget{}, envelope.New(
					envelope.CodeAmbiguousSlot,
					"multiple active local iOS leases held by %q; pass --serial or --lease",
					callerOwner,
				).WithNextAction(env.Program + " ls --platform ios")
			}
		}
	}

	kind := rec.Kind
	if kind == "" {
		if rec.DeviceSet != "" {
			kind = string(slot.KindSimulator)
		} else {
			kind = string(slot.KindPhysical)
		}
	}
	isSim := kind == string(slot.KindSimulator)
	var (
		devSet string
		target ios.Target
	)
	if isSim {
		devSet = rec.DeviceSet
		if devSet == "" {
			if envSet := env.Getenv("SIMULATOR_DEVICE_SET"); envSet != "" {
				devSet, err = ios.NormalizePath(envSet, env.Home, env.Cwd, "SIMULATOR_DEVICE_SET")
				if err != nil {
					return iosTarget{}, err
				}
			} else {
				devSet, err = ios.ResolveDeviceSet("", env.Getenv, env.Home, env.Cwd)
				if err != nil {
					return iosTarget{}, err
				}
			}
		}
		target = ios.Target{
			IsSimulator: true,
			UDID:        rec.Serial,
			DeviceSet:   devSet,
		}
	} else {
		target = ios.Target{
			IsSimulator:  false,
			UDID:         rec.UDID,
			CoreDeviceID: rec.Serial,
		}
	}
	if err := ios.ValidateTarget(target); err != nil {
		return iosTarget{}, err
	}
	return iosTarget{
		local:     true,
		serial:    rec.Serial,
		leaseID:   rec.LeaseID,
		owner:     rec.Owner,
		kind:      kind,
		deviceSet: devSet,
		target:    target,
	}, nil
}

func localIOSOps(env *registry.Env) (ios.Ops, string, error) {
	svc := servicesOf(env)
	var ops ios.Ops
	if svc.ios != nil {
		if o, ok := svc.ios.(ios.Ops); ok {
			ops = o
		}
	}
	if ops == nil {
		ops = ios.Runner{Environ: env.Environ()}
	}
	xcrunPath, err := ops.FindXcrun(env.Getenv)
	if err != nil {
		return nil, "", envelope.New(envelope.CodeCapabilityUnsupported, "xcrun is unavailable on this host: %v", err)
	}
	return ops, xcrunPath, nil
}

func localIOSOpContext() (context.Context, *ios.ProcessTracker, func()) {
	ctx, cancel := iosOpContext()
	tracker := ios.NewProcessTracker()
	stopWatch := context.AfterFunc(ctx, func() {
		_ = tracker.Abort(envelope.CodePreempted)
	})
	cleanup := func() {
		stopWatch()
		cancel()
		_ = tracker.Abort(envelope.CodeLeaseExpired)
	}
	return ctx, tracker, cleanup
}

func makeLocalIOSStagingDir(prefix string) (string, func(), error) {
	dir, err := os.MkdirTemp("", prefix)
	if err != nil {
		return "", nil, envelope.New(envelope.CodeInternal, "create local iOS staging dir: %v", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, envelope.New(envelope.CodeInternal, "chmod local iOS staging dir: %v", err)
	}
	return dir, func() { _ = os.RemoveAll(dir) }, nil
}

func resolveLocalCLIPath(env *registry.Env, raw string) (string, error) {
	if raw == "" {
		return "", envelope.New(envelope.CodeInvalidInput, "path cannot be empty")
	}
	if filepath.IsAbs(raw) {
		return filepath.Clean(raw), nil
	}
	if env.Cwd == "" {
		return "", envelope.New(envelope.CodeUsageError, "cannot resolve relative path %q without working directory", raw)
	}
	return filepath.Clean(filepath.Join(env.Cwd, raw)), nil
}

func iosOpContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), unix.SIGINT, unix.SIGTERM)
}

func parseIOSEnvFlag(raw string) (map[string]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	out := map[string]string{}
	for _, pair := range strings.Split(raw, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		k, v, ok := strings.Cut(pair, "=")
		if !ok || k == "" {
			return nil, envelope.New(envelope.CodeInvalidInput, "invalid --env entry %q (expected KEY=VALUE)", sanitize.Strip(pair))
		}
		out[k] = v
	}
	if err := ioscap.ValidateEnv(out); err != nil {
		return nil, err
	}
	return out, nil
}

func runIOSInfo(env *registry.Env, in registry.Input) (registry.Result, error) {
	tgt, err := resolveIOSTarget(env, in)
	if err != nil {
		return registry.Result{}, err
	}
	if in.Bool("dry-run") {
		return ok(tgt.dryRunPayload(ioscap.OpInfo, nil))
	}
	if tgt.local {
		ops, xcrunPath, err := localIOSOps(env)
		if err != nil {
			return registry.Result{}, err
		}
		ctx, tracker, done := localIOSOpContext()
		defer done()
		det, err := ops.DeviceInfo(ctx, tracker, xcrunPath, tgt.target)
		if err != nil {
			return registry.Result{}, err
		}
		return ok(ioscap.DeviceInfo{
			Platform:   "ios",
			DeviceKind: tgt.kind,
			Name:       det.Name,
			Model:      det.Model,
			OSVersion:  det.OSVersion,
			State:      det.State,
			BootPhase:  "ready",
		})
	}
	ctx, cancel := iosOpContext()
	defer cancel()
	info, err := ioscap.NewLocalClient(tgt.socket).Info(ctx)
	if err != nil {
		return registry.Result{}, err
	}
	return ok(info)
}

func textIOSInfo(d any) string {
	switch v := d.(type) {
	case ioscap.DeviceInfo:
		return fmt.Sprintf("platform=%s kind=%s model=%s os=%s state=%s wda=%s boot_phase=%s",
			v.Platform, v.DeviceKind, v.Model, v.OSVersion, v.State, v.WDAEligibility, v.BootPhase)
	default:
		return fmt.Sprintf("%v", v)
	}
}

func runIOSApps(env *registry.Env, in registry.Input) (registry.Result, error) {
	tgt, err := resolveIOSTarget(env, in)
	if err != nil {
		return registry.Result{}, err
	}
	if in.Bool("dry-run") {
		return ok(tgt.dryRunPayload(ioscap.OpApps, nil))
	}
	if tgt.local {
		ops, xcrunPath, err := localIOSOps(env)
		if err != nil {
			return registry.Result{}, err
		}
		ctx, tracker, done := localIOSOpContext()
		defer done()
		raw, err := ops.ListApps(ctx, tracker, xcrunPath, tgt.target)
		if err != nil {
			return registry.Result{}, err
		}
		apps := make([]ioscap.AppInfo, 0, len(raw))
		for _, a := range raw {
			apps = append(apps, ioscap.AppInfo{
				BundleID: a.BundleID,
				Name:     a.Name,
				Version:  a.Version,
				AppType:  a.AppType,
			})
		}
		return ok(map[string]any{"apps": apps, "count": len(apps)})
	}
	ctx, cancel := iosOpContext()
	defer cancel()
	apps, err := ioscap.NewLocalClient(tgt.socket).Apps(ctx)
	if err != nil {
		return registry.Result{}, err
	}
	return ok(map[string]any{"apps": apps, "count": len(apps)})
}

func textIOSApps(d any) string {
	m, ok := d.(map[string]any)
	if !ok {
		return fmt.Sprintf("%v", d)
	}
	apps, _ := m["apps"].([]ioscap.AppInfo)
	var b strings.Builder
	for _, a := range apps {
		fmt.Fprintf(&b, "%s", a.BundleID)
		if a.Name != "" {
			fmt.Fprintf(&b, "\t%s", a.Name)
		}
		if a.Version != "" {
			fmt.Fprintf(&b, "\t%s", a.Version)
		}
		if a.AppType != "" {
			fmt.Fprintf(&b, "\t[%s]", a.AppType)
		}
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

func detectInstallFormat(localPath string) (format string, isDir bool, err error) {
	st, err := os.Stat(localPath)
	if err != nil {
		return "", false, envelope.New(envelope.CodeNotFound, "stat install input %s: %v", localPath, err)
	}
	low := strings.ToLower(localPath)
	if st.IsDir() {
		if !strings.HasSuffix(low, ".app") {
			return "", true, envelope.New(envelope.CodeInvalidInput, "install directory must end with .app, got %q", filepath.Base(localPath))
		}
		return ioscap.ArchiveFormatTar, true, nil
	}
	switch {
	case strings.HasSuffix(low, ".ipa"):
		return ioscap.ArchiveFormatIPA, false, nil
	case strings.HasSuffix(low, ".tar.gz") || strings.HasSuffix(low, ".tgz"):
		return ioscap.ArchiveFormatTarGz, false, nil
	case strings.HasSuffix(low, ".tar"):
		return ioscap.ArchiveFormatTar, false, nil
	default:
		return "", false, envelope.New(envelope.CodeInvalidInput, "unsupported install artifact %q (expected .app dir, .tar, .tar.gz, or .ipa)", filepath.Base(localPath))
	}
}

func runIOSInstall(env *registry.Env, in registry.Input) (registry.Result, error) {
	tgt, err := resolveIOSTarget(env, in)
	if err != nil {
		return registry.Result{}, err
	}
	localPath, err := resolveLocalCLIPath(env, in.Arg("path"))
	if err != nil {
		return registry.Result{}, err
	}
	format, isDir, err := detectInstallFormat(localPath)
	if err != nil {
		return registry.Result{}, err
	}
	if in.Bool("dry-run") {
		return ok(tgt.dryRunPayload(ioscap.OpInstall, map[string]any{"path": localPath, "format": format}))
	}
	if tgt.local {
		ops, xcrunPath, err := localIOSOps(env)
		if err != nil {
			return registry.Result{}, err
		}
		stageParent, rmStageParent, err := makeLocalIOSStagingDir("ds-ios-local-stage-*")
		if err != nil {
			return registry.Result{}, err
		}
		defer rmStageParent()

		var staged *ioscap.StagedApp
		if isDir {
			pr, pw := io.Pipe()
			packErrCh := make(chan error, 1)
			go func() {
				perr := ioscap.PackAppDirToTar(localPath, pw)
				_ = pw.CloseWithError(perr)
				packErrCh <- perr
			}()
			s, serr := ioscap.StageInstallArchive(stageParent, format, pr, ioscap.MaxInstallArchiveBytes)
			_ = pr.Close()
			perr := <-packErrCh
			if serr != nil {
				if perr != nil && envelope.As(perr).Code == envelope.CodeInvalidInput {
					return registry.Result{}, perr
				}
				return registry.Result{}, serr
			}
			if perr != nil {
				s.Cleanup()
				return registry.Result{}, perr
			}
			staged = s
		} else {
			f, ferr := os.Open(localPath)
			if ferr != nil {
				return registry.Result{}, envelope.New(envelope.CodeNotFound, "open install archive %s: %v", localPath, ferr)
			}
			defer f.Close()
			s, serr := ioscap.StageInstallArchive(stageParent, format, f, ioscap.MaxInstallArchiveBytes)
			if serr != nil {
				return registry.Result{}, serr
			}
			staged = s
		}
		defer staged.Cleanup()

		ctx, tracker, done := localIOSOpContext()
		defer done()
		if err := ops.InstallApp(ctx, tracker, xcrunPath, tgt.target, staged.AppPath); err != nil {
			return registry.Result{}, err
		}
		return ok(map[string]any{"op": ioscap.OpInstall, "installed": true, "format": format})
	}

	ctx, cancel := iosOpContext()
	defer cancel()

	client := ioscap.NewLocalClient(tgt.socket)
	if isDir {
		pr, pw := io.Pipe()
		packErrCh := make(chan error, 1)
		go func() {
			perr := ioscap.PackAppDirToTar(localPath, pw)
			_ = pw.CloseWithError(perr)
			packErrCh <- perr
		}()
		ierr := client.Install(ctx, format, pr)
		_ = pr.Close()
		perr := <-packErrCh
		if ierr != nil {
			return registry.Result{}, ierr
		}
		if perr != nil {
			return registry.Result{}, perr
		}
	} else {
		f, err := os.Open(localPath)
		if err != nil {
			return registry.Result{}, envelope.New(envelope.CodeNotFound, "open install archive %s: %v", localPath, err)
		}
		defer f.Close()
		if err := client.Install(ctx, format, f); err != nil {
			return registry.Result{}, err
		}
	}
	return ok(map[string]any{"op": ioscap.OpInstall, "installed": true, "format": format})
}

func runIOSUninstall(env *registry.Env, in registry.Input) (registry.Result, error) {
	tgt, err := resolveIOSTarget(env, in)
	if err != nil {
		return registry.Result{}, err
	}
	bundleID := in.Arg("bundle-id")
	if err := ioscap.ValidateBundleID(bundleID); err != nil {
		return registry.Result{}, err
	}
	if in.Bool("dry-run") {
		return ok(tgt.dryRunPayload(ioscap.OpUninstall, map[string]any{"bundle_id": bundleID}))
	}
	if tgt.local {
		ops, xcrunPath, err := localIOSOps(env)
		if err != nil {
			return registry.Result{}, err
		}
		ctx, tracker, done := localIOSOpContext()
		defer done()
		if err := ops.UninstallApp(ctx, tracker, xcrunPath, tgt.target, bundleID); err != nil {
			return registry.Result{}, err
		}
		return ok(map[string]any{"op": ioscap.OpUninstall, "bundle_id": bundleID, "uninstalled": true})
	}
	ctx, cancel := iosOpContext()
	defer cancel()
	if err := ioscap.NewLocalClient(tgt.socket).Uninstall(ctx, bundleID); err != nil {
		return registry.Result{}, err
	}
	return ok(map[string]any{"op": ioscap.OpUninstall, "bundle_id": bundleID, "uninstalled": true})
}

func runIOSLaunch(env *registry.Env, in registry.Input) (registry.Result, error) {
	tgt, err := resolveIOSTarget(env, in)
	if err != nil {
		return registry.Result{}, err
	}
	bundleID := in.Arg("bundle-id")
	if err := ioscap.ValidateBundleID(bundleID); err != nil {
		return registry.Result{}, err
	}
	childEnv, err := parseIOSEnvFlag(in.Str("env"))
	if err != nil {
		return registry.Result{}, err
	}
	req := ioscap.Request{
		Op:                ioscap.OpLaunch,
		BundleID:          bundleID,
		Args:              in.Tail(),
		Env:               childEnv,
		TerminateExisting: in.Bool("terminate-existing"),
		Console:           in.Bool("console"),
	}
	if in.Bool("dry-run") {
		return ok(tgt.dryRunPayload(ioscap.OpLaunch, map[string]any{
			"bundle_id":          bundleID,
			"args":               req.Args,
			"terminate_existing": req.TerminateExisting,
			"console":            req.Console,
		}))
	}

	var consoleOut io.Writer
	if req.Console {
		consoleOut = env.Streams.Out
	}
	var pid int
	if tgt.local {
		ops, xcrunPath, err := localIOSOps(env)
		if err != nil {
			return registry.Result{}, err
		}
		ctx, tracker, done := localIOSOpContext()
		defer done()
		lres, err := ops.LaunchApp(ctx, tracker, xcrunPath, tgt.target, ios.LaunchOptions{
			BundleID:          req.BundleID,
			Args:              req.Args,
			Env:               req.Env,
			TerminateExisting: req.TerminateExisting,
			Console:           req.Console,
		}, consoleOut)
		if err != nil {
			return registry.Result{}, err
		}
		pid = lres.PID
	} else {
		ctx, cancel := iosOpContext()
		defer cancel()
		pid, err = ioscap.NewLocalClient(tgt.socket).Launch(ctx, req, consoleOut)
		if err != nil {
			return registry.Result{}, err
		}
	}
	if req.Console {
		zero := 0
		return registry.Result{RawExit: &zero}, nil
	}
	return ok(map[string]any{"op": ioscap.OpLaunch, "bundle_id": bundleID, "pid": pid})
}

func textIOSLaunch(d any) string {
	m, ok := d.(map[string]any)
	if !ok {
		return fmt.Sprintf("%v", d)
	}
	if pid, _ := m["pid"].(int); pid > 0 {
		return fmt.Sprintf("launched %v (pid %d)", m["bundle_id"], pid)
	}
	return fmt.Sprintf("launched %v", m["bundle_id"])
}

func runIOSTerminate(env *registry.Env, in registry.Input) (registry.Result, error) {
	tgt, err := resolveIOSTarget(env, in)
	if err != nil {
		return registry.Result{}, err
	}
	bundleID := in.Arg("bundle-id")
	if err := ioscap.ValidateBundleID(bundleID); err != nil {
		return registry.Result{}, err
	}
	if in.Bool("dry-run") {
		return ok(tgt.dryRunPayload(ioscap.OpTerminate, map[string]any{"bundle_id": bundleID}))
	}
	if tgt.local {
		ops, xcrunPath, err := localIOSOps(env)
		if err != nil {
			return registry.Result{}, err
		}
		ctx, tracker, done := localIOSOpContext()
		defer done()
		if err := ops.TerminateApp(ctx, tracker, xcrunPath, tgt.target, bundleID); err != nil {
			return registry.Result{}, err
		}
		return ok(map[string]any{"op": ioscap.OpTerminate, "bundle_id": bundleID, "terminated": true})
	}
	ctx, cancel := iosOpContext()
	defer cancel()
	if err := ioscap.NewLocalClient(tgt.socket).Terminate(ctx, bundleID); err != nil {
		return registry.Result{}, err
	}
	return ok(map[string]any{"op": ioscap.OpTerminate, "bundle_id": bundleID, "terminated": true})
}

func runIOSLogs(env *registry.Env, in registry.Input) (registry.Result, error) {
	tgt, err := resolveIOSTarget(env, in)
	if err != nil {
		return registry.Result{}, err
	}
	bundleID := in.Arg("bundle-id")
	if err := ioscap.ValidateBundleID(bundleID); err != nil {
		return registry.Result{}, err
	}
	dur := in.Duration("duration")
	maxBytes := int64(in.Int("max-bytes"))
	outFlag := in.Str("out")
	if in.Bool("dry-run") {
		return ok(tgt.dryRunPayload(ioscap.OpLogs, map[string]any{
			"bundle_id":   bundleID,
			"duration_ms": dur.Milliseconds(),
			"max_bytes":   maxBytes,
		}))
	}

	var (
		ops       ios.Ops
		xcrunPath string
	)
	if tgt.local {
		ops, xcrunPath, err = localIOSOps(env)
		if err != nil {
			return registry.Result{}, err
		}
	}

	dst := env.Streams.Out
	var (
		outPath string
		tmpFile *os.File
		tmpPath string
	)
	if outFlag != "" {
		var perr error
		outPath, perr = resolveLocalCLIPath(env, outFlag)
		if perr != nil {
			return registry.Result{}, perr
		}
		f, ferr := os.CreateTemp(filepath.Dir(outPath), ".device-slot-logs-*")
		if ferr != nil {
			return registry.Result{}, envelope.New(envelope.CodeInternal, "create temporary logs output near %s: %v", outPath, ferr)
		}
		tmpPath = f.Name()
		tmpFile = f
		dst = f
	}

	if tgt.local {
		ctx, tracker, done := localIOSOpContext()
		err = ops.StreamLogs(ctx, tracker, xcrunPath, tgt.target, ios.LogsOptions{
			BundleID: bundleID,
			Duration: dur,
			MaxBytes: maxBytes,
		}, dst)
		done()
	} else {
		ctx, cancel := iosOpContext()
		err = ioscap.NewLocalClient(tgt.socket).Logs(ctx, ioscap.Request{
			Op:         ioscap.OpLogs,
			BundleID:   bundleID,
			DurationMS: dur.Milliseconds(),
			MaxBytes:   maxBytes,
		}, dst)
		cancel()
	}

	if tmpFile != nil {
		cerr := tmpFile.Close()
		if err != nil {
			_ = os.Remove(tmpPath)
			return registry.Result{}, err
		}
		if cerr != nil {
			_ = os.Remove(tmpPath)
			return registry.Result{}, envelope.New(envelope.CodeInternal, "close temporary logs output: %v", cerr)
		}
		if rerr := publishPrivateTempFile(tmpPath, outPath, 0o600); rerr != nil {
			_ = os.Remove(tmpPath)
			return registry.Result{}, rerr
		}
		return ok(map[string]any{"op": ioscap.OpLogs, "bundle_id": bundleID, "out": outFlag})
	}
	if err != nil {
		return registry.Result{}, err
	}
	zero := 0
	return registry.Result{RawExit: &zero}, nil
}

func runIOSScreenshot(env *registry.Env, in registry.Input) (registry.Result, error) {
	tgt, err := resolveIOSTarget(env, in)
	if err != nil {
		return registry.Result{}, err
	}
	outFlag := in.Str("out")
	if in.Bool("dry-run") {
		return ok(tgt.dryRunPayload(ioscap.OpScreenshot, map[string]any{"out": outFlag}))
	}

	var pngBytes []byte
	if tgt.local {
		ops, xcrunPath, err := localIOSOps(env)
		if err != nil {
			return registry.Result{}, err
		}
		tmpDir, rmTmpDir, err := makeLocalIOSStagingDir("ds-ios-local-shot-*")
		if err != nil {
			return registry.Result{}, err
		}
		defer rmTmpDir()
		ctx, tracker, done := localIOSOpContext()
		defer done()
		pngBytes, err = ops.Screenshot(ctx, tracker, xcrunPath, tgt.target, tmpDir)
		if err != nil {
			return registry.Result{}, err
		}
		if int64(len(pngBytes)) > ioscap.MaxScreenshotBytes {
			return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "screenshot exceeds %d byte cap", ioscap.MaxScreenshotBytes)
		}
	} else {
		ctx, cancel := iosOpContext()
		defer cancel()
		pngBytes, err = ioscap.NewLocalClient(tgt.socket).Screenshot(ctx)
		if err != nil {
			return registry.Result{}, err
		}
	}

	if outFlag != "" {
		outPath, perr := resolveLocalCLIPath(env, outFlag)
		if perr != nil {
			return registry.Result{}, perr
		}
		if err := os.WriteFile(outPath, pngBytes, 0o644); err != nil {
			return registry.Result{}, envelope.New(envelope.CodeInternal, "write screenshot %s: %v", outPath, err)
		}
		return ok(map[string]any{
			"op":         ioscap.OpScreenshot,
			"out":        outPath,
			"bytes":      len(pngBytes),
			"media_type": "image/png",
		})
	}
	return ok(map[string]any{
		"op":         ioscap.OpScreenshot,
		"bytes":      len(pngBytes),
		"media_type": "image/png",
		"png_base64": base64.StdEncoding.EncodeToString(pngBytes),
	})
}

func textIOSScreenshot(d any) string {
	m, ok := d.(map[string]any)
	if !ok {
		return fmt.Sprintf("%v", d)
	}
	if out, _ := m["out"].(string); out != "" {
		return fmt.Sprintf("wrote %v bytes to %s", m["bytes"], out)
	}
	return fmt.Sprintf("captured %v bytes (image/png)", m["bytes"])
}

func runIOSPull(env *registry.Env, in registry.Input) (registry.Result, error) {
	tgt, err := resolveIOSTarget(env, in)
	if err != nil {
		return registry.Result{}, err
	}
	bundleID := in.Arg("bundle-id")
	if err := ioscap.ValidateBundleID(bundleID); err != nil {
		return registry.Result{}, err
	}
	relPath, err := ioscap.ValidateRelPath(in.Arg("remote-path"))
	if err != nil {
		return registry.Result{}, err
	}
	localPath, err := resolveLocalCLIPath(env, in.Arg("local-path"))
	if err != nil {
		return registry.Result{}, err
	}
	if in.Bool("dry-run") {
		return ok(tgt.dryRunPayload(ioscap.OpPull, map[string]any{
			"bundle_id":   bundleID,
			"remote_path": relPath,
			"local_path":  localPath,
		}))
	}

	var (
		ops       ios.Ops
		xcrunPath string
		tmpDir    string
		rmTmpDir  func()
	)
	if tgt.local {
		ops, xcrunPath, err = localIOSOps(env)
		if err != nil {
			return registry.Result{}, err
		}
		tmpDir, rmTmpDir, err = makeLocalIOSStagingDir("ds-ios-local-pull-*")
		if err != nil {
			return registry.Result{}, err
		}
		defer rmTmpDir()
	}

	tmpFile, err := os.CreateTemp(filepath.Dir(localPath), ".device-slot-pull-*")
	if err != nil {
		return registry.Result{}, envelope.New(envelope.CodeInternal, "create temporary pull destination near %s: %v", localPath, err)
	}
	tmpPath := tmpFile.Name()

	var (
		n    int64
		perr error
	)
	if tgt.local {
		ctx, tracker, done := localIOSOpContext()
		n, perr = ops.PullFile(ctx, tracker, xcrunPath, tgt.target, bundleID, relPath, tmpDir, tmpFile)
		done()
	} else {
		ctx, cancel := iosOpContext()
		n, perr = ioscap.NewLocalClient(tgt.socket).Pull(ctx, bundleID, relPath, tmpFile)
		cancel()
	}
	cerr := tmpFile.Close()
	if perr != nil {
		_ = os.Remove(tmpPath)
		return registry.Result{}, perr
	}
	if cerr != nil {
		_ = os.Remove(tmpPath)
		return registry.Result{}, envelope.New(envelope.CodeInternal, "close temporary pull destination: %v", cerr)
	}
	if err := publishPrivateTempFile(tmpPath, localPath, 0o666); err != nil {
		_ = os.Remove(tmpPath)
		return registry.Result{}, err
	}
	return ok(map[string]any{
		"op":          ioscap.OpPull,
		"bundle_id":   bundleID,
		"remote_path": relPath,
		"local_path":  localPath,
		"bytes":       n,
	})
}

// publishPrivateTempFile atomically renames a 0600 temporary file onto destPath
// while preserving an existing destination file's permissions and respecting
// the process umask when creating a new file (without exposing payload bytes
// under a broader mode during transfer or mutating process-global umask).
func publishPrivateTempFile(tmpPath, destPath string, createMode os.FileMode) error {
	targetPerm := createMode & 0o777
	if st, err := os.Stat(destPath); err == nil {
		targetPerm = st.Mode().Perm()
	} else if os.IsNotExist(err) {
		if createMode == 0o600 {
			targetPerm = 0o600
		} else {
			if umaskPerm, ok := probeUmaskFilePerm(filepath.Dir(destPath), createMode); ok {
				targetPerm = umaskPerm
			} else {
				targetPerm = 0o600
			}
		}
	} else {
		return envelope.New(envelope.CodeInternal, "stat destination %s: %v", destPath, err)
	}
	if targetPerm != 0o600 {
		if err := os.Chmod(tmpPath, targetPerm); err != nil {
			return envelope.New(envelope.CodeInternal, "chmod destination %s: %v", destPath, err)
		}
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return envelope.New(envelope.CodeInternal, "move output into %s: %v", destPath, err)
	}
	return nil
}

// probeUmaskFilePerm creates and immediately removes an empty 0-byte file with
// createMode to read the exact kernel-applied (createMode &^ umask) permission
// without touching process-global umask.
func probeUmaskFilePerm(dir string, createMode os.FileMode) (os.FileMode, bool) {
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return 0, false
	}
	probePath := filepath.Join(dir, ".device-slot-mode-"+hex.EncodeToString(rnd[:]))
	f, err := os.OpenFile(probePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, createMode)
	if err != nil {
		return 0, false
	}
	st, serr := f.Stat()
	_ = f.Close()
	_ = os.Remove(probePath)
	if serr != nil {
		return 0, false
	}
	return st.Mode().Perm(), true
}

func runIOSPush(env *registry.Env, in registry.Input) (registry.Result, error) {
	tgt, err := resolveIOSTarget(env, in)
	if err != nil {
		return registry.Result{}, err
	}
	bundleID := in.Arg("bundle-id")
	if err := ioscap.ValidateBundleID(bundleID); err != nil {
		return registry.Result{}, err
	}
	localPath, err := resolveLocalCLIPath(env, in.Arg("local-path"))
	if err != nil {
		return registry.Result{}, err
	}
	relPath, err := ioscap.ValidateRelPath(in.Arg("remote-path"))
	if err != nil {
		return registry.Result{}, err
	}
	st, err := os.Stat(localPath)
	if err != nil {
		return registry.Result{}, envelope.New(envelope.CodeNotFound, "stat local file %s: %v", localPath, err)
	}
	if !st.Mode().IsRegular() {
		return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "push source %s must be a regular file", localPath)
	}
	if in.Bool("dry-run") {
		return ok(tgt.dryRunPayload(ioscap.OpPush, map[string]any{
			"bundle_id":   bundleID,
			"local_path":  localPath,
			"remote_path": relPath,
		}))
	}
	f, err := os.Open(localPath)
	if err != nil {
		return registry.Result{}, envelope.New(envelope.CodeNotFound, "open local file %s: %v", localPath, err)
	}
	defer f.Close()

	var (
		n    int64
		perr error
	)
	if tgt.local {
		ops, xcrunPath, err := localIOSOps(env)
		if err != nil {
			return registry.Result{}, err
		}
		tmpDir, rmTmpDir, err := makeLocalIOSStagingDir("ds-ios-local-push-*")
		if err != nil {
			return registry.Result{}, err
		}
		defer rmTmpDir()
		ctx, tracker, done := localIOSOpContext()
		n, perr = ops.PushFile(ctx, tracker, xcrunPath, tgt.target, bundleID, relPath, tmpDir, f, ioscap.MaxPushFileBytes)
		done()
	} else {
		ctx, cancel := iosOpContext()
		n, perr = ioscap.NewLocalClient(tgt.socket).Push(ctx, bundleID, relPath, f)
		cancel()
	}
	if perr != nil {
		return registry.Result{}, perr
	}
	return ok(map[string]any{
		"op":          ioscap.OpPush,
		"bundle_id":   bundleID,
		"local_path":  localPath,
		"remote_path": relPath,
		"bytes":       n,
	})
}

func textIOSAction(d any) string {
	m, ok := d.(map[string]any)
	if !ok {
		return fmt.Sprintf("%v", d)
	}
	return fmt.Sprintf("ios %v ok", m["op"])
}

func textIOSFileTransfer(d any) string {
	m, ok := d.(map[string]any)
	if !ok {
		return fmt.Sprintf("%v", d)
	}
	return fmt.Sprintf("ios %v: %v bytes (%v <-> %v)", m["op"], m["bytes"], m["local_path"], m["remote_path"])
}
