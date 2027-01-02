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
	if _, err := r.Parse([]string{"ls", "--json", "--pretty"}); err == nil {
		t.Fatal("expected trailing --json --pretty to fail")
	} else if e := envelope.As(err); e.Code != envelope.CodeUsageError || e.ExitStatus() != 2 {
		t.Fatalf("got %s/%d, want usage_error/2", e.Code, e.ExitStatus())
	}
}

func TestGlobalFlagsAcceptedAnywhereBeforeDoubleDash(t *testing.T) {
	r := testRegistry()
	cases := []struct {
		name     string
		args     []string
		wantVerb string
		wantLim  int
		wantTail []string
		wantJSON bool
		wantNoIn bool
		wantHelp bool
	}{
		{
			name:     "before_verb",
			args:     []string{"--json", "--no-input", "ls", "--limit", "3"},
			wantVerb: "ls", wantLim: 3, wantJSON: true, wantNoIn: true,
		},
		{
			name:     "after_verb_before_flags",
			args:     []string{"ls", "--json", "--limit", "3", "--no-input"},
			wantVerb: "ls", wantLim: 3, wantJSON: true, wantNoIn: true,
		},
		{
			name:     "after_all_flags",
			args:     []string{"ls", "--limit", "3", "--json"},
			wantVerb: "ls", wantLim: 3, wantJSON: true,
		},
		{
			name:     "group_default_after_verb",
			args:     []string{"skill", "--json"},
			wantVerb: "skill.show", wantJSON: true,
		},
		{
			name:     "between_group_and_subverb",
			args:     []string{"skill", "--json", "show"},
			wantVerb: "skill.show", wantJSON: true,
		},
		{
			name:     "after_group_subverb",
			args:     []string{"skill", "show", "--json"},
			wantVerb: "skill.show", wantJSON: true,
		},
		{
			name:     "passthrough_before_double_dash_preserves_tail",
			args:     []string{"exec", "--slot", "emulator-5554", "--json", "--", "adb", "--json", "--pretty"},
			wantVerb: "exec", wantJSON: true, wantTail: []string{"adb", "--json", "--pretty"},
		},
		{
			name:     "help_and_json_in_trailing_order",
			args:     []string{"ls", "--help", "--json"},
			wantVerb: "ls", wantJSON: true, wantHelp: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inv, err := r.Parse(tc.args)
			if err != nil {
				t.Fatalf("Parse(%v) error: %v", tc.args, err)
			}
			if inv.Verb == nil || inv.Verb.ID() != tc.wantVerb {
				t.Fatalf("verb = %v, want %s", inv.Verb, tc.wantVerb)
			}
			if inv.Globals.JSON != tc.wantJSON || inv.Globals.NoInput != tc.wantNoIn || inv.Globals.Help != tc.wantHelp {
				t.Fatalf("globals = %+v, want json=%v noInput=%v help=%v", inv.Globals, tc.wantJSON, tc.wantNoIn, tc.wantHelp)
			}
			if tc.wantLim != 0 && inv.Input.Int("limit") != tc.wantLim {
				t.Fatalf("limit = %d, want %d", inv.Input.Int("limit"), tc.wantLim)
			}
			if len(tc.wantTail) > 0 {
				got := inv.Input.Tail()
				if len(got) != len(tc.wantTail) {
					t.Fatalf("tail = %v, want %v", got, tc.wantTail)
				}
				for i := range tc.wantTail {
					if got[i] != tc.wantTail[i] {
						t.Fatalf("tail[%d] = %q, want %q", i, got[i], tc.wantTail[i])
					}
				}
			}
		})
	}
}

func TestListReachesLs(t *testing.T) {
	run := func(*Env, Input) (Result, error) { return Result{}, nil }
	verb := func(path ...string) *Verb { return &Verb{Path: path, Run: run} }
	for _, tc := range []struct {
		name   string
		groups []Group
		verbs  []*Verb
		words  []string
		want   string // "" is an unknown command
	}{
		{"top level", nil, []*Verb{verb("ls")}, []string{"list"}, "ls"},
		{"in a group", []Group{{Name: "g"}}, []*Verb{verb("g", "ls")}, []string{"g", "list"}, "g.ls"},
		{"a verb of that name", nil, []*Verb{verb("ls"), verb("list")}, []string{"list"}, "list"},
		{"an alias of that name", nil, []*Verb{verb("ls"), {Path: []string{"show"}, Aliases: []string{"list"}, Run: run}}, []string{"list"}, "show"},
		{"a group of that name", []Group{{Name: "list"}}, []*Verb{verb("ls"), verb("list", "add")}, []string{"list", "add"}, "list.add"},
		{"nothing that lists", nil, []*Verb{verb("show")}, []string{"list"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &Registry{Groups: tc.groups, Verbs: tc.verbs}
			if err := r.Validate(); err != nil {
				t.Fatal(err)
			}
			inv, err := r.Parse(tc.words)
			got := ""
			if inv.Verb != nil {
				got = inv.Verb.ID()
			}
			if got != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("%v reached %q (%v), want %q", tc.words, got, err, tc.want)
			}
		})
	}
}
