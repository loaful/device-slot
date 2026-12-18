package lend

import (
	"os"
	"strings"
	"testing"

	"github.com/loaful/device-slot/internal/envelope"
)

// TestMatrixC1LendConfigIOSWDA covers verification matrix row C1:
//   - v1 lend/config.json loads with and without optional ios_wda;
//   - unknown fields (including persisted readiness booleans or thumbprints)
//     fail closed;
//   - identifiers validate strictly;
//   - SaveConfig writes atomically with 0600 permissions and reports changed=false
//     when identical.
func TestMatrixC1LendConfigIOSWDA(t *testing.T) {
	t.Parallel()

	t.Run("v1_without_ios_wda_loads_and_saves_0600", func(t *testing.T) {
		dir := t.TempDir()
		cfg := Config{
			Version: ConfigVersion,
			Brokers: []string{"https://relay.example.com/slot"},
		}
		changed, err := SaveConfig(dir, cfg)
		if err != nil || !changed {
			t.Fatalf("SaveConfig: changed=%v err=%v", changed, err)
		}
		fi, err := os.Stat(ConfigPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Fatalf("config mode = %04o, want 0600", perm)
		}
		loaded, existed, err := LoadConfig(dir)
		if err != nil || !existed || loaded.Version != 1 || loaded.IOSWDA != nil {
			t.Fatalf("LoadConfig: existed=%v cfg=%+v err=%v", existed, loaded, err)
		}
		changed2, err := SaveConfig(dir, loaded)
		if err != nil || changed2 {
			t.Fatalf("idempotent SaveConfig: changed=%v err=%v", changed2, err)
		}
	})

	t.Run("v1_with_ios_wda_roundtrip_and_redacted_copy", func(t *testing.T) {
		dir := t.TempDir()
		cfg := Config{
			Version:    ConfigVersion,
			Brokers:    []string{"https://relay.example.com/slot"},
			TURNURI:    "turn:turn.example.com:3478",
			TURNSecret: "super-secret-turn-credential-value",
			IOSWDA: &IOSWDAConfig{
				AppleTeamID:  "ABCDE12345",
				WDABundleID:  DefaultWDABundleIDForTeam("ABCDE12345"),
				WDAVersion:   DefaultWDAVersion,
				Generation:   "gen-1700000000-abcdef01",
				SimWDAPort:   8100,
				SimMJPEGPort: 9100,
			},
		}
		if _, err := SaveConfig(dir, cfg); err != nil {
			t.Fatalf("SaveConfig: %v", err)
		}
		fi, err := os.Stat(ConfigPath(dir))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("expected 0600 config file, got fi=%v err=%v", fi, err)
		}
		loaded, existed, err := LoadConfig(dir)
		if err != nil || !existed || loaded.Version != 1 || loaded.IOSWDA == nil {
			t.Fatalf("LoadConfig: existed=%v cfg=%+v err=%v", existed, loaded, err)
		}
		if loaded.IOSWDA.AppleTeamID != "ABCDE12345" ||
			loaded.IOSWDA.WDABundleID != "com.loaful.device-slot.wda.abcde12345" ||
			loaded.IOSWDA.WDAVersion != "v16.15.3" ||
			loaded.IOSWDA.Generation != "gen-1700000000-abcdef01" ||
			loaded.IOSWDA.SimWDAPort != 8100 ||
			loaded.IOSWDA.SimMJPEGPort != 9100 {
			t.Fatalf("unexpected ios_wda roundtrip: %+v", loaded.IOSWDA)
		}
		red := loaded.Redacted()
		if red.TURNURI != "" || red.TURNSecret != "" {
			t.Fatalf("Redacted leaked TURN fields: %+v", red)
		}
		if red.IOSWDA == nil || red.IOSWDA.AppleTeamID != "ABCDE12345" {
			t.Fatalf("Redacted dropped non-secret ios_wda identifiers: %+v", red.IOSWDA)
		}
		red.IOSWDA.AppleTeamID = "ZZZZZ99999"
		if loaded.IOSWDA.AppleTeamID != "ABCDE12345" {
			t.Fatalf("Redacted aliased IOSWDA pointer")
		}
		if !loaded.HasLendSetupConfig() {
			t.Fatalf("HasLendSetupConfig must be true when ios_wda is set")
		}
		// Config with ONLY ios_wda also counts as configured.
		onlyWDA := Config{Version: ConfigVersion, IOSWDA: loaded.IOSWDA}
		if !onlyWDA.HasLendSetupConfig() {
			t.Fatalf("HasLendSetupConfig must be true for ios_wda-only config")
		}
	})

	t.Run("unknown_fields_and_forbidden_persisted_state_fail_closed", func(t *testing.T) {
		cases := []struct {
			name string
			body string
		}{
			{
				name: "persisted_readiness_boolean",
				body: `{"version":1,"ios_wda":{"wda_version":"v16.15.3","wda_ready":true}}`,
			},
			{
				name: "persisted_cert_thumbprint",
				body: `{"version":1,"ios_wda":{"apple_team_id":"ABCDE12345","cert_thumbprint":"deadbeef"}}`,
			},
			{
				name: "top_level_unknown_field",
				body: `{"version":1,"unknown_key":123}`,
			},
			{
				name: "unsupported_version_2",
				body: `{"version":2,"ios_wda":{"wda_version":"v16.15.3"}}`,
			},
			{
				name: "lowercase_team_id",
				body: `{"version":1,"ios_wda":{"apple_team_id":"abcde12345"}}`,
			},
			{
				name: "short_team_id",
				body: `{"version":1,"ios_wda":{"apple_team_id":"ABC123"}}`,
			},
			{
				name: "reserved_apple_bundle_id",
				body: `{"version":1,"ios_wda":{"wda_bundle_id":"com.apple.wda"}}`,
			},
			{
				name: "single_label_bundle_id",
				body: `{"version":1,"ios_wda":{"wda_bundle_id":"notreversedns"}}`,
			},
			{
				name: "equal_sim_ports",
				body: `{"version":1,"ios_wda":{"sim_wda_port":8100,"sim_mjpeg_port":8100}}`,
			},
			{
				name: "port_out_of_range",
				body: `{"version":1,"ios_wda":{"sim_wda_port":70000,"sim_mjpeg_port":9100}}`,
			},
			{
				name: "invalid_wda_version",
				body: `{"version":1,"ios_wda":{"wda_version":"../evil"}}`,
			},
			{
				name: "invalid_generation_traversal",
				body: `{"version":1,"ios_wda":{"wda_version":"v16.15.3","generation":"../escape"}}`,
			},
			{
				name: "invalid_generation_slash",
				body: `{"version":1,"ios_wda":{"wda_version":"v16.15.3","generation":"gen/bad"}}`,
			},
			{
				name: "invalid_generation_dot",
				body: `{"version":1,"ios_wda":{"wda_version":"v16.15.3","generation":".hidden"}}`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				if err := os.MkdirAll(LendDir(dir), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(ConfigPath(dir), []byte(tc.body), 0o600); err != nil {
					t.Fatal(err)
				}
				_, _, err := LoadConfig(dir)
				if err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
					t.Fatalf("case %s: expected invalid_input, got %v", tc.name, err)
				}
			})
		}
	})

	t.Run("default_effective_values", func(t *testing.T) {
		var nilCfg *IOSWDAConfig
		if nilCfg.EffectiveSimWDAPort() != 8100 || nilCfg.EffectiveSimMJPEGPort() != 9100 {
			t.Fatalf("unexpected default ports")
		}
		if nilCfg.EffectiveWDAVersion() != DefaultWDAVersion {
			t.Fatalf("unexpected default version %q", nilCfg.EffectiveWDAVersion())
		}
		if !strings.HasPrefix(nilCfg.EffectiveWDABundleID(), DefaultWDABundlePrefix+".") {
			t.Fatalf("unexpected default bundle id %q", nilCfg.EffectiveWDABundleID())
		}
	})
}
