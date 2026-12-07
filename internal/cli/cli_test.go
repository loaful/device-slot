package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/registry"
)

func runInProcess(t *testing.T, argv0 string, args []string, envMap map[string]string, home string) (int, string, string) {
	t.Helper()
	var out, errBuf bytes.Buffer
	prog := ProgramFromArgv0(argv0)
	reg := BuildFor(prog)
	code := Execute(reg, Process{
		Argv0: argv0,
		Args:  args,
		Getenv: func(k string) string {
			if envMap == nil {
				return ""
			}
			return envMap[k]
		},
		Home: home,
		Cwd:  t.TempDir(),
		Now:  func() time.Time { return time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC) },
		Streams: envelope.Streams{
			Out:    &out,
			Err:    &errBuf,
			OutTTY: false,
		},
	})
	return code, out.String(), errBuf.String()
}

func TestSchemaZeroIOAndErrorTable(t *testing.T) {
	code, out, errOut := runInProcess(t, "device-slot", []string{"schema"}, nil, "/nonexistent")
	if code != 0 || errOut != "" {
		t.Fatalf("schema failed: code=%d err=%q out=%q", code, errOut, out)
	}
	var doc struct {
		OK   bool `json:"ok"`
		V    int  `json:"v"`
		Data struct {
			Name       string         `json:"name"`
			SlotSource string         `json:"slot_source"`
			Commands   []any          `json:"commands"`
			Verbs      map[string]any `json:"verbs"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if !doc.OK || doc.V != 1 || doc.Data.Name != "device-slot" || doc.Data.SlotSource != "config_or_autodiscovery" {
		t.Fatalf("unexpected schema: %+v", doc)
	}
	for _, verb := range []string{"version", "schema", "skill", "skill.show", "skill.install"} {
		if _, ok := doc.Data.Verbs[verb]; !ok {
			t.Errorf("schema data.verbs missing %q", verb)
		}
	}

	code, out, errOut = runInProcess(t, "device-slot", []string{"schema", "errors"}, nil, "/nonexistent")
	if code != 0 || errOut != "" {
		t.Fatalf("schema errors failed: code=%d err=%q", code, errOut)
	}
	if !strings.Contains(out, `"no_free_slot"`) || !strings.Contains(out, `"superseded"`) {
		t.Fatalf("schema errors missing expected codes: %s", out)
	}
}

func TestLegacyAdbSlotSchemaErrorsExactKeys(t *testing.T) {
	code, out, errOut := runInProcess(t, "adb-slot", []string{"schema", "errors"}, nil, "/nonexistent")
	if code != 0 || errOut != "" {
		t.Fatalf("adb-slot schema errors failed: code=%d err=%q out=%q", code, errOut, out)
	}
	var doc struct {
		OK   bool `json:"ok"`
		Data struct {
			ExitCodes map[string]map[string]any `json:"exit_codes"`
			Errors    map[string]map[string]any `json:"errors"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("invalid JSON: %v (%s)", err, out)
	}
	if !doc.OK {
		t.Fatalf("expected ok=true: %s", out)
	}
	wantKeys := []string{"0", "1", "2", "4", "5", "6"}
	if len(doc.Data.ExitCodes) != len(wantKeys) {
		t.Fatalf("exit_codes keys = %v, want exactly %v", doc.Data.ExitCodes, wantKeys)
	}
	for _, k := range wantKeys {
		if _, ok := doc.Data.ExitCodes[k]; !ok {
			t.Errorf("adb-slot schema errors missing exit_codes[%q]", k)
		}
	}
	for _, k := range []string{"3", "130", "143"} {
		if _, ok := doc.Data.ExitCodes[k]; ok {
			t.Errorf("adb-slot schema errors should not publish native exit %q", k)
		}
	}
	for _, codeName := range []string{"adb_unavailable", "no_free_slot", "guard_refused", "confirmation_required"} {
		if _, ok := doc.Data.Errors[codeName]; !ok {
			t.Errorf("adb-slot schema errors missing error code %q", codeName)
		}
	}
}

func TestLegacyAdbSlotSkillAndVersion(t *testing.T) {
	code, out, errOut := runInProcess(t, "/usr/local/bin/adb-slot", []string{"skill"}, nil, "/nonexistent")
	if code != 0 || errOut != "" {
		t.Fatalf("adb-slot skill failed: code=%d err=%q", code, errOut)
	}
	for _, want := range []string{
		`slot_env="$(adb-slot lease --export-env)" || exit "$?"`,
		`eval "$slot_env" || exit "$?"`,
		`trap 'adb-slot release' EXIT`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("adb-slot skill missing %q", want)
		}
	}

	// With --json, adb-slot skill returns JSON envelope.
	code, out, errOut = runInProcess(t, "adb-slot", []string{"skill", "--json"}, nil, "/nonexistent")
	if code != 0 || errOut != "" {
		t.Fatalf("adb-slot skill --json failed: code=%d err=%q", code, errOut)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil || doc["ok"] != true {
		t.Fatalf("expected JSON envelope, got %q", out)
	}

	// Parse/usage failure on legacy `adb-slot skill --bogus` must return JSON envelope on stdout with empty stderr (S7).
	code, out, errOut = runInProcess(t, "adb-slot", []string{"skill", "--bogus"}, nil, "/nonexistent")
	if code != 2 || errOut != "" {
		t.Fatalf("adb-slot skill --bogus: code=%d err=%q out=%q, want code=2 empty stderr", code, errOut, out)
	}
	var errDoc struct {
		OK    bool `json:"ok"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(out), &errDoc); err != nil || errDoc.OK || errDoc.Error.Code != "usage_error" {
		t.Fatalf("adb-slot skill --bogus expected usage_error JSON envelope, got %q", out)
	}
}

func TestGlobalVersionNeverRunsMutatingVerb(t *testing.T) {
	targetDir := t.TempDir()
	// Native mode refuses mixing --version with a verb and writes nothing (S3).
	code, out, errOut := runInProcess(t, "device-slot", []string{"skill", "install", "--dir", targetDir, "--version"}, nil, t.TempDir())
	if code != 2 || errOut != "" {
		t.Fatalf("native mixed --version: code=%d err=%q out=%q, want 2", code, errOut, out)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "device-slot", "SKILL.md")); !os.IsNotExist(err) {
		t.Fatalf("native --version executed mutating skill install!")
	}

	// Legacy adb-slot mode short-circuits to version without executing skill install.
	code, out, errOut = runInProcess(t, "adb-slot", []string{"skill", "install", "--dir", targetDir, "--version"}, nil, t.TempDir())
	if code != 0 || errOut != "" || !strings.Contains(out, `"version"`) {
		t.Fatalf("legacy --version: code=%d err=%q out=%q", code, errOut, out)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "device-slot", "SKILL.md")); !os.IsNotExist(err) {
		t.Fatalf("legacy --version executed mutating skill install!")
	}
}

func TestSkillInstallDryRunIdempotentAndPartialReport(t *testing.T) {
	targetDir := t.TempDir()
	code, out, errOut := runInProcess(t, "device-slot", []string{"skill", "install", "--dir", targetDir, "--dry-run"}, nil, t.TempDir())
	if code != 0 || errOut != "" {
		t.Fatalf("dry-run install failed: code=%d err=%q out=%q", code, errOut, out)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "device-slot", "SKILL.md")); !os.IsNotExist(err) {
		t.Fatalf("dry-run created file: %v", err)
	}

	code, out, errOut = runInProcess(t, "device-slot", []string{"skill", "install", "--dir", targetDir}, nil, t.TempDir())
	if code != 0 || errOut != "" || !strings.Contains(out, `"changed":true`) {
		t.Fatalf("install failed: code=%d err=%q out=%q", code, errOut, out)
	}
	// Repeat must report changed: false.
	code, out, errOut = runInProcess(t, "device-slot", []string{"skill", "install", "--dir", targetDir}, nil, t.TempDir())
	if code != 0 || errOut != "" || !strings.Contains(out, `"changed":false`) {
		t.Fatalf("repeat install should report changed:false: code=%d err=%q out=%q", code, errOut, out)
	}

	// Missing HOME without --dir must return exit 2 with runnable next_action (S6).
	code, out, errOut = runInProcess(t, "device-slot", []string{"skill", "install", "--dry-run"}, nil, "")
	if code != 2 || errOut != "" || !strings.Contains(out, `"next_action":"device-slot skill install --help"`) {
		t.Fatalf("empty HOME install: code=%d err=%q out=%q", code, errOut, out)
	}

	// Partial failure preserves achieved targets and sets meta.complete=false (S5).
	partialHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(partialHome, ".claude", "skills", "device-slot", "SKILL.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = runInProcess(t, "device-slot", []string{"skill", "install"}, nil, partialHome)
	if code != 1 || errOut != "" {
		t.Fatalf("partial install: code=%d err=%q out=%q", code, errOut, out)
	}
	var partialDoc struct {
		OK      bool `json:"ok"`
		Changed bool `json:"changed"`
		Error   struct {
			Code       string `json:"code"`
			NextAction string `json:"next_action"`
		} `json:"error"`
		Meta struct {
			Complete bool `json:"complete"`
		} `json:"meta"`
		Data struct {
			Targets []struct {
				Status string `json:"status"`
			} `json:"targets"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &partialDoc); err != nil {
		t.Fatalf("invalid partial JSON: %v (%s)", err, out)
	}
	if partialDoc.OK || !partialDoc.Changed || partialDoc.Meta.Complete || len(partialDoc.Data.Targets) != 2 {
		t.Fatalf("unexpected partial envelope: %+v (%s)", partialDoc, out)
	}
	if partialDoc.Error.NextAction != "device-slot skill install --help" {
		t.Fatalf("partial install error missing runnable next_action: %+v", partialDoc.Error)
	}
	if partialDoc.Data.Targets[0].Status != "updated" || partialDoc.Data.Targets[1].Status != "failed" {
		t.Fatalf("unexpected target statuses: %+v", partialDoc.Data.Targets)
	}
}

func TestPanicWritesRedactedCrashDumpWithoutLeakingValuesOrPanicPayload(t *testing.T) {
	stateDir := t.TempDir()
	reg := Build()
	reg.Verbs = append(reg.Verbs, &registry.Verb{
		Path:    []string{"boom"},
		Summary: "test panic",
		Flags:   []registry.Flag{{Name: "token", Kind: registry.FlagString, Input: "path", Help: "secret"}},
		Run: func(_ *registry.Env, in registry.Input) (registry.Result, error) {
			panic("secret-panic-" + in.Str("token"))
		},
	})
	var out, errBuf bytes.Buffer
	code := Execute(reg, Process{
		Argv0: "device-slot",
		Args:  []string{"boom", "--token", "super_secret_val"},
		Getenv: func(k string) string {
			if k == "DEVICE_SLOT_STATE_DIR" {
				return stateDir
			}
			if k == "AGENT_TRACE_ID" {
				return "trace-123"
			}
			return ""
		},
		Now:     func() time.Time { return time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC) },
		Streams: envelope.Streams{Out: &out, Err: &errBuf},
	})
	if code != 1 {
		t.Fatalf("panic exit = %d, want 1", code)
	}
	if errBuf.Len() != 0 {
		t.Fatalf("unexpected stderr: %q", errBuf.String())
	}
	if strings.Contains(out.String(), "super_secret_val") || strings.Contains(out.String(), "secret-panic") {
		t.Fatalf("stdout leaked panic payload: %s", out.String())
	}
	if !strings.Contains(out.String(), `"next_action":"device-slot --help"`) {
		t.Fatalf("panic envelope missing runnable next_action: %s", out.String())
	}
	crashBytes, err := os.ReadFile(filepath.Join(stateDir, "crash", "last-crash.json"))
	if err != nil {
		t.Fatalf("crash dump missing: %v", err)
	}
	crashStr := string(crashBytes)
	if strings.Contains(crashStr, "super_secret_val") || strings.Contains(crashStr, "secret-panic") {
		t.Fatalf("crash dump leaked secret or panic payload: %s", crashStr)
	}
	if !strings.Contains(crashStr, `"trace-123"`) || !strings.Contains(crashStr, `"command": "boom"`) || !strings.Contains(crashStr, `"token"`) {
		t.Fatalf("crash dump missing safe metadata: %s", crashStr)
	}

	// Also prove a dash-prefixed value in raw argv never enters the dump (S1).
	reg2 := Build()
	reg2.Verbs = append(reg2.Verbs, &registry.Verb{
		Path:            []string{"boomdash"},
		Summary:         "test panic with dash arg",
		PassThroughArgs: true,
		Run: func(*registry.Env, registry.Input) (registry.Result, error) {
			panic("--synthetic-secret-marker")
		},
	})
	out.Reset()
	errBuf.Reset()
	code = Execute(reg2, Process{
		Argv0: "device-slot",
		Args:  []string{"boomdash", "--", "--synthetic-secret-marker"},
		Getenv: func(k string) string {
			if k == "DEVICE_SLOT_STATE_DIR" {
				return stateDir
			}
			return ""
		},
		Now:     func() time.Time { return time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC) },
		Streams: envelope.Streams{Out: &out, Err: &errBuf},
	})
	if code != 1 {
		t.Fatalf("panic exit = %d, want 1", code)
	}
	crashBytes, err = os.ReadFile(filepath.Join(stateDir, "crash", "last-crash.json"))
	if err != nil {
		t.Fatalf("crash dump missing: %v", err)
	}
	if strings.Contains(string(crashBytes), "synthetic-secret-marker") || strings.Contains(out.String(), "synthetic-secret-marker") {
		t.Fatalf("dash-prefixed value leaked: out=%s dump=%s", out.String(), crashBytes)
	}
}

func runInProcessTTY(t *testing.T, argv0 string, args []string) (int, string, string) {
	t.Helper()
	var out, errBuf bytes.Buffer
	code := Execute(BuildFor(ProgramFromArgv0(argv0)), Process{
		Argv0:   argv0,
		Args:    args,
		Home:    "/nonexistent",
		Cwd:     t.TempDir(),
		Now:     func() time.Time { return time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC) },
		Streams: envelope.Streams{Out: &out, Err: &errBuf, OutTTY: true},
	})
	return code, out.String(), errBuf.String()
}

// TestBareInvocationPrintsHelpOrSchema pins the agent-cli-design rule that a
// bare invocation is a help request: root help in text mode, the full schema in
// JSON mode, exit 0, and never a usage error, for both program names.
func TestBareInvocationPrintsHelpOrSchema(t *testing.T) {
	for _, argv0 := range []string{"device-slot", "adb-slot"} {
		t.Run(argv0, func(t *testing.T) {
			for _, tc := range []struct {
				name string
				run  func() (int, string, string)
			}{
				{"tty", func() (int, string, string) { return runInProcessTTY(t, argv0, nil) }},
				{"pretty", func() (int, string, string) { return runInProcess(t, argv0, []string{"--pretty"}, nil, "/nonexistent") }},
			} {
				code, out, errOut := tc.run()
				if code != 0 || errOut != "" {
					t.Fatalf("%s: bare text invocation: code=%d err=%q out=%q", tc.name, code, errOut, out)
				}
				if !strings.Contains(out, "Usage: "+argv0+" ") || strings.Contains(out, "missing command") {
					t.Fatalf("%s: bare text invocation did not print root help:\n%s", tc.name, out)
				}
			}
			type envelopeDoc struct {
				OK   bool            `json:"ok"`
				Data json.RawMessage `json:"data"`
				Meta struct {
					Command string `json:"command"`
				} `json:"meta"`
			}
			decode := func(label, out string) envelopeDoc {
				var doc envelopeDoc
				if err := json.Unmarshal([]byte(out), &doc); err != nil {
					t.Fatalf("%s: invalid JSON: %v\n%s", label, err, out)
				}
				return doc
			}
			code, out, errOut := runInProcess(t, argv0, []string{"schema"}, nil, "/nonexistent")
			if code != 0 || errOut != "" {
				t.Fatalf("schema: code=%d err=%q", code, errOut)
			}
			want := decode("schema", out)
			for _, args := range [][]string{nil, {"--json"}} {
				code, out, errOut := runInProcess(t, argv0, args, nil, "/nonexistent")
				if code != 0 || errOut != "" {
					t.Fatalf("bare JSON invocation %v: code=%d err=%q out=%q", args, code, errOut, out)
				}
				doc := decode(fmt.Sprintf("bare JSON invocation %v", args), out)
				if !doc.OK || doc.Meta.Command != "help" {
					t.Fatalf("bare JSON invocation %v: want ok help envelope, got %s", args, out)
				}
				// The full schema, not a subset: data equals `<program> schema`.
				if !bytes.Equal(doc.Data, want.Data) {
					t.Fatalf("bare JSON invocation %v: data differs from `%s schema`:\n%s", args, argv0, out)
				}
			}
		})
	}
}

// TestHelpRootListsGroupsNotSubcommands keeps root help scannable: each command
// group is one "<group> <command>" row instead of every subcommand joined with
// "|", and every group still appears.
func TestHelpRootListsGroupsNotSubcommands(t *testing.T) {
	for _, prog := range []string{registry.DefaultProgram, registry.LegacyProgram} {
		reg := BuildFor(prog)
		text := reg.HelpRoot()
		if strings.Contains(text, "|") {
			t.Fatalf("%s root help joins subcommands with '|':\n%s", prog, text)
		}
		for _, g := range reg.Groups {
			if !strings.Contains(text, "\n  "+g.Name+" <command> ") {
				t.Errorf("%s root help is missing group row %q:\n%s", prog, g.Name+" <command>", text)
			}
		}
	}
}
