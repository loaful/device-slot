// Package registry is the single declaration of every device-slot command.
// Parsing, input validation, confirmation gates, progressive help, `schema`,
// and the generated sections of SKILL.md all derive from it, so they cannot
// drift apart.
package registry

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
)

// DefaultProgram is the canonical binary name in help, schema, and next_action.
const DefaultProgram = "device-slot"

// FlagKind is the value type of a flag.
type FlagKind string

const (
	FlagBool     FlagKind = "bool"
	FlagString   FlagKind = "string"
	FlagDuration FlagKind = "duration"
	FlagInt      FlagKind = "int"
	FlagUint64   FlagKind = "uint64"
)

// Flag declares one option. A one-letter Name is spelled -N, a longer one
// --name; Short adds a one-letter alias.
type Flag struct {
	Name    string        `json:"name"`
	Short   string        `json:"short,omitempty"`
	Kind    FlagKind      `json:"kind"`
	Input   sanitize.Kind `json:"input,omitempty"`
	Default string        `json:"default,omitempty"`
	// Min and Max bound FlagInt / FlagUint64 (Max 0: no upper bound).
	Min int `json:"min,omitempty"`
	Max int `json:"max,omitempty"`
	// MinDur and MaxDur bound FlagDuration (MaxDur 0: no upper bound).
	MinDur time.Duration `json:"-"`
	MaxDur time.Duration `json:"-"`
	Help   string        `json:"help"`
}

// Spellings are the command-line forms of the flag.
//
//go:noinline
func (f Flag) Spellings() []string {
	out := []string{"--" + f.Name}
	if len(f.Name) == 1 {
		out = []string{"-" + f.Name}
	}
	if f.Short != "" {
		out = append([]string{"-" + f.Short}, out...)
	}
	return out
}

//go:noinline
func (f Flag) primary() string { s := f.Spellings(); return s[len(s)-1] }

// Arg declares one positional argument; its Kind validates the value.
type Arg struct {
	Name     string        `json:"name"`
	Kind     sanitize.Kind `json:"kind"`
	Required bool          `json:"required"`
	Help     string        `json:"help"`
}

// Confirm gates a destructive verb (R6): it runs only when Flag carries the
// target's value. -y/--yes never counts.
type Confirm struct {
	Flag   string `json:"flag"`
	Target string `json:"target,omitempty"`
	When   string `json:"when,omitempty"`
}

// Output selects how a successful verb prints off a terminal.
type Output string

const (
	// OutputEnvelope prints one JSON envelope off a TTY (the default).
	OutputEnvelope Output = "envelope"
	// OutputText prints the verb's text even off a TTY, unless --json.
	OutputText Output = "text"
	// OutputPassthrough streams a launched child's stdio verbatim and returns
	// the child's exit status; --dry-run previews and pre-launch errors use the
	// standard envelope/text format.
	OutputPassthrough Output = "passthrough"
)

// Verb is one command.
type Verb struct {
	Path       []string
	Aliases    []string
	Summary    string
	Mutating   bool
	Idempotent bool
	Args       []Arg
	Flags      []Flag
	// PassThroughArgs collects arguments after "--" into Input.Tail() without
	// rejecting unknown child flags or extra positional words (used by exec).
	PassThroughArgs bool
	Confirm         *Confirm
	Output          Output
	// ForceText opts both success and failure into text mode off a TTY unless
	// --json is passed (used for eval-oriented output like `lease --export-env`).
	ForceText    func(rawArgs []string, program string) bool
	GroupDefault bool
	Guardrails   []string
	Examples     []string
	Run          func(env *Env, in Input) (Result, error)
	Text         envelope.Renderer
}

// ID is the dotted command id ("skill.install").
//
//go:noinline
func (v *Verb) ID() string { return strings.Join(v.Path, ".") }

// Command is the command as typed ("device-slot skill install").
//
//go:noinline
func (v *Verb) Command(program string) string {
	if program == "" {
		program = DefaultProgram
	}
	return program + " " + strings.Join(v.Path, " ")
}

//go:noinline
func (v *Verb) flag(name string) *Flag {
	for i := range v.Flags {
		if v.Flags[i].Name == name {
			return &v.Flags[i]
		}
	}
	return nil
}

// SupportsDryRun reports whether the verb declares --dry-run.
func (v *Verb) SupportsDryRun() bool { return v.flag("dry-run") != nil }

// Group names the first word shared by several verbs.
type Group struct {
	Name    string
	Summary string
}

// Registry holds every group and verb in display order.
type Registry struct {
	Program string
	Groups  []Group
	Verbs   []*Verb
}

//go:noinline
func (r *Registry) prog() string {
	if r.Program != "" {
		return r.Program
	}
	return DefaultProgram
}

// Result is what a verb returns on success or partial outcome.
type Result struct {
	Data       any
	Warnings   []string
	Incomplete bool
	Transport  *envelope.TransportMeta
	// RawExit, when non-nil, means the verb streamed directly to caller stdio
	// (exec) and the dispatcher must exit with *RawExit without printing an
	// envelope.
	RawExit *int
	// Published, when set, is called once after the envelope was written,
	// with whether a success envelope reached stdout intact (the detach
	// handshake's `published`, spec §4.7).
	Published func(written bool)
}

// Env is what a verb may touch outside its input. Every resolution is lazy so
// zero-I/O verbs (schema, version, skill show) need no state, config, or PATH.
type Env struct {
	Program string
	// Args is the invocation's argv after the program name, as parsed; a
	// detachable verb's launcher hands it to its worker unchanged.
	Args     []string
	Getenv   func(string) string
	Environ  func() []string
	Home     string
	Cwd      string
	Now      func() time.Time
	TTY      bool
	Format   envelope.Format
	TraceID  string
	NoInput  bool
	Streams  envelope.Streams
	Registry *Registry
	// Services holds optional CLI-layer dependency overrides (e.g. test ADB/proc).
	Services any
}

// Globals are the flags every command accepts anywhere before "--".
type Globals struct {
	JSON    bool
	Pretty  bool
	NoInput bool
	Help    bool
	Version bool
	// Yes is -y/--yes: accepted and ignored; it never satisfies --confirm.
	Yes bool
}

// GlobalFlags declares the global flags for parsing, help, and schema.
var GlobalFlags = []Flag{
	{Name: "json", Kind: FlagBool, Help: "print one JSON envelope on stdout even at a terminal"},
	{Name: "pretty", Kind: FlagBool, Help: "print human text: data on stdout, diagnostics on stderr, even off a terminal"},
	{Name: "no-input", Kind: FlagBool, Help: "never prompt; fail with exit 2 instead"},
	{Name: "help", Short: "h", Kind: FlagBool, Help: "show help for the command"},
	{Name: "version", Short: "v", Kind: FlagBool, Help: "print build version"},
	{Name: "yes", Short: "y", Kind: FlagBool, Help: "accepted and ignored; it never confirms a destructive action (use --confirm)"},
}

// Input is a parsed, validated invocation of one verb.
type Input struct {
	given     map[string]bool
	args      map[string]string
	strs      map[string]string
	bools     map[string]bool
	durations map[string]time.Duration
	ints      map[string]int
	uints     map[string]uint64
	tail      []string
}

// Given reports whether flag name was explicitly passed on the command line.
//
//go:noinline
func (in Input) Given(name string) bool { return in.given[name] }

// GivenFlagNames returns the sorted parser-validated flag names that were set.
func (in Input) GivenFlagNames() []string {
	out := make([]string, 0, len(in.given))
	for k, ok := range in.given {
		if ok {
			out = append(out, k)
		}
	}
	// Insertion sort keeps this package free of extra imports; flag counts are tiny.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1] > out[j]; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	return out
}

// Arg returns a positional argument, or "".
//
//go:noinline
func (in Input) Arg(name string) string { return in.args[name] }

// Str returns a string flag, or its default.
//
//go:noinline
func (in Input) Str(name string) string { return in.strs[name] }

// Bool reports whether a bool flag was given.
//
//go:noinline
func (in Input) Bool(name string) bool { return in.bools[name] }

// Duration returns a duration flag, or its default.
//
//go:noinline
func (in Input) Duration(name string) time.Duration { return in.durations[name] }

// Int returns an int flag, or its default.
//
//go:noinline
func (in Input) Int(name string) int { return in.ints[name] }

// Uint64 returns a uint64 flag, or its default.
//
//go:noinline
func (in Input) Uint64(name string) uint64 { return in.uints[name] }

// Tail returns the literal arguments after "--" for PassThroughArgs verbs.
func (in Input) Tail() []string { return append([]string(nil), in.tail...) }

// Invocation is a parsed command line.
type Invocation struct {
	Verb    *Verb
	Group   string
	Input   Input
	Globals Globals
	// RawArgs preserves verb args when parsing fails after verb resolution so
	// forceText inspection (e.g. lease --export-env) still knows the stream mode.
	RawArgs []string
}

// Validate checks the declarations once; a failure is a bug in the table.
func (r *Registry) Validate() error {
	ids := map[string]bool{}
	aliases := map[string]bool{}
	groups := map[string]bool{}
	for _, g := range r.Groups {
		groups[g.Name] = true
	}
	defaults := map[string]int{}
	globals := map[string]bool{}
	for _, f := range GlobalFlags {
		for _, s := range f.Spellings() {
			globals[s] = true
		}
	}
	for _, v := range r.Verbs {
		id := v.ID()
		switch {
		case len(v.Path) == 0 || len(v.Path) > 2:
			return fmt.Errorf("verb %q: path must have 1 or 2 words", id)
		case ids[id]:
			return fmt.Errorf("duplicate verb %q", id)
		case v.Run == nil:
			return fmt.Errorf("%s: no Run", id)
		case len(v.Path) == 2 && !groups[v.Path[0]]:
			return fmt.Errorf("%s: group %q is not declared", id, v.Path[0])
		case len(v.Path) == 1 && groups[v.Path[0]]:
			return fmt.Errorf("%s: a verb cannot share its group's name", id)
		case v.GroupDefault && len(v.Path) != 2:
			return fmt.Errorf("%s: only a grouped verb can be its group's default", id)
		case v.Path[0] == "errors":
			return fmt.Errorf("%s: \"errors\" is reserved for `schema errors`", id)
		case v.Output != "" && v.Output != OutputEnvelope && v.Output != OutputText && v.Output != OutputPassthrough:
			return fmt.Errorf("%s: unknown output %q", id, v.Output)
		}
		for _, w := range v.Path {
			if sanitize.Check(sanitize.Name, w) != "" {
				return fmt.Errorf("%s: path word %q is not a command name", id, w)
			}
		}
		for _, a := range v.Aliases {
			if len(v.Path) != 1 {
				return fmt.Errorf("%s: aliases are supported on top-level verbs only", id)
			}
			if aliases[a] || ids[a] || groups[a] {
				return fmt.Errorf("%s: duplicate alias %q", id, a)
			}
			aliases[a] = true
		}
		ids[id] = true
		if v.GroupDefault {
			defaults[v.Path[0]]++
		}
		optional := false
		for _, a := range v.Args {
			if a.Kind.Describe() == "" {
				return fmt.Errorf("%s <%s>: undeclared input kind %q", id, a.Name, a.Kind)
			}
			if a.Required && optional {
				return fmt.Errorf("%s <%s>: a required arg cannot follow an optional one", id, a.Name)
			}
			optional = optional || !a.Required
		}
		for _, f := range v.Flags {
			if err := f.validate(); err != nil {
				return fmt.Errorf("%s: %v", id, err)
			}
			for _, s := range f.Spellings() {
				if globals[s] {
					return fmt.Errorf("%s: flag %s shadows a global flag", id, s)
				}
			}
		}
		if f := v.flag("dry-run"); f != nil && f.Kind != FlagBool {
			return fmt.Errorf("%s: --dry-run must be a bool flag", id)
		}
		if c := v.Confirm; c != nil {
			if f := v.flag(c.Flag); f == nil || f.Kind != FlagString {
				return fmt.Errorf("%s: confirm flag --%s must be a declared string flag", id, c.Flag)
			}
			if c.When != "" {
				if f := v.flag(c.When); f == nil || f.Kind != FlagBool {
					return fmt.Errorf("%s: confirm.when --%s must be a declared bool flag", id, c.When)
				}
			}
			if c.Target != "" && v.arg(c.Target) == nil {
				return fmt.Errorf("%s: confirm target <%s> is not a declared arg", id, c.Target)
			}
		}
	}
	for g, n := range defaults {
		if n > 1 {
			return fmt.Errorf("group %s has %d default verbs", g, n)
		}
	}
	return nil
}

func (f Flag) validate() error {
	switch f.Kind {
	case FlagBool:
		if f.Default != "" {
			return fmt.Errorf("--%s: a bool flag has no default", f.Name)
		}
	case FlagString:
		if f.Input.Describe() == "" {
			return fmt.Errorf("--%s: a string flag needs an input kind", f.Name)
		}
		if f.Default != "" && sanitize.Check(f.Input, f.Default) != "" {
			return fmt.Errorf("--%s: default %q fails its input kind", f.Name, f.Default)
		}
	case FlagDuration:
		if f.Default != "" {
			if _, err := sanitize.ParseDuration(f.Default, f.MinDur, f.MaxDur); err != nil {
				return fmt.Errorf("--%s: default %v", f.Name, err)
			}
		}
	case FlagInt:
		if f.Default != "" {
			if _, err := f.parseInt(f.Default); err != nil {
				return fmt.Errorf("--%s: default %v", f.Name, err)
			}
		}
	case FlagUint64:
		if f.Default != "" {
			if _, err := f.parseUint64(f.Default); err != nil {
				return fmt.Errorf("--%s: default %v", f.Name, err)
			}
		}
	default:
		return fmt.Errorf("--%s: unknown kind %q", f.Name, f.Kind)
	}
	if len(f.Short) > 1 || len(f.Name) < 1 {
		return fmt.Errorf("--%s: bad name or short alias", f.Name)
	}
	return nil
}

func (f Flag) parseInt(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n < f.Min || (f.Max != 0 && n > f.Max) {
		if f.Max != 0 {
			return 0, fmt.Errorf("must be an integer from %d to %d, got %q", f.Min, f.Max, s)
		}
		return 0, fmt.Errorf("must be an integer of at least %d, got %q", f.Min, s)
	}
	return n, nil
}

func (f Flag) parseUint64(s string) (uint64, error) {
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil || (f.Min > 0 && n < uint64(f.Min)) || (f.Max > 0 && n > uint64(f.Max)) {
		if f.Max > 0 {
			return 0, fmt.Errorf("must be an unsigned integer from %d to %d, got %q", f.Min, f.Max, s)
		}
		return 0, fmt.Errorf("must be an unsigned integer of at least %d, got %q", f.Min, s)
	}
	return n, nil
}

func (v *Verb) arg(name string) *Arg {
	for i := range v.Args {
		if v.Args[i].Name == name {
			return &v.Args[i]
		}
	}
	return nil
}

// Find returns the verb with this path or single-word alias, or nil. The word
// `list` also reaches what is called `ls`, unless it names a command or a group
// itself; help, schema, and every output go on saying `ls`.
func (r *Registry) Find(path ...string) *Verb {
	if v := r.named(path...); v != nil {
		return v
	}
	last := len(path) - 1
	if last < 0 || path[last] != "list" || (last == 0 && r.group("list") != nil) {
		return nil
	}
	return r.named(append(slices.Clone(path[:last]), "ls")...)
}

func (r *Registry) named(path ...string) *Verb {
	id := strings.Join(path, ".")
	for _, v := range r.Verbs {
		if v.ID() == id {
			return v
		}
		if len(path) == 1 && len(v.Path) == 1 {
			for _, a := range v.Aliases {
				if a == path[0] {
					return v
				}
			}
		}
	}
	return nil
}

func (r *Registry) group(name string) *Group {
	for i := range r.Groups {
		if r.Groups[i].Name == name {
			return &r.Groups[i]
		}
	}
	return nil
}

func (r *Registry) groupDefault(name string) *Verb {
	for _, v := range r.Verbs {
		if v.GroupDefault && v.Path[0] == name {
			return v
		}
	}
	return nil
}

// GroupVerbs lists a group's verbs in declaration order.
func (r *Registry) GroupVerbs(name string) []*Verb {
	var out []*Verb
	for _, v := range r.Verbs {
		if len(v.Path) == 2 && v.Path[0] == name {
			out = append(out, v)
		}
	}
	return out
}

// IsCommandPrefix reports whether words begin some verb's path.
func (r *Registry) IsCommandPrefix(words ...string) bool {
	if len(words) == 0 {
		return false
	}
	for _, v := range r.Verbs {
		if len(words) <= len(v.Path) && strings.Join(v.Path[:len(words)], ".") == strings.Join(words, ".") {
			return true
		}
		if len(words) == 1 && len(v.Path) == 1 {
			for _, a := range v.Aliases {
				if a == words[0] {
					return true
				}
			}
		}
	}
	return false
}

// Usage builds a usage_error whose next_action is the help command that fixes it.
func (r *Registry) Usage(helpPath []string, format string, a ...any) *envelope.Error {
	return UsageFor(r.prog(), helpPath, format, a...)
}

// UsageFor builds a usage_error naming program.
func UsageFor(program string, helpPath []string, format string, a ...any) *envelope.Error {
	if program == "" {
		program = DefaultProgram
	}
	cmd := strings.TrimSpace(program+" "+strings.Join(helpPath, " ")) + " --help"
	return envelope.New(envelope.CodeUsageError, format, a...).WithHint("run `" + cmd + "`").WithNextAction(cmd)
}

func invalidInput(program string, helpPath []string, what string, kind sanitize.Kind, why string) *envelope.Error {
	if program == "" {
		program = DefaultProgram
	}
	e := envelope.New(envelope.CodeInvalidInput, "%s %s; expected %s", what, why, kind.Describe()).
		WithDetails(map[string]any{"field": what, "kind": string(kind), "reason": why})
	cmd := strings.TrimSpace(program+" "+strings.Join(helpPath, " ")) + " --help"
	return e.WithHint("run `" + cmd + "`").WithNextAction(cmd)
}

// Parse turns the command line into an invocation. Globals are read anywhere
// before "--"; on error, the returned Globals and Verb (if resolved) still
// say how to format the error stream.
func (r *Registry) Parse(words []string) (Invocation, error) {
	var inv Invocation
	rest, err := r.splitGlobals(words, &inv.Globals)
	if err != nil {
		return inv, err
	}
	if len(rest) == 0 {
		return inv, nil
	}
	w0 := rest[0]
	if strings.HasPrefix(w0, "-") {
		return inv, r.Usage(nil, "unknown flag %q before the command (only global flags go there)", w0)
	}
	switch {
	case r.Find(w0) != nil:
		inv.Verb, rest = r.Find(w0), rest[1:]
	case r.group(w0) != nil:
		inv.Group = w0
		if len(rest) > 1 && r.Find(w0, rest[1]) != nil {
			inv.Verb, rest = r.Find(w0, rest[1]), rest[2:]
		} else if inv.Globals.Help || inv.Globals.Version {
			return inv, nil
		} else if d := r.groupDefault(w0); d != nil && (len(rest) == 1 || strings.HasPrefix(rest[1], "-")) {
			inv.Verb, rest = d, rest[1:]
		} else if len(rest) > 1 {
			return inv, r.Usage([]string{w0}, "unknown command %q for %s %s", rest[1], r.prog(), w0)
		} else {
			return inv, r.Usage([]string{w0}, "%s %s needs a command: %s", r.prog(), w0, strings.Join(r.groupNames(w0), ", "))
		}
	default:
		return inv, r.Usage(nil, "unknown command %q; commands: %s", w0, strings.Join(r.topNames(), ", "))
	}
	inv.RawArgs = rest
	if inv.Globals.Version || inv.Globals.Help {
		return inv, nil
	}
	inv.Input, err = inv.Verb.parse(r.prog(), rest)
	return inv, err
}

func (r *Registry) topNames() []string {
	var out []string
	seen := map[string]bool{}
	for _, v := range r.Verbs {
		if !seen[v.Path[0]] {
			seen[v.Path[0]] = true
			out = append(out, v.Path[0])
		}
	}
	return out
}

func (r *Registry) groupNames(g string) []string {
	var out []string
	for _, v := range r.GroupVerbs(g) {
		out = append(out, v.Path[1])
	}
	return out
}

func globalFor(w string) (*Flag, string, bool) {
	name, val, hasVal := strings.Cut(w, "=")
	for i := range GlobalFlags {
		for _, s := range GlobalFlags[i].Spellings() {
			if s == name {
				return &GlobalFlags[i], val, hasVal
			}
		}
	}
	return nil, "", false
}

func (r *Registry) splitGlobals(words []string, g *Globals) ([]string, error) {
	// --json and --pretty decide how every error prints, so read them first.
	for _, w := range words {
		if w == "--" {
			break
		}
		g.JSON = g.JSON || w == "--json"
		g.Pretty = g.Pretty || w == "--pretty"
	}
	var rest []string
	for i := 0; i < len(words); i++ {
		w := words[i]
		if w == "--" {
			rest = append(rest, words[i:]...)
			break
		}
		f, _, hasVal := globalFor(w)
		if f == nil {
			rest = append(rest, w)
			continue
		}
		if hasVal {
			return nil, r.Usage(nil, "%s takes no value", f.primary())
		}
		switch f.Name {
		case "json":
			g.JSON = true
		case "pretty":
			g.Pretty = true
		case "no-input":
			g.NoInput = true
		case "help":
			g.Help = true
		case "version":
			g.Version = true
		case "yes":
			g.Yes = true
		}
	}
	if g.JSON && g.Pretty {
		return nil, r.Usage(nil, "--json and --pretty are mutually exclusive")
	}
	return rest, nil
}

func (v *Verb) parse(program string, words []string) (Input, error) {
	in := Input{
		given:     map[string]bool{},
		args:      map[string]string{},
		strs:      map[string]string{},
		bools:     map[string]bool{},
		durations: map[string]time.Duration{},
		ints:      map[string]int{},
		uints:     map[string]uint64{},
	}
	seen := map[string]bool{}
	var pos []string
	for i := 0; i < len(words); i++ {
		w := words[i]
		if w == "--" {
			if v.PassThroughArgs {
				in.tail = append([]string(nil), words[i+1:]...)
			} else {
				pos = append(pos, words[i+1:]...)
			}
			break
		}
		if !strings.HasPrefix(w, "-") || w == "-" {
			pos = append(pos, w)
			continue
		}
		name, val, hasVal := strings.Cut(w, "=")
		var f *Flag
		for j := range v.Flags {
			for _, s := range v.Flags[j].Spellings() {
				if s == name {
					f = &v.Flags[j]
				}
			}
		}
		if f == nil {
			return in, UsageFor(program, v.Path, "unknown flag %q for %s", name, v.Command(program))
		}
		if seen[f.Name] {
			return in, UsageFor(program, v.Path, "%s given twice", f.primary())
		}
		seen[f.Name] = true
		in.given[f.Name] = true
		if f.Kind == FlagBool {
			if hasVal {
				return in, UsageFor(program, v.Path, "%s takes no value", f.primary())
			}
			in.bools[f.Name] = true
			continue
		}
		if !hasVal {
			if i+1 >= len(words) {
				return in, UsageFor(program, v.Path, "%s needs a value", f.primary())
			}
			i++
			val = words[i]
		}
		if err := in.set(program, v, f, val); err != nil {
			return in, err
		}
	}
	for _, f := range v.Flags {
		if !seen[f.Name] && f.Default != "" {
			if err := in.set(program, v, &f, f.Default); err != nil {
				return in, err
			}
		}
	}
	for _, a := range v.Args {
		if len(pos) == 0 {
			if a.Required {
				return in, UsageFor(program, v.Path, "missing <%s> for %s", a.Name, v.Command(program))
			}
			break
		}
		if why := sanitize.Check(a.Kind, pos[0]); why != "" {
			return in, invalidInput(program, v.Path, "<"+a.Name+">", a.Kind, why)
		}
		in.args[a.Name], pos = pos[0], pos[1:]
	}
	if len(pos) > 0 {
		return in, UsageFor(program, v.Path, "unexpected argument %q for %s", pos[0], v.Command(program))
	}
	return in, nil
}

func (in Input) set(program string, v *Verb, f *Flag, val string) error {
	switch f.Kind {
	case FlagString:
		if why := sanitize.Check(f.Input, val); why != "" {
			return invalidInput(program, v.Path, f.primary(), f.Input, why)
		}
		in.strs[f.Name] = val
	case FlagDuration:
		d, err := sanitize.ParseDuration(val, f.MinDur, f.MaxDur)
		if err != nil {
			cmd := strings.TrimSpace(program+" "+strings.Join(v.Path, " ")) + " --help"
			return envelope.New(envelope.CodeInvalidInput, "%s: %v", f.primary(), err).
				WithNextAction(cmd).
				WithDetails(map[string]any{"field": f.primary(), "kind": "duration", "reason": err.Error()})
		}
		in.durations[f.Name] = d
	case FlagInt:
		n, err := f.parseInt(val)
		if err != nil {
			cmd := strings.TrimSpace(program+" "+strings.Join(v.Path, " ")) + " --help"
			return envelope.New(envelope.CodeInvalidInput, "%s %v", f.primary(), err).
				WithNextAction(cmd).
				WithDetails(map[string]any{"field": f.primary(), "kind": "int", "reason": err.Error()})
		}
		in.ints[f.Name] = n
	case FlagUint64:
		n, err := f.parseUint64(val)
		if err != nil {
			cmd := strings.TrimSpace(program+" "+strings.Join(v.Path, " ")) + " --help"
			return envelope.New(envelope.CodeInvalidInput, "%s %v", f.primary(), err).
				WithNextAction(cmd).
				WithDetails(map[string]any{"field": f.primary(), "kind": "uint64", "reason": err.Error()})
		}
		in.uints[f.Name] = n
	}
	return nil
}

// Gate enforces declared confirmation gates before Run. --dry-run skips
// confirmation for read-only previews (R5/R6).
func (v *Verb) Gate(program string, in Input) error {
	c := v.Confirm
	if c == nil || (c.When != "" && !in.Bool(c.When)) {
		return nil
	}
	if in.Bool("dry-run") {
		return nil
	}
	target := ""
	if c.Target != "" {
		target = in.Arg(c.Target)
	}
	got := in.Str(c.Flag)
	if target == "" {
		hintTarget := "<" + c.Target + ">"
		helpCmd := strings.TrimSpace(program+" "+strings.Join(v.Path, " ")) + " --help"
		return envelope.New(
			envelope.CodeConfirmationRequired,
			"--%s requires positional %s and --%s %s matching it (-y/--yes is ignored)",
			c.When, hintTarget, c.Flag, hintTarget,
		).WithHint(fmt.Sprintf("pass a target serial and repeat it with --%s", c.Flag)).
			WithNextAction(helpCmd)
	}
	if got == "" || got != target {
		next := v.rebuild(program, in, c.Flag, target)
		return envelope.New(
			envelope.CodeConfirmationRequired,
			"%s needs --%s %s matching %s (-y/--yes does not confirm it)",
			v.Command(program), c.Flag, target, target,
		).WithNextAction(next).WithDetails(map[string]any{"flag": "--" + c.Flag, "target": target})
	}
	return nil
}

func (v *Verb) rebuild(program string, in Input, flag, value string) string {
	if program == "" {
		program = DefaultProgram
	}
	words := []string{program}
	words = append(words, v.Path...)
	for _, a := range v.Args {
		if s, ok := in.args[a.Name]; ok {
			words = append(words, sanitize.ShellWord(s))
		}
	}
	for _, f := range v.Flags {
		switch {
		case f.Name == flag:
			words = append(words, f.primary(), sanitize.ShellWord(value))
		case !in.given[f.Name]:
		case f.Kind == FlagBool:
			words = append(words, f.primary())
		case f.Kind == FlagString:
			words = append(words, f.primary(), sanitize.ShellWord(in.strs[f.Name]))
		case f.Kind == FlagDuration:
			words = append(words, f.primary(), in.durations[f.Name].String())
		case f.Kind == FlagInt:
			words = append(words, f.primary(), strconv.Itoa(in.ints[f.Name]))
		case f.Kind == FlagUint64:
			words = append(words, f.primary(), strconv.FormatUint(in.uints[f.Name], 10))
		}
	}
	return strings.Join(words, " ")
}
