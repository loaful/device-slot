package slot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/lock"
	"github.com/loaful/device-slot/internal/proc"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/store"
)

var (
	implicitOwnerEnvKeys = []string{
		"AM_ME",
		"ANTIGRAVITY_CONVERSATION_ID",
		"CLAUDE_SESSION_ID",
		"CODEX_THREAD_ID",
		"REX_BLOCK",
	}
)

// IOSCleanupCheck describes one parked iOS slot to verify before clearing
// cleanup_pending in Manager.Unpark or reconcileBeforeAcquire.
type IOSCleanupCheck struct {
	StateDir  string
	Serial    string
	DeviceSet string
	Marker    store.CleanupPendingRecord
	HasMarker bool
	RawLease  store.LeaseRecord
	HasRaw    bool
	DryRun    bool
}

// Manager executes local Android and iOS slot operations against injectable
// ADB, iOS (xcrun), process, and clock dependencies so every test stays hermetic.
type Manager struct {
	ADB                adb.Client
	IOS                ios.Client
	Proc               proc.Inspector
	Now                func() time.Time
	LockTimeout        time.Duration
	PollInterval       time.Duration
	RevokeScoped       func(ctx context.Context, stateDir string, rec store.LeaseRecord, reason envelope.Code) error
	VerifyReverseClean func(ctx context.Context, serial string) error
	VerifyScreenClean  func(ctx context.Context, serial string, entries []store.ScreenJournalRecord, dryRun bool) error
	VerifyIOSClean     func(ctx context.Context, check IOSCleanupCheck) error
	BootSimulator      func(ctx context.Context, deviceSet, udid string) error
	ShutdownSimulator  func(ctx context.Context, deviceSet, udid string) error
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

//go:noinline
func (m *Manager) lockTimeout() time.Duration {
	if m.LockTimeout > 0 {
		return m.LockTimeout
	}
	return lock.DefaultTimeout
}

func (m *Manager) pollInterval() time.Duration {
	if m.PollInterval > 0 {
		return m.PollInterval
	}
	return 250 * time.Millisecond
}

// RuntimeEnv carries the invocation's isolated environment parameters.
type RuntimeEnv struct {
	Program  string
	StateDir string
	Home     string
	Cwd      string
	Getenv   func(string) string
}

//go:noinline
func (e RuntimeEnv) prog() string {
	if e.Program != "" {
		return e.Program
	}
	return "device-slot"
}

// harnessSessionEnvVars are the environment variables the agent harnesses on
// this Mac set in every shell they start. Any non-empty value, including a
// misspelled one, marks an agent session, where `release --force` may not take
// over another owner's lease. They are a negative signal only: a child process
// can clear them, and none of them grants anything.
var harnessSessionEnvVars = []string{"CLAUDECODE", "CODEX_THREAD_ID", "PI_SESSION_ID", "ANTIGRAVITY_AGENT"}

// agentSessionVars returns the harness session variables set to a non-empty
// value, in harnessSessionEnvVars order; empty outside an agent session.
func agentSessionVars(getenv func(string) string) []string {
	if getenv == nil {
		return nil
	}
	var set []string
	for _, key := range harnessSessionEnvVars {
		if getenv(key) != "" {
			set = append(set, key)
		}
	}
	return set
}

// ResolveOwnerAndPID resolves owner and bound PID from flags, DEVICE_SLOT_OWNER,
// implicit agent/session env markers, or the ancestor process PID.
func ResolveOwnerAndPID(
	explicitOwner string,
	explicitBindPID *int,
	getenv func(string) string,
	inspector proc.Inspector,
) (string, *int, error) {
	if explicitBindPID != nil {
		if *explicitBindPID <= 0 || inspector == nil || !inspector.Alive(*explicitBindPID) {
			return "", nil, envelope.New(envelope.CodeInvalidInput, "--bind-pid %d is not a live process", *explicitBindPID).
				WithDetails(map[string]any{"field": "--bind-pid", "pid": *explicitBindPID})
		}
	}
	if explicitOwner != "" {
		return explicitOwner, explicitBindPID, nil
	}
	if getenv != nil {
		const k = "DEVICE_SLOT_OWNER"
		if raw := strings.TrimSpace(getenv(k)); raw != "" {
			if why := sanitize.Check(sanitize.ID, raw); why != "" {
				return "", nil, envelope.New(envelope.CodeInvalidInput, "%s %s", k, why).
					WithDetails(map[string]any{"field": k, "reason": why})
			}
			return raw, explicitBindPID, nil
		}
	}

	var holderPID int
	if explicitBindPID != nil {
		holderPID = *explicitBindPID
	} else if inspector != nil {
		holderPID = inspector.AncestorPID()
	}
	pidPtr := &holderPID
	if getenv != nil {
		for _, k := range implicitOwnerEnvKeys {
			if raw := strings.TrimSpace(getenv(k)); raw != "" {
				if cleaned := sanitize.SanitizeEnvOwner(raw); cleaned != "" {
					return cleaned, pidPtr, nil
				}
			}
		}
	}
	return fmt.Sprintf("pid-%d", holderPID), pidPtr, nil
}

// ListOptions configures List (`ls`).
type ListOptions struct {
	Platform  Platform
	DeviceSet string
	Fields    []string
	Limit     int
}

// ListResult is the payload of `ls`.
type ListResult struct {
	Source    string           `json:"source"`
	Items     []map[string]any `json:"items"`
	RawItems  []SlotItem       `json:"-"`
	Warnings  []string         `json:"-"`
	Total     int              `json:"total"`
	Truncated bool             `json:"truncated"`
}

// SlotItem is the flat + structured per-slot view emitted by `ls`.
type SlotItem struct {
	ID             string       `json:"id"`
	Serial         string       `json:"serial"`
	Platform       Platform     `json:"platform"`
	Role           string       `json:"role"`
	Kind           string       `json:"kind"`
	AVD            *string      `json:"avd"`
	DeviceSet      string       `json:"device_set,omitempty"`
	UDID           string       `json:"udid,omitempty"`
	Label          string       `json:"label"`
	Backend        string       `json:"backend"`
	Capabilities   []Cap        `json:"capabilities"`
	ADBState       string       `json:"adb_state,omitempty"`
	DeviceState    string       `json:"device_state,omitempty"`
	State          string       `json:"state"`
	Absent         AbsentReason `json:"absent,omitempty"`
	Owner          *string      `json:"owner"`
	PID            *int         `json:"pid"`
	LeaseID        *string      `json:"lease_id"`
	ExpiresAt      *string      `json:"expires_at"`
	Fence          uint64       `json:"fence"`
	PersistedFence uint64       `json:"persisted_fence"`
	Profile        string       `json:"profile,omitempty"`
	Transport      string       `json:"transport,omitempty"`
}

func (s SlotItem) toMap() map[string]any {
	m := map[string]any{
		"id":              s.ID,
		"serial":          s.Serial,
		"platform":        string(s.Platform),
		"role":            s.Role,
		"kind":            s.Kind,
		"avd":             s.AVD,
		"label":           s.Label,
		"backend":         s.Backend,
		"capabilities":    s.Capabilities,
		"device_state":    s.DeviceState,
		"state":           s.State,
		"owner":           s.Owner,
		"pid":             s.PID,
		"lease_id":        s.LeaseID,
		"expires_at":      s.ExpiresAt,
		"fence":           s.Fence,
		"persisted_fence": s.PersistedFence,
	}
	if s.Platform == PlatformAndroid || s.ADBState != "" {
		m["adb_state"] = s.ADBState
	}
	if s.DeviceSet != "" {
		m["device_set"] = s.DeviceSet
	}
	if s.UDID != "" {
		m["udid"] = s.UDID
	}
	if s.Absent != "" {
		m["absent"] = string(s.Absent)
	}
	if s.Profile != "" {
		m["profile"] = s.Profile
	}
	if s.Transport != "" {
		m["transport"] = s.Transport
	}
	return m
}

func projectMap(m map[string]any, fields []string) map[string]any {
	if len(fields) == 0 {
		return m
	}
	out := make(map[string]any, len(fields))
	for _, f := range fields {
		if v, ok := m[f]; ok {
			out[f] = v
		}
	}
	return out
}

// List inspects the slot pool, live Android/iOS states, active leases, and
// persisted fences. It creates nothing when the state directory does not exist.
func (m *Manager) List(ctx context.Context, env RuntimeEnv, opts ListOptions) (ListResult, error) {
	cfgPath := store.ConfigPath(env.Getenv, env.Home)
	cfgSlots, hasCfg, err := store.LoadConfigSlots(cfgPath)
	if err != nil {
		return ListResult{}, err
	}
	platFilter := opts.Platform
	kindFilter := ""
	explicitSet := ""
	if opts.DeviceSet != "" {
		explicitSet, err = ios.NormalizePath(opts.DeviceSet, env.Home, env.Cwd, "--device-set")
		if err != nil {
			return ListResult{}, err
		}
		if platFilter == "" {
			platFilter = PlatformIOS
		}
		kindFilter = string(KindSimulator)
	}
	snap, err := m.discoverPool(ctx, env, cfgSlots, hasCfg, discoveryScope{
		Platform:  platFilter,
		Kind:      kindFilter,
		DeviceSet: opts.DeviceSet,
	})
	if err != nil {
		return ListResult{}, err
	}

	// Take a single read-only shared lock across BOTH leases and persisted
	// fences so ls never mutates disk (matching Mutating:false) and never pairs
	// a live lease_id with a fence from a concurrent grant.
	h, err := lock.AcquireIfExists(ctx, env.StateDir, m.lockTimeout())
	if err != nil {
		return ListResult{}, err
	}
	liveLeases, err := store.ReadAndReapLeases(env.StateDir, m.now(), m.pidAlive, false)
	if err != nil {
		_ = h.Release()
		return ListResult{}, err
	}

	known := map[string]bool{}
	allSpecs := make([]SlotSpec, 0, len(snap.Slots)+len(liveLeases))
	for _, sp := range snap.Slots {
		if platFilter != "" && sp.Platform != platFilter {
			continue
		}
		if kindFilter != "" && sp.Kind != kindFilter {
			continue
		}
		if explicitSet != "" && sp.DeviceSet != explicitSet {
			continue
		}
		known[sp.Serial] = true
		allSpecs = append(allSpecs, sp)
	}
	var extraSerials []string
	for serial := range liveLeases {
		if !known[serial] {
			extraSerials = append(extraSerials, serial)
		}
	}
	sort.Strings(extraSerials)
	for _, serial := range extraSerials {
		rec := liveLeases[serial]
		sp := slotSpecFromLease(serial, rec)
		if platFilter != "" && sp.Platform != platFilter {
			continue
		}
		if kindFilter != "" && sp.Kind != kindFilter {
			continue
		}
		if explicitSet != "" && sp.DeviceSet != explicitSet {
			continue
		}
		allSpecs = append(allSpecs, sp)
	}

	fencesBySerial := make(map[string]uint64, len(allSpecs))
	for _, sp := range allSpecs {
		f, err := store.ReadFence(env.StateDir, sp.Serial)
		if err != nil {
			_ = h.Release()
			return ListResult{}, err
		}
		fencesBySerial[sp.Serial] = f
	}
	cleanupPending, err := store.ReadEffectiveCleanupPending(env.StateDir, m.now(), m.pidAlive)
	if err != nil {
		_ = h.Release()
		return ListResult{}, err
	}
	_ = h.Release()

	rawItems := make([]SlotItem, 0, len(allSpecs))
	for _, sp := range allSpecs {
		rawItems = append(rawItems, m.buildSlotItem(env, sp, snap.Live, liveLeases, cleanupPending, fencesBySerial[sp.Serial]))
	}

	total := len(rawItems)
	truncated := opts.Limit > 0 && opts.Limit < total
	sliced := rawItems
	if truncated {
		sliced = rawItems[:opts.Limit]
	}
	projected := make([]map[string]any, 0, len(sliced))
	for _, item := range sliced {
		projected = append(projected, projectMap(item.toMap(), opts.Fields))
	}
	return ListResult{
		Source:    snap.Source,
		Items:     projected,
		RawItems:  sliced,
		Warnings:  snap.Warnings,
		Total:     total,
		Truncated: truncated,
	}, nil
}

func slotSpecFromLease(serial string, rec store.LeaseRecord) SlotSpec {
	plat := Platform(rec.Platform)
	if plat == "" {
		if rec.Kind == string(KindSimulator) || rec.DeviceSet != "" {
			plat = PlatformIOS
		} else {
			plat = PlatformAndroid
		}
	}
	kind := rec.Kind
	if plat == PlatformIOS {
		if kind != string(KindSimulator) && kind != string(KindPhysical) {
			if rec.DeviceSet != "" {
				kind = string(KindSimulator)
			} else {
				kind = string(KindPhysical)
			}
		}
	} else {
		if kind != string(KindEmulator) && kind != string(KindPhysical) {
			if strings.HasPrefix(serial, "emulator-") {
				kind = string(KindEmulator)
			} else {
				kind = string(KindPhysical)
			}
		}
	}
	role := rec.Role
	if role == "" {
		if kind == string(KindEmulator) || kind == string(KindSimulator) {
			role = string(RolePhone)
		} else {
			role = string(RolePhysical)
		}
	}
	backend := adb.BackendFor(kind, serial)
	if plat == PlatformIOS {
		backend = ios.BackendFor(kind, serial)
	}
	return SlotSpec{
		Platform:  plat,
		Serial:    serial,
		Role:      role,
		Kind:      kind,
		DeviceSet: rec.DeviceSet,
		UDID:      rec.UDID,
		Label:     serial,
		Backend:   backend,
		Transport: TransportLocal,
	}
}

func (m *Manager) buildSlotItem(env RuntimeEnv, sp SlotSpec, liveMap map[string]liveStatus, live map[string]store.LeaseRecord, cleanupPending map[string]store.CleanupPendingRecord, persistedFence uint64) SlotItem {
	st, present := liveMap[sp.Serial]
	adbState := ""
	devState := "offline"
	if sp.Platform == PlatformAndroid {
		adbState = "offline"
		if present {
			adbState = st.ADBState
			devState = st.DeviceState
		}
	} else if present {
		devState = st.DeviceState
	} else {
		devState = "unavailable"
	}
	rec, leased := live[sp.Serial]

	var avdPtr *string
	if sp.AVD != "" {
		v := sp.AVD
		avdPtr = &v
	}
	deviceSet := sp.DeviceSet
	if deviceSet == "" && present && st.DeviceSet != "" {
		deviceSet = st.DeviceSet
	}
	if deviceSet == "" && leased && rec.DeviceSet != "" {
		deviceSet = rec.DeviceSet
	}
	udid := sp.UDID
	if udid == "" && present && st.UDID != "" {
		udid = st.UDID
	}
	if udid == "" && leased && rec.UDID != "" {
		udid = rec.UDID
	}

	item := SlotItem{
		ID:             sp.Serial,
		Serial:         sp.Serial,
		Platform:       sp.Platform,
		Role:           sp.Role,
		Kind:           sp.Kind,
		AVD:            avdPtr,
		DeviceSet:      deviceSet,
		UDID:           udid,
		Label:          sp.Label,
		Backend:        sp.Backend,
		Capabilities:   CapabilitiesFor(sp.Platform, sp.Kind),
		ADBState:       adbState,
		DeviceState:    devState,
		Fence:          persistedFence,
		PersistedFence: persistedFence,
	}
	if leased {
		owner := rec.Owner
		lid := rec.LeaseID
		exp := rec.ExpiresAt
		item.Owner = &owner
		item.PID = rec.PID
		item.LeaseID = &lid
		item.ExpiresAt = &exp
		// Pair the active lease_id strictly with its own lease fence so a
		// takeover tuple read from ls is always valid even if persisted_fence
		// advanced during a failed write.
		item.Fence = rec.Fence
		if rec.Fence > item.PersistedFence {
			item.PersistedFence = rec.Fence
		}
		item.Profile = rec.Profile
		item.Transport = rec.Transport
	}
	if _, parked := cleanupPending[sp.Serial]; parked {
		// Cleanup-pending always takes precedence in slot state even when the
		// parking occurred on a still-live lease record, while preserving the
		// incumbent metadata above (S6).
		item.State = string(StateAbsent)
		item.Absent = AbsentCleanupPending
	} else if leased {
		item.State = string(StateLeased)
	} else if present && st.Online {
		item.State = string(StateFree)
	} else {
		item.State = string(StateAbsent)
		switch {
		case !present:
			item.Absent = AbsentUnplugged
		case st.Absent != "":
			item.Absent = st.Absent
		default:
			item.Absent = AbsentOffline
		}
	}
	return item
}

// AcquireOptions configures `lease` (and `exec`'s exclusive lease acquisition).
type AcquireOptions struct {
	Platform        Platform
	Role            string
	Kind            string
	Serial          string
	DeviceSet       string
	Transport       string
	Profile         Profile
	ProfileExplicit bool
	Owner           string
	BindPID         *int
	TTL             time.Duration
	Wait            time.Duration
	DryRun          bool
	// ExclusiveNew prevents attaching to or re-entering an existing lease even
	// if held by the same owner (used by one-shot `exec`, spec §8.2).
	ExclusiveNew bool
	// AllowScopedH5 allows ProfileH5 on local Android slots when the caller is
	// enforcing capabilities through the scoped ADB adapter (`exec --scoped`,
	// `devtools`). Plain local leases keep failing closed with capability_unsupported.
	AllowScopedH5 bool
	// Scoped marks the persisted LeaseRecord as backed by a live scoped
	// HostBridge/adapter whose revocation barrier must complete before takeover,
	// release, or post-expiry reuse (S1, S2).
	Scoped bool
	// Boot opts into booting an unleased, unparked Shutdown iOS simulator when
	// no already-booted simulator is free (default false keeps CoreSimulator
	// strictly read-only).
	Boot bool
}

// LeaseResult is returned by `lease` (normal and `--takeover`).
type LeaseResult struct {
	Serial          string            `json:"serial"`
	Slot            string            `json:"slot"`
	Platform        string            `json:"platform"`
	Role            string            `json:"role"`
	Kind            string            `json:"kind"`
	AVD             *string           `json:"avd"`
	DeviceSet       string            `json:"device_set,omitempty"`
	UDID            string            `json:"udid,omitempty"`
	Backend         string            `json:"backend"`
	Source          string            `json:"source"`
	LeaseID         string            `json:"lease_id"`
	Owner           string            `json:"owner"`
	Principal       string            `json:"principal"`
	PID             *int              `json:"pid"`
	Fence           uint64            `json:"fence"`
	Transport       string            `json:"transport"`
	Profile         string            `json:"profile"`
	LeaseBooted     bool              `json:"lease_booted,omitempty"`
	TTLSec          int               `json:"ttl_sec"`
	ExpiresEpoch    int64             `json:"expires_epoch,omitempty"`
	ExpiresAt       string            `json:"expires_at"`
	Exports         map[string]string `json:"exports,omitempty"`
	Changed         bool              `json:"changed"`
	DryRun          bool              `json:"dry_run"`
	ReplacedLeaseID string            `json:"replaced_lease_id,omitempty"`
	ReplacedFence   uint64            `json:"replaced_fence,omitempty"`
}

// Acquire acquires an idle matching Android or iOS slot (or idempotently renews
// the caller's own matching live lease unless ExclusiveNew is true).
func (m *Manager) Acquire(ctx context.Context, env RuntimeEnv, opts AcquireOptions) (LeaseResult, error) {
	if opts.Profile == "" {
		opts.Profile = ProfileFull
	}
	if opts.Boot {
		if opts.Platform == PlatformAndroid || opts.Kind == string(KindPhysical) || opts.Kind == string(KindEmulator) || opts.Role == string(RoleFold) {
			return LeaseResult{}, envelope.New(envelope.CodeInvalidInput, "--boot is only valid for iOS simulators").
				WithDetails(map[string]any{"field": "--boot"})
		}
	}
	platFilter := opts.Platform
	kindFilter := opts.Kind
	explicitSet := ""
	if opts.DeviceSet != "" {
		var err error
		explicitSet, err = ios.NormalizePath(opts.DeviceSet, env.Home, env.Cwd, "--device-set")
		if err != nil {
			return LeaseResult{}, err
		}
		if platFilter == "" {
			platFilter = PlatformIOS
		}
		if kindFilter == "" {
			kindFilter = string(KindSimulator)
		}
	}
	if opts.Boot && opts.Serial == "" {
		if platFilter == "" {
			platFilter = PlatformIOS
		}
		if kindFilter == "" {
			kindFilter = string(KindSimulator)
		}
	}
	if platFilter == "" && kindFilter == string(KindSimulator) {
		platFilter = PlatformIOS
	} else if platFilter == "" && (kindFilter == string(KindEmulator) || opts.Role == string(RoleFold)) {
		platFilter = PlatformAndroid
	}

	// Refuse remote iOS requests fail-closed before any I/O or lock acquisition.
	if isRemoteTransport(opts.Transport) && platFilter == PlatformIOS {
		return LeaseResult{}, remoteUnsupportedError(env.prog(), opts.Transport, PlatformIOS, opts.Serial)
	}
	if opts.Profile == ProfileH5 && (!opts.AllowScopedH5 || platFilter == PlatformIOS) {
		return LeaseResult{}, checkLocalProfile(env.prog(), opts.Profile)
	}
	if opts.TTL <= 0 {
		opts.TTL = DefaultTTL
	}
	cfgPath := store.ConfigPath(env.Getenv, env.Home)
	cfgSlots, hasCfg, err := store.LoadConfigSlots(cfgPath)
	if err != nil {
		return LeaseResult{}, err
	}
	if hasCfg {
		defaultSet, err := ios.ResolveDeviceSet(opts.DeviceSet, env.Getenv, env.Home, env.Cwd)
		if err != nil {
			return LeaseResult{}, err
		}
		cfgSpecs, err := specsFromConfig(cfgSlots, defaultSet, env.Home, env.Cwd)
		if err != nil {
			return LeaseResult{}, err
		}
		cfgMatched, err := matchingSlots(env.prog(), cfgSpecs, platFilter, opts.Role, kindFilter, opts.Serial, explicitSet)
		if err != nil {
			return LeaseResult{}, err
		}
		if _, err := filterLocalOrRefuseRemote(env.prog(), opts.Transport, platFilter, opts.Serial, cfgMatched); err != nil {
			return LeaseResult{}, err
		}
	}
	owner, boundPID, err := ResolveOwnerAndPID(opts.Owner, opts.BindPID, env.Getenv, m.Proc)
	if err != nil {
		return LeaseResult{}, err
	}

	scope := discoveryScope{
		Platform:          platFilter,
		Kind:              kindFilter,
		Role:              opts.Role,
		Serial:            opts.Serial,
		DeviceSet:         opts.DeviceSet,
		ExplicitDeviceSet: explicitSet,
	}
	deadline := m.now().Add(opts.Wait)
	for {
		snap, err := m.discoverPool(ctx, env, cfgSlots, hasCfg, scope)
		if err != nil {
			if isRemoteTransport(opts.Transport) {
				return LeaseResult{}, remoteUnsupportedError(env.prog(), opts.Transport, platFilter, opts.Serial)
			}
			return LeaseResult{}, err
		}
		candidates, err := matchingSlots(env.prog(), snap.Slots, platFilter, opts.Role, kindFilter, opts.Serial, explicitSet)
		if err != nil {
			if isRemoteTransport(opts.Transport) {
				return LeaseResult{}, remoteUnsupportedError(env.prog(), opts.Transport, platFilter, opts.Serial)
			}
			return LeaseResult{}, err
		}
		candidates, err = filterLocalOrRefuseRemote(env.prog(), opts.Transport, platFilter, opts.Serial, candidates)
		if err != nil {
			return LeaseResult{}, err
		}
		if opts.Boot && opts.Serial != "" && len(candidates) > 0 {
			if candidates[0].Platform != PlatformIOS || candidates[0].Kind != string(KindSimulator) {
				return LeaseResult{}, envelope.New(
					envelope.CodeInvalidInput,
					"--boot is only valid for iOS simulators, not %s (%s/%s)",
					candidates[0].Serial, candidates[0].Platform, candidates[0].Kind,
				).WithDetails(map[string]any{"field": "--boot", "serial": candidates[0].Serial})
			}
		}

		if !opts.DryRun {
			if err := m.reconcileBeforeAcquire(ctx, env, snap, candidates); err != nil {
				return LeaseResult{}, err
			}
		}

		res, acquired, err := m.tryAcquireOnce(ctx, env, opts, platFilter, snap, candidates, owner, boundPID)
		if err != nil {
			return LeaseResult{}, err
		}
		if acquired {
			return res, nil
		}

		remaining := deadline.Sub(m.now())
		if remaining <= 0 {
			serials := make([]string, len(candidates))
			for i, c := range candidates {
				serials[i] = c.Serial
			}
			return LeaseResult{}, envelope.New(
				envelope.CodeNoFreeSlot,
				"all online matching slots are leased: %v",
				serials,
			).WithNextAction(env.prog() + " ls")
		}
		step := min(m.pollInterval(), remaining)
		timer := time.NewTimer(step)
		select {
		case <-ctx.Done():
			timer.Stop()
			return LeaseResult{}, envelope.New(envelope.CodeNoFreeSlot, "cancelled while waiting for a free slot: %v", ctx.Err()).
				WithNextAction(env.prog() + " ls")
		case <-timer.C:
		}
	}
}

func filterLocalOrRefuseRemote(program, requestedTransport string, platFilter Platform, serial string, candidates []SlotSpec) ([]SlotSpec, error) {
	if isRemoteTransport(requestedTransport) {
		for _, c := range candidates {
			if c.Platform == PlatformIOS {
				return nil, remoteUnsupportedError(program, requestedTransport, PlatformIOS, c.Serial)
			}
		}
		plat := platFilter
		if plat == "" && len(candidates) > 0 {
			plat = candidates[0].Platform
		}
		return nil, remoteUnsupportedError(program, requestedTransport, plat, serial)
	}
	if len(candidates) == 0 {
		return candidates, nil
	}
	local := make([]SlotSpec, 0, len(candidates))
	var firstRemote *SlotSpec
	for i := range candidates {
		if candidates[i].Transport == TransportRemote {
			if firstRemote == nil {
				firstRemote = &candidates[i]
			}
			continue
		}
		local = append(local, candidates[i])
	}
	if len(local) == 0 && firstRemote != nil {
		return nil, remoteUnsupportedError(program, string(firstRemote.Transport), firstRemote.Platform, firstRemote.Serial)
	}
	return local, nil
}

func (m *Manager) tryAcquireOnce(
	ctx context.Context,
	env RuntimeEnv,
	opts AcquireOptions,
	platFilter Platform,
	snap poolSnapshot,
	candidates []SlotSpec,
	owner string,
	boundPID *int,
) (LeaseResult, bool, error) {
	var h *lock.Handle
	var err error
	if opts.DryRun {
		h, err = lock.AcquireIfExists(ctx, env.StateDir, m.lockTimeout())
	} else {
		h, err = lock.Acquire(ctx, env.StateDir, m.lockTimeout())
	}
	if err != nil {
		return LeaseResult{}, false, err
	}
	defer h.Release()

	now := m.now()
	live, err := store.ReadAndReapLeases(env.StateDir, now, m.pidAlive, !opts.DryRun)
	if err != nil {
		return LeaseResult{}, false, err
	}
	cleanupPending, err := store.ReadEffectiveCleanupPending(env.StateDir, now, m.pidAlive)
	if err != nil {
		return LeaseResult{}, false, err
	}
	expiredScoped, err := store.ReadExpiredLiveScopedLeases(env.StateDir, now, m.pidAlive)
	if err != nil {
		return LeaseResult{}, false, err
	}
	blockedScoped := make(map[string]store.LeaseRecord, len(expiredScoped))
	for _, r := range expiredScoped {
		blockedScoped[r.Serial] = r
	}
	if opts.Serial != "" {
		if cp, parked := cleanupPending[opts.Serial]; parked {
			return LeaseResult{}, false, cleanupPendingError(env.prog(), env.StateDir, opts.Serial, cp.Detail)
		}
		if rec, blocked := blockedScoped[opts.Serial]; blocked {
			return LeaseResult{}, false, envelope.New(
				envelope.CodeResourceLocked,
				"slot %s expired scoped lease %s (fence %d) has not completed revocation barrier",
				opts.Serial, rec.LeaseID, rec.Fence,
			).WithNextAction(env.prog() + " ls")
		}
	}

	slotBySerial := make(map[string]SlotSpec, len(snap.Slots))
	for _, s := range snap.Slots {
		slotBySerial[s.Serial] = s
	}
	candSet := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		candSet[c.Serial] = true
	}

	ttlSec, newExp, newExpISO := computeLeaseExpiry(now, opts.TTL)

	// Idempotent re-entry for standard `lease` (disabled for one-shot `exec`).
	if !opts.ExclusiveNew {
		heldSerials := make([]string, 0, len(live))
		for s := range live {
			heldSerials = append(heldSerials, s)
		}
		sort.Strings(heldSerials)
		for _, heldSerial := range heldSerials {
			rec := live[heldSerial]
			if rec.Owner != owner {
				continue
			}
			// Never re-enter or extend a live lease whose slot is already parked
			// as cleanup_pending (S6).
			if cp, parked := cleanupPending[heldSerial]; parked {
				return LeaseResult{}, false, cleanupPendingError(env.prog(), env.StateDir, heldSerial, cp.Detail)
			}
			// Scoped one-shot leases (`exec --scoped`, `devtools`) bind an
			// immutable host bridge PID and deadline; refuse ordinary `lease`
			// re-entry so their PID and deadline can never diverge from the live
			// bridge (S1, S2).
			if rec.Scoped {
				return LeaseResult{}, false, envelope.New(
					envelope.CodeAlreadyLeased,
					"owner %q already holds scoped one-shot lease %s (fence %d) on slot %s; wait for it to exit or use --takeover",
					owner, rec.LeaseID, rec.Fence, heldSerial,
				).WithNextAction(fmt.Sprintf("%s lease --takeover --slot %s --replace-lease %s --replace-fence %d --owner %s", env.prog(), heldSerial, rec.LeaseID, rec.Fence, owner)).
					WithDetails(map[string]any{
						"held_serial": heldSerial,
						"lease_id":    rec.LeaseID,
						"fence":       rec.Fence,
						"scoped":      true,
					})
			}
			spec, inPool := slotBySerial[heldSerial]
			st, present := snap.Live[heldSerial]
			isOnline := present && st.Online
			if inPool && candSet[heldSerial] && isOnline {
				if opts.ProfileExplicit && rec.Profile != "" && rec.Profile != string(opts.Profile) {
					return LeaseResult{}, false, envelope.New(
						envelope.CodeAlreadyLeased,
						"owner %q already holds slot %s with profile %q (requested %q)",
						owner, heldSerial, rec.Profile, opts.Profile,
					).WithNextAction(fmt.Sprintf("%s release %s", env.prog(), heldSerial)).
						WithDetails(map[string]any{"held_serial": heldSerial, "held_profile": rec.Profile})
				}
				updated := rec
				updated.Slot = spec.Serial
				updated.Platform = string(spec.Platform)
				updated.Role = spec.Role
				updated.Kind = spec.Kind
				if spec.DeviceSet != "" {
					updated.DeviceSet = spec.DeviceSet
				}
				if spec.UDID != "" {
					updated.UDID = spec.UDID
				}
				if boundPID != nil {
					updated.PID = boundPID
				}
				if updated.Principal == "" {
					updated.Principal = owner
				}
				if updated.Transport == "" {
					updated.Transport = string(TransportLocal)
				}
				if updated.Profile == "" {
					updated.Profile = string(opts.Profile)
				}
				updated.TTLSec = ttlSec
				updated.ExpiresEpoch = newExp
				updated.ExpiresAt = newExpISO
				if !opts.DryRun {
					if err := store.WriteLeaseAtomic(env.StateDir, heldSerial, updated); err != nil {
						return LeaseResult{}, false, err
					}
				}
				return leaseResultFrom(spec, updated, snap.Source, false, opts.DryRun, "", 0), true, nil
			}
			stateLabel := "offline"
			if present && st.DeviceState != "" {
				stateLabel = st.DeviceState
			}
			return LeaseResult{}, false, envelope.New(
				envelope.CodeAlreadyLeased,
				"owner %q already holds slot %s (state=%s)",
				owner, heldSerial, stateLabel,
			).WithNextAction(fmt.Sprintf("%s release %s", env.prog(), heldSerial)).
				WithDetails(map[string]any{"held_serial": heldSerial})
		}
	}

	var onlineCandidates []SlotSpec
	var shutdownSimCandidates []SlotSpec
	for _, c := range candidates {
		st, ok := snap.Live[c.Serial]
		if ok && st.Online {
			onlineCandidates = append(onlineCandidates, c)
			continue
		}
		if opts.Boot && c.Platform == PlatformIOS && c.Kind == string(KindSimulator) && ok && st.Present && st.Absent == AbsentShutdown {
			shutdownSimCandidates = append(shutdownSimCandidates, c)
		}
	}
	if len(onlineCandidates) == 0 && len(shutdownSimCandidates) == 0 {
		serials := make([]string, len(candidates))
		for i, c := range candidates {
			serials[i] = c.Serial
		}
		return LeaseResult{}, false, envelope.New(
			envelope.CodeSlotOffline,
			"no matching slot is online: %v",
			serials,
		).WithHint(offlineHintFor(env.prog(), platFilter, candidates, snap.Live, snap.OnlineAll)).
			WithNextAction(env.prog() + " ls")
	}

	var chosen *SlotSpec
	needBoot := false
	var parkedMatches []store.CleanupPendingRecord
	var blockedMatches []store.LeaseRecord
	leasedMatches := 0
	for i := range onlineCandidates {
		serial := onlineCandidates[i].Serial
		if cp, parked := cleanupPending[serial]; parked {
			parkedMatches = append(parkedMatches, cp)
			continue
		}
		if rec, blocked := blockedScoped[serial]; blocked {
			blockedMatches = append(blockedMatches, rec)
			continue
		}
		if _, leased := live[serial]; leased {
			leasedMatches++
			continue
		}
		chosen = &onlineCandidates[i]
		break
	}
	if chosen == nil && opts.Boot {
		for i := range shutdownSimCandidates {
			serial := shutdownSimCandidates[i].Serial
			if cp, parked := cleanupPending[serial]; parked {
				parkedMatches = append(parkedMatches, cp)
				continue
			}
			if rec, blocked := blockedScoped[serial]; blocked {
				blockedMatches = append(blockedMatches, rec)
				continue
			}
			if _, leased := live[serial]; leased {
				leasedMatches++
				continue
			}
			chosen = &shutdownSimCandidates[i]
			needBoot = true
			break
		}
	}
	if chosen == nil {
		if leasedMatches == 0 && len(blockedMatches) > 0 {
			rec := blockedMatches[0]
			return LeaseResult{}, false, envelope.New(
				envelope.CodeResourceLocked,
				"slot %s expired scoped lease %s (fence %d) has not completed revocation barrier",
				rec.Serial, rec.LeaseID, rec.Fence,
			).WithNextAction(env.prog() + " ls")
		}
		if leasedMatches == 0 && len(parkedMatches) > 0 {
			return LeaseResult{}, false, cleanupPendingError(env.prog(), env.StateDir, parkedMatches[0].Slot, parkedMatches[0].Detail)
		}
		return LeaseResult{}, false, nil
	}
	if opts.Profile == ProfileH5 && chosen.Platform != PlatformAndroid {
		return LeaseResult{}, false, checkLocalProfile(env.prog(), opts.Profile)
	}
	chosenSpec := *chosen
	if needBoot && chosenSpec.DeviceSet == "" {
		if st, ok := snap.Live[chosenSpec.Serial]; ok && st.DeviceSet != "" {
			chosenSpec.DeviceSet = st.DeviceSet
		} else if snap.DefaultSet != "" {
			chosenSpec.DeviceSet = snap.DefaultSet
		}
	}

	if opts.DryRun {
		curFence, err := store.ReadFence(env.StateDir, chosenSpec.Serial)
		if err != nil {
			return LeaseResult{}, false, err
		}
		nextFence, err := store.NextFence(curFence, 0)
		if err != nil {
			return LeaseResult{}, false, err
		}
		preview := store.LeaseRecord{
			LeaseID:      "dry-run",
			Serial:       chosenSpec.Serial,
			Slot:         chosenSpec.Serial,
			Platform:     string(chosenSpec.Platform),
			Role:         chosenSpec.Role,
			Kind:         chosenSpec.Kind,
			DeviceSet:    chosenSpec.DeviceSet,
			UDID:         chosenSpec.UDID,
			Owner:        owner,
			Principal:    owner,
			PID:          boundPID,
			Fence:        nextFence,
			Transport:    string(TransportLocal),
			Profile:      string(opts.Profile),
			LeaseBooted:  needBoot,
			CreatedAt:    now.UTC().Format(time.RFC3339),
			TTLSec:       ttlSec,
			ExpiresEpoch: newExp,
			ExpiresAt:    newExpISO,
		}
		return leaseResultFrom(chosenSpec, preview, snap.Source, true, true, "", 0), true, nil
	}

	if needBoot && m.BootSimulator == nil {
		return LeaseResult{}, false, envelope.New(envelope.CodeCapabilityUnsupported, "simulator boot hook is unavailable")
	}

	// Persist monotonic per-slot fence BEFORE writing the lease record (spec §4).
	fence, err := store.BumpFence(env.StateDir, chosenSpec.Serial, 0, now)
	if err != nil {
		return LeaseResult{}, false, err
	}
	leaseID, err := store.NewLeaseID()
	if err != nil {
		return LeaseResult{}, false, err
	}
	rec := store.LeaseRecord{
		LeaseID:      leaseID,
		Serial:       chosenSpec.Serial,
		Slot:         chosenSpec.Serial,
		Platform:     string(chosenSpec.Platform),
		Role:         chosenSpec.Role,
		Kind:         chosenSpec.Kind,
		DeviceSet:    chosenSpec.DeviceSet,
		UDID:         chosenSpec.UDID,
		Owner:        owner,
		Principal:    owner,
		PID:          boundPID,
		Fence:        fence,
		Transport:    string(TransportLocal),
		Profile:      string(opts.Profile),
		Scoped:       opts.Scoped,
		LeaseBooted:  needBoot,
		CreatedAt:    now.UTC().Format(time.RFC3339),
		TTLSec:       ttlSec,
		ExpiresEpoch: newExp,
		ExpiresAt:    newExpISO,
	}
	if err := store.WriteLeaseAtomic(env.StateDir, chosenSpec.Serial, rec); err != nil {
		return LeaseResult{}, false, err
	}
	if needBoot {
		// Release pool.lock BEFORE booting the simulator outside the lock so
		// other slots stay unblocked during CoreSimulator boot.
		_ = h.Release()
		if bootErr := m.BootSimulator(ctx, chosenSpec.DeviceSet, chosenSpec.Serial); bootErr != nil {
			_ = m.deleteGenerationWithoutShutdown(context.Background(), env.StateDir, chosenSpec.Serial, leaseID, fence)
			return LeaseResult{}, false, bootErr
		}
		// Verify our generation was not force-released or replaced while booting.
		sh, serr := lock.AcquireIfExists(ctx, env.StateDir, m.lockTimeout())
		if serr == nil {
			curRec, stillPresent, rerr := store.ReadLeaseRaw(env.StateDir, chosenSpec.Serial)
			_ = sh.Release()
			if rerr == nil && (!stillPresent || curRec.LeaseID != leaseID || curRec.Fence != fence) {
				return LeaseResult{}, false, envelope.New(
					envelope.CodePreempted,
					"lease %s for simulator %s was released or replaced while booting",
					leaseID, chosenSpec.Serial,
				).WithNextAction(env.prog() + " ls --platform ios")
			}
		}
	}
	return leaseResultFrom(chosenSpec, rec, snap.Source, true, false, "", 0), true, nil
}

// TakeoverOptions configures spec §4.1 generation-named lease replacement.
type TakeoverOptions struct {
	Platform     Platform
	Serial       string
	DeviceSet    string
	Transport    string
	ReplaceLease string
	ReplaceFence uint64
	Profile      Profile
	Owner        string
	BindPID      *int
	TTL          time.Duration
	DryRun       bool
}

// Takeover atomically replaces an incumbent lease only when:
//  1. the requester matches the incumbent's principal/owner (else held_by_other,
//     checked before fencing/generation so nothing changes), and
//  2. the incumbent's (lease_id, fence) exactly match ReplaceLease and
//     ReplaceFence (else superseded, leaving the current lease intact).
func (m *Manager) Takeover(ctx context.Context, env RuntimeEnv, opts TakeoverOptions) (LeaseResult, error) {
	if opts.Profile == "" {
		opts.Profile = ProfileFull
	}
	platFilter := opts.Platform
	kindFilter := ""
	explicitSet := ""
	if opts.DeviceSet != "" {
		var err error
		explicitSet, err = ios.NormalizePath(opts.DeviceSet, env.Home, env.Cwd, "--device-set")
		if err != nil {
			return LeaseResult{}, err
		}
		if platFilter == "" {
			platFilter = PlatformIOS
		}
		kindFilter = string(KindSimulator)
	}
	if isRemoteTransport(opts.Transport) && platFilter == PlatformIOS {
		return LeaseResult{}, remoteUnsupportedError(env.prog(), opts.Transport, PlatformIOS, opts.Serial)
	}
	if err := checkLocalProfile(env.prog(), opts.Profile); err != nil {
		return LeaseResult{}, err
	}
	if opts.TTL <= 0 {
		opts.TTL = DefaultTTL
	}
	cfgPath := store.ConfigPath(env.Getenv, env.Home)
	cfgSlots, hasCfg, err := store.LoadConfigSlots(cfgPath)
	if err != nil {
		return LeaseResult{}, err
	}
	if hasCfg {
		defaultSet, err := ios.ResolveDeviceSet(opts.DeviceSet, env.Getenv, env.Home, env.Cwd)
		if err != nil {
			return LeaseResult{}, err
		}
		cfgSpecs, err := specsFromConfig(cfgSlots, defaultSet, env.Home, env.Cwd)
		if err != nil {
			return LeaseResult{}, err
		}
		cfgMatched, err := matchingSlots(env.prog(), cfgSpecs, platFilter, "", kindFilter, opts.Serial, explicitSet)
		if err != nil {
			return LeaseResult{}, err
		}
		if _, err := filterLocalOrRefuseRemote(env.prog(), opts.Transport, platFilter, opts.Serial, cfgMatched); err != nil {
			return LeaseResult{}, err
		}
	}
	owner, boundPID, err := ResolveOwnerAndPID(opts.Owner, opts.BindPID, env.Getenv, m.Proc)
	if err != nil {
		return LeaseResult{}, err
	}
	snap, err := m.discoverPool(ctx, env, cfgSlots, hasCfg, discoveryScope{
		Platform:          platFilter,
		Kind:              kindFilter,
		Serial:            opts.Serial,
		DeviceSet:         opts.DeviceSet,
		ExplicitDeviceSet: explicitSet,
	})
	if err != nil {
		if isRemoteTransport(opts.Transport) {
			return LeaseResult{}, remoteUnsupportedError(env.prog(), opts.Transport, platFilter, opts.Serial)
		}
		return LeaseResult{}, err
	}
	matched, err := matchingSlots(env.prog(), snap.Slots, platFilter, "", kindFilter, opts.Serial, explicitSet)
	if err != nil {
		if isRemoteTransport(opts.Transport) {
			return LeaseResult{}, remoteUnsupportedError(env.prog(), opts.Transport, platFilter, opts.Serial)
		}
		return LeaseResult{}, err
	}
	matched, err = filterLocalOrRefuseRemote(env.prog(), opts.Transport, platFilter, opts.Serial, matched)
	if err != nil {
		return LeaseResult{}, err
	}
	spec := matched[0]
	if st, ok := snap.Live[spec.Serial]; !ok || !st.Online {
		return LeaseResult{}, envelope.New(
			envelope.CodeSlotOffline,
			"slot %s is offline",
			spec.Serial,
		).WithHint(offlineHintFor(env.prog(), spec.Platform, matched, snap.Live, snap.OnlineAll)).
			WithNextAction(env.prog() + " ls")
	}

	var h *lock.Handle
	lockedExclusive := false
	if opts.DryRun {
		h, err = lock.AcquireIfExists(ctx, env.StateDir, m.lockTimeout())
	} else {
		h, lockedExclusive, err = lock.AcquireExclusiveIfExists(ctx, env.StateDir, m.lockTimeout())
		if err == nil && !lockedExclusive && dirExists(store.LeasesDir(env.StateDir)) {
			h, err = lock.Acquire(ctx, env.StateDir, m.lockTimeout())
			if err == nil {
				lockedExclusive = true
			}
		}
	}
	if err != nil {
		return LeaseResult{}, err
	}
	defer h.Release()

	now := m.now()
	// Read leases without mutating first so a principal/generation check sees
	// an incumbent bound to a dead runner if it has not expired yet, and a
	// failed takeover leaves state untouched.
	live := map[string]store.LeaseRecord{}
	if opts.DryRun || lockedExclusive {
		live, err = store.ReadAndReapLeases(env.StateDir, now, m.pidAlive, false)
		if err != nil {
			return LeaseResult{}, err
		}
	}
	cleanupPending, err := store.ReadEffectiveCleanupPending(env.StateDir, now, m.pidAlive)
	if err != nil {
		return LeaseResult{}, err
	}
	rec, exists := live[spec.Serial]
	if !exists && (opts.DryRun || lockedExclusive) {
		// Check whether a non-expired record for a dead-PID incumbent is still
		// sitting on disk for this exact generation.
		if rawRec, ok := readUnexpiredRawLease(env.StateDir, spec.Serial, now); ok {
			rec = rawRec
			exists = true
		}
	}
	if !exists {
		if cp, parked := cleanupPending[spec.Serial]; parked {
			return LeaseResult{}, cleanupPendingError(env.prog(), env.StateDir, spec.Serial, cp.Detail)
		}
		return LeaseResult{}, envelope.New(
			envelope.CodeSuperseded,
			"slot %s has no active incumbent matching lease %s (fence %d)",
			spec.Serial, opts.ReplaceLease, opts.ReplaceFence,
		).WithNextAction(env.prog() + " ls").
			WithDetails(map[string]any{
				"serial":            spec.Serial,
				"expected_lease_id": opts.ReplaceLease,
				"expected_fence":    opts.ReplaceFence,
			})
	}

	// Step 1 (spec §4.1): check principal equality BEFORE fencing or generation checks.
	if rec.Owner != owner {
		return LeaseResult{}, envelope.New(
			envelope.CodeHeldByOther,
			"slot %s is held by %q, not %q; takeover refused",
			spec.Serial, rec.Owner, owner,
		).WithNextAction(env.prog() + " ls").
			WithDetails(map[string]any{
				"serial": spec.Serial,
				"owner":  rec.Owner,
			})
	}

	// Step 2 (spec §4.1): expected lease id and generation (fence) must match.
	if rec.LeaseID != opts.ReplaceLease || rec.Fence != opts.ReplaceFence {
		return LeaseResult{}, envelope.New(
			envelope.CodeSuperseded,
			"slot %s incumbent is now lease %s (fence %d), expected %s (fence %d)",
			spec.Serial, rec.LeaseID, rec.Fence, opts.ReplaceLease, opts.ReplaceFence,
		).WithNextAction(env.prog() + " ls").
			WithDetails(map[string]any{
				"serial":            spec.Serial,
				"expected_lease_id": opts.ReplaceLease,
				"expected_fence":    opts.ReplaceFence,
				"current_lease_id":  rec.LeaseID,
				"current_fence":     rec.Fence,
			})
	}

	if cp, parked := cleanupPending[spec.Serial]; parked {
		return LeaseResult{}, cleanupPendingError(env.prog(), env.StateDir, spec.Serial, cp.Detail)
	}

	ttlSec, newExp, newExpISO := computeLeaseExpiry(now, opts.TTL)

	if opts.DryRun {
		curFence, err := store.ReadFence(env.StateDir, spec.Serial)
		if err != nil {
			return LeaseResult{}, err
		}
		nextFence, err := store.NextFence(curFence, rec.Fence)
		if err != nil {
			return LeaseResult{}, err
		}
		preview := store.LeaseRecord{
			LeaseID:      "dry-run",
			Serial:       spec.Serial,
			Slot:         spec.Serial,
			Platform:     string(spec.Platform),
			Role:         spec.Role,
			Kind:         spec.Kind,
			DeviceSet:    spec.DeviceSet,
			UDID:         spec.UDID,
			Owner:        owner,
			Principal:    owner,
			PID:          boundPID,
			Fence:        nextFence,
			Transport:    string(TransportLocal),
			Profile:      string(opts.Profile),
			CreatedAt:    now.UTC().Format(time.RFC3339),
			TTLSec:       ttlSec,
			ExpiresEpoch: newExp,
			ExpiresAt:    newExpISO,
		}
		return leaseResultFrom(spec, preview, snap.Source, true, true, rec.LeaseID, rec.Fence), nil
	}

	// Spec §4.1: if the incumbent is backed by a live scoped adapter/bridge
	// (or a dead incumbent with unreconciled reverse rules), complete its
	// synchronous access barrier and reverse cleanup BEFORE bumping the fence
	// or publishing the replacement generation (S1, S3). Release pool.lock
	// across IPC/ADB I/O and re-verify (lease_id, fence) upon re-acquiring.
	incumbentPIDAlive := store.IsLeasePIDAlive(rec, m.pidAlive)
	if (rec.Scoped && incumbentPIDAlive) || store.HasPendingReverseCleanup(rec) {
		_ = h.Release()
		if rec.Scoped && incumbentPIDAlive {
			if revErr := m.revokeScopedIncumbent(ctx, env.StateDir, rec, envelope.CodePreempted); revErr != nil {
				if envelope.As(revErr).Code == envelope.CodeCleanupPending {
					_ = m.MarkCleanupPendingForLease(ctx, env.StateDir, spec.Serial, rec.LeaseID, rec.Fence, envelope.As(revErr).Message)
				} else if envelope.As(revErr).Code == envelope.CodeResourceLocked {
					// If the incumbent already exited cleanly while we were dialing
					// its control socket, surface superseded rather than resource_locked.
					if curRec, stillPresent, rerr := store.ReadLeaseRaw(env.StateDir, spec.Serial); rerr == nil && (!stillPresent || curRec.LeaseID != opts.ReplaceLease || curRec.Fence != opts.ReplaceFence) {
						return LeaseResult{}, envelope.New(
							envelope.CodeSuperseded,
							"slot %s incumbent changed before takeover revocation barrier completed",
							spec.Serial,
						).WithNextAction(env.prog() + " ls")
					}
				}
				return LeaseResult{}, revErr
			}
		} else if store.HasPendingReverseCleanup(rec) {
			if verErr := m.verifyReverseClean(ctx, spec.Serial); verErr != nil {
				return LeaseResult{}, verErr
			}
		}
		h, err = lock.Acquire(ctx, env.StateDir, m.lockTimeout())
		if err != nil {
			return LeaseResult{}, err
		}
		defer h.Release()

		curRec, stillPresent, rerr := store.ReadLeaseRaw(env.StateDir, spec.Serial)
		if rerr != nil {
			return LeaseResult{}, rerr
		}
		if !stillPresent || curRec.LeaseID != opts.ReplaceLease || curRec.Fence != opts.ReplaceFence {
			return LeaseResult{}, envelope.New(
				envelope.CodeSuperseded,
				"slot %s incumbent changed during takeover revocation barrier",
				spec.Serial,
			).WithNextAction(env.prog() + " ls")
		}
		curParked, perr := store.ReadEffectiveCleanupPending(env.StateDir, m.now(), m.pidAlive)
		if perr != nil {
			return LeaseResult{}, perr
		}
		if cp, parked := curParked[spec.Serial]; parked {
			return LeaseResult{}, cleanupPendingError(env.prog(), env.StateDir, spec.Serial, cp.Detail)
		}
		now = m.now()
		ttlSec, newExp, newExpISO = computeLeaseExpiry(now, opts.TTL)
	}

	// Revoke any attached remote watch-along synchronously before replacing the
	// incumbent local lease.
	var watchReacquired bool
	h, watchReacquired, err = m.revokeAttachedWatchLocked(ctx, env.StateDir, h, spec.Serial, rec.LeaseID, rec.Fence, envelope.CodePreempted)
	if err != nil {
		return LeaseResult{}, err
	}
	if watchReacquired {
		defer h.Release()
		curRec, stillPresent, rerr := store.ReadLeaseRaw(env.StateDir, spec.Serial)
		if rerr != nil {
			return LeaseResult{}, rerr
		}
		if !stillPresent || curRec.LeaseID != opts.ReplaceLease || curRec.Fence != opts.ReplaceFence {
			return LeaseResult{}, envelope.New(
				envelope.CodeSuperseded,
				"slot %s incumbent changed during watch-along revocation barrier",
				spec.Serial,
			).WithNextAction(env.prog() + " ls")
		}
		curParked, perr := store.ReadEffectiveCleanupPending(env.StateDir, m.now(), m.pidAlive)
		if perr != nil {
			return LeaseResult{}, perr
		}
		if cp, parked := curParked[spec.Serial]; parked {
			return LeaseResult{}, cleanupPendingError(env.prog(), env.StateDir, spec.Serial, cp.Detail)
		}
		now = m.now()
		ttlSec, newExp, newExpISO = computeLeaseExpiry(now, opts.TTL)
	}

	// Step 3/4: remove any old lease socket dir & control socket, bump persisted
	// fence with fsync, and publish the fresh lease generation atomically.
	_ = store.RemoveLeaseSocketDir(env.StateDir, rec.LeaseID)
	_ = store.RemoveLeaseControlSocket(env.StateDir, rec.LeaseID)
	nextFence, err := store.BumpFence(env.StateDir, spec.Serial, rec.Fence, now)
	if err != nil {
		return LeaseResult{}, err
	}
	newLeaseID, err := store.NewLeaseID()
	if err != nil {
		return LeaseResult{}, err
	}
	nextRec := store.LeaseRecord{
		LeaseID:         newLeaseID,
		Serial:          spec.Serial,
		Slot:            spec.Serial,
		Platform:        string(spec.Platform),
		Role:            spec.Role,
		Kind:            spec.Kind,
		DeviceSet:       spec.DeviceSet,
		UDID:            spec.UDID,
		Owner:           owner,
		Principal:       owner,
		PID:             boundPID,
		Fence:           nextFence,
		ReplacedLeaseID: rec.LeaseID,
		Transport:       string(TransportLocal),
		Profile:         string(opts.Profile),
		LeaseBooted:     rec.LeaseBooted,
		CreatedAt:       now.UTC().Format(time.RFC3339),
		TTLSec:          ttlSec,
		ExpiresEpoch:    newExp,
		ExpiresAt:       newExpISO,
	}
	if err := store.WriteLeaseAtomic(env.StateDir, spec.Serial, nextRec); err != nil {
		return LeaseResult{}, err
	}
	return leaseResultFrom(spec, nextRec, snap.Source, true, false, rec.LeaseID, rec.Fence), nil
}

// RenewOptions configures `renew`.
type RenewOptions struct {
	Serial  string
	Owner   string
	LeaseID string
	Fence   uint64
	TTL     time.Duration
	DryRun  bool
}

// RenewResult is returned by `renew`.
type RenewResult struct {
	Serial    string `json:"serial"`
	Platform  string `json:"platform,omitempty"`
	LeaseID   string `json:"lease_id"`
	Owner     string `json:"owner"`
	Fence     uint64 `json:"fence"`
	TTLSec    int    `json:"ttl_sec"`
	ExpiresAt string `json:"expires_at"`
	Changed   bool   `json:"changed"`
	DryRun    bool   `json:"dry_run"`
}

// Renew extends TTL on the caller's active lease without changing its generation.
func (m *Manager) Renew(ctx context.Context, env RuntimeEnv, opts RenewOptions) (RenewResult, error) {
	if opts.TTL <= 0 {
		opts.TTL = DefaultTTL
	}
	cfgPath := store.ConfigPath(env.Getenv, env.Home)
	cfgSlots, hasCfg, err := store.LoadConfigSlots(cfgPath)
	if err != nil {
		return RenewResult{}, err
	}
	cfgSerials := map[string]bool{}
	for _, s := range cfgSlots {
		cfgSerials[s.Serial] = true
	}
	owner, _, err := ResolveOwnerAndPID(opts.Owner, nil, env.Getenv, m.Proc)
	if err != nil {
		return RenewResult{}, err
	}

	var h *lock.Handle
	lockedExclusive := false
	if opts.DryRun {
		h, err = lock.AcquireIfExists(ctx, env.StateDir, m.lockTimeout())
	} else {
		h, lockedExclusive, err = lock.AcquireExclusiveIfExists(ctx, env.StateDir, m.lockTimeout())
		if err == nil && !lockedExclusive && dirExists(store.LeasesDir(env.StateDir)) {
			h, err = lock.Acquire(ctx, env.StateDir, m.lockTimeout())
			if err == nil {
				lockedExclusive = true
			}
		}
	}
	if err != nil {
		return RenewResult{}, err
	}
	defer h.Release()

	now := m.now()
	live := map[string]store.LeaseRecord{}
	if opts.DryRun || lockedExclusive {
		live, err = store.ReadAndReapLeases(env.StateDir, now, m.pidAlive, lockedExclusive && !opts.DryRun)
		if err != nil {
			return RenewResult{}, err
		}
	}

	var chosen store.LeaseRecord
	found := false
	if opts.Serial != "" {
		rec, ok := live[opts.Serial]
		if !ok {
			if hasCfg && !cfgSerials[opts.Serial] {
				return RenewResult{}, envelope.New(envelope.CodeNotFound, "unknown slot serial %q", opts.Serial).
					WithNextAction(env.prog() + " ls")
			}
			return RenewResult{}, envelope.New(envelope.CodeNotFound, "slot %s has no active lease", opts.Serial).
				WithNextAction(env.prog() + " ls")
		}
		if rec.Owner != owner {
			return RenewResult{}, envelope.New(
				envelope.CodeHeldByOther,
				"slot %s is leased by %q, not %q",
				opts.Serial, rec.Owner, owner,
			).WithNextAction(env.prog() + " ls")
		}
		chosen, found = rec, true
	} else {
		serials := make([]string, 0, len(live))
		for s := range live {
			serials = append(serials, s)
		}
		sort.Strings(serials)
		for _, s := range serials {
			rec := live[s]
			if rec.Owner == owner {
				if opts.LeaseID != "" && rec.LeaseID != opts.LeaseID {
					continue
				}
				chosen, found = rec, true
				break
			}
		}
		if !found {
			// If owner holds a lease with a different lease_id when --lease was given, report fence_mismatch.
			if opts.LeaseID != "" {
				for _, s := range serials {
					rec := live[s]
					if rec.Owner == owner {
						return RenewResult{}, envelope.New(
							envelope.CodeFenceMismatch,
							"slot %s active lease is %s (fence %d), not %s",
							s, rec.LeaseID, rec.Fence, opts.LeaseID,
						).WithNextAction(env.prog() + " ls")
					}
				}
			}
			return RenewResult{}, envelope.New(envelope.CodeNotFound, "no active lease held by owner %q", owner).
				WithNextAction(env.prog() + " ls")
		}
	}

	genScoped := opts.LeaseID != "" || opts.Fence > 0
	if !genScoped && chosen.ReplacedLeaseID != "" {
		return RenewResult{}, envelope.New(
			envelope.CodeFenceMismatch,
			"slot %s holds a takeover-replaced lease (fence %d); specify --lease or --fence (or set DEVICE_SLOT_LEASE)",
			chosen.Serial, chosen.Fence,
		).WithNextAction(env.prog() + " ls").
			WithDetails(map[string]any{
				"serial":           chosen.Serial,
				"current_lease_id": chosen.LeaseID,
				"current_fence":    chosen.Fence,
			})
	}
	if (opts.LeaseID != "" && chosen.LeaseID != opts.LeaseID) || (opts.Fence > 0 && chosen.Fence != opts.Fence) {
		return RenewResult{}, envelope.New(
			envelope.CodeFenceMismatch,
			"slot %s active generation is lease %s (fence %d), does not match requested lease=%q fence=%d",
			chosen.Serial, chosen.LeaseID, chosen.Fence, opts.LeaseID, opts.Fence,
		).WithNextAction(env.prog() + " ls").
			WithDetails(map[string]any{
				"serial":           chosen.Serial,
				"current_lease_id": chosen.LeaseID,
				"current_fence":    chosen.Fence,
			})
	}

	cleanupPending, err := store.ReadEffectiveCleanupPending(env.StateDir, now, m.pidAlive)
	if err != nil {
		return RenewResult{}, err
	}
	if cp, parked := cleanupPending[chosen.Serial]; parked {
		return RenewResult{}, cleanupPendingError(env.prog(), env.StateDir, chosen.Serial, cp.Detail)
	}
	// Scoped one-shot leases (`exec --scoped`, `devtools`) enforce a fixed
	// startup deadline inside their live HostBridge; refuse renewal rather than
	// publishing a divergent deadline on disk (S2).
	if chosen.Scoped {
		return RenewResult{}, envelope.New(
			envelope.CodeCapabilityUnsupported,
			"scoped one-shot lease %s (fence %d) on slot %s has an immutable bridge deadline (%s) and cannot be renewed; use --takeover to start a new generation",
			chosen.LeaseID, chosen.Fence, chosen.Serial, chosen.ExpiresAt,
		).WithNextAction(fmt.Sprintf("%s lease --takeover --slot %s --replace-lease %s --replace-fence %d --owner %s", env.prog(), chosen.Serial, chosen.LeaseID, chosen.Fence, owner)).
			WithDetails(map[string]any{
				"serial":     chosen.Serial,
				"lease_id":   chosen.LeaseID,
				"fence":      chosen.Fence,
				"expires_at": chosen.ExpiresAt,
				"scoped":     true,
			})
	}

	ttlSec, newExp, newExpISO := computeLeaseExpiry(now, opts.TTL)

	updated := chosen
	updated.TTLSec = ttlSec
	updated.ExpiresEpoch = newExp
	updated.ExpiresAt = newExpISO
	if !opts.DryRun {
		if err := store.WriteLeaseAtomic(env.StateDir, updated.Serial, updated); err != nil {
			return RenewResult{}, err
		}
	}
	return RenewResult{
		Serial:    updated.Serial,
		Platform:  updated.Platform,
		LeaseID:   updated.LeaseID,
		Owner:     owner,
		Fence:     updated.Fence,
		TTLSec:    ttlSec,
		ExpiresAt: newExpISO,
		Changed:   true,
		DryRun:    opts.DryRun,
	}, nil
}

// ReleaseOptions configures `release`.
type ReleaseOptions struct {
	Serial    string
	DeviceSet string
	Owner     string
	LeaseID   string
	Fence     uint64
	Force     bool
	Confirm   string
	DryRun    bool
}

// ReleaseResult is returned by `release`.
type ReleaseResult struct {
	Serial         *string `json:"serial"`
	Platform       string  `json:"platform,omitempty"`
	LeaseID        string  `json:"lease_id,omitempty"`
	Fence          uint64  `json:"fence,omitempty"`
	PreviousOwner  string  `json:"previous_owner,omitempty"`
	Released       bool    `json:"released"`
	Changed        bool    `json:"changed"`
	DryRun         bool    `json:"dry_run"`
	Ignored        bool    `json:"ignored,omitempty"`
	Reason         string  `json:"reason,omitempty"`
	CurrentLeaseID string  `json:"current_lease_id,omitempty"`
	CurrentFence   uint64  `json:"current_fence,omitempty"`
}

// Release frees the active lease for serial (or the caller's own lease) while
// keeping the persisted per-slot fence intact. Generation-scoped releases
// (`--lease` / `--fence`) from an older generation are ignored without mutating
// the active lease (spec §4.1).
func (m *Manager) Release(ctx context.Context, env RuntimeEnv, opts ReleaseOptions) (ReleaseResult, error) {
	// Validate the agent-session guard BEFORE touching config, adb/xcrun, or
	// state dir. --dry-run stays a read-only preview (R5/R6).
	if opts.Force && !opts.DryRun {
		if set := agentSessionVars(env.Getenv); len(set) > 0 {
			return ReleaseResult{}, envelope.New(
				envelope.CodeGuardRefused,
				"--force release is refused inside an agent session (%s is set)",
				strings.Join(set, ", "),
			).WithHint("agent sessions refuse destructive --force release; wait for release or run interactively outside the agent harness").
				WithNextAction(env.prog() + " ls").
				WithDetails(map[string]any{
					"reason":      "agent_session",
					"session_env": set,
					"serial":      opts.Serial,
				})
		}
	}

	cfgPath := store.ConfigPath(env.Getenv, env.Home)
	cfgSlots, hasCfg, err := store.LoadConfigSlots(cfgPath)
	if err != nil {
		return ReleaseResult{}, err
	}
	cfgSerials := map[string]bool{}
	for _, s := range cfgSlots {
		cfgSerials[s.Serial] = true
	}
	owner, _, err := ResolveOwnerAndPID(opts.Owner, nil, env.Getenv, m.Proc)
	if err != nil {
		return ReleaseResult{}, err
	}

	var h *lock.Handle
	lockedExclusive := false
	if opts.DryRun {
		h, err = lock.AcquireIfExists(ctx, env.StateDir, m.lockTimeout())
	} else {
		h, lockedExclusive, err = lock.AcquireExclusiveIfExists(ctx, env.StateDir, m.lockTimeout())
		if err == nil && !lockedExclusive && dirExists(store.LeasesDir(env.StateDir)) {
			h, err = lock.Acquire(ctx, env.StateDir, m.lockTimeout())
			if err == nil {
				lockedExclusive = true
			}
		}
	}
	if err != nil {
		return ReleaseResult{}, err
	}
	defer h.Release()

	now := m.now()
	live := map[string]store.LeaseRecord{}
	if opts.DryRun || lockedExclusive {
		live, err = store.ReadAndReapLeases(env.StateDir, now, m.pidAlive, lockedExclusive && !opts.DryRun)
		if err != nil {
			return ReleaseResult{}, err
		}
	}

	genScoped := opts.LeaseID != "" || opts.Fence > 0

	if opts.Serial != "" {
		serial := opts.Serial
		rec, ok := live[serial]
		if !ok {
			if genScoped {
				return ReleaseResult{
					Serial:   &serial,
					Released: false,
					Changed:  false,
					DryRun:   opts.DryRun,
					Ignored:  true,
					Reason:   "stale_generation",
				}, nil
			}
			if hasCfg {
				if !cfgSerials[serial] {
					return ReleaseResult{}, envelope.New(envelope.CodeNotFound, "unknown slot serial %q", serial).
						WithNextAction(env.prog() + " ls")
				}
			} else {
				// Never hold pool.lock across slow external adb/xcrun calls: no
				// live lease exists for serial, so release the lock before probing.
				_ = h.Release()
				snap, err := m.discoverPool(ctx, env, nil, false, discoveryScope{
					DeviceSet: opts.DeviceSet,
				})
				if err != nil {
					return ReleaseResult{}, err
				}
				if _, known := snap.Live[serial]; !known {
					return ReleaseResult{}, envelope.New(envelope.CodeNotFound, "unknown slot serial %q", serial).
						WithNextAction(env.prog() + " ls")
				}
			}
			return ReleaseResult{Serial: &serial, Released: false, Changed: false, DryRun: opts.DryRun}, nil
		}

		// Generation-scoped release from an old generation changes nothing (spec §4.1).
		if genScoped && !opts.Force {
			if (opts.LeaseID != "" && rec.LeaseID != opts.LeaseID) || (opts.Fence > 0 && rec.Fence != opts.Fence) {
				return ReleaseResult{
					Serial:         &serial,
					Platform:       rec.Platform,
					Released:       false,
					Changed:        false,
					DryRun:         opts.DryRun,
					Ignored:        true,
					Reason:         "stale_generation",
					CurrentLeaseID: rec.LeaseID,
					CurrentFence:   rec.Fence,
				}, nil
			}
		}

		if !opts.Force && rec.Owner != owner {
			return ReleaseResult{}, envelope.New(
				envelope.CodeHeldByOther,
				"slot %s is held by %q, not %q",
				serial, rec.Owner, owner,
			).WithNextAction(fmt.Sprintf("%s release %s --force --confirm %s", env.prog(), serial, serial))
		}

		// A takeover-replaced lease requires generation proof on release so an
		// unscoped late release from the old generation cannot delete the
		// takeover winner (spec §4.1).
		if !opts.Force && !genScoped && rec.ReplacedLeaseID != "" {
			return ReleaseResult{}, envelope.New(
				envelope.CodeFenceMismatch,
				"slot %s holds a takeover-replaced lease (fence %d); pass --lease or --fence (or set DEVICE_SLOT_LEASE)",
				serial, rec.Fence,
			).WithNextAction(env.prog() + " ls").
				WithDetails(map[string]any{
					"serial":           serial,
					"current_lease_id": rec.LeaseID,
					"current_fence":    rec.Fence,
				})
		}

		if !opts.DryRun {
			return m.finalizeReleaseLocked(ctx, env, h, serial, rec, opts)
		}
		return ReleaseResult{
			Serial:        &serial,
			Platform:      rec.Platform,
			LeaseID:       rec.LeaseID,
			Fence:         rec.Fence,
			PreviousOwner: rec.Owner,
			Released:      true,
			Changed:       true,
			DryRun:        opts.DryRun,
		}, nil
	}

	// No explicit serial: find the caller's lease (and verify generation if scoped).
	serials := make([]string, 0, len(live))
	for s := range live {
		serials = append(serials, s)
	}
	sort.Strings(serials)
	for _, s := range serials {
		rec := live[s]
		if rec.Owner != owner {
			continue
		}
		if genScoped {
			if (opts.LeaseID != "" && rec.LeaseID != opts.LeaseID) || (opts.Fence > 0 && rec.Fence != opts.Fence) {
				continue
			}
		} else if rec.ReplacedLeaseID != "" {
			return ReleaseResult{}, envelope.New(
				envelope.CodeFenceMismatch,
				"slot %s holds a takeover-replaced lease (fence %d); pass --lease or --fence (or set DEVICE_SLOT_LEASE)",
				s, rec.Fence,
			).WithNextAction(env.prog() + " ls").
				WithDetails(map[string]any{
					"serial":           s,
					"current_lease_id": rec.LeaseID,
					"current_fence":    rec.Fence,
				})
		}
		if !opts.DryRun {
			return m.finalizeReleaseLocked(ctx, env, h, s, rec, opts)
		}
		serialCopy := s
		return ReleaseResult{
			Serial:        &serialCopy,
			Platform:      rec.Platform,
			LeaseID:       rec.LeaseID,
			Fence:         rec.Fence,
			PreviousOwner: owner,
			Released:      true,
			Changed:       true,
			DryRun:        opts.DryRun,
		}, nil
	}
	res := ReleaseResult{Released: false, Changed: false, DryRun: opts.DryRun}
	if genScoped {
		res.Ignored = true
		res.Reason = "stale_generation"
	}
	return res, nil
}

func (m *Manager) finalizeReleaseLocked(
	ctx context.Context,
	env RuntimeEnv,
	h *lock.Handle,
	serial string,
	rec store.LeaseRecord,
	opts ReleaseOptions,
) (ReleaseResult, error) {
	if rec.Scoped && store.IsLeasePIDAlive(rec, m.pidAlive) {
		_ = h.Release()
		if revErr := m.revokeScopedIncumbent(ctx, env.StateDir, rec, envelope.CodePreempted); revErr != nil {
			if envelope.As(revErr).Code == envelope.CodeCleanupPending {
				_ = m.MarkCleanupPendingForLease(ctx, env.StateDir, serial, rec.LeaseID, rec.Fence, envelope.As(revErr).Message)
			}
			return ReleaseResult{}, revErr
		}
		var err error
		h, err = lock.Acquire(ctx, env.StateDir, m.lockTimeout())
		if err != nil {
			return ReleaseResult{}, err
		}
		defer h.Release()
		curRec, stillPresent, rerr := store.ReadLeaseRaw(env.StateDir, serial)
		if rerr != nil {
			return ReleaseResult{}, rerr
		}
		if !stillPresent || curRec.LeaseID != rec.LeaseID || curRec.Fence != rec.Fence {
			serialCopy := serial
			return ReleaseResult{
				Serial:        &serialCopy,
				Platform:      rec.Platform,
				LeaseID:       rec.LeaseID,
				Fence:         rec.Fence,
				PreviousOwner: rec.Owner,
				Released:      true,
				Changed:       true,
				DryRun:        false,
			}, nil
		}
	}

	var watchReacquired bool
	var werr error
	h, watchReacquired, werr = m.revokeAttachedWatchLocked(ctx, env.StateDir, h, serial, rec.LeaseID, rec.Fence, envelope.CodePreempted)
	if werr != nil {
		return ReleaseResult{}, werr
	}
	if watchReacquired {
		defer h.Release()
		curRec, stillPresent, rerr := store.ReadLeaseRaw(env.StateDir, serial)
		if rerr != nil {
			return ReleaseResult{}, rerr
		}
		if !stillPresent || curRec.LeaseID != rec.LeaseID || curRec.Fence != rec.Fence {
			serialCopy := serial
			return ReleaseResult{
				Serial:        &serialCopy,
				Platform:      rec.Platform,
				LeaseID:       rec.LeaseID,
				Fence:         rec.Fence,
				PreviousOwner: rec.Owner,
				Released:      true,
				Changed:       true,
				DryRun:        false,
			}, nil
		}
	}

	if isLeaseBootedSimulator(rec) {
		deviceSet, dsErr := resolveLeaseShutdownDeviceSet(rec, opts.DeviceSet, env)
		// Run simulator shutdown strictly outside pool.lock while keeping the
		// active lease record on disk so no concurrent caller grabs the
		// simulator before shutdown completes.
		_ = h.Release()
		var shutErr error
		if dsErr != nil {
			shutErr = dsErr
		} else {
			shutErr = m.runShutdownSimulator(ctx, deviceSet, serial)
		}
		var err error
		h, err = lock.Acquire(ctx, env.StateDir, m.lockTimeout())
		if err != nil {
			return ReleaseResult{}, err
		}
		defer h.Release()
		curRec, stillPresent, rerr := store.ReadLeaseRaw(env.StateDir, serial)
		if rerr != nil {
			return ReleaseResult{}, rerr
		}
		if !stillPresent || curRec.LeaseID != rec.LeaseID || curRec.Fence != rec.Fence {
			serialCopy := serial
			return ReleaseResult{
				Serial:        &serialCopy,
				Platform:      rec.Platform,
				LeaseID:       rec.LeaseID,
				Fence:         rec.Fence,
				PreviousOwner: rec.Owner,
				Released:      true,
				Changed:       true,
				DryRun:        false,
			}, nil
		}
		if shutErr != nil {
			return ReleaseResult{}, m.parkFailedSimulatorShutdownLocked(env.prog(), env.StateDir, serial, deviceSet, rec, shutErr)
		}
	}

	if err := store.DeleteLease(env.StateDir, serial); err != nil {
		return ReleaseResult{}, err
	}
	_ = store.RemoveLeaseSocketDir(env.StateDir, rec.LeaseID)
	_ = store.RemoveLeaseControlSocket(env.StateDir, rec.LeaseID)
	serialCopy := serial
	return ReleaseResult{
		Serial:        &serialCopy,
		Platform:      rec.Platform,
		LeaseID:       rec.LeaseID,
		Fence:         rec.Fence,
		PreviousOwner: rec.Owner,
		Released:      true,
		Changed:       true,
		DryRun:        false,
	}, nil
}

func isLeaseBootedSimulator(rec store.LeaseRecord) bool {
	return rec.LeaseBooted && rec.Platform == string(PlatformIOS) && rec.Kind == string(KindSimulator)
}

func resolveLeaseShutdownDeviceSet(rec store.LeaseRecord, explicit string, env RuntimeEnv) (string, error) {
	if rec.DeviceSet != "" {
		return rec.DeviceSet, nil
	}
	return ios.ResolveDeviceSet(explicit, env.Getenv, env.Home, env.Cwd)
}

func (m *Manager) runShutdownSimulator(ctx context.Context, deviceSet, udid string) error {
	if m.ShutdownSimulator == nil {
		return envelope.New(envelope.CodeInternal, "simulator shutdown hook is unavailable")
	}
	return m.ShutdownSimulator(ctx, deviceSet, udid)
}

func (m *Manager) parkFailedSimulatorShutdownLocked(program, stateDir, serial, deviceSet string, rec store.LeaseRecord, shutErr error) error {
	detail := "simctl shutdown failed: " + shutErr.Error()
	fileErr := store.WriteCleanupPendingRecord(stateDir, store.CleanupPendingRecord{
		Slot:      serial,
		Platform:  string(PlatformIOS),
		Kind:      string(KindSimulator),
		DeviceSet: deviceSet,
		Remote:    false,
		LeaseID:   rec.LeaseID,
		Fence:     rec.Fence,
		Detail:    detail,
		UpdatedAt: m.now().UTC().Format(time.RFC3339),
	})
	if fileErr == nil {
		_ = store.DeleteLease(stateDir, serial)
		_ = store.RemoveLeaseSocketDir(stateDir, rec.LeaseID)
		_ = store.RemoveLeaseControlSocket(stateDir, rec.LeaseID)
	} else {
		// Preserve lease record with durable cleanup_pending fallback so the
		// parking obligation survives unwritable cleanup_pending/ (S4).
		_ = store.MarkLeaseCleanupPending(stateDir, serial, rec.LeaseID, rec.Fence, detail)
	}
	if program == "" {
		program = "device-slot"
	}
	cleanupPath := store.CleanupPendingFile(stateDir, serial)
	auditPath := store.AuditLogPath(stateDir)
	return envelope.New(
		envelope.CodeCleanupPending,
		"simulator %s shutdown failed; slot parked as cleanup_pending: %v",
		serial, shutErr,
	).WithHint(fmt.Sprintf("inspect %s and %s, shut down the simulator if still running, then run `%s unpark %s`", cleanupPath, auditPath, program, serial)).
		WithNextAction(fmt.Sprintf("%s unpark %s", program, serial)).
		WithDetails(map[string]any{
			"serial":               serial,
			"platform":             string(PlatformIOS),
			"kind":                 string(KindSimulator),
			"cleanup_pending_path": cleanupPath,
			"audit_log_path":       auditPath,
		})
}

func (m *Manager) deleteGenerationWithoutShutdown(ctx context.Context, stateDir, serial, leaseID string, fence uint64) error {
	h, locked, err := lock.AcquireExclusiveIfExists(ctx, stateDir, m.lockTimeout())
	if err != nil {
		return err
	}
	if !locked && dirExists(store.LeasesDir(stateDir)) {
		h, err = lock.Acquire(ctx, stateDir, m.lockTimeout())
		if err != nil {
			return err
		}
		locked = true
	}
	defer h.Release()
	if !locked {
		return nil
	}
	sockErr := store.RemoveLeaseSocketDir(stateDir, leaseID)
	_ = store.RemoveLeaseControlSocket(stateDir, leaseID)
	rec, ok, err := store.ReadLeaseRaw(stateDir, serial)
	if err != nil {
		return err
	}
	if !ok || rec.LeaseID != leaseID || rec.Fence != fence {
		return sockErr
	}
	if err := store.DeleteLease(stateDir, serial); err != nil {
		return err
	}
	return sockErr
}

// ReleaseGeneration releases strictly the specified (serial, leaseID, fence)
// generation under an exclusive pool lock without reloading pool config,
// querying adb/xcrun, or re-resolving owner identity. Used by one-shot `exec`
// teardown (spec §8.2) so runtime config changes cannot strand an active lease
// or corrupt the child's exit status. If the lease is already gone or replaced
// by a newer generation, ReleaseGeneration leaves newer state untouched and
// returns nil.
//
//go:noinline
func (m *Manager) ReleaseGeneration(ctx context.Context, stateDir, serial, leaseID string, fence uint64) error {
	return m.ReleaseGenerationWithOptions(ctx, stateDir, serial, leaseID, fence, false)
}

// ReleaseGenerationWithOptions releases the specified (serial, leaseID, fence)
// generation under an exclusive pool lock. When preserveRecordForCleanup is
// true (e.g. device reverse cleanup failed and persisting cleanup_pending/
// also failed), the lease record on disk is retained so its durable reverse
// cleanup obligation survives process exit and blocks reuse (S4).
func (m *Manager) ReleaseGenerationWithOptions(ctx context.Context, stateDir, serial, leaseID string, fence uint64, preserveRecordForCleanup bool) error {
	h, locked, err := lock.AcquireExclusiveIfExists(ctx, stateDir, m.lockTimeout())
	if err != nil {
		return err
	}
	if !locked {
		if dirExists(store.LeasesDir(stateDir)) {
			h, err = lock.Acquire(ctx, stateDir, m.lockTimeout())
			if err != nil {
				return err
			}
			locked = true
		}
	}
	defer h.Release()
	if !locked {
		return nil
	}

	sockErr := store.RemoveLeaseSocketDir(stateDir, leaseID)
	_ = store.RemoveLeaseControlSocket(stateDir, leaseID)
	rec, ok, err := store.ReadLeaseRaw(stateDir, serial)
	if err != nil {
		return err
	}
	if !ok || rec.LeaseID != leaseID || rec.Fence != fence {
		return sockErr
	}
	var watchReacquired bool
	h, watchReacquired, err = m.revokeAttachedWatchLocked(ctx, stateDir, h, serial, rec.LeaseID, rec.Fence, envelope.CodePreempted)
	if err != nil {
		return err
	}
	if watchReacquired {
		defer h.Release()
		curRec, stillPresent, rerr := store.ReadLeaseRaw(stateDir, serial)
		if rerr != nil {
			return rerr
		}
		if !stillPresent || curRec.LeaseID != leaseID || curRec.Fence != fence {
			return sockErr
		}
	}
	if preserveRecordForCleanup {
		return sockErr
	}
	if isLeaseBootedSimulator(rec) {
		// Shut down the lease-booted simulator outside pool.lock while keeping
		// the active lease on disk so no concurrent caller grabs it mid-shutdown.
		_ = h.Release()
		shutErr := m.runShutdownSimulator(ctx, rec.DeviceSet, serial)
		h, err = lock.Acquire(ctx, stateDir, m.lockTimeout())
		if err != nil {
			return err
		}
		defer h.Release()
		curRec, stillPresent, rerr := store.ReadLeaseRaw(stateDir, serial)
		if rerr != nil {
			return rerr
		}
		if !stillPresent || curRec.LeaseID != leaseID || curRec.Fence != fence {
			return sockErr
		}
		if shutErr != nil {
			return m.parkFailedSimulatorShutdownLocked("", stateDir, serial, rec.DeviceSet, rec, shutErr)
		}
	}
	if err := store.DeleteLease(stateDir, serial); err != nil {
		return err
	}
	return sockErr
}

// ReleaseWatchGeneration removes the specified (serial, leaseID, fence)
// watch-along sidecar under an exclusive pool lock without ever touching the
// parent local lease in leases/<serial>.json.
func (m *Manager) ReleaseWatchGeneration(ctx context.Context, stateDir, serial, leaseID string, fence uint64) error {
	h, locked, err := lock.AcquireExclusiveIfExists(ctx, stateDir, m.lockTimeout())
	if err != nil {
		return err
	}
	if !locked {
		if dirExists(store.WatchesDir(stateDir)) {
			h, err = lock.Acquire(ctx, stateDir, m.lockTimeout())
			if err != nil {
				return err
			}
			locked = true
		}
	}
	defer h.Release()
	if !locked {
		return nil
	}

	sockErr := store.RemoveLeaseSocketDir(stateDir, leaseID)
	_ = store.RemoveLeaseControlSocket(stateDir, leaseID)
	w, ok, err := store.ReadWatchRaw(stateDir, serial)
	if err != nil {
		return err
	}
	if !ok || w.LeaseID != leaseID || w.Fence != fence {
		return sockErr
	}
	if err := store.DeleteWatch(stateDir, serial); err != nil {
		return err
	}
	return sockErr
}

// revokeAttachedWatchLocked synchronously revokes any watch-along sidecar
// attached to (serial, parentLeaseID, parentFence) before the parent local
// lease is deleted or replaced. Releases and re-acquires pool.lock across IPC.
func (m *Manager) revokeAttachedWatchLocked(
	ctx context.Context,
	stateDir string,
	h *lock.Handle,
	serial, parentLeaseID string,
	parentFence uint64,
	reason envelope.Code,
) (*lock.Handle, bool, error) {
	w, hasWatch, err := store.ReadWatchRaw(stateDir, serial)
	if err != nil || !hasWatch {
		return h, false, err
	}
	if w.ParentLeaseID != parentLeaseID || w.ParentFence != parentFence {
		return h, false, nil
	}
	if w.Scoped && store.IsLeasePIDAlive(w.LeaseRecord, m.pidAlive) {
		_ = h.Release()
		revErr := m.revokeScopedIncumbent(ctx, stateDir, w.LeaseRecord, reason)
		newH, lerr := lock.Acquire(ctx, stateDir, m.lockTimeout())
		if lerr != nil {
			if revErr != nil {
				return nil, false, revErr
			}
			return nil, false, lerr
		}
		if revErr != nil {
			if envelope.As(revErr).Code == envelope.CodeCleanupPending {
				if markCleanupPendingForLeaseLocked(stateDir, w.LeaseRecord, envelope.As(revErr).Message, m.now()) == nil {
					if curW, stillThere, rerr := store.ReadWatchRaw(stateDir, serial); rerr == nil && stillThere && curW.LeaseID == w.LeaseID && curW.Fence == w.Fence {
						_ = store.DeleteWatch(stateDir, serial)
					}
				}
				_ = newH.Release()
				return nil, false, revErr
			}
			// If the watch worker exited cleanly while we were revoking it, proceed.
			curW, stillThere, _ := store.ReadWatchRaw(stateDir, serial)
			if stillThere && curW.LeaseID == w.LeaseID && curW.Fence == w.Fence && store.IsLeasePIDAlive(curW.LeaseRecord, m.pidAlive) {
				_ = newH.Release()
				return nil, false, revErr
			}
		}
		curW, stillThere, rerr := store.ReadWatchRaw(stateDir, serial)
		if rerr == nil && stillThere && curW.LeaseID == w.LeaseID && curW.Fence == w.Fence {
			_ = store.DeleteWatch(stateDir, serial)
			_ = store.RemoveLeaseSocketDir(stateDir, w.LeaseID)
			_ = store.RemoveLeaseControlSocket(stateDir, w.LeaseID)
		}
		return newH, true, nil
	}
	_ = store.DeleteWatch(stateDir, serial)
	_ = store.RemoveLeaseSocketDir(stateDir, w.LeaseID)
	_ = store.RemoveLeaseControlSocket(stateDir, w.LeaseID)
	return h, false, nil
}

// MarkCleanupPending atomically parks serial as cleanup_pending under pool.lock
// when device-side reverse cleanup cannot be confirmed (spec §5.3).
func (m *Manager) MarkCleanupPending(ctx context.Context, stateDir, serial, detail string) error {
	h, err := lock.Acquire(ctx, stateDir, m.lockTimeout())
	if err != nil {
		return err
	}
	defer h.Release()
	return store.WriteCleanupPending(stateDir, serial, detail, m.now())
}

// DoctorOptions configures `doctor`.
type DoctorOptions struct {
	DeviceSet string
}

// DoctorCheck is one diagnostic item emitted by `doctor`.
type DoctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// DoctorResult is the read-only health summary emitted by `doctor`.
type DoctorResult struct {
	Healthy             bool          `json:"healthy"`
	StateDir            string        `json:"state_dir"`
	ADBPath             string        `json:"adb_path,omitempty"`
	ADBPort             string        `json:"adb_port"`
	XcrunPath           string        `json:"xcrun_path,omitempty"`
	SimulatorDeviceSet  string        `json:"simulator_device_set,omitempty"`
	ConfigSource        string        `json:"config_source"`
	ActiveLeases        int           `json:"active_leases"`
	PersistedFences     int           `json:"persisted_fences"`
	StaleSocketDirs     []string      `json:"stale_socket_dirs"`
	CleanupPendingSlots []string      `json:"cleanup_pending_slots,omitempty"`
	Checks              []DoctorCheck `json:"checks"`
}

// Doctor runs read-only diagnostics without creating files or mutating state.
func (m *Manager) Doctor(ctx context.Context, env RuntimeEnv) (DoctorResult, error) {
	return m.DoctorWithOptions(ctx, env, DoctorOptions{})
}

// DoctorWithOptions runs read-only diagnostics with explicit simulator device-set selection.
func (m *Manager) DoctorWithOptions(ctx context.Context, env RuntimeEnv, opts DoctorOptions) (DoctorResult, error) {
	port, portErr := adb.Port(env.Getenv)
	if portErr != nil {
		return DoctorResult{}, portErr
	}
	simSet, setErr := ios.ResolveDeviceSet(opts.DeviceSet, env.Getenv, env.Home, env.Cwd)
	if setErr != nil {
		return DoctorResult{}, setErr
	}

	res := DoctorResult{
		Healthy:            true,
		StateDir:           env.StateDir,
		ADBPort:            port,
		SimulatorDeviceSet: simSet,
		ConfigSource:       "autodiscovery",
		StaleSocketDirs:    []string{},
		Checks:             []DoctorCheck{},
	}

	cfgPath := store.ConfigPath(env.Getenv, env.Home)
	cfgSlots, hasCfg, cfgErr := store.LoadConfigSlots(cfgPath)
	cfgHasAndroid := false
	cfgHasIOSSim := false
	cfgHasIOSPhys := false
	var cfgSimSets []string
	switch {
	case cfgErr != nil:
		res.Healthy = false
		res.ConfigSource = "invalid"
		res.Checks = append(res.Checks, DoctorCheck{Name: "config", Status: "error", Detail: cfgErr.Error()})
	case hasCfg:
		cfgSpecs, specErr := specsFromConfig(cfgSlots, simSet, env.Home, env.Cwd)
		if specErr != nil {
			res.Healthy = false
			res.ConfigSource = "invalid"
			res.Checks = append(res.Checks, DoctorCheck{Name: "config", Status: "error", Detail: specErr.Error()})
		} else {
			res.ConfigSource = "config"
			localSpecs := scopedLocalConfigSpecs(cfgSpecs, discoveryScope{})
			for _, s := range localSpecs {
				if s.Platform == PlatformIOS {
					if s.Kind == string(KindSimulator) {
						cfgHasIOSSim = true
					} else {
						cfgHasIOSPhys = true
					}
				} else {
					cfgHasAndroid = true
				}
			}
			cfgSimSets = distinctSimulatorSets(localSpecs)
			if len(cfgSimSets) == 1 && opts.DeviceSet == "" {
				res.SimulatorDeviceSet = cfgSimSets[0]
			}
			res.Checks = append(res.Checks, DoctorCheck{Name: "config", Status: "ok", Detail: fmt.Sprintf("%s (%d slots)", cfgPath, len(cfgSpecs))})
		}
	default:
		res.Checks = append(res.Checks, DoctorCheck{Name: "config", Status: "ok", Detail: "zero-config autodiscovery"})
	}

	adbHealthy := false
	explicitADBPath := env.Getenv != nil && strings.TrimSpace(env.Getenv("ADB_PATH")) != ""
	var adbPath string
	var adbErr error
	if m.ADB == nil {
		adbErr = envelope.New(envelope.CodeAdbUnavailable, "adb client is not configured")
	} else {
		adbPath, adbErr = m.ADB.FindBinary(env.Getenv, env.Home)
	}
	if adbErr != nil {
		status := "warn"
		if explicitADBPath || cfgHasAndroid {
			status = "error"
			res.Healthy = false
		}
		res.Checks = append(res.Checks, DoctorCheck{Name: "adb_binary", Status: status, Detail: adbErr.Error()})
	} else {
		res.ADBPath = adbPath
		res.Checks = append(res.Checks, DoctorCheck{Name: "adb_binary", Status: "ok", Detail: adbPath})
		devs, devErr := m.ADB.Devices(ctx, adbPath, port)
		if devErr != nil {
			res.Healthy = false
			res.Checks = append(res.Checks, DoctorCheck{Name: "adb_devices", Status: "error", Detail: devErr.Error()})
		} else {
			adbHealthy = true
			res.Checks = append(res.Checks, DoctorCheck{Name: "adb_devices", Status: "ok", Detail: fmt.Sprintf("%d device(s) visible on port %s", len(devs), port)})
		}
	}

	iosHealthy := false
	var xcrunPath string
	var xcrunErr error
	if m.IOS == nil {
		xcrunErr = ios.ErrXcrunNotFound
	} else {
		xcrunPath, xcrunErr = m.IOS.FindXcrun(env.Getenv)
	}
	if xcrunErr != nil {
		status := "warn"
		if cfgHasIOSSim || cfgHasIOSPhys {
			status = "error"
			res.Healthy = false
		}
		detail := xcrunErr.Error()
		if errors.Is(xcrunErr, ios.ErrXcrunNotFound) {
			detail = "xcrun not found on PATH (local iOS discovery disabled)"
		}
		res.Checks = append(res.Checks, DoctorCheck{Name: "xcrun_binary", Status: status, Detail: detail})
	} else {
		res.XcrunPath = xcrunPath
		res.Checks = append(res.Checks, DoctorCheck{Name: "xcrun_binary", Status: "ok", Detail: xcrunPath})

		setsToCheck := []string{simSet}
		if cfgHasIOSSim && opts.DeviceSet == "" {
			setsToCheck = cfgSimSets
		}
		var passedSets []string
		var failedSets []string
		for _, ds := range setsToCheck {
			sims, simErr := m.IOS.ListSimulators(ctx, xcrunPath, ds)
			if simErr != nil {
				failedSets = append(failedSets, fmt.Sprintf("%s: %s", ds, simErr.Error()))
				continue
			}
			iosHealthy = true
			booted := 0
			avail := 0
			for _, s := range sims {
				if !s.Available {
					continue
				}
				avail++
				if ok, _, _ := ios.SimulatorOnlineState(s); ok {
					booted++
				}
			}
			passedSets = append(passedSets, fmt.Sprintf("%s (%d available, %d booted)", ds, avail, booted))
		}
		if len(failedSets) > 0 {
			status := "warn"
			if cfgHasIOSSim {
				status = "error"
				res.Healthy = false
			}
			detail := "failed: " + strings.Join(failedSets, "; ")
			if len(passedSets) > 0 {
				detail = "ok: " + strings.Join(passedSets, "; ") + "; " + detail
			}
			res.Checks = append(res.Checks, DoctorCheck{Name: "ios_simulators", Status: status, Detail: detail})
		} else {
			res.Checks = append(res.Checks, DoctorCheck{
				Name:   "ios_simulators",
				Status: "ok",
				Detail: strings.Join(passedSets, "; "),
			})
		}

		phys, physErr := m.IOS.ListPhysicalDevices(ctx, xcrunPath)
		if physErr != nil {
			status := "warn"
			if cfgHasIOSPhys {
				status = "error"
				res.Healthy = false
			}
			res.Checks = append(res.Checks, DoctorCheck{Name: "ios_devices", Status: status, Detail: physErr.Error()})
		} else {
			iosHealthy = true
			online := 0
			for _, d := range phys {
				if ok, _, _ := ios.PhysicalOnlineState(d); ok {
					online++
				}
			}
			res.Checks = append(res.Checks, DoctorCheck{
				Name:   "ios_devices",
				Status: "ok",
				Detail: fmt.Sprintf("%d physical iOS device(s) (%d online)", len(phys), online),
			})
		}
	}
	res.Checks = append(res.Checks, DoctorCheck{
		Name:   "ios_remote",
		Status: "ok",
		Detail: "unsupported (local-only; remote iOS lease requests fail with capability_unsupported)",
	})
	if !adbHealthy && !iosHealthy {
		res.Healthy = false
	}

	live, err := store.ReadAndReapLeases(env.StateDir, m.now(), m.pidAlive, false)
	if err != nil {
		res.Healthy = false
		res.Checks = append(res.Checks, DoctorCheck{Name: "leases", Status: "error", Detail: err.Error()})
	} else {
		visibleLeases := 0
		liveIDs := map[string]bool{}
		for _, r := range live {
			if r.LeaseID != "" {
				liveIDs[r.LeaseID] = true
			}
			visibleLeases++
		}
		res.ActiveLeases = visibleLeases
		stale, staleErr := store.ListStaleSocketDirs(env.StateDir, liveIDs)
		if staleErr == nil && len(stale) > 0 {
			res.StaleSocketDirs = stale
			res.Checks = append(res.Checks, DoctorCheck{Name: "stale_socket_dirs", Status: "warn", Detail: fmt.Sprintf("%d stale socket dir(s) awaiting reap", len(stale))})
		} else {
			res.Checks = append(res.Checks, DoctorCheck{Name: "leases", Status: "ok", Detail: fmt.Sprintf("%d active lease(s)", visibleLeases)})
		}
	}

	fences, err := store.CountFences(env.StateDir)
	if err != nil {
		res.Healthy = false
		res.Checks = append(res.Checks, DoctorCheck{Name: "fences", Status: "error", Detail: err.Error()})
	} else {
		res.PersistedFences = fences
		res.Checks = append(res.Checks, DoctorCheck{Name: "fences", Status: "ok", Detail: fmt.Sprintf("%d persisted per-slot fence(s)", fences)})
	}

	cleanupPending, cpErr := store.ReadEffectiveCleanupPending(env.StateDir, m.now(), m.pidAlive)
	if cpErr != nil {
		res.Healthy = false
		res.Checks = append(res.Checks, DoctorCheck{Name: "cleanup_pending", Status: "error", Detail: cpErr.Error()})
	} else if len(cleanupPending) > 0 {
		parked := make([]string, 0, len(cleanupPending))
		for s := range cleanupPending {
			parked = append(parked, s)
		}
		sort.Strings(parked)
		res.CleanupPendingSlots = parked
		res.Checks = append(res.Checks, DoctorCheck{
			Name:   "cleanup_pending",
			Status: "warn",
			Detail: fmt.Sprintf("%d slot(s) parked as cleanup_pending: %s", len(parked), strings.Join(parked, ", ")),
		})
	}

	return res, nil
}

func (m *Manager) pidAlive(pid int) bool {
	if m.Proc == nil {
		return false
	}
	return m.Proc.Alive(pid)
}

func matchingSlots(program string, slots []SlotSpec, platform Platform, role, kind, serial, explicitDeviceSet string) ([]SlotSpec, error) {
	if serial != "" {
		valid := make([]string, 0, len(slots))
		for _, s := range slots {
			if platform != "" && s.Platform != platform {
				continue
			}
			if kind != "" && s.Kind != kind {
				continue
			}
			if s.Serial == serial {
				if explicitDeviceSet != "" && s.DeviceSet != explicitDeviceSet {
					return nil, envelope.New(
						envelope.CodeNotFound,
						"slot %q belongs to simulator device set %q, not requested --device-set %q",
						serial, s.DeviceSet, explicitDeviceSet,
					).WithNextAction(program + " ls --platform ios")
				}
				return []SlotSpec{s}, nil
			}
			if explicitDeviceSet == "" || s.DeviceSet == explicitDeviceSet {
				valid = append(valid, s.Serial)
			}
		}
		avail := "(none)"
		if len(valid) > 0 {
			avail = strings.Join(valid, ", ")
		}
		return nil, envelope.New(
			envelope.CodeNotFound,
			"unknown slot serial %q; available serials: %s",
			serial, avail,
		).WithNextAction(program + " ls")
	}
	var out []SlotSpec
	for _, s := range slots {
		if platform != "" && s.Platform != platform {
			continue
		}
		if role != "" && s.Role != role {
			continue
		}
		if kind != "" && s.Kind != kind {
			continue
		}
		if explicitDeviceSet != "" && s.DeviceSet != explicitDeviceSet {
			continue
		}
		out = append(out, s)
	}
	return out, nil
}

func leaseResultFrom(spec SlotSpec, rec store.LeaseRecord, source string, changed, dryRun bool, replacedID string, replacedFence uint64) LeaseResult {
	var avdPtr *string
	if spec.AVD != "" {
		v := spec.AVD
		avdPtr = &v
	}
	deviceSet := spec.DeviceSet
	if deviceSet == "" {
		deviceSet = rec.DeviceSet
	}
	udid := spec.UDID
	if udid == "" {
		udid = rec.UDID
	}
	return LeaseResult{
		Serial:          spec.Serial,
		Slot:            spec.Serial,
		Platform:        string(spec.Platform),
		Role:            spec.Role,
		Kind:            spec.Kind,
		AVD:             avdPtr,
		DeviceSet:       deviceSet,
		UDID:            udid,
		Backend:         spec.Backend,
		Source:          source,
		LeaseID:         rec.LeaseID,
		Owner:           rec.Owner,
		Principal:       rec.Principal,
		PID:             rec.PID,
		Fence:           rec.Fence,
		Transport:       rec.Transport,
		Profile:         rec.Profile,
		LeaseBooted:     rec.LeaseBooted,
		TTLSec:          rec.TTLSec,
		ExpiresEpoch:    rec.ExpiresEpoch,
		ExpiresAt:       rec.ExpiresAt,
		Exports:         LeaseExports(spec.Platform, spec.Kind, spec.Serial, deviceSet, udid, rec.LeaseID),
		Changed:         changed,
		DryRun:          dryRun,
		ReplacedLeaseID: replacedID,
		ReplacedFence:   replacedFence,
	}
}

func readUnexpiredRawLease(stateDir, serial string, now time.Time) (store.LeaseRecord, bool) {
	live, err := store.ReadAndReapLeases(stateDir, now, func(int) bool { return true }, false)
	if err != nil {
		return store.LeaseRecord{}, false
	}
	rec, ok := live[serial]
	return rec, ok
}

func checkLocalProfile(program string, p Profile) error {
	if p == ProfileH5 {
		return envelope.New(
			envelope.CodeCapabilityUnsupported,
			"profile %q requires the scoped ADB adapter and is unsupported for local leases",
			p,
		).WithHint("use --profile full for local leases, or run `device-slot exec --scoped --profile h5 -- <cmd>`").
			WithNextAction(program + " lease --help")
	}
	return nil
}

func cleanupPendingError(program, stateDir, serial, detail string) error {
	if program == "" {
		program = "device-slot"
	}
	cleanupPath := store.CleanupPendingFile(stateDir, serial)
	auditPath := store.AuditLogPath(stateDir)
	details := map[string]any{
		"serial": serial,
		"detail": detail,
	}
	hint := fmt.Sprintf("inspect %s and %s, verify device cleanup, then run `%s unpark %s`", cleanupPath, auditPath, program, serial)
	if stateDir != "" {
		details["cleanup_pending_path"] = cleanupPath
		details["audit_log_path"] = auditPath
	} else {
		hint = fmt.Sprintf("inspect <stateDir>/cleanup_pending/%s.json and <stateDir>/audit.jsonl, then run `%s unpark %s`", serial, program, serial)
	}
	return envelope.New(
		envelope.CodeCleanupPending,
		"slot %s is parked as cleanup_pending (%s)",
		serial, detail,
	).WithHint(hint).
		WithDetails(details).
		WithNextAction(program + " unpark " + serial)
}

func dirExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}
