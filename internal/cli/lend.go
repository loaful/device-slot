package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/androidhost"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/ioshost"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/lock"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/slot"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
	"github.com/loaful/device-slot/internal/upgrade"
)

func lendGroup() registry.Group {
	return registry.Group{
		Name:    "lend",
		Summary: "lend a local Android or iOS device via click-to-lend invitations",
	}
}

func lendVerbs(program string) []*registry.Verb {
	return []*registry.Verb{
		{
			Path:       []string{"lend", "setup"},
			Summary:    "configure trusted click-to-lend brokers, adb path, keep-awake default, and macOS URL-handler applet",
			Mutating:   true,
			Idempotent: true,
			Flags: []registry.Flag{
				{Name: "broker", Kind: registry.FlagString, Input: sanitize.SingleLine, Help: "add and trust an exact broker URL (https/wss; loopback http/ws for tests)"},
				{Name: "remove-broker", Kind: registry.FlagString, Input: sanitize.SingleLine, Help: "remove a previously configured broker URL"},
				{Name: "adb-path", Kind: registry.FlagString, Input: sanitize.Path, Help: "record an explicit absolute path to the adb binary for lend discovery"},
				{Name: "clear-adb-path", Kind: registry.FlagBool, Help: "clear a previously recorded adb_path"},
				{Name: "max-ttl", Kind: registry.FlagDuration, MinDur: lend.MinLeaseTTL, MaxDur: lend.MaxLeaseTTL, Help: "maximum duration this host will grant per lend (default 30m, hard cap 2h)"},
				{Name: "transport", Kind: registry.FlagString, Input: sanitize.Name, Help: "default owner transport policy persisted in lend/config.json: auto (default), direct, or relay"},
				{Name: "stun", Kind: registry.FlagString, Input: sanitize.SingleLine, Help: "local STUN server URI (stun:host[:port]) persisted in lend/config.json and enabling STUN; never accepted from peer"},
				{Name: "no-stun", Kind: registry.FlagBool, Help: "disable STUN gathering on this host (persisted in lend/config.json; cannot be combined with --stun)"},
				{Name: "turn-uri", Kind: registry.FlagString, Input: sanitize.SingleLine, Help: "owner-only TURN/UDP server URI (turn:host[:port]) persisted in lend/config.json (UDP only; requires --turn-secret-stdin unless a secret is already saved; never echoed or sent to peer)"},
				{Name: "turn-secret-stdin", Kind: registry.FlagBool, Help: "read owner-scoped TURN REST shared secret on stdin (never argv) for local short-lived HMAC-SHA1 credential derivation"},
				{Name: "clear-turn", Kind: registry.FlagBool, Help: "clear configured TURN URI and shared secret from lend/config.json"},
				{Name: "keep-awake", Kind: registry.FlagString, Input: sanitize.Name, Help: "default keep-awake checkbox state on the macOS lend page: on (default) or off"},
				{Name: "ios", Kind: registry.FlagBool, Help: "macOS: prepare iOS screens and input: WebDriverAgent (fetch pinned archive or use --wda-project, build simulator runner, and build signed physical runner when --apple-team-id is set) and, on Apple silicon, sim-video for H.264 of simulators (fetch pinned archive; not with --wda-project)"},
				{Name: "apple-team-id", Kind: registry.FlagString, Input: sanitize.ID, Help: "10-character [A-Z0-9] Apple Team ID for automatic signing of the physical iPhone WDA runner (requires --ios)"},
				{Name: "wda-bundle-id", Kind: registry.FlagString, Input: sanitize.SingleLine, Help: "reverse-DNS bundle identifier for WDA (default: com.loaful.device-slot.wda.<lower-team>; requires --ios)"},
				{Name: "wda-project", Kind: registry.FlagString, Input: sanitize.Path, Help: "local WebDriverAgent directory or .tar.gz archive override (zero network fetch; requires --ios)"},
				{Name: "sim-wda-port", Kind: registry.FlagInt, Min: 1, Max: 65535, Help: "fixed per-host loopback port for simulator WDA HTTP (default 8100; requires --ios)"},
				{Name: "sim-mjpeg-port", Kind: registry.FlagInt, Min: 1, Max: 65535, Help: "fixed per-host loopback port for simulator WDA MJPEG (default 9100; requires --ios)"},
				{Name: "uninstall", Kind: registry.FlagBool, Help: "macOS: unregister and remove ~/Applications/device-slot Approver.app without modifying lend/config.json"},
				{Name: "dry-run", Kind: registry.FlagBool, Help: "validate and preview config, applet install/uninstall, iOS WDA plan, and adb health without writing, fetching, or building"},
			},
			Guardrails: []string{
				"writes only <stateDir>/lend/config.json (0600, atomic, strict, versioned), ~/Applications/device-slot Approver.app on macOS, and <stateDir>/ios/ when --ios is passed",
				"without --ios, lend setup performs zero download or build; --ios --dry-run previews without fetching or building",
				"opt-in --ios fetch verifies the compiled-in SHA-256 of pinned appium/WebDriverAgent and facebook/idb (sim-video alone is kept) over https and extracts root-confined; pass --wda-project for zero-network builds",
				"--ios compiles the embedded source of the video helper (H.264 of WebDriverAgent's pictures, for an iPhone and for a simulator without sim-video) with swiftc; a failure is a warning, and those screens stay MJPEG",
				"persists only non-secret ios_wda identifiers (team id, bundle id, version, ports) in lend/config.json v1; never stores certificates, keys, thumbprints, or readiness booleans",
				"validates broker URLs strictly (https/wss, no userinfo/query/fragment; loopback http/ws for tests)",
				"on macOS checks adb as a GUI-launched process sees it and records a working non-standard adb_path automatically; --dry-run reports adb health and never fails only because adb is missing",
				"off macOS, the applet section reports capability_unsupported with next_action while cross-platform config and adb health still succeed",
				"--uninstall removes only a marker-verified device-slot Approver.app bundle on macOS and cannot be combined with config-mutating flags",
				"rerunning with identical settings and a healthy applet reports changed: false",
			},
			Examples: []string{
				program + " lend setup --broker https://relay.example.com/slot",
				program + " lend setup --ios --dry-run",
				program + " lend setup --ios --apple-team-id ABCDE12345",
				program + " lend setup --broker https://relay.example.com/slot --keep-awake off --dry-run",
				program + " lend setup --uninstall",
			},
			Run:  runLendSetup,
			Text: textLendSetup,
		},
		{
			Path:       []string{"lend", "accept"},
			Summary:    "accept a click-to-lend invitation link on stdin and serve one ephemeral phone lend",
			Mutating:   true,
			Idempotent: false,
			Flags: []registry.Flag{
				{Name: "gui", Kind: registry.FlagBool, Help: "macOS only: open the ephemeral loopback lend page in the default browser instead of prompting on a TTY (used by the URL-handler applet)"},
			},
			Guardrails: []string{
				"reads the invitation link on stdin only (never in argv) and never logs or echoes the raw link or seed I",
				"refuses any broker not explicitly configured via `lend setup --broker <url>` with zero DNS, dial, or redirects",
				"requires interactive terminal consent (or --gui on macOS opening the ephemeral 127.0.0.1 lend page after TLS + Request verification); no flag, env var, or config key bypasses consent",
				"lists devices matching the caller's platform/kind filter (physical phones and virtual devices under the host-wide virtual-device mutex), shares pool.lock and monotonic fences with local leases, and exits cleanly with zero workers/listeners/sockets left",
			},
			Examples: []string{
				program + " lend accept",
				program + " lend accept --gui",
			},
			Run:  runLendAccept,
			Text: textLendAccept,
		},
		lendOfferVerb(program),
		{
			Path:    []string{"lend", "status"},
			Summary: "list active click-to-lend leases from pool lease files and recent ended lends, or reopen live lend pages on macOS",
			Flags: []registry.Flag{
				{Name: "open", Kind: registry.FlagBool, Help: "macOS: ask each live lend over its LeaseControlSocket for a fresh lend page URL and open it"},
				{Name: "gui", Kind: registry.FlagBool, Help: "macOS (with --open): show a native dialog if nothing is currently lent (used by the Finder applet)"},
			},
			Guardrails: []string{
				"read-only: never creates state directories, lock files, or config files",
				"--open mints fresh single-use #boot= URLs strictly in memory over each live lend's 0600 control socket and opens them via stdin (never argv); off macOS fails with capability_unsupported",
			},
			Examples: []string{
				program + " lend status",
				program + " --json lend status",
				program + " lend status --open",
			},
			Run:  runLendStatus,
			Text: textLendStatus,
		},
		{
			Path:       []string{"lend", "stop"},
			Summary:    "stop a live click-to-lend worker via its generation-bound control socket",
			Mutating:   true,
			Idempotent: false,
			Args: []registry.Arg{
				{Name: "slot", Kind: sanitize.ID, Required: false, Help: "device serial of the live lend to stop (optional when only one lend is active)"},
			},
			Flags: []registry.Flag{
				{Name: "slot", Kind: registry.FlagString, Input: sanitize.ID, Help: "device serial of the live lend to stop"},
				{Name: "lease", Kind: registry.FlagString, Input: sanitize.ID, Help: "require exact matching lease id"},
				{Name: "fence", Kind: registry.FlagUint64, Min: 1, Help: "require exact matching generation fence"},
				{Name: "dry-run", Kind: registry.FlagBool, Help: "resolve and preview the live lend generation that would be stopped without revoking"},
			},
			Guardrails: []string{
				"revokes strictly through the live worker's 0600 AF_UNIX control socket (RequestControlRevoke); never kills a PID read from a file",
				"refuses stale generation (--lease/--fence mismatch) with fence_mismatch and never touches a newer generation",
			},
			Examples: []string{
				program + " lend stop",
				program + " lend stop R3CT101234 --lease sl-abc123 --fence 4",
			},
			Run:  runLendStop,
			Text: textLendStop,
		},
	}
}

// --- lend setup ---

type lendADBHealth struct {
	ResolvedPath     string              `json:"resolved_path,omitempty"`
	Source           string              `json:"source,omitempty"`
	Available        bool                `json:"available"`
	GUIAvailable     *bool               `json:"gui_available,omitempty"`
	GUIResolvedPath  string              `json:"gui_resolved_path,omitempty"`
	GUIError         string              `json:"gui_error,omitempty"`
	AutoRecordedPath string              `json:"auto_recorded_path,omitempty"`
	Error            string              `json:"error,omitempty"`
	Devices          []lend.DeviceOption `json:"devices,omitempty"`
}

type lendSetupApplet struct {
	Supported  bool              `json:"supported"`
	ErrorCode  envelope.Code     `json:"error_code,omitempty"`
	Error      string            `json:"error,omitempty"`
	NextAction string            `json:"next_action,omitempty"`
	Report     *URLHandlerReport `json:"report,omitempty"`
}

type lendSetupIOSWDA struct {
	Enabled            bool   `json:"enabled"`
	DryRun             bool   `json:"dry_run,omitempty"`
	Version            string `json:"version"`
	SourceMode         string `json:"source_mode,omitempty"`
	SourceDir          string `json:"source_dir,omitempty"`
	SimBuildDir        string `json:"sim_build_dir,omitempty"`
	PhysicalBuildDir   string `json:"physical_build_dir,omitempty"`
	Fetched            bool   `json:"fetched,omitempty"`
	WouldFetch         bool   `json:"would_fetch,omitempty"`
	SimBuilt           bool   `json:"sim_built"`
	PhysicalBuilt      bool   `json:"physical_built"`
	WouldBuildSim      bool   `json:"would_build_sim,omitempty"`
	WouldBuildPhysical bool   `json:"would_build_physical,omitempty"`

	SimVideo    lendSetupSimVideo    `json:"sim_video"`
	VideoHelper lendSetupVideoHelper `json:"video_helper"`
}

type lendSetupOutput struct {
	ConfigPath     string           `json:"config_path"`
	Config         lend.Config      `json:"config"`
	KeepAwake      bool             `json:"keep_awake"`
	TURNConfigured bool             `json:"turn_configured"`
	Changed        bool             `json:"changed"`
	DryRun         bool             `json:"dry_run"`
	ADB            lendADBHealth    `json:"adb"`
	Applet         lendSetupApplet  `json:"applet"`
	IOSWDA         *lendSetupIOSWDA `json:"ios_wda,omitempty"`
}

func guiEnvLookup(stateDir, home string) func(string) string {
	return func(k string) string {
		switch k {
		case "DEVICE_SLOT_STATE_DIR":
			return stateDir
		case "PATH":
			return "/usr/bin:/bin:/usr/sbin:/sbin"
		case "HOME":
			return home
		default:
			return ""
		}
	}
}

func guiEnviron(stateDir, home string) []string {
	return []string{
		"DEVICE_SLOT_STATE_DIR=" + stateDir,
		"HOME=" + home,
		"PATH=/usr/bin:/bin:/usr/sbin:/sbin",
	}
}

// guiADBClientFor returns the adb.Client with the exact stripped environment
// the macOS applet provides when launching `device-slot lend accept --gui`.
func guiADBClientFor(env *registry.Env, stateDir string) adb.Client {
	svc := servicesOf(env)
	if svc.adb != nil {
		return svc.adb
	}
	return adb.Runner{
		Environ:          guiEnviron(stateDir, env.Home),
		SystemSearchDirs: adb.DefaultSystemSearchDirs(),
	}
}

// probeNonStandardLendADB checks whether a GUI-launched process on macOS
// (stripped PATH + standard SDK + Homebrew dirs, default port 5037, no shell
// PATH/ANDROID_HOME/ADB_PATH/DEVICE_SLOT_ADB_PORT) can locate the same adb
// binary as the current shell. When it cannot and the shell's adb succeeds
// under the GUI-launched environment, it returns that absolute path so `lend
// setup` can record it in lend/config.json. Never runs under config.lock.
func probeNonStandardLendADB(ctx context.Context, env *registry.Env, stateDir string) string {
	shellClient := lendADBClientFor(env)
	shellPath, shellErr := shellClient.FindBinary(env.Getenv, env.Home)
	if shellErr != nil || shellPath == "" {
		return ""
	}
	shellPath = filepath.Clean(shellPath)
	if !filepath.IsAbs(shellPath) || verifyExecutableFile(shellPath) != nil {
		return ""
	}
	guiGetenv := guiEnvLookup(stateDir, env.Home)
	guiClient := guiADBClientFor(env, stateDir)
	guiPath, guiErr := guiClient.FindBinary(guiGetenv, env.Home)
	if guiErr == nil && filepath.Clean(guiPath) == shellPath {
		return ""
	}
	guiPort, perr := adb.Port(guiGetenv)
	if perr != nil {
		return ""
	}
	if _, derr := guiClient.Devices(ctx, shellPath, guiPort); derr != nil {
		// Never auto-record a binary that fails under the applet's environment
		// (e.g. ADB_PATH=/usr/bin/false or a binary requiring a non-default port).
		return ""
	}
	return shellPath
}

func runLendSetup(env *registry.Env, in registry.Input) (registry.Result, error) {
	path := []string{"lend", "setup"}
	if in.Bool("uninstall") {
		for _, conflict := range []string{"broker", "remove-broker", "adb-path", "clear-adb-path", "max-ttl", "transport", "stun", "no-stun", "turn-uri", "turn-secret-stdin", "clear-turn", "keep-awake", "ios", "apple-team-id", "wda-bundle-id", "wda-project", "sim-wda-port", "sim-mjpeg-port"} {
			if in.Given(conflict) {
				return registry.Result{}, registry.UsageFor(env.Program, path, "--uninstall cannot be combined with --%s", conflict)
			}
		}
		svc := servicesOf(env)
		if svc.mac == nil {
			return registry.Result{}, envelope.New(
				envelope.CodeCapabilityUnsupported,
				"uninstalling the macOS click-to-lend applet requires macOS",
			).WithNextAction(env.Program + " lend setup --help")
		}
		stateDir, err := StateDir(env.Getenv, env.Home)
		if err != nil {
			return registry.Result{}, err
		}
		cfg, _, err := lend.LoadConfig(stateDir)
		if err != nil {
			return registry.Result{}, err
		}
		dry := in.Bool("dry-run")
		actx, acancel := context.WithTimeout(context.Background(), 2*time.Minute)
		rep, uerr := uninstallURLHandler(actx, env, svc.mac, dry)
		acancel()
		if uerr != nil {
			return registry.Result{}, uerr
		}
		var warnings []string
		if dry && rep.Changed {
			warnings = append(warnings, "dry run: nothing removed")
		}
		repCopy := rep
		return registry.Result{
			Data: lendSetupOutput{
				ConfigPath:     lend.ConfigPath(stateDir),
				Config:         cfg.Redacted(),
				KeepAwake:      cfg.EffectiveKeepAwake(),
				TURNConfigured: cfg.HasTURN(),
				Changed:        rep.Changed,
				DryRun:         dry,
				Applet: lendSetupApplet{
					Supported: true,
					Report:    &repCopy,
				},
			},
			Warnings: warnings,
		}, nil
	}
	if in.Given("adb-path") && in.Bool("clear-adb-path") {
		return registry.Result{}, registry.UsageFor(env.Program, path, "--adb-path and --clear-adb-path cannot be combined")
	}
	if in.Given("stun") && in.Bool("no-stun") {
		return registry.Result{}, registry.UsageFor(env.Program, path, "--stun and --no-stun cannot be combined")
	}
	if in.Bool("clear-turn") && (in.Given("turn-uri") || in.Bool("turn-secret-stdin")) {
		return registry.Result{}, registry.UsageFor(env.Program, path, "--clear-turn cannot be combined with --turn-uri or --turn-secret-stdin")
	}
	wantIOSWDA := in.Bool("ios")
	if !wantIOSWDA {
		for _, iosFlag := range []string{"apple-team-id", "wda-bundle-id", "wda-project", "sim-wda-port", "sim-mjpeg-port"} {
			if in.Given(iosFlag) {
				return registry.Result{}, registry.UsageFor(env.Program, path, "--%s requires --ios", iosFlag)
			}
		}
	}

	// Validate all independent flags BEFORE any adb probe, lock, or disk I/O (S3).
	var transportVal lend.TransportMode
	if in.Given("transport") {
		tm, terr := lend.ParseTransportMode(in.Str("transport"))
		if terr != nil {
			return registry.Result{}, terr
		}
		transportVal = tm
	}
	var stunURIVal string
	var stunEnabledVal *bool
	if in.Given("stun") {
		normSTUN, serr := lend.ValidateSTUNURI(in.Str("stun"))
		if serr != nil {
			return registry.Result{}, serr
		}
		stunURIVal = normSTUN
		v := true
		stunEnabledVal = &v
	}
	if in.Bool("no-stun") {
		v := false
		stunEnabledVal = &v
	}
	var turnURIVal string
	if in.Given("turn-uri") {
		normTURN, terr := lend.ValidateTURNURI(in.Str("turn-uri"))
		if terr != nil {
			return registry.Result{}, terr
		}
		turnURIVal = normTURN
	}
	var turnSecretVal string
	if in.Bool("turn-secret-stdin") {
		sec, serr := readTURNSecretFromStdin(env.Streams.In, env.Streams.InTTY)
		if serr != nil {
			return registry.Result{}, serr
		}
		turnSecretVal = sec
	}
	var keepAwakeVal *bool
	if in.Given("keep-awake") {
		switch strings.ToLower(strings.TrimSpace(in.Str("keep-awake"))) {
		case "on":
			v := true
			keepAwakeVal = &v
		case "off":
			v := false
			keepAwakeVal = &v
		default:
			return registry.Result{}, registry.UsageFor(env.Program, path, "--keep-awake must be on or off")
		}
	}
	var addBroker string
	if in.Given("broker") {
		canon, berr := lend.NormalizeBrokerURL(in.Str("broker"))
		if berr != nil {
			return registry.Result{}, berr
		}
		addBroker = canon
	}
	var removeBroker string
	if in.Given("remove-broker") {
		canon, berr := lend.NormalizeBrokerURL(in.Str("remove-broker"))
		if berr != nil {
			return registry.Result{}, berr
		}
		removeBroker = canon
	}
	var explicitADBPath string
	if in.Given("adb-path") {
		adbPath := strings.TrimSpace(in.Str("adb-path"))
		if adbPath == "" {
			return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "--adb-path cannot be empty; use --clear-adb-path to unset")
		}
		if !filepath.IsAbs(adbPath) {
			if env.Cwd == "" {
				return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "relative --adb-path %q cannot be resolved without cwd", adbPath)
			}
			adbPath = filepath.Join(env.Cwd, adbPath)
		}
		adbPath = filepath.Clean(adbPath)
		if err := verifyExecutableFile(adbPath); err != nil {
			return registry.Result{}, err
		}
		explicitADBPath = adbPath
	}
	var maxTTLSec int
	if in.Given("max-ttl") {
		dur := in.Duration("max-ttl")
		if dur < lend.MinLeaseTTL || dur > lend.MaxLeaseTTL {
			return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "--max-ttl %s must be between %s and %s", dur, lend.MinLeaseTTL, lend.MaxLeaseTTL)
		}
		maxTTLSec = int(dur / time.Second)
	}

	var (
		wdaTeamIDVal   string
		wdaBundleIDVal string
		wdaProjectPath string
		wdaProjectMode string
		simWDAPortVal  int
		simMJPEGVal    int
	)
	if wantIOSWDA {
		if in.Given("apple-team-id") {
			team, terr := lend.ValidateAppleTeamID(in.Str("apple-team-id"))
			if terr != nil {
				return registry.Result{}, terr
			}
			wdaTeamIDVal = team
		}
		if in.Given("wda-bundle-id") {
			bid, berr := lend.ValidateWDABundleID(in.Str("wda-bundle-id"))
			if berr != nil {
				return registry.Result{}, berr
			}
			wdaBundleIDVal = bid
		}
		if in.Given("sim-wda-port") {
			simWDAPortVal = in.Int("sim-wda-port")
		}
		if in.Given("sim-mjpeg-port") {
			simMJPEGVal = in.Int("sim-mjpeg-port")
		}
		if in.Given("wda-project") {
			rawProj := strings.TrimSpace(in.Str("wda-project"))
			if rawProj == "" {
				return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "--wda-project cannot be empty")
			}
			if !filepath.IsAbs(rawProj) {
				if env.Cwd == "" {
					return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "relative --wda-project %q cannot be resolved without cwd", rawProj)
				}
				rawProj = filepath.Join(env.Cwd, rawProj)
			}
			rawProj = filepath.Clean(rawProj)
			fi, serr := os.Stat(rawProj)
			if serr != nil {
				return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "--wda-project %s not accessible: %v", rawProj, serr)
			}
			if fi.IsDir() {
				if xfi, xerr := os.Stat(filepath.Join(rawProj, "WebDriverAgent.xcodeproj")); xerr != nil || !xfi.IsDir() {
					return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "--wda-project directory %s does not contain WebDriverAgent.xcodeproj", rawProj)
				}
				wdaProjectMode = "local_dir"
			} else if fi.Mode().IsRegular() {
				low := strings.ToLower(rawProj)
				if !strings.HasSuffix(low, ".tar.gz") && !strings.HasSuffix(low, ".tgz") {
					return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "--wda-project file %s must be a .tar.gz archive or directory", rawProj)
				}
				wdaProjectMode = "local_tarball"
			} else {
				return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "--wda-project %s must be a directory or .tar.gz archive", rawProj)
			}
			wdaProjectPath = rawProj
		}
	}

	stateDir, err := StateDir(env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	preCfg, _, err := lend.LoadConfig(stateDir)
	if err != nil {
		return registry.Result{}, err
	}

	svc := servicesOf(env)
	dry := in.Bool("dry-run")

	// Resolve and validate candidate ios_wda config BEFORE any fetch, build, or lock.
	computeCandidateIOSWDA := func(base *lend.IOSWDAConfig) (lend.IOSWDAConfig, error) {
		cand := lend.IOSWDAConfig{
			WDAVersion:   upgrade.PinnedWDAVersion,
			SimWDAPort:   lend.DefaultSimWDAPort,
			SimMJPEGPort: lend.DefaultSimMJPEGPort,
		}
		if base != nil {
			cand = *base
			if cand.WDAVersion == "" {
				cand.WDAVersion = upgrade.PinnedWDAVersion
			}
			if cand.SimWDAPort == 0 {
				cand.SimWDAPort = lend.DefaultSimWDAPort
			}
			if cand.SimMJPEGPort == 0 {
				cand.SimMJPEGPort = lend.DefaultSimMJPEGPort
			}
		}
		if wdaTeamIDVal != "" {
			prevTeam := cand.AppleTeamID
			cand.AppleTeamID = wdaTeamIDVal
			if wdaBundleIDVal == "" && (cand.WDABundleID == "" || cand.WDABundleID == lend.DefaultWDABundleIDForTeam(prevTeam)) {
				cand.WDABundleID = lend.DefaultWDABundleIDForTeam(wdaTeamIDVal)
			}
		}
		if wdaBundleIDVal != "" {
			cand.WDABundleID = wdaBundleIDVal
		}
		if cand.WDABundleID == "" {
			cand.WDABundleID = lend.DefaultWDABundleIDForTeam(cand.AppleTeamID)
		}
		if simWDAPortVal > 0 {
			cand.SimWDAPort = simWDAPortVal
		}
		if simMJPEGVal > 0 {
			cand.SimMJPEGPort = simMJPEGVal
		}
		return cand.Normalize()
	}

	var (
		targetIOSWDA     *lend.IOSWDAConfig
		iosWDAReport     *lendSetupIOSWDA
		iosWDAChange     bool
		stagedGenID      string
		stagedGenDir     string
		cleanupStagedGen bool
	)
	defer func() {
		if cleanupStagedGen && stagedGenDir != "" {
			_ = os.RemoveAll(stagedGenDir)
		}
	}()
	if wantIOSWDA {
		normWDA, werr := computeCandidateIOSWDA(preCfg.IOSWDA)
		if werr != nil {
			return registry.Result{}, werr
		}
		targetIOSWDA = &normWDA

		srcDir := ios.WDASourceDir(stateDir, normWDA.WDAVersion)
		preGen := ""
		if preCfg.IOSWDA != nil && preCfg.IOSWDA.EffectiveWDAVersion() == normWDA.WDAVersion {
			preGen = preCfg.IOSWDA.EffectiveGeneration()
		}
		artsBefore := ios.FindWDABuildArtifactsForConfig(stateDir, normWDA.WDAVersion, ios.WDALookupConfig{
			AppleTeamID: normWDA.AppleTeamID,
			WDABundleID: normWDA.WDABundleID,
			Generation:  preGen,
			Now:         env.Now(),
		})
		srcMode := wdaProjectMode
		if srcMode == "" {
			srcMode = "pinned_fetch"
		}
		effectiveSrcDir := srcDir
		if srcMode == "local_dir" || srcMode == "local_tarball" {
			effectiveSrcDir = wdaProjectPath
		}
		expectedFetchURL := upgrade.PinnedWDAURL
		expectedFetchSHA := upgrade.PinnedWDASHA256
		if svc.wdaFetch != nil {
			if strings.TrimSpace(svc.wdaFetch.URL) != "" {
				expectedFetchURL = svc.wdaFetch.URL
			}
			if strings.TrimSpace(svc.wdaFetch.ExpectedSHA256) != "" {
				expectedFetchSHA = svc.wdaFetch.ExpectedSHA256
			}
		}
		needFetch := false
		if srcMode == "pinned_fetch" {
			needFetch = !upgrade.IsVerifiedWDASource(srcDir, expectedFetchURL, expectedFetchSHA)
		}

		if dry {
			simVideo, _ := setupSimVideo(context.Background(), env, stateDir, srcMode == "pinned_fetch", true)
			iosWDAReport = &lendSetupIOSWDA{
				SimVideo:           simVideo,
				Enabled:            true,
				DryRun:             true,
				Version:            normWDA.WDAVersion,
				SourceMode:         srcMode,
				SourceDir:          effectiveSrcDir,
				SimBuildDir:        artsBefore.SimBuildDir,
				PhysicalBuildDir:   artsBefore.PhysicalBuildDir,
				WouldFetch:         needFetch,
				SimBuilt:           artsBefore.SimBuilt,
				PhysicalBuilt:      artsBefore.PhysicalBuilt,
				WouldBuildSim:      true,
				WouldBuildPhysical: normWDA.AppleTeamID != "",
				VideoHelper:        videoHelperState(stateDir),
			}
			iosWDAReport.VideoHelper.WouldBuild = true
			iosWDAChange = true
		} else {
			if svc.mac == nil && svc.ios == nil && svc.wdaFetch == nil {
				return registry.Result{}, envelope.New(
					envelope.CodeCapabilityUnsupported,
					"iOS WebDriverAgent preparation requires macOS and Xcode",
				).WithNextAction(env.Program + " lend setup --help")
			}
			// Prepare WDA source & build into an isolated staged generation
			// outside config.lock so failed fetches/rebuilds or concurrent
			// setups never corrupt active build trees or persist invalid config (S3-2, S3-4).
			var fetched bool
			projectDir := srcDir
			switch srcMode {
			case "local_dir":
				projectDir = wdaProjectPath
			case "local_tarball":
				baseDir := ios.WDABaseDir(stateDir, normWDA.WDAVersion)
				if err := os.MkdirAll(baseDir, 0o700); err != nil {
					return registry.Result{}, envelope.New(envelope.CodeInternal, "create WDA base dir: %v", err)
				}
				localStage, lerr := os.MkdirTemp(baseDir, ".local-tarball-*")
				if lerr != nil {
					return registry.Result{}, envelope.New(envelope.CodeInternal, "create local WDA extract dir: %v", lerr)
				}
				defer func() { _ = os.RemoveAll(localStage) }()
				if err := os.Chmod(localStage, 0o700); err != nil {
					return registry.Result{}, envelope.New(envelope.CodeInternal, "chmod local WDA extract dir: %v", err)
				}
				var eerr error
				projectDir, eerr = upgrade.ExtractWDATarGzToDir(wdaProjectPath, filepath.Join(localStage, "src"))
				if eerr != nil {
					return registry.Result{}, eerr
				}
			default:
				if needFetch {
					fetchCfg := upgrade.PinnedFetchConfig{
						URL:            upgrade.PinnedWDAURL,
						ExpectedSHA256: upgrade.PinnedWDASHA256,
						DestDir:        srcDir,
						UserAgent:      env.Program + "/" + version,
					}
					if svc.wdaFetch != nil {
						fetchCfg = *svc.wdaFetch
						if fetchCfg.DestDir == "" {
							fetchCfg.DestDir = srcDir
						}
					}
					var ferr error
					projectDir, ferr = upgrade.FetchAndExtractWDAArchive(context.Background(), fetchCfg)
					if ferr != nil {
						return registry.Result{}, ferr
					}
					fetched = true
				}
			}

			simVideo, verr := setupSimVideo(context.Background(), env, stateDir, srcMode == "pinned_fetch", false)
			if verr != nil {
				return registry.Result{}, verr
			}

			stagedGenID = ios.NewWDAGenerationID()
			stagedGenDir = ios.WDAGenerationDir(stateDir, normWDA.WDAVersion, stagedGenID)
			cleanupStagedGen = true
			simBuildDir := filepath.Join(stagedGenDir, "build-sim")
			physBuildDir := filepath.Join(stagedGenDir, "build-ios")
			if err := os.MkdirAll(stagedGenDir, 0o700); err != nil {
				return registry.Result{}, envelope.New(envelope.CodeInternal, "create staged WDA generation dir: %v", err)
			}

			wdaRunner := ios.Runner{Environ: env.Environ()}
			if err := wdaRunner.BuildWDASimulator(context.Background(), env.Getenv, ios.WDABuildOptions{
				ProjectDir:     projectDir,
				DerivedDataDir: simBuildDir,
			}); err != nil {
				return registry.Result{}, err
			}
			if normWDA.AppleTeamID != "" {
				now := time.Now()
				_ = os.Chtimes(stagedGenDir, now, now)
				if err := wdaRunner.BuildWDAPhysical(context.Background(), env.Getenv, ios.WDABuildOptions{
					ProjectDir:     projectDir,
					DerivedDataDir: physBuildDir,
					AppleTeamID:    normWDA.AppleTeamID,
					WDABundleID:    normWDA.WDABundleID,
				}); err != nil {
					return registry.Result{}, err
				}
			}
			// Verify staged build products BEFORE acquiring config.lock, but do
			// NOT write manifest.json until holding config.lock right before
			// SaveConfig: a manifest-less staging dir is protected from
			// concurrent PruneOldWDAGenerations while waiting on config.lock (S3-4).
			artsAfter := ios.InspectStagedWDABuildDir(stagedGenDir, ios.WDALookupConfig{
				AppleTeamID: normWDA.AppleTeamID,
				WDABundleID: normWDA.WDABundleID,
				Now:         env.Now(),
			})
			if !artsAfter.SimBuilt {
				return registry.Result{}, envelope.New(envelope.CodeInternal, "simulator WDA build completed without producing complete WebDriverAgentRunner-Runner.app under %s", simBuildDir)
			}
			if normWDA.AppleTeamID != "" && !artsAfter.PhysicalBuilt {
				return registry.Result{}, envelope.New(envelope.CodeInternal, "physical WDA build completed without producing verified signed .xctestrun and Runner.app under %s", physBuildDir)
			}
			nowTouch := time.Now()
			_ = os.Chtimes(stagedGenDir, nowTouch, nowTouch)
			reportSrcDir := projectDir
			if srcMode == "local_tarball" {
				reportSrcDir = wdaProjectPath
			}
			iosWDAReport = &lendSetupIOSWDA{
				Enabled:          true,
				Version:          normWDA.WDAVersion,
				SourceMode:       srcMode,
				SourceDir:        reportSrcDir,
				SimBuildDir:      simBuildDir,
				PhysicalBuildDir: physBuildDir,
				Fetched:          fetched,
				SimBuilt:         artsAfter.SimBuilt,
				PhysicalBuilt:    artsAfter.PhysicalBuilt,
				SimVideo:         simVideo,
				VideoHelper:      buildVideoHelper(env, stateDir),
			}
			iosWDAChange = true
		}
	} else if preCfg.IOSWDA != nil {
		ver := preCfg.IOSWDA.EffectiveWDAVersion()
		arts := ios.FindWDABuildArtifactsForConfig(stateDir, ver, ios.WDALookupConfig{
			AppleTeamID: preCfg.IOSWDA.AppleTeamID,
			WDABundleID: preCfg.IOSWDA.EffectiveWDABundleID(),
			Generation:  preCfg.IOSWDA.EffectiveGeneration(),
			Now:         env.Now(),
		})
		simVideo, _ := setupSimVideo(context.Background(), env, stateDir, false, true)
		iosWDAReport = &lendSetupIOSWDA{
			Enabled:          false,
			Version:          ver,
			SimBuildDir:      arts.SimBuildDir,
			PhysicalBuildDir: arts.PhysicalBuildDir,
			SimBuilt:         arts.SimBuilt,
			PhysicalBuilt:    arts.PhysicalBuilt,
			SimVideo:         simVideo,
			VideoHelper:      videoHelperState(stateDir),
		}
	}

	// Read-only pre-check outside config.lock to decide if we should probe for
	// a non-standard adb_path on macOS (never hold config.lock across adb, and
	// only after all CLI inputs and existing config passed validation).
	var autoADBPath string
	if svc.mac != nil && !in.Given("adb-path") && !in.Bool("clear-adb-path") && preCfg.ADBPath == "" {
		autoADBPath = probeNonStandardLendADB(context.Background(), env, stateDir)
	}

	hasMutation := addBroker != "" || removeBroker != "" || explicitADBPath != "" || in.Bool("clear-adb-path") || maxTTLSec > 0 || transportVal != "" || stunURIVal != "" || stunEnabledVal != nil || turnURIVal != "" || turnSecretVal != "" || in.Bool("clear-turn") || keepAwakeVal != nil || autoADBPath != "" || targetIOSWDA != nil

	// Serialize mutating load/merge/save under an inode-stable lock so
	// concurrent `lend setup` calls cannot clobber each other's broker list;
	// keep --dry-run and read-only inspection lock-free and release the lock
	// BEFORE running applet install or ADB health discovery (S2-7).
	var cfgLock *lock.Handle
	if hasMutation && !dry {
		acquireFn := lock.AcquireNamed
		if svc.acquireConfigLock != nil {
			acquireFn = svc.acquireConfigLock
		}
		cfgLock, err = acquireFn(context.Background(), lend.LendDir(stateDir), lend.ConfigLockFilename, lock.DefaultTimeout)
		if err != nil {
			return registry.Result{}, err
		}
		defer func() {
			if cfgLock != nil {
				_ = cfgLock.Release()
			}
		}()
	}

	cfg, existed, err := lend.LoadConfig(stateDir)
	if err != nil {
		return registry.Result{}, err
	}
	mutated := false
	autoRecorded := ""
	next := cfg
	next.Brokers = append([]string(nil), cfg.Brokers...)
	if cfg.KeepAwake != nil {
		v := *cfg.KeepAwake
		next.KeepAwake = &v
	}
	if cfg.STUN != nil {
		v := *cfg.STUN
		next.STUN = &v
	}
	if cfg.IOSWDA != nil {
		cp := *cfg.IOSWDA
		next.IOSWDA = &cp
	}

	if addBroker != "" {
		if !slices.Contains(next.Brokers, addBroker) {
			next.Brokers = append(next.Brokers, addBroker)
		}
		mutated = true
	}
	if removeBroker != "" {
		next.Brokers = slices.DeleteFunc(next.Brokers, func(b string) bool { return b == removeBroker })
		mutated = true
	}
	if explicitADBPath != "" {
		next.ADBPath = explicitADBPath
		mutated = true
	}
	if in.Bool("clear-adb-path") {
		next.ADBPath = ""
		mutated = true
	}
	if explicitADBPath == "" && !in.Bool("clear-adb-path") && next.ADBPath == "" && autoADBPath != "" {
		next.ADBPath = autoADBPath
		autoRecorded = autoADBPath
		mutated = true
	}
	if maxTTLSec > 0 {
		next.MaxTTLSec = maxTTLSec
		mutated = true
	}
	if transportVal != "" {
		next.Transport = transportVal
		mutated = true
	}
	if stunURIVal != "" {
		next.STUNURI = stunURIVal
		mutated = true
	}
	if stunEnabledVal != nil {
		v := *stunEnabledVal
		next.STUN = &v
		mutated = true
	}
	if in.Bool("clear-turn") {
		next.TURNURI = ""
		next.TURNSecret = ""
		mutated = true
	}
	if turnURIVal != "" {
		next.TURNURI = turnURIVal
		mutated = true
	}
	if turnSecretVal != "" {
		next.TURNSecret = turnSecretVal
		mutated = true
	}
	if keepAwakeVal != nil {
		v := *keepAwakeVal
		next.KeepAwake = &v
		mutated = true
	}
	prevCommittedGen := ""
	if targetIOSWDA != nil {
		if dry {
			cp := *targetIOSWDA
			next.IOSWDA = &cp
			mutated = true
		} else {
			// Recompute final ios_wda under config.lock against freshly-loaded
			// cfg so concurrent `lend setup --ios` invocations can never publish
			// a config that disagrees with the staged generation's signing (S3-4).
			lockedWDA, werr := computeCandidateIOSWDA(cfg.IOSWDA)
			if werr != nil {
				return registry.Result{}, werr
			}
			if lockedWDA.WDAVersion != targetIOSWDA.WDAVersion ||
				lockedWDA.AppleTeamID != targetIOSWDA.AppleTeamID ||
				lockedWDA.WDABundleID != targetIOSWDA.WDABundleID {
				return registry.Result{}, envelope.New(
					envelope.CodeResourceLocked,
					"concurrent lend setup --ios changed iOS WDA signing settings during build; retry",
				)
			}
			// Capture the currently committed generation before SaveConfig so
			// PruneOldWDAGenerations pins exact committed generations (S3-10).
			if cfg.IOSWDA != nil && cfg.IOSWDA.EffectiveWDAVersion() == lockedWDA.WDAVersion {
				prevCommittedGen = cfg.IOSWDA.EffectiveGeneration()
			}
			cp := lockedWDA
			cp.Generation = stagedGenID
			next.IOSWDA = &cp
			mutated = true
		}
	}

	norm, err := next.Normalize()
	if err != nil {
		return registry.Result{}, err
	}
	wantBytes, err := lend.MarshalConfig(norm)
	if err != nil {
		return registry.Result{}, err
	}
	configChanged := false
	if mutated {
		if existed {
			curBytes, _ := lend.MarshalConfig(cfg)
			configChanged = string(curBytes) != string(wantBytes)
		} else {
			configChanged = true
		}
	}

	if mutated && !dry {
		// Single atomic commit point under config.lock: write manifest.json
		// ONLY while holding config.lock right before SaveConfig, with a
		// strictly monotonic timestamp, so concurrent writers waiting for
		// config.lock remain protected as in-progress staging dirs and can
		// never be pruned before publishing. A crash before SaveConfig leaves
		// the previous committed config and generation completely intact, and
		// SaveConfig failure removes stagedGenDir before releasing the lock (S3-4).
		if stagedGenID != "" && norm.IOSWDA != nil {
			artsLocked := ios.InspectStagedWDABuildDir(stagedGenDir, ios.WDALookupConfig{
				AppleTeamID: norm.IOSWDA.AppleTeamID,
				WDABundleID: norm.IOSWDA.WDABundleID,
				Now:         env.Now(),
			})
			if !artsLocked.SimBuilt || (norm.IOSWDA.AppleTeamID != "" && !artsLocked.PhysicalBuilt) {
				return registry.Result{}, envelope.New(
					envelope.CodeResourceLocked,
					"staged WDA build directory %s is no longer intact before publish; retry",
					stagedGenID,
				)
			}
			ts, terr := ios.NextWDAGenerationTimestamp(stateDir, norm.IOSWDA.WDAVersion, env.Now())
			if terr != nil {
				return registry.Result{}, terr
			}
			manifest := ios.WDAGenerationManifest{
				Generation:        stagedGenID,
				WDAVersion:        norm.IOSWDA.WDAVersion,
				SimBuilt:          true,
				PhysicalBuilt:     norm.IOSWDA.AppleTeamID != "",
				AppleTeamID:       norm.IOSWDA.AppleTeamID,
				WDABundleID:       norm.IOSWDA.WDABundleID,
				RunnerBundleID:    ios.RunnerBundleID(norm.IOSWDA.WDABundleID, false),
				CompletedUnixNano: ts,
			}
			if norm.IOSWDA.AppleTeamID == "" {
				manifest.RunnerBundleID = ""
			}
			if err := ios.WriteWDAGenerationManifest(stagedGenDir, manifest); err != nil {
				return registry.Result{}, err
			}
		}
		configChanged, err = lend.SaveConfig(stateDir, norm)
		if err != nil {
			if cleanupStagedGen && stagedGenDir != "" {
				_ = os.RemoveAll(stagedGenDir)
				cleanupStagedGen = false
			}
			return registry.Result{}, err
		}
		if stagedGenID != "" && norm.IOSWDA != nil {
			cleanupStagedGen = false
			ios.PruneOldWDAGenerations(stateDir, norm.IOSWDA.WDAVersion, []string{stagedGenID, prevCommittedGen}, 2)
		}
	}
	if cfgLock != nil {
		_ = cfgLock.Release()
		cfgLock = nil
	}

	var (
		appletOut     lendSetupApplet
		appletChanged bool
	)
	if svc.mac == nil {
		appletOut = lendSetupApplet{
			Supported:  false,
			ErrorCode:  envelope.CodeCapabilityUnsupported,
			Error:      "the macOS click-to-lend applet requires macOS; on this platform paste links into `device-slot lend accept`",
			NextAction: env.Program + " lend accept",
		}
	} else {
		actx, acancel := context.WithTimeout(context.Background(), 2*time.Minute)
		rep, aerr := installOrRepairURLHandler(actx, env, svc.mac, dry)
		acancel()
		if aerr != nil {
			adbHealth := inspectLendADBHealth(context.Background(), env, stateDir, norm, autoRecorded)
			return registry.Result{
				Data: lendSetupOutput{
					ConfigPath:     lend.ConfigPath(stateDir),
					Config:         norm.Redacted(),
					KeepAwake:      norm.EffectiveKeepAwake(),
					TURNConfigured: norm.HasTURN(),
					Changed:        configChanged || iosWDAChange,
					DryRun:         dry,
					ADB:            adbHealth,
					IOSWDA:         iosWDAReport,
					Applet: lendSetupApplet{
						Supported:  true,
						ErrorCode:  envelope.As(aerr).Code,
						Error:      envelope.As(aerr).Message,
						NextAction: envelope.As(aerr).NextAction,
						Report:     &rep,
					},
				},
				Incomplete: configChanged || iosWDAChange,
			}, aerr
		}
		appletChanged = rep.Changed
		appletOut = lendSetupApplet{
			Supported:  true,
			NextAction: rep.NextAction,
			Report:     &rep,
		}
	}

	adbHealth := inspectLendADBHealth(context.Background(), env, stateDir, norm, autoRecorded)
	var warnings []string
	if dry && (configChanged || appletChanged || iosWDAChange) {
		warnings = append(warnings, "dry run: nothing written")
	}
	if adbHealth.Error != "" {
		warnings = append(warnings, "adb health: "+adbHealth.Error)
	}
	if adbHealth.GUIAvailable != nil && !*adbHealth.GUIAvailable {
		if adbHealth.GUIError != "" && adbHealth.GUIError != adbHealth.Error {
			warnings = append(warnings, "gui adb health: "+adbHealth.GUIError)
		} else if adbHealth.Error == "" {
			warnings = append(warnings, "adb is not available to GUI-launched processes; pass --adb-path <path> or install platform-tools")
		}
	}
	if iosWDAReport != nil {
		warnings = append(warnings, iosWDAReport.VideoHelper.warnings()...)
	}
	res := registry.Result{
		Data: lendSetupOutput{
			ConfigPath:     lend.ConfigPath(stateDir),
			Config:         norm.Redacted(),
			KeepAwake:      norm.EffectiveKeepAwake(),
			TURNConfigured: norm.HasTURN(),
			Changed:        configChanged || appletChanged || iosWDAChange,
			DryRun:         dry,
			ADB:            adbHealth,
			Applet:         appletOut,
			IOSWDA:         iosWDAReport,
		},
		Warnings: warnings,
	}
	return res, nil
}

func verifyExecutableFile(path string) error {
	if why := sanitize.Check(sanitize.Path, path); why != "" {
		return envelope.New(envelope.CodeInvalidInput, "adb_path %s", why)
	}
	fi, err := os.Stat(path)
	if err != nil {
		return envelope.New(envelope.CodeInvalidInput, "adb_path %s not accessible: %v", path, err)
	}
	if fi.IsDir() || fi.Mode()&0o111 == 0 {
		return envelope.New(envelope.CodeInvalidInput, "adb_path %s is not an executable file", path)
	}
	return nil
}

func lendADBClientFor(env *registry.Env) adb.Client {
	svc := servicesOf(env)
	if svc.adb != nil {
		return svc.adb
	}
	return adb.Runner{
		Environ:          env.Environ(),
		SystemSearchDirs: adb.DefaultSystemSearchDirs(),
	}
}

func resolveLendADBPath(env *registry.Env, client adb.Client, cfg lend.Config) (string, string, error) {
	if cfg.ADBPath != "" {
		if err := verifyExecutableFile(cfg.ADBPath); err != nil {
			return "", "config", envelope.New(envelope.CodeAdbUnavailable, "configured adb_path %s is unavailable: %v", cfg.ADBPath, envelope.As(err).Message)
		}
		return cfg.ADBPath, "config", nil
	}
	bin, err := client.FindBinary(env.Getenv, env.Home)
	if err != nil {
		return "", "auto", err
	}
	return bin, "auto", nil
}

func discoverLendAndroidDevices(ctx context.Context, env *registry.Env, cfg lend.Config, adbPort string) ([]lend.DeviceOption, error) {
	client := lendADBClientFor(env)
	disc := androidhost.Discoverer{
		Client: client,
		ResolveADBPath: func() (string, error) {
			p, _, err := resolveLendADBPath(env, client, cfg)
			return p, err
		},
		ADBPort: adbPort,
	}
	found, err := disc.Discover(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]lend.DeviceOption, 0, len(found))
	for _, d := range found {
		out = append(out, lend.DeviceOptionFromDiscovered(d))
	}
	return out, nil
}

func lendIOSClientFor(env *registry.Env) ios.Client {
	svc := servicesOf(env)
	if svc.ios != nil {
		return svc.ios
	}
	return ios.Runner{Environ: env.Environ()}
}

func lendIOSOpsFor(env *registry.Env) ios.Ops {
	svc := servicesOf(env)
	if ops, ok := svc.ios.(ios.Ops); ok && ops != nil {
		return ops
	}
	return ios.Runner{Environ: env.Environ()}
}

func iosWDAConfigFromLend(stateDir string, cfg lend.Config) ioshost.WDAConfig {
	appleTeamID := ""
	if cfg.IOSWDA != nil {
		appleTeamID = cfg.IOSWDA.AppleTeamID
	}
	return ioshost.WDAConfig{
		StateDir:     stateDir,
		Version:      cfg.IOSWDA.EffectiveWDAVersion(),
		Generation:   cfg.IOSWDA.EffectiveGeneration(),
		AppleTeamID:  appleTeamID,
		BundleID:     cfg.IOSWDA.EffectiveWDABundleID(),
		SimWDAPort:   cfg.IOSWDA.EffectiveSimWDAPort(),
		SimMJPEGPort: cfg.IOSWDA.EffectiveSimMJPEGPort(),
	}
}

func discoverLendIOSDevices(ctx context.Context, env *registry.Env, cfg lend.Config) ([]lend.DeviceOption, error) {
	devSet, err := ios.ResolveDeviceSet("", env.Getenv, env.Home, env.Cwd)
	if err != nil {
		return nil, err
	}
	stateDir, _ := StateDir(env.Getenv, env.Home)
	raw, err := (ioshost.Discoverer{
		Client:         lendIOSClientFor(env),
		DeviceSet:      devSet,
		Getenv:         env.Getenv,
		WDAEligibility: ioshost.LiveWDAEligibility(iosWDAConfigFromLend(stateDir, cfg)),
	}).Discover(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]lend.DeviceOption, 0, len(raw))
	for _, d := range raw {
		out = append(out, lend.DeviceOptionFromDiscovered(d))
	}
	return out, nil
}

func discoverLendDevices(ctx context.Context, env *registry.Env, cfg lend.Config, adbPort string, p lend.PlatformFilter) ([]lend.DeviceOption, error) {
	switch p {
	case lend.PlatformFilterAndroid:
		return discoverLendAndroidDevices(ctx, env, cfg, adbPort)
	case lend.PlatformFilterIOS:
		return discoverLendIOSDevices(ctx, env, cfg)
	}
	androidDevs, adbErr := discoverLendAndroidDevices(ctx, env, cfg, adbPort)
	iosDevs, iosErr := discoverLendIOSDevices(ctx, env, cfg)
	if adbErr != nil && iosErr != nil {
		return nil, adbErr
	}
	combined := make([]lend.DeviceOption, 0, len(androidDevs)+len(iosDevs))
	combined = append(combined, androidDevs...)
	combined = append(combined, iosDevs...)
	if len(combined) == 0 && adbErr != nil {
		return nil, adbErr
	}
	return combined, nil
}

func inspectLendADBHealth(ctx context.Context, env *registry.Env, stateDir string, cfg lend.Config, autoRecordedPath string) lendADBHealth {
	client := lendADBClientFor(env)
	svc := servicesOf(env)
	health := lendADBHealth{AutoRecordedPath: autoRecordedPath}

	adbPath, src, err := resolveLendADBPath(env, client, cfg)
	health.Source = src
	if err != nil {
		health.Error = err.Error()
	} else {
		health.ResolvedPath = adbPath
		adbPort, perr := adb.Port(env.Getenv)
		if perr != nil {
			health.Error = perr.Error()
		} else if devs, derr := discoverLendAndroidDevices(ctx, env, cfg, adbPort); derr != nil {
			health.Error = derr.Error()
		} else {
			health.Available = true
			health.Devices = devs
		}
	}

	if svc.mac != nil {
		// Always evaluate GUI ADB health independently under the applet's
		// exact stripped environment and default port (S1).
		guiAvail := false
		guiGetenv := guiEnvLookup(stateDir, env.Home)
		guiClient := guiADBClientFor(env, stateDir)
		guiPort, gperr := adb.Port(guiGetenv)
		if gperr != nil {
			health.GUIError = gperr.Error()
		} else {
			var (
				gp   string
				gerr error
			)
			if cfg.ADBPath != "" {
				if verr := verifyExecutableFile(cfg.ADBPath); verr != nil {
					gerr = envelope.New(envelope.CodeAdbUnavailable, "configured adb_path %s is unavailable: %s", cfg.ADBPath, envelope.As(verr).Message)
				} else {
					gp = cfg.ADBPath
				}
			} else {
				gp, gerr = guiClient.FindBinary(guiGetenv, env.Home)
			}
			if gerr != nil {
				health.GUIError = gerr.Error()
			} else if gp != "" {
				gp = filepath.Clean(gp)
				health.GUIResolvedPath = gp
				if _, derr := guiClient.Devices(ctx, gp, guiPort); derr != nil {
					health.GUIError = derr.Error()
				} else {
					guiAvail = true
				}
			}
		}
		health.GUIAvailable = &guiAvail
	}
	return health
}

func textLendSetup(d any) string {
	o := d.(lendSetupOutput)
	var b strings.Builder
	mode := "saved"
	if o.DryRun {
		mode = "dry-run"
	} else if !o.Changed {
		mode = "unchanged"
	}
	fmt.Fprintf(&b, "lend setup (%s): %s\n", mode, o.ConfigPath)
	if len(o.Config.Brokers) == 0 {
		fmt.Fprintf(&b, "  brokers: (none — run `device-slot lend setup --broker <url>`)\n")
	} else {
		fmt.Fprintf(&b, "  brokers: %s\n", strings.Join(o.Config.Brokers, ", "))
	}
	fmt.Fprintf(&b, "  max_ttl: %s\n", o.Config.EffectiveMaxTTL())
	fmt.Fprintf(&b, "  transport: %s\n", o.Config.EffectiveTransport())
	stunStr := "on"
	if !o.Config.EffectiveSTUN() {
		stunStr = "off"
	}
	fmt.Fprintf(&b, "  stun: %s\n", stunStr)
	turnStr := "off"
	if o.TURNConfigured {
		turnStr = "configured"
	}
	fmt.Fprintf(&b, "  turn: %s\n", turnStr)
	keepAwakeStr := "on"
	if !o.KeepAwake {
		keepAwakeStr = "off"
	}
	fmt.Fprintf(&b, "  keep_awake: %s\n", keepAwakeStr)
	if o.Config.ADBPath != "" {
		if o.ADB.AutoRecordedPath != "" {
			fmt.Fprintf(&b, "  adb_path: %s (auto-recorded for GUI launch)\n", o.Config.ADBPath)
		} else {
			fmt.Fprintf(&b, "  adb_path: %s\n", o.Config.ADBPath)
		}
	}
	if o.ADB.Available {
		fmt.Fprintf(&b, "  adb: ok (%s, %d Android device(s))\n", o.ADB.ResolvedPath, len(o.ADB.Devices))
		for _, dev := range o.ADB.Devices {
			state := dev.State
			if state == "unauthorized" {
				state = "unauthorized (accept the USB debugging prompt on the phone)"
			}
			fmt.Fprintf(&b, "    - %s (%s): %s\n", dev.DisplayName(), dev.Serial, state)
		}
	} else {
		fmt.Fprintf(&b, "  adb: unavailable (%s)\n", o.ADB.Error)
	}
	if o.ADB.GUIAvailable != nil && !*o.ADB.GUIAvailable && o.ADB.GUIError != "" && o.ADB.GUIError != o.ADB.Error {
		fmt.Fprintf(&b, "  adb (GUI): unavailable (%s)\n", o.ADB.GUIError)
	}
	if o.Applet.Supported && o.Applet.Report != nil {
		r := o.Applet.Report
		switch {
		case r.Action == "uninstall" && o.DryRun && r.Changed:
			fmt.Fprintf(&b, "  applet: would uninstall %s\n", r.Bundle)
		case r.Action == "uninstall" && r.Changed:
			fmt.Fprintf(&b, "  applet: uninstalled %s\n", r.Bundle)
		case r.Action == "uninstall":
			fmt.Fprintf(&b, "  applet: not installed (%s)\n", r.Bundle)
		case o.DryRun && r.Changed:
			fmt.Fprintf(&b, "  applet: would install %s (cli=%s)\n", r.Bundle, r.WantCLI)
		case r.Installed && r.Changed:
			fmt.Fprintf(&b, "  applet: installed %s (cli=%s)\n", r.Bundle, r.CLI)
		case r.Installed:
			fmt.Fprintf(&b, "  applet: ok %s (cli=%s)\n", r.Bundle, r.CLI)
		default:
			fmt.Fprintf(&b, "  applet: not installed (%s)\n", r.Bundle)
		}
		if o.Applet.NextAction != "" {
			fmt.Fprintf(&b, "  applet next: %s\n", o.Applet.NextAction)
		}
	} else if !o.Applet.Supported {
		fmt.Fprintf(&b, "  applet: unsupported (%s; next: %s)\n", o.Applet.ErrorCode, o.Applet.NextAction)
	}
	if o.IOSWDA != nil {
		w := o.IOSWDA
		switch {
		case w.DryRun:
			fmt.Fprintf(&b, "  ios_wda: dry-run (version=%s, source=%s, would_fetch=%v, would_build_sim=%v, would_build_physical=%v, sim_video=%s, %s)\n",
				w.Version, w.SourceMode, w.WouldFetch, w.WouldBuildSim, w.WouldBuildPhysical, w.SimVideo.text(), w.VideoHelper.text())
		case w.Enabled:
			fmt.Fprintf(&b, "  ios_wda: prepared (version=%s, source=%s, sim_built=%v, physical_built=%v, sim_video=%s, %s)\n",
				w.Version, w.SourceMode, w.SimBuilt, w.PhysicalBuilt, w.SimVideo.text(), w.VideoHelper.text())
		default:
			fmt.Fprintf(&b, "  ios_wda: configured (version=%s, sim_built=%v, physical_built=%v, sim_video=%s, %s)\n",
				w.Version, w.SimBuilt, w.PhysicalBuilt, w.SimVideo.text(), w.VideoHelper.text())
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// --- lend accept ---

func runLendAccept(env *registry.Env, in registry.Input) (registry.Result, error) {
	path := []string{"lend", "accept"}
	guiMode := in.Bool("gui")
	svc := servicesOf(env)

	if guiMode {
		if svc.mac == nil {
			return registry.Result{}, envelope.New(
				envelope.CodeCapabilityUnsupported,
				"lend accept --gui requires macOS; on this platform paste links into `device-slot lend accept` at a terminal",
			).WithNextAction(env.Program + " lend accept")
		}
		if env.NoInput {
			return registry.Result{}, registry.UsageFor(env.Program, path, "--gui asks for owner consent in the browser lend page, and --no-input forbids asking")
		}
	}

	stateDir, err := StateDir(env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	cfg, _, err := lend.LoadConfig(stateDir)
	if err != nil {
		return registry.Result{}, err
	}
	adbPort, err := adb.Port(env.Getenv)
	if err != nil {
		return registry.Result{}, err
	}

	var (
		presenter lend.Presenter
		rawLink   string
	)

	ctx, stopSig := signal.NotifyContext(context.Background(), unix.SIGINT, unix.SIGTERM)
	defer stopSig()
	workerCtx, cancelWorker := context.WithCancel(ctx)
	defer cancelWorker()

	if guiMode {
		rawLink, err = readSingleStdinLine(env.Streams.In)
		if err != nil {
			showLendPrecheckFailureDialog(svc.mac, env.Program, false, err)
			return registry.Result{}, err
		}
	} else if svc.lendPresenter != nil {
		// In-process Go test fake presenter only (never reachable in shipped binary).
		presenter = svc.lendPresenter
		rawLink, err = readSingleStdinLine(env.Streams.In)
		if err != nil {
			return registry.Result{}, err
		}
	} else {
		if !env.Streams.InTTY || !env.Streams.ErrTTY || env.NoInput {
			return registry.Result{}, envelope.New(
				envelope.CodeUsageError,
				"lend accept requires an interactive terminal (stdin and stderr TTY, without --no-input) for owner consent",
			)
		}
		// Disable TTY ECHO before starting lineReader or printing the prompt so
		// the kernel never echoes the pasted invitation link (carrying secret I)
		// to terminal output or scrollback. Fail closed if echo suppression
		// cannot be established on the shipped path (S2-2).
		restoreEcho := func() {}
		echoHidden := false
		if fdProvider, ok := env.Streams.In.(interface{ Fd() uintptr }); ok {
			restoreEcho, echoHidden = disableTTYEcho(int(fdProvider.Fd()))
			if !echoHidden {
				return registry.Result{}, envelope.New(
					envelope.CodeCapabilityUnsupported,
					"cannot suppress terminal echo for invitation input; refusing to read secret link on an echoing terminal",
				)
			}
		} else if !svc.allowSyntheticTTY {
			return registry.Result{}, envelope.New(
				envelope.CodeCapabilityUnsupported,
				"cannot suppress terminal echo on non-file stdin; refusing to read secret link on an echoing terminal",
			)
		}
		defer restoreEcho()
		lr := newLineReader(env.Streams.In)
		fmt.Fprintf(env.Streams.Err, "Paste click-to-lend invitation link (input hidden, or press Enter to cancel): ")
		line, ok := lr.nextCtx(workerCtx)
		restoreEcho()
		if echoHidden {
			fmt.Fprintf(env.Streams.Err, "\n")
		}
		if !ok || line == "" {
			return registry.Result{}, envelope.New(envelope.CodeLeaseNotApproved, "lend accept cancelled before invitation link")
		}
		rawLink = line
		presenter = newTTYLendPresenter(lr, env.Streams.Err, env.Now)
	}

	inv, err := lend.ParseInvitationURL(rawLink)
	if err != nil {
		// Never echo rawLink or seed I in any error message.
		perr := envelope.New(envelope.CodeInvalidInput, "invalid click-to-lend invitation link: %s", envelope.As(err).Message)
		if guiMode {
			showLendPrecheckFailureDialog(svc.mac, env.Program, false, perr)
		}
		return registry.Result{}, perr
	}

	// Refuse same-state self-open BEFORE any broker dial, loopback UI, or
	// owner rid dedup/reopen check so the running borrow's rid stays waiting
	// untouched on the broker (D5.2).
	if ownErr := lend.CheckNotOwnInvitation(stateDir, inv.RID); ownErr != nil {
		if guiMode {
			showLendPrecheckFailureDialog(svc.mac, env.Program, false, ownErr)
		}
		return registry.Result{}, ownErr
	}

	// Fast-fail expired clock or untrusted broker before spawning discovery,
	// loopback UI, or network activity. When an already-expired invitation link
	// matches a configured trusted broker in --gui mode, allow owner-private
	// reopen of a still-active local worker for that rid (whose granted lease
	// outlives the offer window) with zero broker request or new listener.
	if cerr := lend.ValidateProviderClock(inv.ExpiresAtUnix, env.Now()); cerr != nil {
		if guiMode && envelope.As(cerr).Code == envelope.CodeDeviceCodeExpired {
			if _, merr := lend.MatchConfiguredBroker(inv.BrokerURL, cfg.Brokers); merr == nil {
				if rerr := reopenExistingRIDOnce(workerCtx, stateDir, inv.RID, svc.mac); rerr == nil {
					return ok(lend.WorkerResult{
						Broker:        inv.BrokerURL,
						TerminalCause: "reopened",
						Detail:        "reopened existing lend page",
					})
				}
			}
		}
		if guiMode {
			showLendPrecheckFailureDialog(svc.mac, env.Program, false, cerr)
		}
		return registry.Result{}, cerr
	}
	if _, merr := lend.MatchConfiguredBroker(inv.BrokerURL, cfg.Brokers); merr != nil {
		berr := envelope.As(merr).WithNextAction(env.Program + " lend setup --broker <team-broker-url>")
		if guiMode {
			showLendPrecheckFailureDialog(svc.mac, env.Program, true, berr)
		}
		return registry.Result{}, berr
	}

	mgr, _, err := managerFor(env)
	if err != nil {
		return registry.Result{}, err
	}
	ownerName := resolveApprover(env, "")
	selfPID := mgr.Proc.SelfPID()

	// Crash-restart reap: clean up any orphaned WDA runner left behind by a
	// dead Provider process before serving new requests (row W4). Failed reaps
	// park the affected slot as WDA cleanup_pending, while confirmed reaps
	// retire matching WDA cleanup_pending markers under pool.lock (S3-6).
	if _, serr := os.Stat(ios.WDARunnerJournalDir(stateDir)); serr == nil {
		rctx, rcancel := context.WithTimeout(workerCtx, 5*time.Second)
		reapRes := (ioshost.Driver{
			Ops:      lendIOSOpsFor(env),
			Getenv:   env.Getenv,
			PIDAlive: mgr.Proc.Alive,
		}).ReapOrphans(rctx, stateDir)
		rcancel()
		lend.ApplyOrphanReapResult(stateDir, reapRes, env.Now(), mgr.Proc.Alive, lock.DefaultTimeout)
	}

	var (
		guiSess     *guiLendSession
		onRIDLocked func(context.Context, string) (func(), error)
	)
	startControl := startControlAdapter
	if guiMode {
		guiSess = newGUILendSession(env, svc.mac, stateDir, cfg, adbPort, selfPID, mgr.Proc.Alive, cancelWorker, svc.lendUIUnattendedPicker, svc.lendUILongPollMaxWait)
		presenter = guiSess
		startControl = guiSess.startControl
		onRIDLocked = guiSess.onRIDLocked
		defer func() {
			guiSess.stopKeepAwake()
			guiSess.closeUI()
		}()
	}

	var onActivated func(lend.ActiveLendInfo)
	if env.Streams.Err != nil || guiSess != nil {
		onActivated = func(info lend.ActiveLendInfo) {
			if guiSess != nil {
				guiSess.onGrantActivated(info)
			}
			if env.Streams.Err == nil {
				return
			}
			if env.Format == envelope.FormatJSON {
				ev := map[string]any{
					"event":          "lend_active",
					"lease_id":       info.LeaseID,
					"serial":         info.Serial,
					"fence":          info.Fence,
					"rights":         info.Rights,
					"caller_fp":      info.CallerFP,
					"broker":         info.Broker,
					"started_at":     info.StartedAt.UTC().Format(time.RFC3339),
					"expires_at":     info.ExpiresAt.UTC().Format(time.RFC3339),
					"control_socket": info.ControlSocket,
				}
				if info.Platform != "" {
					ev["platform"] = info.Platform
				}
				if info.DeviceKind != "" {
					ev["device_kind"] = info.DeviceKind
				}
				if info.Model != "" {
					ev["model"] = info.Model
				}
				if info.Path != "" {
					ev["path"] = info.Path
				}
				if info.FallbackReason != "" {
					ev["fallback_reason"] = info.FallbackReason
					if w := fallbackDiagnosticWarning(info.FallbackReason); w != "" {
						ev["hint"] = w
						ev["warnings"] = []string{w}
					}
				}
				if info.OwnerAttribution != nil {
					ev["owner_attribution"] = info.OwnerAttribution
				}
				enc := json.NewEncoder(env.Streams.Err)
				enc.SetEscapeHTML(false)
				_ = enc.Encode(ev)
			} else {
				fmt.Fprintf(env.Streams.Err, "Lend active: %s (%s) lease=%s fence=%d rights=%s until %s (Ctrl-C or `%s lend stop %s` to stop)\n",
					sanitize.Strip(info.Model), info.Serial, info.LeaseID, info.Fence, info.Rights,
					info.ExpiresAt.Local().Format("15:04:05"), env.Program, info.Serial)
				if w := fallbackDiagnosticWarning(info.FallbackReason); w != "" {
					fmt.Fprintf(env.Streams.Err, "warning: %s\n", w)
				}
			}
		}
	}

	var onWDAStatus func(string)
	if guiSess != nil {
		onWDAStatus = guiSess.onWDAStatus
	}
	wc := hostLendWorkerConfig(env, stateDir, cfg, adbPort, mgr)
	wc.StartControl = startControl
	wc.Presenter = presenter
	wc.OwnerName = ownerName
	wc.OnRIDLocked = onRIDLocked
	wc.OnGrantActivated = onActivated
	wc.OnWDAStatus = onWDAStatus
	res, err := lend.RunWorker(workerCtx, inv, wc)
	if guiSess != nil {
		if openErr := guiSess.browserOpenErr(); openErr != nil && envelope.As(err).Code != envelope.CodeDeviceCodeExpired {
			err = openErr
		} else if !guiSess.startedUI() && lend.IsRIDLocked(err) {
			if rerr := reopenExistingRID(workerCtx, stateDir, inv.RID, svc.mac); rerr == nil {
				return ok(lend.WorkerResult{
					Broker:        inv.BrokerURL,
					TerminalCause: "reopened",
					Detail:        "reopened existing lend page",
				})
			} else if envelope.As(rerr).Code != envelope.CodeResourceLocked {
				err = rerr
			}
		} else if guiSess.wasCancelledConnecting() && err != nil && envelope.As(err).Code != envelope.CodeDeviceCodeExpired {
			err = envelope.New(envelope.CodeLeaseNotApproved, "lend request cancelled before grant")
		}
		guiSess.finish(res, err)
	}
	if err != nil {
		return registry.Result{}, err
	}
	return ok(res)
}

// startControlAdapter binds a lend worker's per-lease 0600 control socket.
func startControlAdapter(dir, leaseID string, fence uint64, onRevoke func(envelope.Code) error) (lend.ControlHandle, error) {
	return adbadapter.StartControlServer(dir, leaseID, fence, onRevoke)
}

// hostLendWorkerConfig composes the Provider side shared by `lend accept` and
// `lend offer`: the Android/iOS hostcap.Router, owner transport/STUN/TURN
// policy and TTL cap, device discovery, the upstream dialer, and the default
// control socket starter.
func hostLendWorkerConfig(env *registry.Env, stateDir string, cfg lend.Config, adbPort string, mgr *slot.Manager) lend.WorkerConfig {
	svc := servicesOf(env)
	ownerSTUN := cfg.EffectiveSTUN()
	turnURI, turnCred := ownerTURNProviderFor(cfg)
	return lend.WorkerConfig{
		HostDriver: hostcap.Router{Drivers: map[string]hostcap.Driver{
			tunnel.PlatformAndroid: androidhost.Driver{},
			tunnel.PlatformIOS: ioshost.Driver{
				Ops:      lendIOSOpsFor(env),
				Getenv:   env.Getenv,
				PIDAlive: mgr.Proc.Alive,
				WDA:      iosWDAConfigFromLend(stateDir, cfg),
			},
		}},
		StateDir:          stateDir,
		ConfiguredBrokers: cfg.Brokers,
		MaxTTL:            cfg.EffectiveMaxTTL(),
		Transport:         cfg.EffectiveTransport(),
		STUN:              &ownerSTUN,
		STUNURI:           cfg.EffectiveSTUNURI(),
		TURNURI:           turnURI,
		TURNCredential:    turnCred,
		Direct:            directProviderFor(env),
		OpenLease:         openLease,
		OpenRelay:         svc.relayOpener(),
		DiscoverDevices: func(dctx context.Context, p lend.PlatformFilter) ([]lend.DeviceOption, error) {
			return discoverLendDevices(dctx, env, cfg, adbPort, p)
		},
		DialUpstream: lendUpstreamDialer(svc.upstreamDialer, adbPort),
		StartControl: startControlAdapter,
		OwnerName:    resolveApprover(env, ""),
		Now:          env.Now,
		NowMono:      svc.nowMono,
		SelfPID:      mgr.Proc.SelfPID(),
		PIDAlive:     mgr.Proc.Alive,
	}
}

func readTURNSecretFromStdin(r io.Reader, inTTY bool) (string, error) {
	if inTTY {
		return "", envelope.New(envelope.CodeUsageError, "--turn-secret-stdin refuses interactive TTY input (pipe or redirect the secret via stdin)")
	}
	if r == nil {
		return "", envelope.New(envelope.CodeInvalidInput, "missing TURN shared secret on stdin")
	}
	const maxRead = 1024
	raw, err := io.ReadAll(io.LimitReader(r, maxRead+1))
	if err != nil {
		return "", envelope.New(envelope.CodeInvalidInput, "failed to read TURN shared secret from stdin")
	}
	if len(raw) > maxRead {
		return "", envelope.New(envelope.CodeInvalidInput, "TURN shared secret on stdin exceeds maximum length")
	}
	s := strings.TrimSuffix(string(raw), "\n")
	s = strings.TrimSuffix(s, "\r")
	if strings.ContainsAny(s, "\r\n") {
		return "", envelope.New(envelope.CodeInvalidInput, "TURN shared secret on stdin must be a single line")
	}
	return lend.ValidateTURNSecret(s)
}

func ownerTURNProviderFor(cfg lend.Config) (string, lend.TURNCredentialProvider) {
	if !cfg.HasTURN() {
		return "", nil
	}
	secret := cfg.TURNSecret
	return cfg.TURNURI, func(now time.Time, ttl time.Duration) (lend.TURNCredential, error) {
		return lend.DeriveTURNRESTCredential(secret, now, ttl)
	}
}

func readSingleStdinLine(r io.Reader) (string, error) {
	if r == nil {
		return "", envelope.New(envelope.CodeInvalidInput, "missing invitation link on stdin")
	}
	raw, err := io.ReadAll(io.LimitReader(r, maxAnswerBytes+1))
	if err != nil {
		return "", envelope.New(envelope.CodeInvalidInput, "read invitation link from stdin: %v", err)
	}
	if len(raw) > maxAnswerBytes {
		return "", envelope.New(envelope.CodeInvalidInput, "invitation link on stdin exceeds maximum length")
	}
	line := string(raw)
	if idx := strings.IndexByte(line, '\n'); idx >= 0 {
		line = line[:idx]
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return "", envelope.New(envelope.CodeInvalidInput, "empty invitation link on stdin")
	}
	return line, nil
}

func textLendAccept(d any) string {
	r := d.(lend.WorkerResult)
	if r.TerminalCause == "reopened" {
		return "reopened existing lend page"
	}
	return fmt.Sprintf("lend ended (%s): serial=%s lease=%s fence=%d rights=%s", r.TerminalCause, r.Serial, r.LeaseID, r.Fence, r.Rights)
}

// --- lend status ---

type activeLendStatus struct {
	LeaseID       string `json:"lease_id"`
	Platform      string `json:"platform,omitempty"`
	DeviceKind    string `json:"device_kind,omitempty"`
	Serial        string `json:"serial"`
	Model         string `json:"model,omitempty"`
	Fence         uint64 `json:"fence"`
	Rights        string `json:"rights"`
	CallerFP      string `json:"caller_fp"`
	Broker        string `json:"broker"`
	StartedAt     string `json:"started_at"`
	ExpiresAt     string `json:"expires_at"`
	TTLSec        int    `json:"ttl_sec"`
	RemainingSec  int64  `json:"remaining_sec"`
	ControlSocket string `json:"control_socket"`
	// Phase is offered or active for a `lend offer` lease; empty otherwise.
	Phase           string                `json:"phase,omitempty"`
	FallbackReason  tunnel.FallbackReason `json:"fallback_reason,omitempty"`
	AttachedLeaseID string                `json:"attached_lease_id,omitempty"`
}

type lendStatusOutput struct {
	Active []activeLendStatus  `json:"active"`
	Recent []lend.HistoryEntry `json:"recent"`
	Opened []string            `json:"opened,omitempty"`
}

type activeLendRecord struct {
	store.LeaseRecord
	AttachedLeaseID string
}

func readActiveLendsReadOnly(ctx context.Context, stateDir string, now time.Time, pidAlive func(int) bool) ([]activeLendRecord, error) {
	h, err := lock.AcquireIfExists(ctx, stateDir, lock.DefaultTimeout)
	if err != nil {
		return nil, err
	}
	defer h.Release()

	live, err := store.ReadAndReapLeases(stateDir, now, pidAlive, false)
	if err != nil {
		return nil, err
	}
	watches, err := store.ReadAndReapWatches(stateDir, live, now, pidAlive, false)
	if err != nil {
		return nil, err
	}
	var out []activeLendRecord
	for _, rec := range live {
		if rec.Transport == "lend" {
			out = append(out, activeLendRecord{LeaseRecord: rec})
		}
	}
	for _, w := range watches {
		if w.Transport == "lend" {
			out = append(out, activeLendRecord{LeaseRecord: w.LeaseRecord, AttachedLeaseID: w.ParentLeaseID})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Serial != out[j].Serial {
			return out[i].Serial < out[j].Serial
		}
		return out[i].LeaseID < out[j].LeaseID
	})
	return out, nil
}

func runLendStatus(env *registry.Env, in registry.Input) (registry.Result, error) {
	path := []string{"lend", "status"}
	openFlag := in.Bool("open")
	guiFlag := in.Bool("gui")
	if guiFlag && !openFlag {
		return registry.Result{}, registry.UsageFor(env.Program, path, "--gui requires --open")
	}
	svc := servicesOf(env)
	if openFlag && svc.mac == nil {
		return registry.Result{}, envelope.New(envelope.CodeCapabilityUnsupported, "reopening a lend page requires macOS; on this platform inspect lends with `device-slot lend status`").
			WithNextAction(env.Program + " lend status")
	}

	stateDir, err := StateDir(env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	mgr, _, err := managerFor(env)
	if err != nil {
		return registry.Result{}, err
	}
	now := env.Now()
	recs, err := readActiveLendsReadOnly(context.Background(), stateDir, now, mgr.Proc.Alive)
	if err != nil {
		return registry.Result{}, err
	}
	active := make([]activeLendStatus, 0, len(recs))
	for _, rec := range recs {
		rem := rec.ExpiresEpoch - now.Unix()
		if rem < 0 {
			rem = 0
		}
		ctlSock, _ := store.ResolveLeaseControlSocket(stateDir, rec.LeaseID)
		item := activeLendStatus{
			LeaseID:         rec.LeaseID,
			Platform:        rec.Platform,
			DeviceKind:      rec.Kind,
			Serial:          lendDeviceID(rec.LeaseRecord),
			Fence:           rec.Fence,
			StartedAt:       rec.CreatedAt,
			ExpiresAt:       rec.ExpiresAt,
			TTLSec:          rec.TTLSec,
			RemainingSec:    rem,
			ControlSocket:   ctlSock,
			AttachedLeaseID: rec.AttachedLeaseID,
		}
		if rec.Lend != nil {
			item.Rights = rec.Lend.Rights
			item.CallerFP = rec.Lend.CallerFP
			item.Broker = rec.Lend.Broker
			item.Model = rec.Lend.Model
			item.Phase = rec.Lend.Phase
			if fb := tunnel.FallbackReason(rec.Lend.FallbackReason); fb.Valid() {
				item.FallbackReason = fb
			}
		}
		active = append(active, item)
	}
	recent, err := lend.ReadRecentHistory(stateDir, lend.DefaultHistoryLimit)
	if err != nil {
		return registry.Result{}, err
	}
	if recent == nil {
		recent = []lend.HistoryEntry{}
	}

	var (
		opened        []string
		warnings      = lendStatusFallbackWarnings(active, recent)
		headlessCount int
		failedReopens []error
	)
	if openFlag {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		for _, rec := range recs {
			launchURL, rerr := adbadapter.RequestControlReopen(ctx, stateDir, rec.LeaseID, rec.Fence)
			if rerr != nil {
				ae := envelope.As(rerr)
				if ae.Code == envelope.CodeCapabilityUnsupported {
					headlessCount++
				} else {
					failedReopens = append(failedReopens, rerr)
				}
				warnings = append(warnings, fmt.Sprintf("reopen %s (%s): %s", lendDeviceID(rec.LeaseRecord), rec.LeaseID, ae.Message))
				continue
			}
			if oerr := openLendPageURL(ctx, svc.mac, launchURL); oerr != nil {
				failedReopens = append(failedReopens, oerr)
				warnings = append(warnings, fmt.Sprintf("open browser for %s (%s): %s", lendDeviceID(rec.LeaseRecord), rec.LeaseID, envelope.As(oerr).Message))
				continue
			}
			opened = append(opened, rec.LeaseID)
		}
		cancel()

		out := lendStatusOutput{
			Active: active,
			Recent: recent,
			Opened: opened,
		}
		if len(opened) == 0 {
			if len(failedReopens) > 0 {
				if guiFlag {
					dctx, dcancel := context.WithTimeout(context.Background(), 15*time.Second)
					if derr := showInfoDialog(dctx, svc.mac, "device-slot", reopenFailedDialogBody(active, failedReopens[0])); derr != nil {
						warnings = append(warnings, "fallback dialog: "+envelope.As(derr).Message)
					}
					dcancel()
				}
				return registry.Result{Data: out, Warnings: warnings, Incomplete: true}, failedReopens[0]
			}
			if guiFlag {
				dctx, dcancel := context.WithTimeout(context.Background(), 15*time.Second)
				derr := showInfoDialog(dctx, svc.mac, "device-slot", nothingLentDialogBody(headlessCount, recent))
				dcancel()
				if derr != nil {
					return registry.Result{Data: out, Warnings: warnings, Incomplete: true}, derr
				}
			}
		}
		return registry.Result{Data: out, Warnings: warnings}, nil
	}

	return registry.Result{
		Data: lendStatusOutput{
			Active: active,
			Recent: recent,
		},
		Warnings: warnings,
	}, nil
}

func reopenFailedDialogBody(active []activeLendStatus, cause error) string {
	return fmt.Sprintf("Could not reopen the lend page for %d active lend(s): %s\n\nRun `device-slot lend status` or `device-slot lend stop` in Terminal.", len(active), sanitize.Strip(envelope.As(cause).Message))
}

func nothingLentDialogBody(headlessCount int, recent []lend.HistoryEntry) string {
	if headlessCount > 0 {
		return fmt.Sprintf("%d active terminal lend(s) running with no browser lend page attached.\n\nRun `device-slot lend status` or `device-slot lend stop` in Terminal.", headlessCount)
	}
	if len(recent) > 0 {
		last := recent[0]
		name := sanitize.Strip(last.Serial)
		if last.Model != "" {
			name = sanitize.Strip(last.Model) + " (" + name + ")"
		}
		ended := last.EndedAt
		if ts, err := time.Parse(time.RFC3339, last.EndedAt); err == nil {
			ended = ts.Local().Format("15:04:05")
		}
		return fmt.Sprintf("Nothing is currently being lent.\n\nLast lend: %s ended (%s) at %s.", name, sanitize.Strip(last.Cause), ended)
	}
	return "Nothing is currently being lent.\n\nClick a colleague's click-to-lend link to lend a plugged-in Android phone."
}

func textLendStatus(d any) string {
	o := d.(lendStatusOutput)
	var b strings.Builder
	fmt.Fprintf(&b, "Active lends: %d\n", len(o.Active))
	for _, a := range o.Active {
		name := a.Serial
		if a.Model != "" {
			name = a.Model + " (" + a.Serial + ")"
		}
		phase := ""
		if a.Phase != "" {
			phase = "  phase=" + a.Phase
		}
		if a.FallbackReason != "" {
			phase += "  fallback=" + string(a.FallbackReason)
		}
		if a.AttachedLeaseID != "" {
			phase += "  attached_lease=" + a.AttachedLeaseID
		}
		fmt.Fprintf(&b, "  %s  lease=%s  fence=%d  rights=%s  caller_fp=%s  remaining=%ds%s\n",
			name, a.LeaseID, a.Fence, a.Rights, a.CallerFP, a.RemainingSec, phase)
	}
	if len(o.Recent) > 0 {
		fmt.Fprintf(&b, "Recent lends: %d\n", len(o.Recent))
		for _, r := range o.Recent {
			extra := ""
			if r.Path != "" {
				extra += "  path=" + r.Path
			}
			var fb string
			var negMS int64
			if r.CloseReport != nil {
				fb = string(r.CloseReport.FallbackReason)
				negMS = r.CloseReport.NegotiateMS
			}
			if fb == "" && r.OwnerAttribution != nil {
				fb = string(r.OwnerAttribution.FallbackReason)
			}
			if negMS == 0 && r.OwnerAttribution != nil {
				negMS = r.OwnerAttribution.NegotiateMS
			}
			if fb != "" {
				extra += "  fallback=" + fb
			}
			if negMS > 0 {
				extra += fmt.Sprintf("  negotiate_ms=%d", negMS)
			}
			fmt.Fprintf(&b, "  %s  lease=%s  fence=%d  rights=%s  cause=%s%s  ended=%s\n",
				r.Serial, r.LeaseID, r.Fence, r.Rights, r.Cause, extra, r.EndedAt)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// --- lend stop ---

type lendStopOutput struct {
	Stopped          bool   `json:"stopped"`
	BarrierCompleted bool   `json:"barrier_completed"`
	PoolReleased     bool   `json:"pool_released"`
	DryRun           bool   `json:"dry_run"`
	LeaseID          string `json:"lease_id"`
	Serial           string `json:"serial"`
	Fence            uint64 `json:"fence"`
	Rights           string `json:"rights,omitempty"`
}

func runLendStop(env *registry.Env, in registry.Input) (registry.Result, error) {
	path := []string{"lend", "stop"}
	slotArg := in.Arg("slot")
	slotFlag := in.Str("slot")
	if slotArg != "" && slotFlag != "" && slotArg != slotFlag {
		return registry.Result{}, registry.UsageFor(env.Program, path, "positional <slot> %q conflicts with --slot %q", slotArg, slotFlag)
	}
	serialFilter := slotArg
	if serialFilter == "" {
		serialFilter = slotFlag
	}
	leaseFilter := in.Str("lease")
	hasFence := in.Given("fence")
	fenceFilter := in.Uint64("fence")

	stateDir, err := StateDir(env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	mgr, _, err := managerFor(env)
	if err != nil {
		return registry.Result{}, err
	}
	now := env.Now()
	recs, err := readActiveLendsReadOnly(context.Background(), stateDir, now, mgr.Proc.Alive)
	if err != nil {
		return registry.Result{}, err
	}

	target, err := selectLendToStop(env.Program, path, recs, serialFilter, leaseFilter, hasFence, fenceFilter)
	if err != nil {
		return registry.Result{}, err
	}

	rights := ""
	if target.Lend != nil {
		rights = target.Lend.Rights
	}
	if in.Bool("dry-run") {
		return ok(lendStopOutput{
			Stopped: false,
			DryRun:  true,
			LeaseID: target.LeaseID,
			Serial:  lendDeviceID(target.LeaseRecord),
			Fence:   target.Fence,
			Rights:  rights,
		})
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := adbadapter.RequestControlRevoke(ctx, stateDir, target.LeaseID, target.Fence, envelope.CodePreempted); err != nil {
		return registry.Result{}, err
	}
	// Generation-conditioned release ensures the pool file is gone immediately
	// when `lend stop` returns, without ever touching a newer generation.
	// For a watch-along, delete only watches/<serial>.json so the parent local
	// lease remains intact.
	var relErr error
	if target.AttachedLeaseID != "" {
		relErr = mgr.ReleaseWatchGeneration(ctx, stateDir, target.Serial, target.LeaseID, target.Fence)
	} else {
		relErr = mgr.ReleaseGeneration(ctx, stateDir, target.Serial, target.LeaseID, target.Fence)
	}
	if relErr != nil {
		ae := envelope.As(relErr)
		return registry.Result{}, envelope.New(
			ae.Code,
			"revocation barrier completed for %s (lease %s fence %d), but pool lease cleanup failed: %s",
			lendDeviceID(target.LeaseRecord), target.LeaseID, target.Fence, ae.Message,
		).WithDetails(map[string]any{
			"barrier_completed": true,
			"pool_released":     false,
			"serial":            lendDeviceID(target.LeaseRecord),
			"lease_id":          target.LeaseID,
			"fence":             target.Fence,
		})
	}

	return ok(lendStopOutput{
		Stopped:          true,
		BarrierCompleted: true,
		PoolReleased:     true,
		DryRun:           false,
		LeaseID:          target.LeaseID,
		Serial:           lendDeviceID(target.LeaseRecord),
		Fence:            target.Fence,
		Rights:           rights,
	})
}

func selectLendToStop(program string, path []string, recs []activeLendRecord, serialFilter, leaseFilter string, hasFence bool, fenceFilter uint64) (activeLendRecord, error) {
	if serialFilter != "" {
		for _, rec := range recs {
			if rec.Serial != serialFilter && lendDeviceID(rec.LeaseRecord) != serialFilter {
				continue
			}
			if leaseFilter != "" && rec.LeaseID != leaseFilter {
				return activeLendRecord{}, envelope.New(
					envelope.CodeFenceMismatch,
					"slot %s is held by newer lend %s (fence %d), not %s",
					lendDeviceID(rec.LeaseRecord), rec.LeaseID, rec.Fence, leaseFilter,
				)
			}
			if hasFence && rec.Fence != fenceFilter {
				return activeLendRecord{}, envelope.New(
					envelope.CodeFenceMismatch,
					"slot %s active lend %s has fence %d, not %d",
					lendDeviceID(rec.LeaseRecord), rec.LeaseID, rec.Fence, fenceFilter,
				)
			}
			return rec, nil
		}
		return activeLendRecord{}, envelope.New(envelope.CodeNotFound, "no active lend on slot %s", serialFilter)
	}

	if leaseFilter != "" {
		for _, rec := range recs {
			if rec.LeaseID != leaseFilter {
				continue
			}
			if hasFence && rec.Fence != fenceFilter {
				return activeLendRecord{}, envelope.New(
					envelope.CodeFenceMismatch,
					"active lend %s on %s has fence %d, not %d",
					rec.LeaseID, lendDeviceID(rec.LeaseRecord), rec.Fence, fenceFilter,
				)
			}
			return rec, nil
		}
		if len(recs) > 0 && hasFence {
			return activeLendRecord{}, envelope.New(
				envelope.CodeFenceMismatch,
				"lease %s (fence %d) is no longer active",
				leaseFilter, fenceFilter,
			)
		}
		return activeLendRecord{}, envelope.New(envelope.CodeNotFound, "no active lend with lease_id %s", leaseFilter)
	}

	if len(recs) == 0 {
		return activeLendRecord{}, envelope.New(envelope.CodeNotFound, "no active click-to-lend sessions")
	}
	if len(recs) > 1 {
		serials := make([]string, 0, len(recs))
		for _, rec := range recs {
			serials = append(serials, lendDeviceID(rec.LeaseRecord))
		}
		return activeLendRecord{}, registry.UsageFor(
			program, path,
			"%d active lends (%s); specify one: %s lend stop <slot>",
			len(recs), strings.Join(serials, ", "), program,
		)
	}
	rec := recs[0]
	if hasFence && rec.Fence != fenceFilter {
		return activeLendRecord{}, envelope.New(
			envelope.CodeFenceMismatch,
			"active lend %s on %s has fence %d, not %d",
			rec.LeaseID, lendDeviceID(rec.LeaseRecord), rec.Fence, fenceFilter,
		)
	}
	return rec, nil
}

// lendDeviceID is the device id lend status and stop print and accept: the
// serial on Android, a stable fingerprint for an iOS UDID.
func lendDeviceID(rec store.LeaseRecord) string {
	return lend.RedactedDeviceID(rec.Platform, rec.Serial)
}

func textLendStop(d any) string {
	o := d.(lendStopOutput)
	if o.DryRun {
		return fmt.Sprintf("dry-run: would stop lend on %s (lease=%s fence=%d)", o.Serial, o.LeaseID, o.Fence)
	}
	return fmt.Sprintf("stopped lend on %s (lease=%s fence=%d)", o.Serial, o.LeaseID, o.Fence)
}

// lendUpstreamDialer returns the host upstream ADB dialer for a lend worker:
// the Process.UpstreamDialer test override when set (as tests use), else
// the real adb server on adbPort.
func lendUpstreamDialer(override adbbridge.UpstreamDialer, adbPort string) adbbridge.UpstreamDialer {
	if override != nil {
		return override
	}
	return adbbridge.DefaultUpstreamDialer(adbPort)
}
