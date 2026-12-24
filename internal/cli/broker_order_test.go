package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/loaful/device-slot/internal/cli"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
)

// TestBrokerOrder: every command that needs a broker takes the flag, then
// DEVICE_SLOT_BROKER, then the only saved one; with several saved it names
// them, and with none its next action is the command that saves one.
func TestBrokerOrder(t *testing.T) {
	var asked string // the broker whose status was read last
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = "http://" + r.Host + strings.TrimSuffix(r.URL.Path, "/v1/status")
		_, _ = w.Write([]byte(`{"ok":true,"data":{}}`))
	}))
	defer srv.Close()
	flagURL, envURL, savedURL, otherURL := srv.URL+"/flag", srv.URL+"/env", srv.URL+"/saved", srv.URL+"/other"

	fromData := func(out string) string {
		var doc struct {
			Data struct {
				Broker string `json:"broker"`
			} `json:"data"`
		}
		_ = json.Unmarshal([]byte(out), &doc)
		return doc.Data.Broker
	}
	commands := []struct {
		name string
		args []string
		used func(stdout string) string
		// trustsAny: a broker named by flag or variable need not be saved.
		trustsAny bool
	}{
		{"borrow", []string{"borrow", "--hold", "--dry-run"}, fromData, true},
		{"broker status", []string{"broker", "status"}, func(string) string { return asked }, true},
		{"lend offer", []string{"lend", "offer", "--platform", "android", "--rights", "info", "--no-screen", "--dry-run"}, fromData, false},
	}
	for _, c := range commands {
		t.Run(c.name, func(t *testing.T) {
			run := func(t *testing.T, saved []string, env, flag string) (int, string) {
				t.Helper()
				stateDir := shortCLIDir(t, "ds-bo-")
				if len(saved) > 0 {
					if _, err := lend.SaveConfig(stateDir, lend.Config{Version: lend.ConfigVersion, Brokers: saved}); err != nil {
						t.Fatal(err)
					}
				}
				args := append([]string{"--json"}, c.args...)
				if flag != "" {
					args = append(args, "--broker", flag)
				}
				asked = ""
				code, out, _ := runNativeCLI(t, stateDir, shortCLIDir(t, "ds-bo-home-"), map[string]string{"DEVICE_SLOT_BROKER": env}, args...)
				after, _, err := lend.LoadConfig(stateDir)
				if err != nil || !slices.Equal(after.Brokers, saved) {
					t.Errorf("the saved list went from %q to %q (err %v)", saved, after.Brokers, err)
				}
				return code, out
			}

			all := []string{envURL, flagURL, savedURL} // sorted, as saved
			for _, tc := range []struct {
				name, env, flag string
				saved           []string
				want            string
			}{
				{"flag over variable and saved", envURL, flagURL, all, flagURL},
				{"variable over saved", envURL, "", all, envURL},
				{"the only saved one", "", "", []string{savedURL}, savedURL},
			} {
				if code, out := run(t, tc.saved, tc.env, tc.flag); code != 0 || c.used(out) != tc.want {
					t.Errorf("%s: exit %d, used %q, want %q\n%s", tc.name, code, c.used(out), tc.want, out)
				}
			}
			if c.trustsAny {
				if code, out := run(t, []string{savedURL}, "", flagURL); code != 0 || c.used(out) != flagURL {
					t.Errorf("an unsaved --broker: exit %d, used %q, want %q\n%s", code, c.used(out), flagURL, out)
				}
			}

			type failure struct {
				Error struct {
					Code       string `json:"code"`
					Message    string `json:"message"`
					NextAction string `json:"next_action"`
					Details    struct {
						Brokers []string `json:"brokers"`
					} `json:"details"`
				} `json:"error"`
			}
			var none, several failure
			code, out := run(t, nil, "", "")
			if err := json.Unmarshal([]byte(out), &none); err != nil || code != 2 || none.Error.Code != "usage_error" ||
				none.Error.NextAction != "device-slot lend setup --broker <broker-url>" || strings.Contains(out, "DEVICE_SLOT_BROKER") {
				t.Errorf("none saved: exit %d err %v\n%s", code, err, out)
			}
			saved := []string{otherURL, savedURL}
			code, out = run(t, saved, "", "")
			if err := json.Unmarshal([]byte(out), &several); err != nil || code != 2 || several.Error.Code != "usage_error" ||
				!slices.Equal(several.Error.Details.Brokers, saved) || !strings.Contains(several.Error.Message, "--broker") ||
				!strings.Contains(several.Error.Message, otherURL) || !strings.Contains(several.Error.Message, savedURL) {
				t.Errorf("several saved: exit %d err %v\n%s", code, err, out)
			}
		})
	}
}

// TestNamedBrokerIgnoresSavedList: a borrow with its own broker still works
// when the saved list cannot be read.
func TestNamedBrokerIgnoresSavedList(t *testing.T) {
	stateDir := shortCLIDir(t, "ds-bo-")
	if err := os.MkdirAll(lend.LendDir(stateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lend.ConfigPath(stateDir), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	home := shortCLIDir(t, "ds-bo-home-")
	if code, out, _ := runNativeCLI(t, stateDir, home, nil, "--json", "borrow", "--hold", "--dry-run", "--broker", "https://relay.example.com/slot"); code != 0 {
		t.Errorf("named broker: exit %d\n%s", code, out)
	}
	if code, out, _ := runNativeCLI(t, stateDir, home, nil, "--json", "borrow", "--hold", "--dry-run"); code == 0 || !strings.Contains(out, "lend config") {
		t.Errorf("unreadable saved list: exit %d\n%s", code, out)
	}
}

type brokenMacTools struct{}

func (brokenMacTools) Run(context.Context, string, ...string) (cli.MacToolResult, error) {
	return cli.MacToolResult{}, errors.New("no macOS tools here")
}

// TestBrokerSavedWithoutApplet: the skill and install.sh read a failed
// `lend setup --broker` that reports changed:true as a saved URL.
func TestBrokerSavedWithoutApplet(t *testing.T) {
	const url = "https://relay.example.com/slot"
	stateDir, home := shortCLIDir(t, "ds-bo-"), shortCLIDir(t, "ds-bo-home-")
	getenv := func(k string) string { return map[string]string{"DEVICE_SLOT_STATE_DIR": stateDir}[k] }
	var out bytes.Buffer
	code := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
		Argv0:   "device-slot",
		Args:    []string{"--json", "lend", "setup", "--broker", url},
		Getenv:  getenv,
		Environ: func() []string { return nil },
		Home:    home,
		Cwd:     home,
		ADB:     staticADBClient{},
		Mac:     brokenMacTools{},
		Streams: envelope.Streams{In: strings.NewReader(""), Out: &out, Err: io.Discard},
	})
	cfg, _, err := lend.LoadConfig(stateDir)
	if code == 0 || !strings.Contains(out.String(), `"ok":false`) || !strings.Contains(out.String(), `"changed":true`) ||
		err != nil || !slices.Equal(cfg.Brokers, []string{url}) {
		t.Fatalf("exit %d, saved %q (err %v)\n%s", code, cfg.Brokers, err, out.String())
	}
}
