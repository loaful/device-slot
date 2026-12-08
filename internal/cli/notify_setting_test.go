package cli_test

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestProviderNotifySetting: `provider setup --notify` saves auto or off,
// `provider serve` takes the flag over config over the built-in off, and
// any other value is refused before anything is written.
func TestProviderNotifySetting(t *testing.T) {
	state, home := shortCLIDir(t, "ds-notify-st-"), shortCLIDir(t, "ds-notify-h-")
	serveNotify := func(args ...string) string {
		t.Helper()
		code, out, _ := runNativeCLI(t, state, home, nil, append([]string{"--json", "provider", "serve", "--broker", "ws://127.0.0.1:8080/slot", "--dry-run"}, args...)...)
		if code != 0 {
			t.Fatalf("serve --dry-run %v: %d %s", args, code, out)
		}
		var r struct {
			Data struct {
				Notify string `json:"notify"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(out), &r); err != nil {
			t.Fatal(err)
		}
		return r.Data.Notify
	}
	if got := serveNotify(); got != "off" {
		t.Fatalf("built-in notify %q, want off", got)
	}
	if got := serveNotify("--notify", "auto"); got != "auto" {
		t.Fatalf("--notify auto over the built-in default: %q", got)
	}
	if code, out, _ := runNativeCLI(t, state, home, nil, "--json", "provider", "setup", "--notify", "auto"); code != 0 {
		t.Fatalf("setup --notify auto: %d %s", code, out)
	}
	if got := serveNotify(); got != "auto" {
		t.Fatalf("notify from config %q, want auto", got)
	}
	if code, out, _ := runNativeCLI(t, state, home, nil, "--json", "provider", "setup", "--notify", "sometimes"); code != 2 || !strings.Contains(out, "invalid_input") {
		t.Fatalf("setup --notify sometimes: %d %s", code, out)
	}
	if code, out, _ := runNativeCLI(t, state, home, nil, "--json", "provider", "setup", "--notify", "off"); code != 0 || !strings.Contains(out, `"notify": "off"`) && !strings.Contains(out, `"notify":"off"`) {
		t.Fatalf("setup --notify off: %d %s", code, out)
	}
	if got := serveNotify(); got != "off" {
		t.Fatalf("notify from config %q, want off", got)
	}
	if got := serveNotify("--notify", "auto"); got != "auto" {
		t.Fatalf("--notify auto over config: %q", got)
	}
	if code, out, _ := runNativeCLI(t, state, home, nil, "--json", "provider", "serve", "--broker", "ws://127.0.0.1:8080/slot", "--dry-run", "--notify", "loud"); code != 2 || !strings.Contains(out, "usage_error") {
		t.Fatalf("serve --notify loud: %d %s", code, out)
	}
	if code, out, _ := runNativeCLI(t, state, home, nil, "--json", "provider", "setup", "--unset", "notify"); code != 0 {
		t.Fatalf("setup --unset notify: %d %s", code, out)
	}
	if got := serveNotify(); got != "off" {
		t.Fatalf("notify after unset %q, want off", got)
	}
}
