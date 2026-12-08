package lend_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
)

func TestLendConfigReadOnlyStrictAtomicAndIsolatedFromV1(t *testing.T) {
	stateDir := t.TempDir()

	// Missing config is read-only: creates no directories or files.
	cfg, existed, err := lend.LoadConfig(stateDir)
	if err != nil {
		t.Fatalf("LoadConfig missing: %v", err)
	}
	if existed || cfg.Version != lend.ConfigVersion || cfg.EffectiveMaxTTL() != lend.DefaultOwnerMaxTTL || !cfg.EffectiveKeepAwake() {
		t.Fatalf("unexpected default config: existed=%v cfg=%+v", existed, cfg)
	}
	if _, err := os.Stat(lend.LendDir(stateDir)); !os.IsNotExist(err) {
		t.Fatalf("read-only LoadConfig created lend dir: %v", err)
	}

	// Save normalized config atomically with 0600 permissions inside 0700 dir.
	changed, err := lend.SaveConfig(stateDir, lend.Config{
		Version:   lend.ConfigVersion,
		Brokers:   []string{"https://relay.example.com/slot/", "http://127.0.0.1:8080/slot"},
		ADBPath:   "/usr/local/bin/adb",
		MaxTTLSec: 1800,
	})
	if err != nil || !changed {
		t.Fatalf("SaveConfig first = (%v, %v), want (true, nil)", changed, err)
	}
	fi, err := os.Stat(lend.ConfigPath(stateDir))
	if err != nil {
		t.Fatalf("stat config: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("config mode = %o, want 0600", fi.Mode().Perm())
	}
	// Idempotent rewrite reports changed=false.
	changed, err = lend.SaveConfig(stateDir, lend.Config{
		Version:   lend.ConfigVersion,
		Brokers:   []string{"http://127.0.0.1:8080/slot", "https://relay.example.com/slot"},
		ADBPath:   "/usr/local/bin/adb",
		MaxTTLSec: 1800,
	})
	if err != nil || changed {
		t.Fatalf("SaveConfig idempotent = (%v, %v), want (false, nil)", changed, err)
	}
	// Never creates or touches a legacy provider/config.json.
	if _, err := os.Stat(filepath.Join(stateDir, "provider", "config.json")); !os.IsNotExist(err) {
		t.Fatalf("lend.SaveConfig touched provider/config.json: %v", err)
	}

	loaded, existed, err := lend.LoadConfig(stateDir)
	if err != nil || !existed {
		t.Fatalf("LoadConfig saved = (%+v, %v, %v)", loaded, existed, err)
	}
	if len(loaded.Brokers) != 2 || loaded.Brokers[0] != "http://127.0.0.1:8080/slot" || loaded.Brokers[1] != "https://relay.example.com/slot" {
		t.Fatalf("loaded brokers = %v", loaded.Brokers)
	}

	// Strict rejection cases.
	badCases := []struct {
		name string
		raw  string
	}{
		{name: "unknown_key", raw: `{"version":1,"extra":true}`},
		{name: "duplicate_key", raw: `{"version":1,"max_ttl_sec":60,"max_ttl_sec":120}`},
		{name: "wrong_version", raw: `{"version":99}`},
		{name: "trailing_data", raw: `{"version":1} {}`},
		{name: "insecure_remote_http", raw: `{"version":1,"brokers":["http://relay.example.com/slot"]}`},
		{name: "broker_with_query", raw: `{"version":1,"brokers":["https://relay.example.com/slot?x=1"]}`},
		{name: "relative_adb_path", raw: `{"version":1,"adb_path":"relative/adb"}`},
		{name: "max_ttl_exceeds_hard_cap", raw: `{"version":1,"max_ttl_sec":99999}`},
		{name: "max_ttl_below_min", raw: `{"version":1,"max_ttl_sec":2}`},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			d := t.TempDir()
			if err := os.MkdirAll(lend.LendDir(d), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(lend.ConfigPath(d), []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, _, err := lend.LoadConfig(d); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
				t.Fatalf("LoadConfig(%s) = %v, want invalid_input", tc.name, err)
			}
		})
	}

	// Symlink config refused.
	symDir := t.TempDir()
	if err := os.MkdirAll(lend.LendDir(symDir), 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(symDir, "real.json")
	if err := os.WriteFile(target, []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, lend.ConfigPath(symDir)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := lend.LoadConfig(symDir); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("symlink config = %v, want invalid_input", err)
	}
}

func TestLendConfigKeepAwakeDefaultAndPersistence(t *testing.T) {
	stateDir := t.TempDir()
	// Default (omitted) is keep_awake=true.
	if _, err := lend.SaveConfig(stateDir, lend.Config{Version: lend.ConfigVersion}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(lend.ConfigPath(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "keep_awake") {
		t.Fatalf("omitted keep_awake should stay omitted for backwards compatibility: %s", raw)
	}
	cfg, _, err := lend.LoadConfig(stateDir)
	if err != nil || !cfg.EffectiveKeepAwake() || cfg.KeepAwake != nil {
		t.Fatalf("default keep_awake = (%+v, %v), want EffectiveKeepAwake=true", cfg, err)
	}

	// Explicit false persists `"keep_awake": false` and is idempotent.
	off := false
	changed, err := lend.SaveConfig(stateDir, lend.Config{Version: lend.ConfigVersion, KeepAwake: &off})
	if err != nil || !changed {
		t.Fatalf("save keep_awake=false = (%v, %v)", changed, err)
	}
	cfg, _, err = lend.LoadConfig(stateDir)
	if err != nil || cfg.EffectiveKeepAwake() || cfg.KeepAwake == nil || *cfg.KeepAwake {
		t.Fatalf("loaded keep_awake=false = (%+v, %v)", cfg, err)
	}
	changed, err = lend.SaveConfig(stateDir, lend.Config{Version: lend.ConfigVersion, KeepAwake: &off})
	if err != nil || changed {
		t.Fatalf("repeat keep_awake=false = (%v, %v), want changed=false", changed, err)
	}

	// Explicit true persists `"keep_awake": true`.
	on := true
	changed, err = lend.SaveConfig(stateDir, lend.Config{Version: lend.ConfigVersion, KeepAwake: &on})
	if err != nil || !changed {
		t.Fatalf("save keep_awake=true = (%v, %v)", changed, err)
	}
	cfg, _, err = lend.LoadConfig(stateDir)
	if err != nil || !cfg.EffectiveKeepAwake() || cfg.KeepAwake == nil || !*cfg.KeepAwake {
		t.Fatalf("loaded keep_awake=true = (%+v, %v)", cfg, err)
	}
}

func TestLendHistoryAppendReadBoundedAndNoSecrets(t *testing.T) {
	stateDir := t.TempDir()

	// Missing history is read-only.
	got, err := lend.ReadRecentHistory(stateDir, 5)
	if err != nil || len(got) != 0 {
		t.Fatalf("ReadRecentHistory missing = (%v, %v)", got, err)
	}
	if _, err := os.Stat(lend.LendDir(stateDir)); !os.IsNotExist(err) {
		t.Fatalf("ReadRecentHistory created lend dir")
	}

	now := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
	for i := 1; i <= 5; i++ {
		if err := lend.AppendHistory(stateDir, lend.HistoryEntry{
			Timestamp: now.Add(time.Duration(i) * time.Minute).Format(time.RFC3339),
			LeaseID:   "sl-hist-" + string(rune('0'+i)),
			Serial:    "SER1",
			Fence:     uint64(i),
			Rights:    lend.RightsDebug,
			CallerFP:  "0123456789abcdef",
			Broker:    "http://127.0.0.1:8080/slot",
			Cause:     lend.CauseCallerReleased,
			StartedAt: now.Format(time.RFC3339),
			EndedAt:   now.Add(time.Duration(i) * time.Minute).Format(time.RFC3339),
			ExpiresAt: now.Add(15 * time.Minute).Format(time.RFC3339),
		}); err != nil {
			t.Fatalf("AppendHistory %d: %v", i, err)
		}
	}
	fi, err := os.Stat(lend.HistoryPath(stateDir))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("history mode = (%v, %v), want 0600", fi.Mode().Perm(), err)
	}
	recent, err := lend.ReadRecentHistory(stateDir, 3)
	if err != nil {
		t.Fatalf("ReadRecentHistory: %v", err)
	}
	if len(recent) != 3 || recent[0].Fence != 5 || recent[2].Fence != 3 {
		t.Fatalf("unexpected newest-first bounded history: %+v", recent)
	}
	raw, _ := os.ReadFile(lend.HistoryPath(stateDir))
	if strings.Contains(string(raw), "invite_seed") || strings.Contains(string(raw), "data_route_id") {
		t.Fatalf("history file leaked secret fields: %s", string(raw))
	}
}

func TestLendConfigShareOptInAndSetupDetection(t *testing.T) {
	stateDir := t.TempDir()
	cfg, existed, err := lend.LoadConfig(stateDir)
	if err != nil || existed || cfg.ShareEnabled || cfg.HasLendSetupConfig() {
		t.Fatalf("default config = (%+v, %v, %v), want share disabled and no lend setup", cfg, existed, err)
	}

	if _, err := lend.SaveConfig(stateDir, lend.Config{
		Version:      lend.ConfigVersion,
		ShareEnabled: true,
		ShareBrokers: []string{"https://relay.example.com/slot/", "http://127.0.0.1:8080/slot"},
	}); err != nil {
		t.Fatalf("SaveConfig share: %v", err)
	}
	loaded, existed, err := lend.LoadConfig(stateDir)
	if err != nil || !existed || !loaded.ShareEnabled || loaded.HasLendSetupConfig() {
		t.Fatalf("loaded share config = (%+v, %v, %v), want share_enabled=true and HasLendSetupConfig=false", loaded, existed, err)
	}
	if len(loaded.ShareBrokers) != 2 || loaded.ShareBrokers[0] != "http://127.0.0.1:8080/slot" || loaded.ShareBrokers[1] != "https://relay.example.com/slot" {
		t.Fatalf("loaded share_brokers = %v", loaded.ShareBrokers)
	}

	loaded.Brokers = []string{"https://relay.example.com/slot"}
	if !loaded.HasLendSetupConfig() {
		t.Fatal("expected HasLendSetupConfig=true when brokers configured")
	}
	ka := false
	if !(lend.Config{Version: 1, ShareEnabled: true, KeepAwake: &ka}).HasLendSetupConfig() {
		t.Fatal("expected HasLendSetupConfig=true when keep_awake configured")
	}
	if !(lend.Config{Version: 1, ShareEnabled: true, Transport: lend.TransportRelay}).HasLendSetupConfig() {
		t.Fatal("expected HasLendSetupConfig=true when transport configured")
	}
	if !(lend.Config{Version: 1, ShareEnabled: true, MaxTTLSec: 600}).HasLendSetupConfig() {
		t.Fatal("expected HasLendSetupConfig=true when max_ttl_sec configured")
	}
	if !(lend.Config{Version: 1, ShareEnabled: true, ADBPath: "/usr/local/bin/adb"}).HasLendSetupConfig() {
		t.Fatal("expected HasLendSetupConfig=true when adb_path configured")
	}
	stunOff := false
	if !(lend.Config{Version: 1, ShareEnabled: true, STUN: &stunOff}).HasLendSetupConfig() {
		t.Fatal("expected HasLendSetupConfig=true when stun configured")
	}
	if _, err := (lend.Config{Version: 1, ShareEnabled: true, ShareBrokers: []string{"http://remote.example.com/slot"}}).Normalize(); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("invalid share_brokers = %v, want invalid_input", err)
	}
}
