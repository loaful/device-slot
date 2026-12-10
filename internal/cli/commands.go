// Package cli is device-slot's command table and dispatcher: it declares every
// verb in one registry and turns an invocation into one structured outcome.
package cli

import (
	"path/filepath"
	"slices"
	"strings"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/skill"
)

// version is set at build time with -ldflags "-X
// github.com/loaful/device-slot/internal/cli.version=<v>".
var version = "v0.8.0"

// Build declares every device-slot command with the canonical program name.
func Build() *registry.Registry {
	return BuildFor(registry.DefaultProgram)
}

// BuildFor declares every command using program ("device-slot" or "adb-slot").
func BuildFor(program string) *registry.Registry {
	if program == "" {
		program = registry.DefaultProgram
	}
	verbs := append(slotVerbs(program), execVerb(program))
	groups := []registry.Group{
		{Name: "skill", Summary: "the SKILL.md embedded in this binary: print or install it"},
	}
	if program != registry.LegacyProgram {
		verbs = append(verbs, devtoolsVerb(program))
		verbs = append(verbs, screenVerbs(program)...)
		verbs = append(verbs, brokerVerbs(program)...)
		verbs = append(verbs, lendVerbs(program)...)
		verbs = append(verbs, borrowVerbs(program)...)
		verbs = append(verbs, shareVerb(program))
		groups = append([]registry.Group{screenGroup()}, brokerGroups()...)
		groups = append(groups, lendGroup(), borrowGroup())
		groups = append(groups, registry.Group{Name: "skill", Summary: "the SKILL.md embedded in this binary: print or install it"})
	}
	r := &registry.Registry{
		Program: program,
		Groups:  groups,
		Verbs: append(verbs, []*registry.Verb{
			versionVerb(program),
			upgradeVerb(program),
			{
				Path:    []string{"schema"},
				Summary: "describe every command, flag, input kind, and exit code as JSON",
				Args: []registry.Arg{
					{Name: "target", Kind: sanitize.Name, Help: "a command id such as skill.install, a group name, or errors"},
				},
				Guardrails: []string{
					"needs no state directory, config, HOME, PATH, or network",
					"`schema errors` is the closed exit-code and error-code table; codes are never renumbered",
				},
				Examples: []string{program + " schema", program + " schema skill.install", program + " schema errors"},
				Run:      runSchema,
			},
			{
				Path:         []string{"skill", "show"},
				Summary:      "print the embedded SKILL.md (or a named references/<topic>.md doc)",
				GroupDefault: true,
				Args: []registry.Arg{
					{Name: "topic", Kind: sanitize.SingleLine, Help: "optional reference topic: provider, local-slots, troubleshooting, or commands"},
				},
				ForceTextSuccess: func(_ registry.Input, prog string) bool {
					return prog == registry.LegacyProgram
				},
				Examples: []string{program + " skill show --pretty", program + " skill show provider --pretty"},
				Run:      runSkillShow,
				Text:     textSkillShow,
			},
			{
				Path:       []string{"skill", "install"},
				Summary:    "write SKILL.md and references/ to <dir>/device-slot, skills-switch's catalog, or ~/.agents/skills/device-slot",
				Mutating:   true,
				Idempotent: true,
				Flags: []registry.Flag{
					{Name: "dir", Kind: registry.FlagString, Input: sanitize.Path, Help: "skills directory: write only <dir>/device-slot/SKILL.md and references/"},
					{Name: "dry-run", Kind: registry.FlagBool, Help: "list the targets and whether each would change; write nothing"},
				},
				Guardrails: []string{
					"writes only <skills dir>/device-slot/SKILL.md and <skills dir>/device-slot/references/*.md, atomically",
					"rerunning when files already match reports changed: false",
				},
				Examples: []string{program + " skill install --dry-run", program + " skill install --dir ./skills"},
				Run:      runSkillInstall,
			},
		}...),
	}
	if program == registry.LegacyProgram {
		// adb-slot stays Android-only and offline: it has no upgrade verb.
		r.Verbs = slices.DeleteFunc(r.Verbs, func(v *registry.Verb) bool { return v.ID() == "upgrade" })
	}
	if err := r.Validate(); err != nil {
		panic("registry: " + err.Error())
	}
	return r
}

//go:noinline
func ok(data any) (registry.Result, error) { return registry.Result{Data: data}, nil }

func runSchema(env *registry.Env, in registry.Input) (registry.Result, error) {
	target := in.Arg("target")
	if target == "" {
		return ok(env.Registry.SchemaAll(version))
	}
	d, err := env.Registry.SchemaOf(target)
	if err != nil {
		return registry.Result{}, err
	}
	return ok(d)
}

// SkillDoc is `device-slot skill show`'s data.
type SkillDoc struct {
	Name       string   `json:"name"`
	Topic      string   `json:"topic,omitempty"`
	Markdown   string   `json:"markdown"`
	References []string `json:"references,omitempty"`
}

func runSkillShow(env *registry.Env, in registry.Input) (registry.Result, error) {
	topic := strings.TrimSpace(in.Arg("topic"))
	if env.Legacy {
		if topic != "" {
			return registry.Result{}, registry.UsageFor(env.Program, []string{"skill", "show"}, "adb-slot skill show takes no arguments")
		}
		return ok(SkillDoc{Name: registry.LegacyProgram, Markdown: skill.LegacyAdbSlotDoc})
	}
	if topic == "" {
		return ok(SkillDoc{
			Name:       skill.Name,
			Markdown:   skill.Doc,
			References: skill.ReferenceNames(),
		})
	}
	refName, body, found := skill.LookupReference(topic)
	if !found {
		return registry.Result{}, envelope.New(
			envelope.CodeNotFound,
			"unknown skill reference %q (valid topics: %s)",
			topic, strings.Join(skill.ReferenceNames(), ", "),
		).WithNextAction(env.Program + " skill show")
	}
	return ok(SkillDoc{
		Name:       skill.Name,
		Topic:      "references/" + refName,
		Markdown:   body,
		References: skill.ReferenceNames(),
	})
}

func textSkillShow(d any) string { return d.(SkillDoc).Markdown }

// SkillInstall is `device-slot skill install`'s data.
type SkillInstall struct {
	Targets    []skill.Target `json:"targets"`
	Changed    bool           `json:"changed"`
	DryRun     bool           `json:"dry_run"`
	NextAction string         `json:"next_action,omitempty"`
}

func runSkillInstall(env *registry.Env, in registry.Input) (registry.Result, error) {
	dry := in.Bool("dry-run")
	dir := in.Str("dir")
	if dir != "" && !filepath.IsAbs(dir) {
		if env.Cwd == "" {
			return registry.Result{}, registry.UsageFor(env.Program, []string{"skill", "install"}, "working directory is unknown, so relative --dir %q cannot be resolved", dir)
		}
		dir = filepath.Join(env.Cwd, dir)
	}
	specs, catalog, err := skill.Targets(env.Home, dir)
	if err != nil {
		e := envelope.As(err)
		if e.NextAction == "" {
			e.WithNextAction(env.Program + " skill install --help")
		}
		return registry.Result{}, e
	}
	targets, err := skill.Install(specs, dry)
	out := SkillInstall{Targets: targets, DryRun: dry}
	if catalog {
		out.NextAction = skill.EnableCommand(env.Home)
	}
	var paths []string
	for _, t := range targets {
		out.Changed = out.Changed || t.Changed
		if t.Changed {
			paths = append(paths, t.Path)
		}
	}
	if err != nil {
		return registry.Result{Data: out, Incomplete: true}, err
	}
	res := registry.Result{Data: out}
	if dry && out.Changed {
		res.Warnings = []string{"dry run: nothing written; would update " + strings.Join(paths, ", ")}
	}
	return res, nil
}
