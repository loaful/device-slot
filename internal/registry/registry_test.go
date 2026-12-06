package registry

import (
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
)

func testRegistry() *Registry {
	r := &Registry{
		Program: DefaultProgram,
		Groups:  []Group{{Name: "skill", Summary: "skills"}},
		Verbs: []*Verb{
			{
				Path:    []string{"ls"},
				Aliases: []string{"status"},
				Summary: "list slots",
				Flags: []Flag{
					{Name: "fields", Kind: FlagString, Input: sanitize.Fields, Help: "fields"},
					{Name: "limit", Kind: FlagInt, Min: 1, Help: "limit"},
				},
				Run: func(*Env, Input) (Result, error) { return Result{}, nil },
			},
			{
				Path:    []string{"release"},
				Summary: "release slot",
				Args:    []Arg{{Name: "serial", Kind: sanitize.ID, Help: "serial"}},
				Flags: []Flag{
					{Name: "force", Kind: FlagBool, Help: "force"},
					{Name: "confirm", Kind: FlagString, Input: sanitize.ID, Help: "confirm"},
					{Name: "dry-run", Kind: FlagBool, Help: "dry run"},
				},
				Confirm: &Confirm{Flag: "confirm", Target: "serial", When: "force"},
				Run:     func(*Env, Input) (Result, error) { return Result{}, nil },
			},
			{
				Path:            []string{"exec"},
				Summary:         "exec command",
				PassThroughArgs: true,
				Flags: []Flag{
					{Name: "slot", Kind: FlagString, Input: sanitize.ID, Help: "slot"},
					{Name: "ttl", Kind: FlagDuration, Default: "30m", MinDur: time.Second, MaxDur: 4 * time.Hour, Help: "ttl"},
				},
				Run: func(*Env, Input) (Result, error) { return Result{}, nil },
			},
			{
				Path:         []string{"skill", "show"},
				Summary:      "show skill",
				GroupDefault: true,
				Run:          func(*Env, Input) (Result, error) { return Result{}, nil },
			},
		},
	}
	if err := r.Validate(); err != nil {
		panic(err)
	}
	return r
}

func TestParseAliasAndPassThroughArgs(t *testing.T) {
	r := testRegistry()
	inv, err := r.Parse([]string{"status", "--limit", "2"})
	if err != nil {
		t.Fatalf("parse status alias: %v", err)
	}
	if inv.Verb.ID() != "ls" || inv.Input.Int("limit") != 2 {
		t.Fatalf("got verb=%s limit=%d", inv.Verb.ID(), inv.Input.Int("limit"))
	}

	// Global flags after "--" must pass through literally into Tail() for exec.
	inv, err = r.Parse([]string{"exec", "--slot", "emulator-5554", "--", "mycmd", "--json", "-h", "-y", "--pretty"})
	if err != nil {
		t.Fatalf("parse exec: %v", err)
	}
	if inv.Globals.JSON || inv.Globals.Help || inv.Globals.Yes || inv.Globals.Pretty {
		t.Fatalf("globals leaked across '--': %+v", inv.Globals)
	}
	if inv.Input.Str("slot") != "emulator-5554" || inv.Input.Duration("ttl") != 30*time.Minute {
		t.Fatalf("unexpected flags: slot=%q ttl=%v", inv.Input.Str("slot"), inv.Input.Duration("ttl"))
	}
	wantTail := []string{"mycmd", "--json", "-h", "-y", "--pretty"}
	gotTail := inv.Input.Tail()
	if len(gotTail) != len(wantTail) {
		t.Fatalf("tail = %v, want %v", gotTail, wantTail)
	}
	for i := range wantTail {
		if gotTail[i] != wantTail[i] {
			t.Fatalf("tail[%d] = %q, want %q", i, gotTail[i], wantTail[i])
		}
	}
}

func TestConfirmationGateRefusesYesAndMismatch(t *testing.T) {
	r := testRegistry()
	for _, args := range [][]string{
		{"release", "emulator-5554", "--force", "-y"},
		{"release", "emulator-5554", "--force", "--yes"},
		{"release", "emulator-5554", "--force", "--confirm", "other-5556"},
		{"release", "--force"},
	} {
		inv, err := r.Parse(args)
		if err != nil {
			t.Fatalf("parse %v failed unexpectedly: %v", args, err)
		}
		err = inv.Verb.Gate(DefaultProgram, inv.Input)
		if err == nil {
			t.Fatalf("gate %v succeeded, want confirmation_required", args)
		}
		if e := envelope.As(err); e.Code != envelope.CodeConfirmationRequired || e.ExitStatus() != 2 {
			t.Fatalf("gate %v got %s/%d, want confirmation_required/2", args, e.Code, e.ExitStatus())
		}
	}

	// Matching confirm succeeds.
	inv, err := r.Parse([]string{"release", "emulator-5554", "--force", "--confirm", "emulator-5554"})
	if err != nil {
		t.Fatalf("parse valid force: %v", err)
	}
	if err := inv.Verb.Gate(DefaultProgram, inv.Input); err != nil {
		t.Fatalf("valid confirm failed gate: %v", err)
	}

	// --dry-run skips confirmation gate.
	inv, err = r.Parse([]string{"release", "emulator-5554", "--force", "--dry-run"})
	if err != nil {
		t.Fatalf("parse dry-run force: %v", err)
	}
	if err := inv.Verb.Gate(DefaultProgram, inv.Input); err != nil {
		t.Fatalf("dry-run force failed gate: %v", err)
	}

	// Missing target arg must produce a runnable help next_action without shell placeholders (S6).
	inv, err = r.Parse([]string{"release", "--force"})
	if err != nil {
		t.Fatal(err)
	}
	gateErr := envelope.As(inv.Verb.Gate(DefaultProgram, inv.Input))
	if gateErr.NextAction != "device-slot release --help" {
		t.Fatalf("next_action = %q, want %q", gateErr.NextAction, "device-slot release --help")
	}
}

func TestConflictingGlobalsBeforeDoubleDashRejected(t *testing.T) {
	r := testRegistry()
	if _, err := r.Parse([]string{"--json", "--pretty", "ls", "--", "ignored"}); err == nil {
		t.Fatal("expected --json --pretty before -- to fail")
	} else if e := envelope.As(err); e.Code != envelope.CodeUsageError || e.ExitStatus() != 2 {
		t.Fatalf("got %s/%d, want usage_error/2", e.Code, e.ExitStatus())
	}
}
