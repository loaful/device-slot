package cli

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/loaful/device-slot/internal/lend"
)

// A worker detached from an SSH session loses macOS Local Network access when
// that session closes; the launcher says so while the owner can still act.
func TestDetachedWorkerWarnsAboutSSHLocalNetwork(t *testing.T) {
	ssh := map[string]string{"SSH_CONNECTION": "192.0.2.1 50000 192.0.2.2 22"}
	for _, tc := range []struct {
		name  string
		env   map[string]string
		extra []string
		want  bool
	}{
		{"ssh", ssh, nil, runtime.GOOS == "darwin"},
		{"ssh relay only", ssh, []string{"--transport", "relay"}, false},
		{"local terminal", nil, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newOfferSandbox(t)
			if _, err := lend.SaveConfig(s.stateDir, lend.Config{Version: 1, Brokers: []string{s.broker}}); err != nil {
				t.Fatal(err)
			}
			c := s.run(t, tc.env, append([]string{"--json", "lend", "offer", "--platform", "android", "--kind", "physical"}, tc.extra...)...)
			offerData(t, c)
			got := fmt.Sprint(parseJSONStrict(t, c.stdout, c.stderr)["warnings"])
			if strings.Contains(got, "keep this SSH session open") != tc.want {
				t.Fatalf("warnings = %s, want ssh warning %v", got, tc.want)
			}
		})
	}
}
