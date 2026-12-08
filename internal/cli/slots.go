package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/proc"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/slot"
	"github.com/loaful/device-slot/internal/store"
)

func slotVerbs(program string) []*registry.Verb {
	legacy := program == registry.LegacyProgram
	lsSummary := "list Android and iOS device slots, live states, active leases, and persisted fences"
	lsFlags := []registry.Flag{
		{Name: "platform", Kind: registry.FlagString, Input: sanitize.Platform, Help: "filter slots by platform: android or ios"},
		{Name: "device-set", Kind: registry.FlagString, Input: sanitize.Path, Help: "CoreSimulator device set directory passed to xcrun simctl --set <dir>"},
		{Name: "fields", Kind: registry.FlagString, Input: sanitize.Fields, Help: "comma-separated item fields to include in JSON output"},
		{Name: "limit", Kind: registry.FlagInt, Min: 1, Help: "maximum number of slot items to return"},
	}
	lsGuardrails := []string{
		"read-only: never mutates lease files, fences, or subdirectories",
		"runs only fixed list commands (adb devices -l, xcrun simctl --set <dir> list -j, xcrun devicectl list devices --json-output - --timeout 5)",
		"reports total and truncated in-band when --limit truncates results",
	}
	lsExamples := []string{
		program + " ls",
		program + " ls --platform ios",
		program + " ls --fields serial,platform,state,owner --limit 2",
	}

	leaseSummary := "acquire an idle Android or iOS slot, idempotently re-enter your lease, or take over a named generation"
	leaseFlags := []registry.Flag{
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
		{Name: "profile", Kind: registry.FlagString, Input: sanitize.Profile, Default: string(slot.ProfileFull), Help: "lease capability profile: full or h5"},
		{Name: "owner", Kind: registry.FlagString, Input: sanitize.ID, Help: "explicit lease owner/principal identifier"},
		{Name: "bind-pid", Kind: registry.FlagInt, Min: 1, Help: "bind lease liveness to an active local PID"},
		{Name: "ttl", Kind: registry.FlagDuration, Default: "30m", MinDur: slot.MinTTL, MaxDur: slot.MaxTTL, Help: "lease time-to-live (1s..4h)"},
		{Name: "wait", Kind: registry.FlagDuration, Default: "0s", MinDur: 0, MaxDur: slot.MaxWait, Help: "bounded wait for a free slot (0s..10m)"},
		{Name: "export-env", Kind: registry.FlagBool, Help: "print shell export lines for eval (fail-fast stderr on error)"},
		{Name: "takeover", Kind: registry.FlagBool, Help: "explicitly replace an incumbent lease owned by the same principal"},
		{Name: "replace-lease", Kind: registry.FlagString, Input: sanitize.ID, Help: "incumbent lease_id expected by --takeover"},
		{Name: "replace-fence", Kind: registry.FlagUint64, Min: 1, Help: "incumbent fence generation expected by --takeover"},
		{Name: "dry-run", Kind: registry.FlagBool, Help: "resolve and preview without creating lock or lease files"},
	}
	leaseGuardrails := []string{
		"choose at most one target selector (--phone, --fold, --tablet, --emulator, --simulator, --physical, --serial, --slot); --platform and --device-set narrow compatible selectors",
		"--export-env unsets inactive managed lease variables and prints explicit ANDROID_SERIAL/ADB_SLOT_LEASE, SIMULATOR_UDID/SIMULATOR_DEVICE_SET/DEVICE_SLOT_LEASE, or IOS_DEVICE_ID/IOS_DEVICE_UDID/DEVICE_SLOT_LEASE (never 'booted'); cannot be combined with --dry-run",
		"remote iOS config entries fail closed with capability_unsupported (exit 5)",
		"--takeover requires --slot/--serial, --replace-lease, and --replace-fence; concurrent racers receive superseded and other principals receive held_by_other",
		"persists a monotonic per-slot fence on disk before granting any new lease",
	}
	leaseExamples := []string{
		program + " lease --owner worker-1",
		program + " lease --simulator --device-set ~/Library/Developer/CoreSimulator/Devices --export-env",
		program + " lease --platform ios --physical --export-env",
		program + " lease --slot emulator-5554 --takeover --replace-lease sl-1234abcd --replace-fence 1 --owner worker-1",
	}

	releaseFlags := []registry.Flag{
		{Name: "owner", Kind: registry.FlagString, Input: sanitize.ID, Help: "explicit lease owner identifier"},
		{Name: "device-set", Kind: registry.FlagString, Input: sanitize.Path, Help: "CoreSimulator device set directory for verifying an unleased simulator serial"},
		{Name: "lease", Kind: registry.FlagString, Input: sanitize.ID, Help: "scope release to this lease_id (stale generations are ignored)"},
		{Name: "fence", Kind: registry.FlagUint64, Min: 1, Help: "scope release to this fence generation (stale generations are ignored)"},
		{Name: "force", Kind: registry.FlagBool, Help: "release another owner's lease (requires --confirm <serial>; refused when unattended)"},
		{Name: "confirm", Kind: registry.FlagString, Input: sanitize.ID, Help: "must repeat <serial> to authorize --force (-y/--yes never counts)"},
		{Name: "dry-run", Kind: registry.FlagBool, Help: "preview release without mutating state"},
	}

	renewFlags := []registry.Flag{
		{Name: "owner", Kind: registry.FlagString, Input: sanitize.ID, Help: "explicit lease owner identifier"},
		{Name: "lease", Kind: registry.FlagString, Input: sanitize.ID, Help: "require active lease_id to match before renewing"},
		{Name: "fence", Kind: registry.FlagUint64, Min: 1, Help: "require active fence generation to match before renewing"},
		{Name: "ttl", Kind: registry.FlagDuration, Default: "30m", MinDur: slot.MinTTL, MaxDur: slot.MaxTTL, Help: "new lease time-to-live (1s..4h)"},
		{Name: "dry-run", Kind: registry.FlagBool, Help: "preview renewal without mutating state"},
	}

	doctorSummary := "inspect local adb and xcrun discovery, config validity, active leases, fences, and stale socket directories"
	doctorFlags := []registry.Flag{
		{Name: "device-set", Kind: registry.FlagString, Input: sanitize.Path, Help: "CoreSimulator device set directory to inspect"},
	}

	if legacy {
		lsSummary = "list Android device slots, live adb states, active leases, and persisted fences"
		lsFlags = []registry.Flag{
			{Name: "fields", Kind: registry.FlagString, Input: sanitize.Fields, Help: "comma-separated item fields to include in JSON output"},
			{Name: "limit", Kind: registry.FlagInt, Min: 1, Help: "maximum number of slot items to return"},
		}
		lsGuardrails = []string{
			"read-only: never mutates lease files, fences, or subdirectories",
			"reports total and truncated in-band when --limit truncates results",
		}
		lsExamples = []string{program + " ls", program + " ls --fields serial,state,owner --limit 2"}

		leaseSummary = "acquire an idle Android slot, idempotently re-enter your lease, or take over a named generation"
		leaseFlags = []registry.Flag{
			{Name: "phone", Kind: registry.FlagBool, Help: "select a phone role slot"},
			{Name: "fold", Kind: registry.FlagBool, Help: "select a foldable/resizable role slot"},
			{Name: "emulator", Kind: registry.FlagBool, Help: "select an emulator slot"},
			{Name: "physical", Kind: registry.FlagBool, Help: "select a physical USB device slot"},
			{Name: "serial", Kind: registry.FlagString, Input: sanitize.ID, Help: "select an explicit slot serial"},
			{Name: "slot", Kind: registry.FlagString, Input: sanitize.ID, Help: "select an explicit slot id (alias for --serial)"},
			{Name: "profile", Kind: registry.FlagString, Input: sanitize.Profile, Default: string(slot.ProfileFull), Help: "lease capability profile: full or h5"},
			{Name: "owner", Kind: registry.FlagString, Input: sanitize.ID, Help: "explicit lease owner/principal identifier"},
			{Name: "bind-pid", Kind: registry.FlagInt, Min: 1, Help: "bind lease liveness to an active local PID"},
			{Name: "ttl", Kind: registry.FlagDuration, Default: "30m", MinDur: slot.MinTTL, MaxDur: slot.MaxTTL, Help: "lease time-to-live (1s..4h)"},
			{Name: "wait", Kind: registry.FlagDuration, Default: "0s", MinDur: 0, MaxDur: slot.MaxWait, Help: "bounded wait for a free slot (0s..10m)"},
			{Name: "export-env", Kind: registry.FlagBool, Help: "print shell export lines for eval (fail-fast stderr on error)"},
			{Name: "takeover", Kind: registry.FlagBool, Help: "explicitly replace an incumbent lease owned by the same principal"},
			{Name: "replace-lease", Kind: registry.FlagString, Input: sanitize.ID, Help: "incumbent lease_id expected by --takeover"},
			{Name: "replace-fence", Kind: registry.FlagUint64, Min: 1, Help: "incumbent fence generation expected by --takeover"},
			{Name: "dry-run", Kind: registry.FlagBool, Help: "resolve and preview without creating lock or lease files"},
		}
		leaseGuardrails = []string{
			"choose at most one selector (--phone, --fold, --emulator, --physical, --serial, --slot)",
			"--export-env cannot be combined with --dry-run",
			"--takeover requires --slot/--serial, --replace-lease, and --replace-fence; concurrent racers receive superseded and other principals receive held_by_other",
			"persists a monotonic per-slot fence on disk before granting any new lease",
		}
		leaseExamples = []string{
			program + " lease --owner worker-1",
			program + " lease --fold --wait 10s --ttl 15m",
			program + " lease --export-env",
			program + " lease --slot emulator-5554 --takeover --replace-lease sl-1234abcd --replace-fence 1 --owner worker-1",
		}

		releaseFlags = []registry.Flag{
			{Name: "owner", Kind: registry.FlagString, Input: sanitize.ID, Help: "explicit lease owner identifier"},
			{Name: "lease", Kind: registry.FlagString, Input: sanitize.ID, Help: "scope release to this lease_id (stale generations are ignored)"},
			{Name: "fence", Kind: registry.FlagUint64, Min: 1, Help: "scope release to this fence generation (stale generations are ignored)"},
			{Name: "force", Kind: registry.FlagBool, Help: "release another owner's lease (requires --confirm <serial>; refused when unattended)"},
			{Name: "confirm", Kind: registry.FlagString, Input: sanitize.ID, Help: "must repeat <serial> to authorize --force (-y/--yes never counts)"},
			{Name: "dry-run", Kind: registry.FlagBool, Help: "preview release without mutating state"},
		}
		renewFlags = []registry.Flag{
			{Name: "owner", Kind: registry.FlagString, Input: sanitize.ID, Help: "explicit lease owner identifier"},
			{Name: "lease", Kind: registry.FlagString, Input: sanitize.ID, Help: "require active lease_id to match before renewing"},
			{Name: "fence", Kind: registry.FlagUint64, Min: 1, Help: "require active fence generation to match before renewing"},
			{Name: "ttl", Kind: registry.FlagDuration, Default: "30m", MinDur: slot.MinTTL, MaxDur: slot.MaxTTL, Help: "new lease time-to-live (1s..4h)"},
			{Name: "dry-run", Kind: registry.FlagBool, Help: "preview renewal without mutating state"},
		}

		doctorSummary = "inspect local adb discovery, config validity, active leases, fences, and stale socket directories"
		doctorFlags = nil
	}
	verbs := []*registry.Verb{
		{
			Path:       []string{"ls"},
			Aliases:    []string{"status"},
			Summary:    lsSummary,
			Mutating:   false,
			Flags:      lsFlags,
			Guardrails: lsGuardrails,
			Examples:   lsExamples,
			Run:        runLS,
			Text:       textLS,
		},
		{
			Path:       []string{"lease"},
			Summary:    leaseSummary,
			Mutating:   true,
			Idempotent: true,
			Flags:      leaseFlags,
			ForceText: func(rawArgs []string, _ string) bool {
				return hasFlagBeforeDD(rawArgs, "--export-env")
			},
			Guardrails: leaseGuardrails,
			Examples:   leaseExamples,
			Run:        runLease,
			Text:       textLease,
		},
		{
			Path:       []string{"renew"},
			Summary:    "extend TTL on an active lease without advancing its fence generation",
			Mutating:   true,
			Idempotent: true,
			Args: []registry.Arg{
				{Name: "serial", Kind: sanitize.ID, Help: "optional slot id/serial; defaults to the caller's active lease"},
			},
			Flags: renewFlags,
			Guardrails: []string{
				"returns fence_mismatch if --lease or --fence does not match the active generation",
			},
			Examples: []string{program + " renew --ttl 20m", program + " renew emulator-5554 --owner worker-1 --ttl 10m"},
			Run:      runRenew,
			Text:     textRenew,
		},
		{
			Path:       []string{"release"},
			Summary:    "release an active lease while keeping the persisted per-slot fence intact",
			Mutating:   true,
			Idempotent: true,
			Args: []registry.Arg{
				{Name: "serial", Kind: sanitize.ID, Help: "optional slot id/serial; required with --force"},
			},
			Flags:   releaseFlags,
			Confirm: &registry.Confirm{Flag: "confirm", Target: "serial", When: "force"},
			Guardrails: []string{
				"--force requires positional <serial> and --confirm <serial>; -y/--yes is ignored",
				"unattended markers (ME_UNATTENDED, AGY_UNATTENDED, OWL_DISPATCH_RUN, OWL_DISPATCH_RUN_ID) refuse --force with exit 6",
				"a late release scoped with --lease/--fence from an older generation changes nothing",
			},
			Examples: []string{
				program + " release",
				program + " release emulator-5554 --owner worker-1 --lease sl-1234abcd --fence 1",
				program + " release emulator-5554 --force --confirm emulator-5554",
			},
			Run:  runRelease,
			Text: textRelease,
		},
		{
			Path:     []string{"doctor"},
			Summary:  doctorSummary,
			Mutating: false,
			Flags:    doctorFlags,
			Guardrails: []string{
				"read-only: creates no files or directories",
			},
			Examples: []string{program + " doctor", program + " doctor --pretty"},
			Run:      runDoctor,
			Text:     textDoctor,
		},
	}
	if !legacy {
		verbs = append(verbs, &registry.Verb{
			Path:       []string{"unpark"},
			Summary:    "verify zero lingering adb reverse mappings on a parked Android slot and clear cleanup_pending",
			Mutating:   true,
			Idempotent: true,
			Args: []registry.Arg{
				{Name: "slot", Kind: sanitize.ID, Required: true, Help: "parked Android slot serial to verify and unpark"},
			},
			Flags: []registry.Flag{
				{Name: "dry-run", Kind: registry.FlagBool, Help: "verify reverse cleanup and preview unpark without mutating state"},
			},
			Guardrails: []string{
				"verifies zero remaining adb reverse mappings via upstream reverse:list-forward before clearing cleanup_pending",
				"clears both the cleanup_pending marker and any dead reverse-bearing lease record under pool.lock while preserving the persisted per-slot fence",
				"fails closed with cleanup_pending if reverse mappings remain or the device cannot be reached",
			},
			Examples: []string{
				program + " unpark USB0001",
				program + " unpark USB0001 --dry-run",
			},
			Run:  runUnpark,
			Text: textUnpark,
		})
	}
	return verbs
}

type slotSelectors struct {
	platform  slot.Platform
	role      string
	kind      string
	serial    string
	deviceSet string
}

func parseSlotSelectors(env *registry.Env, verbPath []string, in registry.Input) (slotSelectors, error) {
	sel := slotSelectors{
		platform:  slot.Platform(in.Str("platform")),
		deviceSet: in.Str("device-set"),
	}
	filterCount := 0
	if in.Bool("phone") {
		sel.role = string(slot.RolePhone)
		filterCount++
	}
	if in.Bool("fold") {
		sel.role = string(slot.RoleFold)
		filterCount++
	}
	if in.Bool("tablet") {
		sel.role = string(slot.RoleTablet)
		filterCount++
	}
	if in.Bool("emulator") {
		sel.kind = string(slot.KindEmulator)
		filterCount++
	}
	if in.Bool("simulator") {
		sel.kind = string(slot.KindSimulator)
		filterCount++
	}
	if in.Bool("physical") {
		sel.kind = string(slot.KindPhysical)
		filterCount++
	}
	if s := in.Str("serial"); s != "" {
		sel.serial = s
		filterCount++
	}
	if s := in.Str("slot"); s != "" {
		sel.serial = s
		filterCount++
	}
	if filterCount > 1 {
		return slotSelectors{}, registry.UsageFor(env.Program, verbPath, "choose at most one of --phone, --fold, --tablet, --emulator, --simulator, --physical, --serial, --slot")
	}
	if env.Legacy {
		if sel.platform == slot.PlatformIOS || sel.kind == string(slot.KindSimulator) || sel.deviceSet != "" {
			return slotSelectors{}, registry.UsageFor(env.Program, verbPath, "iOS selectors (--platform ios, --simulator, --device-set) are only supported via device-slot, not legacy adb-slot")
		}
	}
	if sel.platform == slot.PlatformAndroid && sel.kind == string(slot.KindSimulator) {
		return slotSelectors{}, registry.UsageFor(env.Program, verbPath, "--simulator is only valid for platform ios")
	}
	if sel.platform == slot.PlatformIOS && sel.kind == string(slot.KindEmulator) {
		return slotSelectors{}, registry.UsageFor(env.Program, verbPath, "--emulator is only valid for platform android")
	}
	if sel.platform == slot.PlatformIOS && sel.role == string(slot.RoleFold) {
		return slotSelectors{}, registry.UsageFor(env.Program, verbPath, "--fold is only valid for platform android")
	}
	if sel.deviceSet != "" && (sel.platform == slot.PlatformAndroid || sel.kind == string(slot.KindEmulator) || sel.kind == string(slot.KindPhysical) || sel.role == string(slot.RoleFold)) {
		return slotSelectors{}, registry.UsageFor(env.Program, verbPath, "--device-set is only valid for iOS simulators")
	}
	return sel, nil
}

func hasFlagBeforeDD(args []string, flag string) bool {
	for _, tok := range args {
		if tok == "--" {
			return false
		}
		if tok == flag {
			return true
		}
	}
	return false
}

func managerFor(env *registry.Env) (*slot.Manager, slot.RuntimeEnv, error) {
	stateDir, err := StateDir(env.Legacy, env.Getenv, env.Home)
	if err != nil {
		return nil, slot.RuntimeEnv{}, err
	}
	var svc cliServices
	if s, ok := env.Services.(cliServices); ok {
		svc = s
	}
	adbClient := svc.adb
	if adbClient == nil {
		adbClient = adb.Runner{Environ: env.Environ()}
	}
	iosClient := svc.ios
	if iosClient == nil {
		iosClient = ios.Runner{Environ: env.Environ()}
	}
	procInspector := svc.proc
	if procInspector == nil {
		procInspector = proc.OS{PathEnv: env.Getenv("PATH")}
	}
	mgr := &slot.Manager{
		ADB:  adbClient,
		IOS:  iosClient,
		Proc: procInspector,
		Now:  env.Now,
		RevokeScoped: func(ctx context.Context, stateDir string, rec store.LeaseRecord, reason envelope.Code) error {
			return adbadapter.RequestControlRevoke(ctx, stateDir, rec.LeaseID, rec.Fence, reason)
		},
		VerifyReverseClean: func(ctx context.Context, serial string) error {
			dialer := svc.upstreamDialer
			if dialer == nil {
				adbPort, portErr := adb.Port(env.Legacy, env.Getenv)
				if portErr != nil {
					return portErr
				}
				dialer = adbbridge.DefaultUpstreamDialer(adbPort)
			}
			return adbbridge.VerifyDeviceReverseClean(ctx, dialer, serial)
		},
		VerifyScreenClean: func(ctx context.Context, serial string, entries []store.ScreenJournalRecord, dryRun bool) error {
			dialer := svc.upstreamDialer
			if dialer == nil {
				adbPort, portErr := adb.Port(env.Legacy, env.Getenv)
				if portErr != nil {
					return portErr
				}
				dialer = adbbridge.DefaultUpstreamDialer(adbPort)
			}
			return screen.VerifyDeviceScreenEntries(ctx, dialer, serial, entries, dryRun)
		},
	}
	rt := slot.RuntimeEnv{
		Program:  env.Program,
		Legacy:   env.Legacy,
		StateDir: stateDir,
		Home:     env.Home,
		Cwd:      env.Cwd,
		Getenv:   env.Getenv,
	}
	return mgr, rt, nil
}

type lsOutput struct {
	slot.ListResult
	legacy bool
}

func runLS(env *registry.Env, in registry.Input) (registry.Result, error) {
	platform := slot.Platform(in.Str("platform"))
	deviceSet := in.Str("device-set")
	if env.Legacy && (platform == slot.PlatformIOS || deviceSet != "") {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"ls"}, "iOS filters (--platform ios, --device-set) are only supported via device-slot, not legacy adb-slot")
	}
	if platform == slot.PlatformAndroid && deviceSet != "" {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"ls"}, "--device-set is only valid for iOS simulators")
	}
	var fields []string
	if raw := in.Str("fields"); raw != "" {
		fields = strings.Split(raw, ",")
	}
	limit := in.Int("limit")
	mgr, rt, err := managerFor(env)
	if err != nil {
		return registry.Result{}, err
	}
	res, err := mgr.List(context.Background(), rt, slot.ListOptions{
		Platform:  platform,
		DeviceSet: deviceSet,
		Fields:    fields,
		Limit:     limit,
	})
	if err != nil {
		return registry.Result{}, err
	}
	return registry.Result{Data: lsOutput{ListResult: res, legacy: env.Legacy}, Warnings: res.Warnings}, nil
}

func textLS(d any) string {
	out := d.(lsOutput)
	res := out.ListResult
	serialW := 14
	for _, item := range res.RawItems {
		if len(item.Serial) > serialW {
			serialW = len(item.Serial)
		}
	}
	if out.legacy {
		lines := []string{fmt.Sprintf("%-*s %-9s %-9s %-7s %s", serialW, "SERIAL", "ROLE", "ADB", "STATE", "OWNER")}
		for _, item := range res.RawItems {
			owner := "-"
			if item.Owner != nil && *item.Owner != "" {
				owner = *item.Owner
			}
			lines = append(lines, fmt.Sprintf("%-*s %-9s %-9s %-7s %s", serialW, item.Serial, item.Role, item.ADBState, item.State, owner))
		}
		return strings.Join(lines, "\n")
	}
	lines := []string{fmt.Sprintf("%-*s %-8s %-9s %-9s %-12s %-7s %s", serialW, "SERIAL", "PLATFORM", "KIND", "ROLE", "DEVICE", "STATE", "OWNER")}
	for _, item := range res.RawItems {
		owner := "-"
		if item.Owner != nil && *item.Owner != "" {
			owner = *item.Owner
		}
		devState := item.DeviceState
		if devState == "" {
			devState = item.ADBState
		}
		lines = append(lines, fmt.Sprintf("%-*s %-8s %-9s %-9s %-12s %-7s %s", serialW, item.Serial, item.Platform, item.Kind, item.Role, devState, item.State, owner))
	}
	return strings.Join(lines, "\n")
}

type leaseOutput struct {
	slot.LeaseResult
	exportEnv bool
	legacy    bool
}

func runLease(env *registry.Env, in registry.Input) (registry.Result, error) {
	sel, err := parseSlotSelectors(env, []string{"lease"}, in)
	if err != nil {
		return registry.Result{}, err
	}

	dryRun := in.Bool("dry-run")
	exportEnv := in.Bool("export-env")
	if dryRun && exportEnv {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"lease"}, "--export-env cannot be combined with --dry-run; use --json or --pretty to preview")
	}

	takeover := in.Bool("takeover")
	replaceLease := in.Str("replace-lease")
	replaceFence := in.Uint64("replace-fence")
	if !takeover && (replaceLease != "" || replaceFence > 0) {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"lease"}, "--replace-lease and --replace-fence require --takeover")
	}
	if takeover {
		if sel.role != "" || sel.kind != "" {
			return registry.Result{}, registry.UsageFor(env.Program, []string{"lease"}, "--takeover requires an explicit --slot or --serial, not a role/kind filter")
		}
		if sel.serial == "" || replaceLease == "" || replaceFence == 0 {
			return registry.Result{}, registry.UsageFor(env.Program, []string{"lease"}, "--takeover requires --slot (or --serial), --replace-lease, and --replace-fence")
		}
		if in.Given("wait") && in.Duration("wait") > 0 {
			return registry.Result{}, registry.UsageFor(env.Program, []string{"lease"}, "--takeover cannot be combined with --wait")
		}
	}

	var bindPID *int
	if in.Given("bind-pid") {
		p := in.Int("bind-pid")
		bindPID = &p
	}

	mgr, rt, err := managerFor(env)
	if err != nil {
		return registry.Result{}, err
	}

	var res slot.LeaseResult
	if takeover {
		res, err = mgr.Takeover(context.Background(), rt, slot.TakeoverOptions{
			Platform:     sel.platform,
			Serial:       sel.serial,
			DeviceSet:    sel.deviceSet,
			Transport:    string(slot.TransportLocal),
			ReplaceLease: replaceLease,
			ReplaceFence: replaceFence,
			Profile:      slot.Profile(in.Str("profile")),
			Owner:        in.Str("owner"),
			BindPID:      bindPID,
			TTL:          in.Duration("ttl"),
			DryRun:       dryRun,
		})
	} else {
		res, err = mgr.Acquire(context.Background(), rt, slot.AcquireOptions{
			Platform:        sel.platform,
			Role:            sel.role,
			Kind:            sel.kind,
			Serial:          sel.serial,
			DeviceSet:       sel.deviceSet,
			Transport:       string(slot.TransportLocal),
			Profile:         slot.Profile(in.Str("profile")),
			ProfileExplicit: in.Given("profile"),
			Owner:           in.Str("owner"),
			BindPID:         bindPID,
			TTL:             in.Duration("ttl"),
			Wait:            in.Duration("wait"),
			DryRun:          dryRun,
		})
	}
	if err != nil {
		return registry.Result{}, err
	}
	return ok(leaseOutput{LeaseResult: res, exportEnv: exportEnv, legacy: env.Legacy})
}

func shellSingleQuote(v string) string {
	return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'"
}

func orderedExportKeys(res slot.LeaseResult) []string {
	if res.Platform == string(slot.PlatformIOS) {
		if res.Kind == string(slot.KindSimulator) {
			return []string{"SIMULATOR_UDID", "SIMULATOR_DEVICE_SET", "DEVICE_SLOT_LEASE"}
		}
		return []string{"IOS_DEVICE_ID", "IOS_DEVICE_UDID", "DEVICE_SLOT_LEASE"}
	}
	return []string{"ANDROID_SERIAL", "ADB_SLOT_LEASE"}
}

func leaseExportsFor(res slot.LeaseResult) map[string]string {
	if len(res.Exports) > 0 {
		out := make(map[string]string, len(res.Exports))
		for k, v := range res.Exports {
			out[k] = v
		}
		return out
	}
	return slot.LeaseExports(slot.Platform(res.Platform), res.Kind, res.Serial, res.DeviceSet, res.UDID, res.LeaseID)
}

func textLease(d any) string {
	out := d.(leaseOutput)
	if out.exportEnv {
		exports := leaseExportsFor(out.LeaseResult)
		var lines []string
		// In native mode, unset inactive managed lease variables before applying
		// the new exports so switching platforms or optional IOS_DEVICE_UDID in
		// one shell never leaves stale DEVICE_SLOT_LEASE or device IDs behind.
		// Legacy adb-slot preserves its exact two-line export ABI.
		if !out.legacy {
			var toUnset []string
			for _, k := range allLeaseEnvKeys {
				if v, ok := exports[k]; !ok || v == "" {
					toUnset = append(toUnset, k)
				}
			}
			if len(toUnset) > 0 {
				lines = append(lines, "unset "+strings.Join(toUnset, " "))
			}
		}
		for _, k := range orderedExportKeys(out.LeaseResult) {
			if v, ok := exports[k]; ok && v != "" {
				lines = append(lines, fmt.Sprintf("export %s=%s", k, shellSingleQuote(v)))
			}
		}
		return strings.Join(lines, "\n")
	}
	return fmt.Sprintf("%s (%s/%s, lease=%s, fence=%d, owner=%s)", out.Serial, out.Platform, out.Role, out.LeaseID, out.Fence, out.Owner)
}

func scopedLeaseFromEnv(env *registry.Env) (string, error) {
	if env.Getenv == nil {
		return "", nil
	}
	keys := []string{"DEVICE_SLOT_LEASE", "ADB_SLOT_LEASE"}
	if env.Legacy {
		keys = []string{"ADB_SLOT_LEASE", "DEVICE_SLOT_LEASE"}
	}
	for _, k := range keys {
		raw := strings.TrimSpace(env.Getenv(k))
		if raw == "" {
			continue
		}
		if why := sanitize.Check(sanitize.ID, raw); why != "" {
			return "", envelope.New(envelope.CodeInvalidInput, "%s %s", k, why).
				WithDetails(map[string]any{"field": k, "reason": why})
		}
		return raw, nil
	}
	return "", nil
}

func runRenew(env *registry.Env, in registry.Input) (registry.Result, error) {
	leaseID := in.Str("lease")
	fence := in.Uint64("fence")
	if leaseID == "" && fence == 0 {
		var err error
		if leaseID, err = scopedLeaseFromEnv(env); err != nil {
			return registry.Result{}, err
		}
	}
	mgr, rt, err := managerFor(env)
	if err != nil {
		return registry.Result{}, err
	}
	res, err := mgr.Renew(context.Background(), rt, slot.RenewOptions{
		Serial:  in.Arg("serial"),
		Owner:   in.Str("owner"),
		LeaseID: leaseID,
		Fence:   fence,
		TTL:     in.Duration("ttl"),
		DryRun:  in.Bool("dry-run"),
	})
	if err != nil {
		return registry.Result{}, err
	}
	return ok(res)
}

func textRenew(d any) string {
	res := d.(slot.RenewResult)
	return fmt.Sprintf("renewed %s until %s", res.Serial, res.ExpiresAt)
}

func runRelease(env *registry.Env, in registry.Input) (registry.Result, error) {
	deviceSet := in.Str("device-set")
	if env.Legacy && deviceSet != "" {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"release"}, "--device-set is only supported via device-slot, not legacy adb-slot")
	}
	force := in.Bool("force")
	confirm := in.Str("confirm")
	leaseID := in.Str("lease")
	fence := in.Uint64("fence")
	if !force && confirm != "" {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"release"}, "--confirm requires --force")
	}
	if force && (leaseID != "" || fence > 0) {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"release"}, "--force cannot be combined with --lease or --fence")
	}
	if !force && leaseID == "" && fence == 0 {
		var err error
		if leaseID, err = scopedLeaseFromEnv(env); err != nil {
			return registry.Result{}, err
		}
	}
	mgr, rt, err := managerFor(env)
	if err != nil {
		return registry.Result{}, err
	}
	res, err := mgr.Release(context.Background(), rt, slot.ReleaseOptions{
		Serial:    in.Arg("serial"),
		DeviceSet: deviceSet,
		Owner:     in.Str("owner"),
		LeaseID:   leaseID,
		Fence:     fence,
		Force:     force,
		Confirm:   confirm,
		DryRun:    in.Bool("dry-run"),
	})
	if err != nil {
		return registry.Result{}, err
	}
	return ok(res)
}

func textRelease(d any) string {
	res := d.(slot.ReleaseResult)
	if res.Released && res.Serial != nil {
		return "released " + *res.Serial
	}
	if res.Ignored {
		return "ignored stale generation release"
	}
	return "no matching lease to release"
}

func runDoctor(env *registry.Env, in registry.Input) (registry.Result, error) {
	deviceSet := in.Str("device-set")
	if env.Legacy && deviceSet != "" {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"doctor"}, "--device-set is only supported via device-slot, not legacy adb-slot")
	}
	mgr, rt, err := managerFor(env)
	if err != nil {
		return registry.Result{}, err
	}
	res, err := mgr.DoctorWithOptions(context.Background(), rt, slot.DoctorOptions{DeviceSet: deviceSet})
	if err != nil {
		return registry.Result{}, err
	}
	return ok(res)
}

func runUnpark(env *registry.Env, in registry.Input) (registry.Result, error) {
	mgr, rt, err := managerFor(env)
	if err != nil {
		return registry.Result{}, err
	}
	res, err := mgr.Unpark(context.Background(), rt, slot.UnparkOptions{
		Serial: in.Arg("slot"),
		DryRun: in.Bool("dry-run"),
	})
	if err != nil {
		return registry.Result{}, err
	}
	return ok(res)
}

func textUnpark(d any) string {
	res := d.(slot.UnparkResult)
	if res.DryRun {
		if res.WasParked {
			return fmt.Sprintf("dry-run unpark %s: reverse clean, would clear cleanup_pending", res.Serial)
		}
		return fmt.Sprintf("dry-run unpark %s: reverse clean, slot is not parked", res.Serial)
	}
	if res.Changed {
		return fmt.Sprintf("unparked %s (reverse verified clean)", res.Serial)
	}
	return fmt.Sprintf("%s is not parked (reverse verified clean)", res.Serial)
}

func textDoctor(d any) string {
	res := d.(slot.DoctorResult)
	var b strings.Builder
	status := "healthy"
	if !res.Healthy {
		status = "unhealthy"
	}
	fmt.Fprintf(&b, "doctor: %s (state=%s, adb_port=%s, config=%s", status, res.StateDir, res.ADBPort, res.ConfigSource)
	if res.SimulatorDeviceSet != "" {
		fmt.Fprintf(&b, ", sim_set=%s", res.SimulatorDeviceSet)
	}
	b.WriteString(")\n")
	for _, c := range res.Checks {
		fmt.Fprintf(&b, "  [%s] %s: %s\n", c.Status, c.Name, c.Detail)
	}
	return strings.TrimRight(b.String(), "\n")
}
