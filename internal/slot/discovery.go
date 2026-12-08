package slot

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/store"
)

type discoveryScope struct {
	Platform          Platform
	Kind              string
	Role              string
	Serial            string
	DeviceSet         string
	ExplicitDeviceSet string
}

type liveStatus struct {
	Present     bool
	Online      bool
	ADBState    string
	DeviceState string
	Absent      AbsentReason
	DeviceSet   string
	UDID        string
}

type poolSnapshot struct {
	Slots      []SlotSpec
	Source     string
	ADBPort    string
	Live       map[string]liveStatus
	OnlineAll  int
	Warnings   []string
	DefaultSet string
}

func specsFromConfig(cfg []store.SlotConfig, legacy bool, defaultSet, home, cwd string) ([]SlotSpec, error) {
	out := make([]SlotSpec, 0, len(cfg))
	for _, c := range cfg {
		plat := Platform(c.Platform)
		if plat == "" {
			plat = PlatformAndroid
		}
		if legacy && plat != PlatformAndroid {
			continue
		}
		ds := c.DeviceSet
		if plat == PlatformIOS && c.Kind == string(KindSimulator) {
			if ds != "" {
				var err error
				ds, err = ios.NormalizePath(ds, home, cwd, "config.device_set")
				if err != nil {
					return nil, err
				}
			} else {
				ds = defaultSet
			}
		}
		tr := TransportKind(c.Transport)
		if tr == "" {
			tr = TransportLocal
		}
		out = append(out, SlotSpec{
			Platform:    plat,
			Serial:      c.Serial,
			Role:        c.Role,
			Kind:        c.Kind,
			AVD:         c.AVD,
			DeviceSet:   ds,
			UDID:        c.UDID,
			Label:       c.Label,
			OfflineHint: c.OfflineHint,
			Backend:     c.Backend,
			Transport:   tr,
		})
	}
	return out, nil
}

func scopedLocalConfigSpecs(cfgSpecs []SlotSpec, scope discoveryScope) []SlotSpec {
	out := make([]SlotSpec, 0, len(cfgSpecs))
	for _, sp := range cfgSpecs {
		if sp.Transport == TransportRemote {
			continue
		}
		if scope.Platform != "" && sp.Platform != scope.Platform {
			continue
		}
		if scope.Serial != "" && sp.Serial != scope.Serial {
			continue
		}
		if scope.Kind != "" && sp.Kind != scope.Kind {
			continue
		}
		if scope.Role != "" && sp.Role != scope.Role {
			continue
		}
		if scope.ExplicitDeviceSet != "" {
			if sp.Platform != PlatformIOS || sp.Kind != string(KindSimulator) || sp.DeviceSet != scope.ExplicitDeviceSet {
				continue
			}
		}
		out = append(out, sp)
	}
	return out
}

func distinctSimulatorSets(specs []SlotSpec) []string {
	seen := map[string]bool{}
	var sets []string
	for _, sp := range specs {
		if sp.Platform == PlatformIOS && sp.Kind == string(KindSimulator) && !seen[sp.DeviceSet] {
			seen[sp.DeviceSet] = true
			sets = append(sets, sp.DeviceSet)
		}
	}
	sort.Strings(sets)
	return sets
}

func (m *Manager) discoverPool(ctx context.Context, env RuntimeEnv, cfgRaw []store.SlotConfig, hasCfg bool, scope discoveryScope) (poolSnapshot, error) {
	snap := poolSnapshot{
		Live: map[string]liveStatus{},
	}

	// Validate adb port early whenever Android might be queried so bad port
	// configuration always fails loudly with invalid_input.
	needAndroid := true
	needIOSSim := !env.Legacy
	needIOSPhys := !env.Legacy

	if !env.Legacy && scope.DeviceSet != "" {
		normSet, err := ios.NormalizePath(scope.DeviceSet, env.Home, env.Cwd, "--device-set")
		if err != nil {
			return poolSnapshot{}, err
		}
		scope.ExplicitDeviceSet = normSet
		if scope.Platform == "" {
			scope.Platform = PlatformIOS
		}
		if scope.Kind == "" {
			scope.Kind = string(KindSimulator)
		}
	}

	if !env.Legacy {
		if scope.Platform == PlatformAndroid || scope.Kind == string(KindEmulator) || scope.Role == string(RoleFold) {
			needIOSSim = false
			needIOSPhys = false
		}
		if scope.Platform == PlatformIOS || scope.Kind == string(KindSimulator) {
			needAndroid = false
		}
		if scope.Kind == string(KindSimulator) {
			needIOSPhys = false
		}
		if scope.Kind == string(KindPhysical) {
			needIOSSim = false
		}
	}

	var defaultSet string
	if needIOSSim || (!env.Legacy && hasCfg) {
		var err error
		defaultSet, err = ios.ResolveDeviceSet(scope.DeviceSet, env.Getenv, env.Home, env.Cwd)
		if err != nil {
			return poolSnapshot{}, err
		}
		snap.DefaultSet = defaultSet
	}

	var cfgSpecs []SlotSpec
	var scopedCfgSpecs []SlotSpec
	if hasCfg {
		var err error
		cfgSpecs, err = specsFromConfig(cfgRaw, env.Legacy, defaultSet, env.Home, env.Cwd)
		if err != nil {
			return poolSnapshot{}, err
		}
		scopedCfgSpecs = scopedLocalConfigSpecs(cfgSpecs, scope)
		// Narrow discovery strictly to the local backends referenced by
		// scoped, eligible config slots.
		needAndroid = false
		needIOSSim = false
		needIOSPhys = false
		for _, sp := range scopedCfgSpecs {
			switch {
			case sp.Platform == PlatformAndroid:
				needAndroid = true
			case sp.Platform == PlatformIOS && sp.Kind == string(KindSimulator):
				needIOSSim = true
			case sp.Platform == PlatformIOS:
				needIOSPhys = true
			}
		}
	}

	var (
		adbPort    string
		adbPath    string
		adbDevices map[string]adb.DeviceInfo
		adbErr     error
		adbFound   bool
		androidOK  bool
	)
	explicitBadADBPath := false
	if needAndroid {
		var portErr error
		adbPort, portErr = adb.Port(env.Legacy, env.Getenv)
		if portErr != nil {
			return poolSnapshot{}, portErr
		}
		snap.ADBPort = adbPort
		if m.ADB == nil {
			adbErr = envelope.New(envelope.CodeAdbUnavailable, "adb client is not configured").WithRetryable(false)
		} else {
			adbPath, adbErr = m.ADB.FindBinary(env.Getenv, env.Home)
			if adbErr != nil && env.Getenv != nil && strings.TrimSpace(env.Getenv("ADB_PATH")) != "" {
				explicitBadADBPath = true
			}
			if adbErr == nil {
				adbFound = true
				adbDevices, adbErr = m.ADB.Devices(ctx, adbPath, adbPort)
			}
		}
		androidOK = adbErr == nil
	} else {
		// Preserve port string for error messages if needed.
		if p, err := adb.Port(env.Legacy, env.Getenv); err == nil {
			snap.ADBPort = p
		}
	}

	var (
		xcrunPath string
		xcrunErr  error
		simsBySet = map[string]map[string]ios.SimulatorInfo{}
		simErr    error
		iosSimOK  bool
		physDevs  map[string]ios.PhysicalDeviceInfo
		physErr   error
		iosPhysOK bool
	)
	needIOS := needIOSSim || needIOSPhys
	if needIOS {
		if m.IOS == nil {
			xcrunErr = ios.ErrXcrunNotFound
		} else {
			xcrunPath, xcrunErr = m.IOS.FindXcrun(env.Getenv)
		}
		if xcrunErr == nil {
			if needIOSSim {
				var sets []string
				if hasCfg {
					sets = distinctSimulatorSets(scopedCfgSpecs)
				} else {
					sets = []string{defaultSet}
				}
				for _, ds := range sets {
					list, err := m.IOS.ListSimulators(ctx, xcrunPath, ds)
					if err != nil {
						simErr = err
						break
					}
					simsBySet[ds] = list
				}
				iosSimOK = simErr == nil
			}
			if needIOSPhys {
				physDevs, physErr = m.IOS.ListPhysicalDevices(ctx, xcrunPath)
				iosPhysOK = physErr == nil
			}
		}
	}

	iosAnyOK := iosSimOK || iosPhysOK
	iosErr := firstIOSError(xcrunErr, simErr, physErr)

	// Decide whether discovery failed loudly or degraded cleanly across platforms.
	if env.Legacy {
		if !androidOK {
			return poolSnapshot{}, adbErr
		}
	} else if hasCfg {
		if needAndroid && !androidOK {
			return poolSnapshot{}, adbErr
		}
		if needIOSSim && !iosSimOK {
			return poolSnapshot{}, firstIOSError(xcrunErr, simErr, nil)
		}
		if needIOSPhys && !iosPhysOK {
			return poolSnapshot{}, firstIOSError(xcrunErr, nil, physErr)
		}
	} else {
		switch {
		case explicitBadADBPath:
			return poolSnapshot{}, adbErr
		case adbFound && !androidOK:
			return poolSnapshot{}, adbErr
		case needAndroid && !needIOS:
			if !androidOK {
				return poolSnapshot{}, adbErr
			}
		case !needAndroid && needIOS:
			if xcrunErr != nil {
				return poolSnapshot{}, iosErr
			}
			if needIOSSim && !needIOSPhys && !iosSimOK {
				return poolSnapshot{}, simErr
			}
			if needIOSPhys && !needIOSSim && !iosPhysOK {
				return poolSnapshot{}, physErr
			}
			if !iosAnyOK {
				return poolSnapshot{}, iosErr
			}
			if needIOSSim && !iosSimOK {
				snap.Warnings = append(snap.Warnings, "iOS simulator discovery unavailable: "+simErr.Error())
			}
			if needIOSPhys && !iosPhysOK {
				snap.Warnings = append(snap.Warnings, "iOS physical device discovery unavailable: "+physErr.Error())
			}
		case needAndroid && needIOS:
			if !androidOK && !iosAnyOK {
				if adbErr != nil {
					return poolSnapshot{}, adbErr
				}
				return poolSnapshot{}, iosErr
			}
			if androidOK && xcrunErr == nil {
				if needIOSSim && !iosSimOK {
					snap.Warnings = append(snap.Warnings, "iOS simulator discovery unavailable: "+simErr.Error())
				}
				if needIOSPhys && !iosPhysOK {
					snap.Warnings = append(snap.Warnings, "iOS physical device discovery unavailable: "+physErr.Error())
				}
			}
		}
	}

	// Build unified live status map and slot list.
	if androidOK {
		for serial, dev := range adbDevices {
			online := dev.State == "device"
			var abs AbsentReason
			if !online {
				if dev.State == "unauthorized" {
					abs = AbsentUnauthorized
				} else {
					abs = AbsentOffline
				}
			}
			snap.Live[serial] = liveStatus{
				Present:     true,
				Online:      online,
				ADBState:    dev.State,
				DeviceState: dev.State,
				Absent:      abs,
			}
			if online {
				snap.OnlineAll++
			}
		}
	}

	if hasCfg {
		snap.Source = "config"
		snap.Slots = cfgSpecs
		for i := range snap.Slots {
			sp := &snap.Slots[i]
			switch {
			case sp.Platform == PlatformIOS && sp.Kind == string(KindSimulator):
				if setDevs, ok := simsBySet[sp.DeviceSet]; ok {
					if sim, found := setDevs[sp.Serial]; found {
						online, devState, abs := ios.SimulatorOnlineState(sim)
						if sp.DeviceSet == "" && sim.DeviceSet != "" {
							sp.DeviceSet = sim.DeviceSet
						}
						snap.Live[sp.Serial] = liveStatus{
							Present:     true,
							Online:      online,
							DeviceState: devState,
							Absent:      AbsentReason(abs),
							DeviceSet:   sp.DeviceSet,
							UDID:        sim.UDID,
						}
						if online {
							snap.OnlineAll++
						}
					}
				}
			case sp.Platform == PlatformIOS && sp.Kind == string(KindPhysical):
				if dev, found := physDevs[sp.Serial]; found {
					online, devState, abs := ios.PhysicalOnlineState(dev)
					if sp.UDID == "" && dev.UDID != "" {
						sp.UDID = dev.UDID
					}
					snap.Live[sp.Serial] = liveStatus{
						Present:     true,
						Online:      online,
						DeviceState: devState,
						Absent:      AbsentReason(abs),
						UDID:        sp.UDID,
					}
					if online {
						snap.OnlineAll++
					}
				}
			}
		}
		return snap, nil
	}

	// Autodiscovery mode.
	snap.Source = "autodiscovery"
	seen := map[string]bool{}
	var discovered []SlotSpec

	if androidOK {
		androidSlots := adb.DiscoverSlots(adbDevices, func(serial string) string {
			return m.ADB.QueryEmulatorAVD(ctx, adbPath, adbPort, serial)
		})
		for _, a := range androidSlots {
			seen[a.Serial] = true
			discovered = append(discovered, SlotSpec{
				Platform:  PlatformAndroid,
				Serial:    a.Serial,
				Role:      a.Role,
				Kind:      a.Kind,
				AVD:       a.AVD,
				Label:     a.Label,
				Backend:   a.Backend,
				Transport: TransportLocal,
			})
		}
	}

	if iosSimOK {
		if setDevs, ok := simsBySet[defaultSet]; ok {
			var simSpecs []SlotSpec
			for _, sim := range setDevs {
				// Skip uninstalled/unavailable runtimes in autodiscovery.
				if !sim.Available {
					continue
				}
				if seen[sim.UDID] {
					continue
				}
				online, devState, abs := ios.SimulatorOnlineState(sim)
				snap.Live[sim.UDID] = liveStatus{
					Present:     true,
					Online:      online,
					DeviceState: devState,
					Absent:      AbsentReason(abs),
					DeviceSet:   sim.DeviceSet,
					UDID:        sim.UDID,
				}
				if online {
					snap.OnlineAll++
				}
				seen[sim.UDID] = true
				simSpecs = append(simSpecs, SlotSpec{
					Platform:  PlatformIOS,
					Serial:    sim.UDID,
					Role:      ios.SimulatorRole(sim),
					Kind:      string(KindSimulator),
					DeviceSet: sim.DeviceSet,
					UDID:      sim.UDID,
					Label:     sim.Name,
					Backend:   ios.BackendFor(string(KindSimulator), sim.UDID),
					Transport: TransportLocal,
				})
			}
			sortSlotSpecs(simSpecs)
			discovered = append(discovered, simSpecs...)
		}
	}

	if iosPhysOK {
		var physSpecs []SlotSpec
		for _, dev := range physDevs {
			if seen[dev.Identifier] {
				continue
			}
			online, devState, abs := ios.PhysicalOnlineState(dev)
			snap.Live[dev.Identifier] = liveStatus{
				Present:     true,
				Online:      online,
				DeviceState: devState,
				Absent:      AbsentReason(abs),
				UDID:        dev.UDID,
			}
			if online {
				snap.OnlineAll++
			}
			seen[dev.Identifier] = true
			physSpecs = append(physSpecs, SlotSpec{
				Platform:  PlatformIOS,
				Serial:    dev.Identifier,
				Role:      string(RolePhysical),
				Kind:      string(KindPhysical),
				UDID:      dev.UDID,
				Label:     ios.PhysicalLabel(dev),
				Backend:   ios.BackendFor(string(KindPhysical), dev.Identifier),
				Transport: TransportLocal,
			})
		}
		sortSlotSpecs(physSpecs)
		discovered = append(discovered, physSpecs...)
	}

	snap.Slots = discovered
	return snap, nil
}

func firstIOSError(xcrunErr, simErr, physErr error) error {
	if xcrunErr != nil {
		if errors.Is(xcrunErr, ios.ErrXcrunNotFound) {
			return envelope.New(envelope.CodeInternal, "xcrun binary not found on PATH; local iOS discovery requires Xcode command-line tools").
				WithRetryable(false).
				WithHint("install Xcode / command-line tools or put xcrun on PATH")
		}
		return xcrunErr
	}
	if simErr != nil {
		return simErr
	}
	return physErr
}

func sortSlotSpecs(specs []SlotSpec) {
	sort.Slice(specs, func(i, j int) bool {
		return unifiedSlotLess(specs[i], specs[j])
	})
}

func unifiedSlotLess(a, b SlotSpec) bool {
	pa, pb := platformRank(a.Platform), platformRank(b.Platform)
	if pa != pb {
		return pa < pb
	}
	ka, kb := unifiedKindRank(a.Kind), unifiedKindRank(b.Kind)
	if ka != kb {
		return ka < kb
	}
	ra, rb := unifiedRoleRank(a.Role), unifiedRoleRank(b.Role)
	if ra != rb {
		return ra < rb
	}
	na, okA := emuPortNum(a.Serial)
	nb, okB := emuPortNum(b.Serial)
	if okA != okB {
		return okA
	}
	if okA && na != nb {
		return na < nb
	}
	return a.Serial < b.Serial
}

func platformRank(p Platform) int {
	if p == PlatformIOS {
		return 1
	}
	return 0
}

func unifiedKindRank(k string) int {
	switch k {
	case string(KindEmulator), string(KindSimulator):
		return 0
	default:
		return 1
	}
}

func unifiedRoleRank(r string) int {
	switch r {
	case string(RolePhone), string(RolePhysical):
		return 0
	case string(RoleFold), string(RoleTablet):
		return 1
	default:
		return 2
	}
}

func emuPortNum(serial string) (int, bool) {
	suffix, ok := strings.CutPrefix(serial, "emulator-")
	if !ok || suffix == "" {
		return 0, false
	}
	n, err := strconv.Atoi(suffix)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

//go:noinline
func isRemoteTransport(t string) bool {
	tr := strings.TrimSpace(t)
	return tr != "" && tr != string(TransportLocal)
}

func remoteUnsupportedError(program, requestedTransport string, plat Platform, slotID string) error {
	if plat == PlatformIOS {
		details := map[string]any{
			"platform":  string(PlatformIOS),
			"transport": requestedTransport,
		}
		if slotID != "" {
			details["slot"] = slotID
		}
		return envelope.New(
			envelope.CodeCapabilityUnsupported,
			"remote lease for iOS slot is not supported (transport=%q); iOS slots only support local leases on the host that owns the device",
			requestedTransport,
		).WithHint("run device-slot locally on the Mac that owns the iOS simulator or device").
			WithNextAction(program + " ls --platform ios").
			WithDetails(details)
	}
	details := map[string]any{
		"transport": requestedTransport,
	}
	if plat != "" {
		details["platform"] = string(plat)
	}
	if slotID != "" {
		details["slot"] = slotID
	}
	return envelope.New(
		envelope.CodeCapabilityUnsupported,
		"remote lease transport %q is not supported; only local transport is available",
		requestedTransport,
	).WithHint("use a local device slot or click-to-lend (`borrow`)").
		WithNextAction(program + " ls").
		WithDetails(details)
}

// LeaseExports builds the explicit environment variable map for a granted
// local lease. Both `lease --export-env` and `exec` read from this single
// source of truth so exported identifiers never drift and never use `booted`.
func LeaseExports(platform Platform, kind, serial, deviceSet, udid, leaseID string) map[string]string {
	if platform == PlatformIOS {
		if kind == string(KindSimulator) {
			exp := map[string]string{
				"SIMULATOR_UDID":    serial,
				"DEVICE_SLOT_LEASE": leaseID,
			}
			if deviceSet != "" {
				exp["SIMULATOR_DEVICE_SET"] = deviceSet
			}
			return exp
		}
		exp := map[string]string{
			"IOS_DEVICE_ID":     serial,
			"DEVICE_SLOT_LEASE": leaseID,
		}
		if udid != "" {
			exp["IOS_DEVICE_UDID"] = udid
		}
		return exp
	}
	return map[string]string{
		"ANDROID_SERIAL": serial,
		"ADB_SLOT_LEASE": leaseID,
	}
}

func offlineHintFor(program string, platFilter Platform, candidates []SlotSpec, live map[string]liveStatus, onlineTotal int) string {
	if len(candidates) == 0 {
		if onlineTotal > 0 {
			return fmt.Sprintf(
				"No slot matches the requested filter (%d other device(s) online). Run '%s ls' to inspect available platforms/roles/serials or configure slots in config.json.",
				onlineTotal, program,
			)
		}
		if platFilter == PlatformIOS {
			return "No iOS simulators or physical devices found. Boot a simulator explicitly with 'xcrun simctl --set <dir> boot <udid>' or connect and pair an iOS device."
		}
		return "No Android or iOS devices found. Start an emulator/simulator, connect a USB device, or configure slots in config.json."
	}
	hints := make([]string, 0, len(candidates))
	for _, spec := range candidates {
		switch {
		case spec.OfflineHint != "":
			hints = append(hints, spec.Serial+": "+spec.OfflineHint)
		case spec.Platform == PlatformIOS && spec.Kind == string(KindSimulator):
			if spec.DeviceSet != "" {
				hints = append(hints, fmt.Sprintf("%s: boot simulator explicitly with 'xcrun simctl --set %s boot %s'", spec.Serial, sanitize.ShellWord(spec.DeviceSet), sanitize.ShellWord(spec.Serial)))
			} else {
				hints = append(hints, fmt.Sprintf("%s: boot simulator explicitly with 'xcrun simctl boot %s'", spec.Serial, sanitize.ShellWord(spec.Serial)))
			}
		case spec.Platform == PlatformIOS:
			st := live[spec.Serial]
			switch st.Absent {
			case AbsentUnpaired:
				hints = append(hints, spec.Serial+": pair and trust this Mac on the iOS device, then verify with 'xcrun devicectl list devices'")
			case AbsentUnauthorized:
				hints = append(hints, spec.Serial+": enable Developer Mode on the iOS device, then verify with 'xcrun devicectl list devices'")
			default:
				hints = append(hints, spec.Serial+": connect and unlock the iOS device, then verify with 'xcrun devicectl list devices'")
			}
		case spec.AVD != "":
			hints = append(hints, fmt.Sprintf("%s: start AVD @%s (e.g. emulator @%s -no-window)", spec.Serial, spec.AVD, spec.AVD))
		case spec.Kind == string(KindEmulator):
			hints = append(hints, spec.Serial+": start an Android emulator and verify it shows as 'device' in 'adb devices'")
		default:
			hints = append(hints, spec.Serial+": connect the device over USB/ADB with USB debugging enabled")
		}
	}
	return strings.Join(hints, "; ")
}
