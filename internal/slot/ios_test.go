package slot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/store"
)

type fakeIOS struct {
	mu          sync.Mutex
	findErr     error
	simsBySet   map[string]map[string]ios.SimulatorInfo
	simErr      error
	simErrBySet map[string]error
	phys        map[string]ios.PhysicalDeviceInfo
	physErr     error
	simCalls    []string
	physCalls   int
	findCalls   int
}

func (f *fakeIOS) FindXcrun(func(string) string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.findCalls++
	if f.findErr != nil {
		return "", f.findErr
	}
	return "/fake/xcrun", nil
}

func (f *fakeIOS) ListSimulators(_ context.Context, _, deviceSet string) (map[string]ios.SimulatorInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.simCalls = append(f.simCalls, deviceSet)
	if f.simErrBySet != nil {
		if err := f.simErrBySet[deviceSet]; err != nil {
			return nil, err
		}
	}
	if f.simErr != nil {
		return nil, f.simErr
	}
	src := f.simsBySet[deviceSet]
	if src == nil {
		src = f.simsBySet["*"]
	}
	out := make(map[string]ios.SimulatorInfo, len(src))
	for k, v := range src {
		if v.DeviceSet == "" {
			v.DeviceSet = deviceSet
		}
		out[k] = v
	}
	return out, nil
}

func (f *fakeIOS) ListPhysicalDevices(_ context.Context, _ string) (map[string]ios.PhysicalDeviceInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.physCalls++
	if f.physErr != nil {
		return nil, f.physErr
	}
	out := make(map[string]ios.PhysicalDeviceInfo, len(f.phys))
	for k, v := range f.phys {
		out[k] = v
	}
	return out, nil
}

type missingADB struct{}

func (missingADB) FindBinary(func(string) string, string) (string, error) {
	return "", envelope.New(envelope.CodeAdbUnavailable, "adb missing")
}
func (missingADB) Devices(context.Context, string, string) (map[string]adb.DeviceInfo, error) {
	return nil, envelope.New(envelope.CodeAdbUnavailable, "adb missing")
}
func (missingADB) QueryEmulatorAVD(context.Context, string, string, string) string { return "" }

func TestIOSSimulatorAndPhysicalLifecycleWithoutADB(t *testing.T) {
	stateDir := t.TempDir()
	home := t.TempDir()
	simSet := filepath.Join(t.TempDir(), "custom-sim-set")
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	simBooted := "589C0CBE-9DBE-4537-8961-C899FAAAF66C"
	simShutdown := "7535918F-455F-4792-B342-23A97286BC35"
	physOnline := "F1C710A1-81F7-4BAA-8F11-102030405060"
	physHWUDID := "00008140-0011223344556677"
	physUnpaired := "E9A1B2C3-1111-2222-3333-444455556666"

	fIOS := &fakeIOS{
		simsBySet: map[string]map[string]ios.SimulatorInfo{
			simSet: {
				simBooted: {
					UDID:       simBooted,
					Name:       "iPhone 17 Pro",
					State:      "Booted",
					Available:  true,
					DeviceType: "com.apple.CoreSimulator.SimDeviceType.iPhone-17-Pro",
					DeviceSet:  simSet,
				},
				simShutdown: {
					UDID:       simShutdown,
					Name:       "iPad Pro 11-inch",
					State:      "Shutdown",
					Available:  true,
					DeviceType: "com.apple.CoreSimulator.SimDeviceType.iPad-Pro-11-inch",
					DeviceSet:  simSet,
				},
			},
		},
		phys: map[string]ios.PhysicalDeviceInfo{
			physOnline: {
				Identifier:    physOnline,
				UDID:          physHWUDID,
				Name:          "Lab iPhone",
				MarketingName: "Example iPhone",
				Platform:      "iOS",
				PairingState:  "paired",
				TunnelState:   "connected",
				TransportType: "wired",
				DeveloperMode: "enabled",
			},
			physUnpaired: {
				Identifier:   physUnpaired,
				Name:         "Unpaired iPhone",
				Platform:     "iOS",
				PairingState: "unpaired",
				TunnelState:  "unavailable",
			},
		},
	}

	// Verify pure-iOS host works even with no adb binary installed!
	curTime := now
	getNow := func() time.Time { return curTime }
	newMgr := func() *Manager {
		return &Manager{
			ADB:  missingADB{},
			IOS:  fIOS,
			Proc: &fakeProc{alive: map[int]bool{}},
			Now:  getNow,
		}
	}
	mgr := newMgr()
	env := RuntimeEnv{
		Program:  "device-slot",
		StateDir: stateDir,
		Home:     home,
		Getenv: func(k string) string {
			if k == "DEVICE_SLOT_SIMULATOR_SET" {
				return simSet
			}
			return ""
		},
	}

	// 1. Read-only `ls` discovers simulators (from DEVICE_SLOT_SIMULATOR_SET) and physical
	// devices without creating stateDir files; explicit ListOptions.DeviceSet narrows strictly
	// to simulators in that set.
	lsRes, err := mgr.List(context.Background(), env, ListOptions{})
	if err != nil {
		t.Fatalf("List failed without adb: %v", err)
	}
	if entries, err := os.ReadDir(stateDir); err != nil || len(entries) != 0 {
		t.Fatalf("read-only List mutated stateDir: entries=%v err=%v", entries, err)
	}
	if lsRes.Total != 4 {
		t.Fatalf("total = %d, want 4 (%+v)", lsRes.Total, lsRes.RawItems)
	}
	lsSimOnly, err := mgr.List(context.Background(), env, ListOptions{DeviceSet: simSet})
	if err != nil || lsSimOnly.Total != 2 {
		t.Fatalf("explicit DeviceSet List = (total=%d, err=%v), want 2 simulators only", lsSimOnly.Total, err)
	}
	byID := map[string]SlotItem{}
	for _, it := range lsRes.RawItems {
		byID[it.ID] = it
	}
	if byID[simBooted].State != string(StateFree) || byID[simBooted].Backend != "sim:"+simBooted || byID[simBooted].DeviceSet != simSet {
		t.Fatalf("booted sim item = %+v", byID[simBooted])
	}
	if byID[simShutdown].State != string(StateAbsent) || byID[simShutdown].Absent != AbsentShutdown || byID[simShutdown].Role != string(RoleTablet) {
		t.Fatalf("shutdown ipad item = %+v", byID[simShutdown])
	}
	if byID[physOnline].State != string(StateFree) || byID[physOnline].Backend != "devicectl:"+physOnline || byID[physOnline].UDID != physHWUDID {
		t.Fatalf("online phys item = %+v", byID[physOnline])
	}
	if byID[physUnpaired].State != string(StateAbsent) || byID[physUnpaired].Absent != AbsentUnpaired {
		t.Fatalf("unpaired phys item = %+v", byID[physUnpaired])
	}

	// 2. Lease simulator: exports explicit SIMULATOR_UDID, SIMULATOR_DEVICE_SET, DEVICE_SLOT_LEASE.
	simLease, err := mgr.Acquire(context.Background(), env, AcquireOptions{
		Kind:      string(KindSimulator),
		DeviceSet: simSet,
		Owner:     "sim-worker",
		TTL:       10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("Acquire simulator: %v", err)
	}
	if simLease.Serial != simBooted || simLease.Platform != string(PlatformIOS) || simLease.Kind != string(KindSimulator) || simLease.Fence != 1 {
		t.Fatalf("sim lease = %+v", simLease)
	}
	if simLease.Exports["SIMULATOR_UDID"] != simBooted || simLease.Exports["SIMULATOR_DEVICE_SET"] != simSet || simLease.Exports["DEVICE_SLOT_LEASE"] != simLease.LeaseID {
		t.Fatalf("sim exports = %+v", simLease.Exports)
	}
	if _, hasBooted := simLease.Exports["booted"]; hasBooted || strings.EqualFold(simLease.Exports["SIMULATOR_UDID"], "booted") {
		t.Fatalf("sim exports must never rely on booted selector: %+v", simLease.Exports)
	}

	// 3. Shutdown tablet simulator refuses with slot_offline and an explicit --set + UDID boot hint.
	_, err = mgr.Acquire(context.Background(), env, AcquireOptions{
		Platform:  PlatformIOS,
		Role:      string(RoleTablet),
		DeviceSet: simSet,
		Owner:     "tablet-worker",
	})
	if err == nil || envelope.As(err).Code != envelope.CodeSlotOffline {
		t.Fatalf("shutdown simulator lease got %v, want slot_offline", err)
	}
	if hint := envelope.As(err).Hint; !strings.Contains(hint, "--set") || !strings.Contains(hint, simShutdown) || strings.Contains(hint, "boot booted") {
		t.Fatalf("shutdown simulator hint must name explicit --set and UDID: %q", hint)
	}

	// 4. Lease physical iOS device: exports explicit IOS_DEVICE_ID, IOS_DEVICE_UDID, DEVICE_SLOT_LEASE.
	physLease, err := mgr.Acquire(context.Background(), env, AcquireOptions{
		Platform: PlatformIOS,
		Kind:     string(KindPhysical),
		Owner:    "phys-worker",
		TTL:      15 * time.Minute,
	})
	if err != nil {
		t.Fatalf("Acquire physical iOS: %v", err)
	}
	if physLease.Serial != physOnline || physLease.Platform != string(PlatformIOS) || physLease.Kind != string(KindPhysical) || physLease.Fence != 1 {
		t.Fatalf("phys lease = %+v", physLease)
	}
	if physLease.Exports["IOS_DEVICE_ID"] != physOnline || physLease.Exports["IOS_DEVICE_UDID"] != physHWUDID || physLease.Exports["DEVICE_SLOT_LEASE"] != physLease.LeaseID {
		t.Fatalf("phys exports = %+v", physLease.Exports)
	}

	// 5. Renew both leases without bumping fence and prove durable TTL extension
	// past original expiry via a fresh Manager instance.
	rnSim, err := mgr.Renew(context.Background(), env, RenewOptions{
		Serial:  simBooted,
		Owner:   "sim-worker",
		LeaseID: simLease.LeaseID,
		Fence:   simLease.Fence,
		TTL:     25 * time.Minute,
	})
	if err != nil || rnSim.Fence != 1 || rnSim.Platform != string(PlatformIOS) || rnSim.ExpiresAt == simLease.ExpiresAt {
		t.Fatalf("renew sim = (%+v, %v), orig expires=%s", rnSim, err, simLease.ExpiresAt)
	}
	rnPhys, err := mgr.Renew(context.Background(), env, RenewOptions{
		Serial:  physOnline,
		Owner:   "phys-worker",
		LeaseID: physLease.LeaseID,
		Fence:   physLease.Fence,
		TTL:     25 * time.Minute,
	})
	if err != nil || rnPhys.Fence != 1 || rnPhys.Platform != string(PlatformIOS) || rnPhys.ExpiresAt == physLease.ExpiresAt {
		t.Fatalf("renew phys = (%+v, %v), orig expires=%s", rnPhys, err, physLease.ExpiresAt)
	}

	// Advance past original 10m / 15m TTLs (to +18m) and verify a fresh Manager
	// still observes both renewed leases alive with the same lease IDs and fence 1.
	curTime = now.Add(18 * time.Minute)
	afterRenewLS, err := newMgr().List(context.Background(), env, ListOptions{})
	if err != nil {
		t.Fatalf("List after renew clock advance: %v", err)
	}
	afterByID := map[string]SlotItem{}
	for _, it := range afterRenewLS.RawItems {
		afterByID[it.ID] = it
	}
	if afterByID[simBooted].State != string(StateLeased) || afterByID[simBooted].LeaseID == nil || *afterByID[simBooted].LeaseID != simLease.LeaseID || afterByID[simBooted].ExpiresAt == nil || *afterByID[simBooted].ExpiresAt != rnSim.ExpiresAt {
		t.Fatalf("sim lease did not durably extend TTL: %+v (want expires=%s)", afterByID[simBooted], rnSim.ExpiresAt)
	}
	if afterByID[physOnline].State != string(StateLeased) || afterByID[physOnline].LeaseID == nil || *afterByID[physOnline].LeaseID != physLease.LeaseID || afterByID[physOnline].ExpiresAt == nil || *afterByID[physOnline].ExpiresAt != rnPhys.ExpiresAt {
		t.Fatalf("phys lease did not durably extend TTL: %+v (want expires=%s)", afterByID[physOnline], rnPhys.ExpiresAt)
	}

	// 6. Generation-named takeover on iOS simulator advances fence to 2.
	tk, err := mgr.Takeover(context.Background(), env, TakeoverOptions{
		Platform:     PlatformIOS,
		Serial:       simBooted,
		DeviceSet:    simSet,
		ReplaceLease: simLease.LeaseID,
		ReplaceFence: simLease.Fence,
		Owner:        "sim-worker",
		TTL:          5 * time.Minute,
	})
	if err != nil || tk.Fence != 2 || tk.Exports["SIMULATOR_UDID"] != simBooted || tk.Exports["SIMULATOR_DEVICE_SET"] != simSet {
		t.Fatalf("takeover sim = (%+v, %v)", tk, err)
	}

	// 7. Release both leases (generation-scoped for takeover winner) and confirm idempotent second release.
	relSim, err := mgr.Release(context.Background(), env, ReleaseOptions{
		Serial:    simBooted,
		DeviceSet: simSet,
		Owner:     "sim-worker",
		LeaseID:   tk.LeaseID,
		Fence:     tk.Fence,
	})
	if err != nil || !relSim.Released || relSim.Fence != 2 {
		t.Fatalf("release sim = (%+v, %v)", relSim, err)
	}
	relSimAgain, err := mgr.Release(context.Background(), env, ReleaseOptions{
		Serial:    simBooted,
		DeviceSet: simSet,
		Owner:     "sim-worker",
	})
	if err != nil || relSimAgain.Released || relSimAgain.Changed {
		t.Fatalf("idempotent second release sim = (%+v, %v)", relSimAgain, err)
	}
	relPhys, err := mgr.Release(context.Background(), env, ReleaseOptions{
		Serial:  physOnline,
		Owner:   "phys-worker",
		LeaseID: physLease.LeaseID,
	})
	if err != nil || !relPhys.Released {
		t.Fatalf("release phys = (%+v, %v)", relPhys, err)
	}

	// Persisted fences survive release.
	if f, err := store.ReadFence(stateDir, simBooted); err != nil || f != 2 {
		t.Fatalf("persisted sim fence = (%d, %v), want 2", f, err)
	}
	if f, err := store.ReadFence(stateDir, physOnline); err != nil || f != 1 {
		t.Fatalf("persisted phys fence = (%d, %v), want 1", f, err)
	}

	// 8. Doctor reports healthy on pure-iOS host and includes ios_remote check.
	doc, err := mgr.DoctorWithOptions(context.Background(), env, DoctorOptions{DeviceSet: simSet})
	if err != nil || !doc.Healthy || doc.XcrunPath != "/fake/xcrun" || doc.SimulatorDeviceSet != simSet {
		t.Fatalf("doctor = (%+v, %v)", doc, err)
	}
	foundIOSRemote := false
	for _, c := range doc.Checks {
		if c.Name == "ios_remote" && c.Status == "ok" && strings.Contains(c.Detail, "capability_unsupported") {
			foundIOSRemote = true
		}
	}
	if !foundIOSRemote {
		t.Fatalf("doctor checks missing ios_remote capability_unsupported entry: %+v", doc.Checks)
	}
}

func TestIOSRemoteRefusedWithCapabilityUnsupported(t *testing.T) {
	stateDir := t.TempDir()
	home := t.TempDir()
	simSet := filepath.Join(t.TempDir(), "set")
	simUDID := "589C0CBE-9DBE-4537-8961-C899FAAAF66C"
	physID := "F1C710A1-81F7-4BAA-8F11-102030405060"

	fIOS := &fakeIOS{
		simsBySet: map[string]map[string]ios.SimulatorInfo{
			simSet: {
				simUDID: {UDID: simUDID, Name: "iPhone 17 Pro", State: "Booted", Available: true, DeviceSet: simSet},
			},
		},
		phys: map[string]ios.PhysicalDeviceInfo{
			physID: {Identifier: physID, Name: "Lab iPhone", Platform: "iOS", PairingState: "paired", TunnelState: "connected"},
		},
	}
	mgr := &Manager{ADB: missingADB{}, IOS: fIOS, Proc: &fakeProc{}}
	env := RuntimeEnv{Program: "device-slot", StateDir: stateDir, Home: home}

	for _, tr := range []string{"remote", "auto", "p2p", "relay"} {
		// By explicit platform
		if _, err := mgr.Acquire(context.Background(), env, AcquireOptions{
			Platform: PlatformIOS, Transport: tr, Owner: "remote-caller",
		}); err == nil || envelope.As(err).Code != envelope.CodeCapabilityUnsupported || envelope.As(err).ExitStatus() != 5 {
			t.Fatalf("Acquire(--platform ios --transport %s) = %v, want capability_unsupported (exit 5)", tr, err)
		}
		// By simulator kind
		if _, err := mgr.Acquire(context.Background(), env, AcquireOptions{
			Kind: string(KindSimulator), Transport: tr, Owner: "remote-caller",
		}); err == nil || envelope.As(err).Code != envelope.CodeCapabilityUnsupported {
			t.Fatalf("Acquire(--simulator --transport %s) = %v, want capability_unsupported", tr, err)
		}
		// By explicit physical iOS serial without --platform ios
		if _, err := mgr.Acquire(context.Background(), env, AcquireOptions{
			Serial: physID, DeviceSet: simSet, Transport: tr, Owner: "remote-caller",
		}); err == nil || envelope.As(err).Code != envelope.CodeCapabilityUnsupported {
			t.Fatalf("Acquire(--slot %s --transport %s) = %v, want capability_unsupported", physID, tr, err)
		}
		// Takeover on iOS with remote transport
		if _, err := mgr.Takeover(context.Background(), env, TakeoverOptions{
			Platform: PlatformIOS, Serial: simUDID, DeviceSet: simSet, Transport: tr, ReplaceLease: "sl-1", ReplaceFence: 1, Owner: "remote-caller",
		}); err == nil || envelope.As(err).Code != envelope.CodeCapabilityUnsupported {
			t.Fatalf("Takeover(ios, transport=%s) = %v, want capability_unsupported", tr, err)
		}
	}

	// Remote iOS slot in config.json also fails closed with capability_unsupported even under default transport.
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	cfgBody := `{"slots":[{"serial":"SIM-REM-1","platform":"ios","kind":"simulator","transport":"remote"}]}`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgEnv := RuntimeEnv{
		Program:  "device-slot",
		StateDir: stateDir,
		Home:     home,
		Getenv: func(k string) string {
			if k == "DEVICE_SLOT_CONFIG" {
				return cfgPath
			}
			return ""
		},
	}
	if _, err := mgr.Acquire(context.Background(), cfgEnv, AcquireOptions{Serial: "SIM-REM-1", Owner: "caller"}); err == nil || envelope.As(err).Code != envelope.CodeCapabilityUnsupported {
		t.Fatalf("config remote iOS slot got %v, want capability_unsupported", err)
	}

	// Refusals must create zero leases and zero persisted fences.
	if entries, err := os.ReadDir(store.LeasesDir(stateDir)); err == nil && len(entries) > 0 {
		t.Fatalf("remote iOS refusals created lease files: %v", entries)
	}
	if n, err := store.CountFences(stateDir); err != nil || n != 0 {
		t.Fatalf("remote iOS refusals created fences: (%d, %v)", n, err)
	}
}

func TestLegacyModeNeverQueriesIOS(t *testing.T) {
	fADB := &fakeADB{
		devices: map[string]adb.DeviceInfo{
			"emulator-5554": {Serial: "emulator-5554", State: "device", Props: map[string]string{"model": "Pixel"}},
		},
	}
	fIOS := &fakeIOS{
		phys: map[string]ios.PhysicalDeviceInfo{
			"IOS-1": {Identifier: "IOS-1", Platform: "iOS", PairingState: "paired", TunnelState: "connected"},
		},
	}
	mgr := &Manager{ADB: fADB, IOS: fIOS, Proc: &fakeProc{}}
	env := RuntimeEnv{Program: "adb-slot", Legacy: true, StateDir: t.TempDir(), Home: t.TempDir()}

	res, err := mgr.List(context.Background(), env, ListOptions{})
	if err != nil {
		t.Fatalf("legacy ls: %v", err)
	}
	if res.Total != 1 || res.RawItems[0].Serial != "emulator-5554" {
		t.Fatalf("legacy ls items = %+v", res.RawItems)
	}
	if fIOS.findCalls != 0 || len(fIOS.simCalls) != 0 || fIOS.physCalls != 0 {
		t.Fatalf("legacy mode must never invoke xcrun: find=%d sim=%d phys=%d", fIOS.findCalls, len(fIOS.simCalls), fIOS.physCalls)
	}
}

func TestConfiguredSimulatorSetScopingDoctorAndRemoteExclusion(t *testing.T) {
	tmp := t.TempDir()
	goodSet := filepath.Join(tmp, "good-set")
	brokenSet := filepath.Join(tmp, "broken-set")
	defaultSet := filepath.Join(tmp, "home", "Library", "Developer", "CoreSimulator", "Devices")
	simGood := "589C0CBE-9DBE-4537-8961-C899FAAAF66C"
	simBroken := "7535918F-455F-4792-B342-23A97286BC35"

	// S1 regression: explicit lease of booted simulator in goodSet must NOT be
	// blocked by another configured simulator in brokenSet.
	cfgPath := filepath.Join(tmp, "sets-config.json")
	cfgJSON := `{"slots":[` +
		`{"serial":"` + simBroken + `","platform":"ios","kind":"simulator","device_set":"` + brokenSet + `"},` +
		`{"serial":"` + simGood + `","platform":"ios","kind":"simulator","device_set":"` + goodSet + `"}` +
		`]}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	fIOS := &fakeIOS{
		simsBySet: map[string]map[string]ios.SimulatorInfo{
			goodSet: {
				simGood: {UDID: simGood, Name: "Good Sim", State: "Booted", Available: true, DeviceSet: goodSet},
			},
		},
		simErrBySet: map[string]error{
			brokenSet:  envelope.New(envelope.CodeInternal, "broken set unreadable"),
			defaultSet: envelope.New(envelope.CodeInternal, "default set should not be queried"),
		},
	}
	mgr := &Manager{ADB: missingADB{}, IOS: fIOS, Proc: &fakeProc{}}
	env := RuntimeEnv{
		Program:  "device-slot",
		StateDir: filepath.Join(tmp, "state1"),
		Home:     filepath.Join(tmp, "home"),
		Getenv: func(k string) string {
			if k == "DEVICE_SLOT_CONFIG" {
				return cfgPath
			}
			return ""
		},
	}
	res, err := mgr.Acquire(context.Background(), env, AcquireOptions{
		Serial: simGood,
		Owner:  "probe",
		DryRun: true,
	})
	if err != nil || res.Serial != simGood || res.DeviceSet != goodSet {
		t.Fatalf("scoped acquire on goodSet failed: (%+v, %v)", res, err)
	}
	if len(fIOS.simCalls) != 1 || fIOS.simCalls[0] != goodSet {
		t.Fatalf("expected only goodSet to be queried, got simCalls=%v", fIOS.simCalls)
	}

	// S2 regression: doctor honors configured simulator sets (not just fallback set).
	// Case A: config points only to goodSet while defaultSet fails -> healthy:true.
	goodOnlyCfg := filepath.Join(tmp, "good-only.json")
	if err := os.WriteFile(goodOnlyCfg, []byte(`{"slots":[{"serial":"`+simGood+`","platform":"ios","kind":"simulator","device_set":"`+goodSet+`"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	envGoodOnly := env
	envGoodOnly.Getenv = func(k string) string {
		if k == "DEVICE_SLOT_CONFIG" {
			return goodOnlyCfg
		}
		return ""
	}
	docGood, err := mgr.DoctorWithOptions(context.Background(), envGoodOnly, DoctorOptions{})
	if err != nil || !docGood.Healthy || docGood.SimulatorDeviceSet != goodSet {
		t.Fatalf("doctor with configured goodSet = (%+v, %v), want healthy:true", docGood, err)
	}

	// Case B: config points to brokenSet while DEVICE_SLOT_SIMULATOR_SET=goodSet -> healthy:false.
	brokenOnlyCfg := filepath.Join(tmp, "broken-only.json")
	if err := os.WriteFile(brokenOnlyCfg, []byte(`{"slots":[{"serial":"`+simBroken+`","platform":"ios","kind":"simulator","device_set":"`+brokenSet+`"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	envBroken := env
	envBroken.Getenv = func(k string) string {
		switch k {
		case "DEVICE_SLOT_CONFIG":
			return brokenOnlyCfg
		case "DEVICE_SLOT_SIMULATOR_SET":
			return goodSet
		}
		return ""
	}
	docBroken, err := mgr.DoctorWithOptions(context.Background(), envBroken, DoctorOptions{})
	if err != nil || docBroken.Healthy {
		t.Fatalf("doctor with configured brokenSet = (%+v, %v), want healthy:false", docBroken, err)
	}

	// S3 regression: unsupported remote iOS entry in config must not prevent
	// leasing an online local Android slot when xcrun is absent.
	mixedCfg := filepath.Join(tmp, "mixed-remote.json")
	if err := os.WriteFile(mixedCfg, []byte(`{"slots":[{"serial":"PIXEL"},{"serial":"SIM-REMOTE","platform":"ios","kind":"simulator","transport":"remote"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fADB := &fakeADB{
		devices: map[string]adb.DeviceInfo{
			"PIXEL": {Serial: "PIXEL", State: "device", Props: map[string]string{"model": "Pixel"}},
		},
	}
	noXcrunIOS := &fakeIOS{findErr: ios.ErrXcrunNotFound}
	mixedMgr := &Manager{ADB: fADB, IOS: noXcrunIOS, Proc: &fakeProc{}}
	mixedEnv := RuntimeEnv{
		Program:  "device-slot",
		StateDir: filepath.Join(tmp, "state-mixed"),
		Home:     filepath.Join(tmp, "home"),
		Getenv: func(k string) string {
			if k == "DEVICE_SLOT_CONFIG" {
				return mixedCfg
			}
			return ""
		},
	}
	androidLease, err := mixedMgr.Acquire(context.Background(), mixedEnv, AcquireOptions{
		Owner:  "worker",
		DryRun: true,
	})
	if err != nil || androidLease.Serial != "PIXEL" {
		t.Fatalf("local Android acquire blocked by remote iOS config entry: (%+v, %v)", androidLease, err)
	}
	if noXcrunIOS.findCalls != 0 {
		t.Fatalf("xcrun should not be queried for remote-only iOS config entry; findCalls=%d", noXcrunIOS.findCalls)
	}
}

func TestLegacyDoctorFiltersIOSLeasesAndConfigOnSharedStateRoot(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "shared-state")
	home := filepath.Join(tmp, "home")
	simSet := filepath.Join(tmp, "sim-set")
	simID := "589C0CBE-9DBE-4537-8961-C899FAAAF66C"
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	sharedCfg := filepath.Join(tmp, "shared-config.json")
	cfgBody := `{"slots":[{"serial":"PIXEL"},{"serial":"` + simID + `","platform":"ios","kind":"simulator","device_set":"` + simSet + `"}]}`
	if err := os.WriteFile(sharedCfg, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	fADB := &fakeADB{
		devices: map[string]adb.DeviceInfo{
			"PIXEL": {Serial: "PIXEL", State: "device"},
		},
	}
	fIOS := &fakeIOS{
		simsBySet: map[string]map[string]ios.SimulatorInfo{
			simSet: {
				simID: {UDID: simID, Name: "iPhone", State: "Booted", Available: true, DeviceSet: simSet},
			},
		},
	}
	mgr := &Manager{ADB: fADB, IOS: fIOS, Proc: &fakeProc{}, Now: func() time.Time { return now }}
	cfgEnv := func(k string) string {
		if k == "DEVICE_SLOT_CONFIG" || k == "ADB_SLOT_CONFIG" {
			return sharedCfg
		}
		return ""
	}

	// Lease the iOS simulator via native device-slot and create an owned socket dir for its lease.
	iosLease, err := mgr.Acquire(context.Background(), RuntimeEnv{
		Program: "device-slot", StateDir: stateDir, Home: home, Getenv: cfgEnv,
	}, AcquireOptions{Serial: simID, Owner: "ios-owner", TTL: 10 * time.Minute})
	if err != nil {
		t.Fatalf("native iOS acquire: %v", err)
	}
	if _, err := store.CreateLeaseSocketDir(stateDir, iosLease.LeaseID); err != nil {
		t.Fatalf("create lease socket dir: %v", err)
	}

	// S4 regression: legacy adb-slot doctor on the same shared state root must
	// count only Android slots/leases while NOT flagging the live iOS lease's
	// socket directory as stale.
	doc, err := mgr.Doctor(context.Background(), RuntimeEnv{
		Program: "adb-slot", Legacy: true, StateDir: stateDir, Home: home, Getenv: cfgEnv,
	})
	if err != nil || !doc.Healthy {
		t.Fatalf("legacy doctor = (%+v, %v)", doc, err)
	}
	if doc.ActiveLeases != 0 {
		t.Fatalf("legacy doctor active_leases = %d, want 0 (iOS lease must not be counted)", doc.ActiveLeases)
	}
	if len(doc.StaleSocketDirs) != 0 {
		t.Fatalf("legacy doctor misreported live iOS socket dir as stale: %v", doc.StaleSocketDirs)
	}
	for _, c := range doc.Checks {
		if c.Name == "config" && !strings.Contains(c.Detail, "(1 slots)") {
			t.Fatalf("legacy doctor config check = %q, want '(1 slots)'", c.Detail)
		}
		if c.Name == "leases" && !strings.Contains(c.Detail, "0 active lease(s)") {
			t.Fatalf("legacy doctor leases check = %q, want '0 active lease(s)'", c.Detail)
		}
	}
}
