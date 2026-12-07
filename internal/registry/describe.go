package registry

import (
	"fmt"
	"strings"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
)

// Signature renders "skill install [--dry-run]".
func (v *Verb) Signature() string {
	parts := append([]string(nil), v.Path...)
	for _, a := range v.Args {
		if a.Required {
			parts = append(parts, "<"+a.Name+">")
		} else {
			parts = append(parts, "["+a.Name+"]")
		}
	}
	for _, f := range v.Flags {
		s := f.primary()
		if f.Kind != FlagBool {
			s += " <" + valueName(f) + ">"
		}
		parts = append(parts, "["+s+"]")
	}
	if v.PassThroughArgs {
		parts = append(parts, "-- <cmd...>")
	}
	return strings.Join(parts, " ")
}

func valueName(f Flag) string {
	switch f.Kind {
	case FlagString:
		return string(f.Input)
	case FlagDuration:
		return "duration"
	case FlagInt, FlagUint64:
		return "n"
	}
	return ""
}

func flagLine(f Flag) string {
	s := strings.Join(f.Spellings(), ", ")
	if f.Kind != FlagBool {
		s += " <" + valueName(f) + ">"
	}
	help := f.Help
	if f.Default != "" {
		help += " (default " + f.Default + ")"
	}
	return fmt.Sprintf("  %-26s %s\n", s, help)
}

// HelpRoot renders `<program> --help`.
func (r *Registry) HelpRoot() string {
	prog := r.prog()
	var b strings.Builder
	if prog == LegacyProgram {
		fmt.Fprintf(&b, "%s coordinates exclusive Android device slot leases with per-slot fencing.\n\n", prog)
	} else {
		fmt.Fprintf(&b, "%s coordinates exclusive Android and iOS device slot leases with per-slot fencing.\n\n", prog)
	}
	fmt.Fprintf(&b, "Usage: %s [global flags] <command> [args]\n\nCommands:\n", prog)
	done := map[string]bool{}
	for _, v := range r.Verbs {
		if len(v.Path) == 1 {
			name := v.Path[0]
			if len(v.Aliases) > 0 {
				name += " (" + strings.Join(v.Aliases, ", ") + ")"
			}
			fmt.Fprintf(&b, "  %-26s %s\n", name, v.Summary)
			continue
		}
		g := v.Path[0]
		if done[g] {
			continue
		}
		done[g] = true
		// List the group, not every subcommand: `<group> --help` names them.
		fmt.Fprintf(&b, "  %-26s %s\n", g+" <command>", r.group(g).Summary)
	}
	b.WriteString("\nGlobal flags:\n")
	for _, f := range GlobalFlags {
		b.WriteString(flagLine(f))
	}
	fmt.Fprintf(&b, "\nOff a terminal (or with --json) every command prints one JSON envelope on stdout.\n")
	fmt.Fprintf(&b, "Machine-readable commands: %s schema; exit codes: %s schema errors.\n", prog, prog)
	fmt.Fprintf(&b, "Help for one command or group: %s <command> --help\n", prog)
	return b.String()
}

// HelpGroup renders `<program> <group> --help`.
func (r *Registry) HelpGroup(name string) string {
	prog := r.prog()
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s: %s\n\nCommands:\n", prog, name, r.group(name).Summary)
	for _, v := range r.GroupVerbs(name) {
		def := ""
		if v.GroupDefault {
			def = " (default)"
		}
		fmt.Fprintf(&b, "  %-26s %s%s\n", v.Path[1], v.Summary, def)
	}
	fmt.Fprintf(&b, "\nHelp for one command: %s %s <command> --help\n", prog, name)
	return b.String()
}

// HelpVerb renders `<program> <verb> --help`.
func (v *Verb) HelpVerb(program string) string {
	if program == "" {
		program = DefaultProgram
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s\n\n%s\n", program, v.Signature(), v.Summary)
	if len(v.Args) > 0 {
		b.WriteString("\nArguments:\n")
		for _, a := range v.Args {
			fmt.Fprintf(&b, "  %-26s %s (%s: %s)\n", "<"+a.Name+">", a.Help, a.Kind, a.Kind.Describe())
		}
	}
	if len(v.Flags) > 0 {
		b.WriteString("\nFlags:\n")
		for _, f := range v.Flags {
			b.WriteString(flagLine(f))
		}
	}
	if c := v.Confirm; c != nil {
		when := ""
		if c.When != "" {
			when = " with --" + c.When
		}
		fmt.Fprintf(&b, "\nConfirmation: %s needs --%s repeating <%s>; -y/--yes does not count.\n",
			strings.TrimSpace(strings.Join(v.Path, " ")+when), c.Flag, c.Target)
	}
	if len(v.Guardrails) > 0 {
		b.WriteString("\nGuardrails:\n")
		for _, g := range v.Guardrails {
			fmt.Fprintf(&b, "  - %s\n", g)
		}
	}
	if len(v.Examples) > 0 {
		b.WriteString("\nExamples:\n")
		for _, e := range v.Examples {
			fmt.Fprintf(&b, "  %s\n", e)
		}
	}
	return b.String()
}

// ArgSchema and FlagSchema are the machine forms of Arg and Flag.
type ArgSchema struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Required bool   `json:"required"`
	Help     string `json:"help"`
}

type FlagSchema struct {
	Name      string   `json:"name"`
	Spellings []string `json:"spellings"`
	Kind      FlagKind `json:"kind"`
	Input     string   `json:"input,omitempty"`
	Default   string   `json:"default,omitempty"`
	Min       *int     `json:"min,omitempty"`
	Max       *int     `json:"max,omitempty"`
	Help      string   `json:"help"`
}

func flagSchema(f Flag) FlagSchema {
	s := FlagSchema{Name: f.Name, Spellings: f.Spellings(), Kind: f.Kind, Input: string(f.Input), Default: f.Default, Help: f.Help}
	if f.Kind == FlagInt || f.Kind == FlagUint64 {
		lo, hi := f.Min, f.Max
		s.Min = &lo
		if hi != 0 {
			s.Max = &hi
		}
	}
	return s
}

// VerbSchema is the machine description of one verb.
type VerbSchema struct {
	ID             string       `json:"id"`
	Command        string       `json:"command"`
	Usage          string       `json:"usage"`
	Summary        string       `json:"summary"`
	Aliases        []string     `json:"aliases,omitempty"`
	Mutating       bool         `json:"mutating"`
	Idempotent     bool         `json:"idempotent"`
	SupportsDryRun bool         `json:"supports_dry_run"`
	Output         Output       `json:"output"`
	Confirm        *Confirm     `json:"confirm,omitempty"`
	Args           []ArgSchema  `json:"args"`
	Flags          []FlagSchema `json:"flags"`
	Guardrails     []string     `json:"guardrails"`
	Examples       []string     `json:"examples"`
}

func (v *Verb) schema(program string) VerbSchema {
	if program == "" {
		program = DefaultProgram
	}
	out := v.Output
	if out == "" {
		out = OutputEnvelope
	}
	s := VerbSchema{
		ID: v.ID(), Command: v.Command(program), Usage: program + " " + v.Signature(), Summary: v.Summary,
		Aliases: v.Aliases, Mutating: v.Mutating, Idempotent: v.Idempotent || !v.Mutating,
		SupportsDryRun: v.SupportsDryRun(), Output: out, Confirm: v.Confirm,
		Args: []ArgSchema{}, Flags: []FlagSchema{}, Guardrails: nonNil(v.Guardrails), Examples: nonNil(v.Examples),
	}
	for _, a := range v.Args {
		s.Args = append(s.Args, ArgSchema{Name: a.Name, Kind: string(a.Kind), Required: a.Required, Help: a.Help})
	}
	for _, f := range v.Flags {
		s.Flags = append(s.Flags, flagSchema(f))
	}
	return s
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// Schema is `<program> schema`: every verb, global flags, input kinds, and
// stream contract. Keeps both `commands` (array) and `verbs` (map) plus
// `slot_source` for adb-slot schema parity.
type Schema struct {
	Name            string                `json:"name"`
	CLI             string                `json:"cli"`
	Version         string                `json:"version"`
	EnvelopeVersion int                   `json:"envelope_version"`
	ErrorMode       string                `json:"error_mode"`
	SlotSource      string                `json:"slot_source"`
	GlobalFlags     []FlagSchema          `json:"global_flags"`
	InputKinds      map[string]string     `json:"input_kinds"`
	Commands        []VerbSchema          `json:"commands"`
	Verbs           map[string]VerbSchema `json:"verbs"`
}

// ErrorsSchema is `<program> schema errors`.
type ErrorsSchema struct {
	ExitCodes []envelope.ExitClass                   `json:"exit_codes"`
	Codes     []envelope.CodeInfo                    `json:"codes"`
	Errors    map[envelope.Code]envelope.CodeSummary `json:"errors"`
}

// LegacyExitClass matches adb-slot's published exit_codes object entry.
type LegacyExitClass struct {
	Name    string `json:"name"`
	Meaning string `json:"meaning"`
}

// LegacyCodeSummary matches adb-slot's published errors map entry.
type LegacyCodeSummary struct {
	Exit      int  `json:"exit"`
	Retryable bool `json:"retryable"`
}

// LegacyErrorsSchema is `adb-slot schema errors` (spec §8.1).
type LegacyErrorsSchema struct {
	ExitCodes map[string]LegacyExitClass          `json:"exit_codes"`
	Errors    map[envelope.Code]LegacyCodeSummary `json:"errors"`
}

// LegacySchema is `adb-slot schema`, preserving adb-slot's top-level exit_codes
// object and error map alongside the registry declarations.
type LegacySchema struct {
	Schema
	ExitCodes map[string]LegacyExitClass          `json:"exit_codes"`
	Errors    map[envelope.Code]LegacyCodeSummary `json:"errors"`
}

// SchemaAll describes the whole registry without touching config, state, or network.
func (r *Registry) SchemaAll(version string) any {
	prog := r.prog()
	s := Schema{
		Name:            prog,
		CLI:             prog,
		Version:         version,
		EnvelopeVersion: envelope.Version,
		ErrorMode:       "stdout_envelope: every result, failures included, is one JSON envelope on stdout; stderr stays empty. Exceptions: (1) --pretty, lease --export-env, and interactive TTY print text on stdout and diagnostics on stderr with stdout empty, unless --json; (2) output \"passthrough\" (exec) streams child stdio verbatim and returns the child exit status once launched, while --dry-run previews and pre-launch failures use the standard envelope/text format",
		SlotSource:      "config_or_autodiscovery",
		GlobalFlags:     []FlagSchema{},
		InputKinds:      map[string]string{},
		Commands:        []VerbSchema{},
		Verbs:           map[string]VerbSchema{},
	}
	for _, f := range GlobalFlags {
		s.GlobalFlags = append(s.GlobalFlags, flagSchema(f))
	}
	for _, k := range sanitize.Kinds() {
		s.InputKinds[string(k)] = k.Describe()
	}
	for _, v := range r.Verbs {
		vs := v.schema(prog)
		s.Commands = append(s.Commands, vs)
		s.Verbs[v.ID()] = vs
		if v.GroupDefault && len(v.Path) == 2 {
			// Expose group default (e.g. "skill") directly in verbs map for adb-slot parity.
			s.Verbs[v.Path[0]] = vs
		}
	}
	if prog == LegacyProgram {
		leg := LegacySchemaErrors()
		return LegacySchema{
			Schema:    s,
			ExitCodes: leg.ExitCodes,
			Errors:    leg.Errors,
		}
	}
	return s
}

// SchemaErrors returns the native device-slot closed exit-code and error-code table.
func SchemaErrors() ErrorsSchema {
	return ErrorsSchema{
		ExitCodes: envelope.ExitClasses(),
		Codes:     envelope.Codes(),
		Errors:    envelope.CodeMap(),
	}
}

// LegacySchemaErrors returns the exact adb-slot exit map {0,1,2,4,5,6} and
// legacy error-code map (spec §8.1).
func LegacySchemaErrors() LegacyErrorsSchema {
	exitMap := map[string]LegacyExitClass{
		"0": {Name: "ok", Meaning: "Success, dry-run preview, or idempotent no-op"},
		"1": {Name: "runtime", Meaning: "Runtime or adb failure"},
		"2": {Name: "usage", Meaning: "Usage error, invalid input/config/duration, or missing confirmation"},
		"4": {Name: "not_found", Meaning: "Slot serial or lease not found"},
		"5": {Name: "conflict", Meaning: "Pool locked, no free slot, slot offline, already leased, or held by another"},
		"6": {Name: "guard", Meaning: "Unattended guard refused --force release"},
	}
	legacyCodes := []envelope.Code{
		envelope.CodeAdbUnavailable,
		envelope.CodeInternal,
		envelope.CodeInvalidInput,
		envelope.CodeUsageError,
		envelope.CodeConfirmationRequired,
		envelope.CodeNotFound,
		envelope.CodeResourceLocked,
		envelope.CodeAlreadyLeased,
		envelope.CodeNoFreeSlot,
		envelope.CodeSlotOffline,
		envelope.CodeHeldByOther,
		envelope.CodeGuardRefused,
	}
	full := envelope.CodeMap()
	errMap := make(map[envelope.Code]LegacyCodeSummary, len(legacyCodes))
	for _, c := range legacyCodes {
		info := full[c]
		errMap[c] = LegacyCodeSummary{Exit: info.Exit, Retryable: info.Retryable}
	}
	return LegacyErrorsSchema{
		ExitCodes: exitMap,
		Errors:    errMap,
	}
}

// SchemaOf describes one target: "errors", a verb id ("skill.install"), or a
// group name (its verbs).
func (r *Registry) SchemaOf(target string) (any, error) {
	prog := r.prog()
	if target == "errors" {
		if prog == LegacyProgram {
			return LegacySchemaErrors(), nil
		}
		return SchemaErrors(), nil
	}
	if v := r.Find(strings.Split(target, ".")...); v != nil {
		return v.schema(prog), nil
	}
	if r.group(target) != nil {
		var out []VerbSchema
		for _, v := range r.GroupVerbs(target) {
			out = append(out, v.schema(prog))
		}
		return map[string]any{"commands": out}, nil
	}
	var ids []string
	for _, v := range r.Verbs {
		ids = append(ids, v.ID())
	}
	return nil, envelope.New(envelope.CodeNotFound, "unknown schema topic %q; targets: errors, %s", target, strings.Join(ids, ", ")).
		WithNextAction(prog + " schema")
}

// SkillSection is one generated block of SKILL.md.
type SkillSection struct {
	Name string
	Body string
}

// SkillSections renders the parts of SKILL.md that must match the binary:
// commands, global flags, and exit codes.
func (r *Registry) SkillSections() []SkillSection {
	prog := r.prog()
	var cmds strings.Builder
	for _, v := range r.Verbs {
		var tags []string
		if v.Mutating {
			tags = append(tags, "mutating")
		} else {
			tags = append(tags, "read-only")
		}
		if v.SupportsDryRun() {
			tags = append(tags, "--dry-run")
		}
		if v.Confirm != nil {
			tags = append(tags, "needs --"+v.Confirm.Flag)
		}
		fmt.Fprintf(&cmds, "- `%s %s` — %s (%s)\n", prog, v.Signature(), v.Summary, strings.Join(tags, ", "))
		for _, a := range v.Args {
			fmt.Fprintf(&cmds, "  - `<%s>` (%s): %s\n", a.Name, a.Kind, a.Help)
		}
		for _, f := range v.Flags {
			fmt.Fprintf(&cmds, "  - `%s`: %s\n", strings.Join(f.Spellings(), "`, `"), f.Help)
		}
	}
	var globals strings.Builder
	for _, f := range GlobalFlags {
		name := strings.Join(f.Spellings(), "`, `")
		if f.Kind != FlagBool {
			name += " <" + valueName(f) + ">"
		}
		fmt.Fprintf(&globals, "- `%s`: %s\n", name, f.Help)
	}
	var exits strings.Builder
	exits.WriteString("| exit | class | meaning |\n|---|---|---|\n")
	for _, c := range envelope.ExitClasses() {
		fmt.Fprintf(&exits, "| %d | %s | %s |\n", c.Exit, c.Name, c.Meaning)
	}
	exits.WriteString("\n| code | exit | retryable | meaning |\n|---|---|---|---|\n")
	for _, c := range envelope.Codes() {
		fmt.Fprintf(&exits, "| `%s` | %d | %t | %s |\n", c.Code, c.Exit, c.Retryable, c.Description)
	}
	return []SkillSection{
		{Name: "commands", Body: cmds.String()},
		{Name: "global-flags", Body: globals.String()},
		{Name: "exit-codes", Body: exits.String()},
	}
}
