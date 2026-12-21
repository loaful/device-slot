package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/device-slot/internal/lend"
)

// TestShareIsRetiredWithoutShims witnesses spec §9.9 and §9.13 on the binary:
// the share verb and `borrow --grant-stdin` are gone with no alias,
// `share_disabled` stays in the error table as retired, and a config still
// carrying a retired share key fails loading with a hint naming the key.
func TestShareIsRetiredWithoutShims(t *testing.T) {
	sb := newSandbox(t)
	if code, out, _ := sb.runDeviceSlot([]string{"--json", "schema", "share"}, "", nil); code == 0 {
		t.Fatalf("schema share exited 0: %s", out)
	}
	if code, out, _ := sb.runDeviceSlot([]string{"--json", "share"}, "", nil); code == 0 {
		t.Fatalf("share exited 0: %s", out)
	}
	code, out, _ := sb.runDeviceSlot([]string{"--json", "borrow", "--grant-stdin", "--hold", "--broker", "https://relay.example.com/slot"}, "", nil)
	if code != 2 || !strings.Contains(out, `"usage_error"`) {
		t.Fatalf("borrow --grant-stdin = %d %s", code, out)
	}
	code, out, _ = sb.runDeviceSlot([]string{"--json", "schema", "errors"}, "", nil)
	if code != 0 || !strings.Contains(out, `"share_disabled"`) || !strings.Contains(out, "retired") {
		t.Fatalf("schema errors = %d %s", code, out)
	}

	if err := os.MkdirAll(lend.LendDir(sb.stateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	raw := `{"version":1,"brokers":["https://relay.example.com/slot"],"share_enabled":true}`
	if err := os.WriteFile(filepath.Join(lend.LendDir(sb.stateDir), "config.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"--json", "lend", "setup", "--broker", "https://relay.example.com/slot", "--dry-run"},
		{"--json", "lend", "offer", "--dry-run"},
	} {
		code, out, _ := sb.runDeviceSlot(args, "", nil)
		if code == 0 || !strings.Contains(out, "share_enabled") || !strings.Contains(out, "delete") {
			t.Fatalf("%v with share_enabled = %d %s", args, code, out)
		}
	}
}
