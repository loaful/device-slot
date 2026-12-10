package cli_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/loaful/device-slot/internal/cli"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
)

func TestLendSetupTURNConfigValidationAndZeroSecretEcho(t *testing.T) {
	stateDir := t.TempDir()
	turnURISentinel := "turn:turn-sentinel-setup-8877.example.test:45678"
	turnSecretSentinel := "turn-secret-sentinel-setup-44332211"

	runSetup := func(stdin string, args ...string) (int, string, string) {
		var out, errBuf bytes.Buffer
		full := append([]string{"--json", "lend", "setup"}, args...)
		code := cli.Execute(cli.Build(), cli.Process{
			Argv0: "device-slot",
			Args:  full,
			Streams: envelope.Streams{
				In:  strings.NewReader(stdin),
				Out: &out,
				Err: &errBuf,
			},
			Getenv: func(k string) string {
				if k == "DEVICE_SLOT_STATE_DIR" {
					return stateDir
				}
				return ""
			},
			Home: stateDir,
		})
		return code, out.String(), errBuf.String()
	}

	assertNoSentinels := func(label, stdout, stderr string) {
		t.Helper()
		combined := stdout + "\n" + stderr
		for _, tok := range []string{turnURISentinel, "turn-sentinel-setup-8877.example.test", "45678", turnSecretSentinel} {
			if strings.Contains(combined, tok) {
				t.Fatalf("%s leaked sentinel %q in output:\nstdout=%s\nstderr=%s", label, tok, stdout, stderr)
			}
		}
	}

	// 1. Reject turns:, ?transport=tcp, ?transport=tls, embedded userinfo, query secrets, TTY stdin, half-config, and conflicting flags.
	for _, badURI := range []string{
		"turns:turn.example.test:5349",
		"turn:turn.example.test:3478?transport=tcp",
		"turn:turn.example.test:3478?transport=tls",
		"turn:turn.example.test:3478?secret=" + turnSecretSentinel,
		"turn:alice:pw@turn.example.test:3478",
		" turn:turn.example.test:3478",
		"turn:[::ffff:198.51.100.50]:3478",
		"turn:turn.example.test:+3478",
	} {
		code, out, errOut := runSetup(turnSecretSentinel+"\n", "--turn-uri", badURI, "--turn-secret-stdin")
		if code == 0 {
			t.Fatalf("lend setup --turn-uri %q succeeded, want error (out=%s)", badURI, out)
		}
		assertNoSentinels("invalid_"+badURI, out, errOut)
	}

	// G4S1-F1: --turn-secret-stdin MUST fail closed when stdin is an interactive TTY
	// (preventing echoing shared secrets into terminal history/scrollback).
	{
		var out, errBuf bytes.Buffer
		code := cli.Execute(cli.Build(), cli.Process{
			Argv0: "device-slot",
			Args:  []string{"--json", "lend", "setup", "--turn-uri", turnURISentinel, "--turn-secret-stdin"},
			Streams: envelope.Streams{
				In:    strings.NewReader(turnSecretSentinel + "\n"),
				InTTY: true,
				Out:   &out,
				Err:   &errBuf,
			},
			Getenv: func(k string) string {
				if k == "DEVICE_SLOT_STATE_DIR" {
					return stateDir
				}
				return ""
			},
			Home: stateDir,
		})
		if code != envelope.ExitCode(envelope.CodeUsageError) {
			t.Fatalf("TTY --turn-secret-stdin exit code = %d, want usage_error (%d); out=%s err=%s",
				code, envelope.ExitCode(envelope.CodeUsageError), out.String(), errBuf.String())
		}
		assertNoSentinels("tty_turn_secret_stdin", out.String(), errBuf.String())
	}

	// Missing secret when none persisted fails closed.
	if code, out, errOut := runSetup("", "--turn-uri", turnURISentinel); code == 0 {
		t.Fatalf("lend setup --turn-uri without secret succeeded: %s", out)
	} else {
		assertNoSentinels("missing_secret", out, errOut)
	}

	// --clear-turn cannot combine with --turn-uri or --turn-secret-stdin.
	if code, _, _ := runSetup(turnSecretSentinel+"\n", "--clear-turn", "--turn-uri", turnURISentinel); code == 0 {
		t.Fatal("expected --clear-turn + --turn-uri to fail")
	}

	// 2. --dry-run previews without writing and NEVER echoes TURN URI or secret.
	code, out, errOut := runSetup(turnSecretSentinel+"\n", "--turn-uri", turnURISentinel, "--turn-secret-stdin", "--dry-run")
	if code != 0 {
		t.Fatalf("dry-run failed (code=%d): out=%s err=%s", code, out, errOut)
	}
	assertNoSentinels("dry_run_json", out, errOut)
	if _, existed, err := lend.LoadConfig(stateDir); err != nil || existed {
		t.Fatalf("dry-run wrote config: existed=%v err=%v", existed, err)
	}
	var envOut struct {
		Data struct {
			TURNConfigured bool        `json:"turn_configured"`
			Changed        bool        `json:"changed"`
			DryRun         bool        `json:"dry_run"`
			Config         lend.Config `json:"config"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &envOut); err != nil {
		t.Fatalf("parse dry-run JSON: %v\n%s", err, out)
	}
	if !envOut.Data.TURNConfigured || !envOut.Data.Changed || !envOut.Data.DryRun {
		t.Fatalf("unexpected dry-run data: %+v", envOut.Data)
	}

	// 3. Real save writes 0600 config.json and NEVER echoes TURN URI or secret in JSON or text.
	code, out, errOut = runSetup(turnSecretSentinel+"\n", "--turn-uri", turnURISentinel, "--turn-secret-stdin")
	if code != 0 {
		t.Fatalf("real lend setup failed (code=%d): out=%s err=%s", code, out, errOut)
	}
	assertNoSentinels("real_save_json", out, errOut)

	cfg, existed, err := lend.LoadConfig(stateDir)
	if err != nil || !existed || !cfg.HasTURN() || cfg.TURNURI != turnURISentinel || cfg.TURNSecret != turnSecretSentinel {
		t.Fatalf("loaded config mismatch: existed=%v err=%v cfg=%+v", existed, err, cfg)
	}

	// Text mode inspection also never echoes TURN URI or secret and displays "turn: configured".
	var txtOut, txtErr bytes.Buffer
	txtCode := cli.Execute(cli.Build(), cli.Process{
		Argv0:   "device-slot",
		Args:    []string{"lend", "setup"},
		Streams: envelope.Streams{Out: &txtOut, Err: &txtErr, OutTTY: true},
		Getenv: func(k string) string {
			if k == "DEVICE_SLOT_STATE_DIR" {
				return stateDir
			}
			return ""
		},
		Home: stateDir,
	})
	if txtCode != 0 {
		t.Fatalf("text lend setup failed (code=%d): %s %s", txtCode, txtOut.String(), txtErr.String())
	}
	assertNoSentinels("text_inspect", txtOut.String(), txtErr.String())
	if !strings.Contains(txtOut.String(), "turn: configured") {
		t.Fatalf("text output missing 'turn: configured':\n%s", txtOut.String())
	}

	// 4. --clear-turn removes TURN config cleanly.
	code, out, errOut = runSetup("", "--clear-turn")
	if code != 0 {
		t.Fatalf("--clear-turn failed (code=%d): out=%s err=%s", code, out, errOut)
	}
	assertNoSentinels("clear_turn", out, errOut)
	cfgAfter, _, err := lend.LoadConfig(stateDir)
	if err != nil || cfgAfter.HasTURN() || cfgAfter.TURNURI != "" || cfgAfter.TURNSecret != "" {
		t.Fatalf("config after --clear-turn still has TURN: err=%v cfg=%+v", err, cfgAfter)
	}
}
