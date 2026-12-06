// Package cli is device-slot's command table and dispatcher: it declares every
// verb in one registry and turns an invocation into one structured outcome.
package cli

import (
	"fmt"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/skill"
)

// version is set at build time with -ldflags "-X
// github.com/loaful/device-slot/internal/cli.version=<v>".
var version = "0.1.0-dev"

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
		verbs = append(verbs, remoteVerbs(program)...)
		groups = append(remoteGroups(), groups...)
	}
	r := &registry.Registry{
		Program: program,
		Groups:  groups,
		Verbs: append(verbs, []*registry.Verb{
			{
				Path:     []string{"version"},
				Summary:  "print the build version",
				Examples: []string{program + " version", program + " version --json"},
				Run:      runVersion,
				Text:     textVersion,
			},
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
				Summary:      "print the embedded SKILL.md",
				GroupDefault: true,
				ForceTextSuccess: func(_ registry.Input, prog string) bool {
					return prog == registry.LegacyProgram
				},
				Examples: []string{program + " skill show --pretty"},
				Run:      runSkillShow,
				Text:     textSkillShow,
			},
			{
				Path:       []string{"skill", "install"},
				Summary:    "write SKILL.md to <dir>/device-slot, skills-switch's catalog, or ~/.agents/skills/device-slot",
				Mutating:   true,
				Idempotent: true,
				Flags: []registry.Flag{
					{Name: "dir", Kind: registry.FlagString, Input: sanitize.Path, Help: "skills directory: write only <dir>/device-slot/SKILL.md"},
					{Name: "dry-run", Kind: registry.FlagBool, Help: "list the targets and whether each would change; write nothing"},
				},
				Guardrails: []string{
					"writes only <skills dir>/device-slot/SKILL.md, atomically",
					"rerunning when files already match reports changed: false",
				},
				Examples: []string{program + " skill install --dry-run", program + " skill install --dir ./skills"},
				Run:      runSkillInstall,
			},
		}...),
	}
	if err := r.Validate(); err != nil {
		panic("registry: " + err.Error())
	}
	return r
}

func ok(data any) (registry.Result, error) { return registry.Result{Data: data}, nil }

// VersionInfo is `device-slot version`'s data.
type VersionInfo struct {
	Name            string   `json:"name"`
	Version         string   `json:"version"`
	Commit          string   `json:"commit,omitempty"`
	Go              string   `json:"go"`
	EnvelopeVersion int      `json:"envelope_version"`
	Capabilities    []string `json:"capabilities"`
}

var (
	nativeCapabilities = []string{"cli_core", "schema_zero_io", "adb_slot_compat", "local_android_leasing", "local_ios_leasing", "persisted_fence", "generation_takeover", "one_shot_exec", "scoped_adb_adapter", "devtools_proxy", "relay_tunnel", "direct_tsnet_transport", "routing_broker", "device_code_approval", "executor_trust_gate"}
	legacyCapabilities = []string{"cli_core", "schema_zero_io", "adb_slot_compat", "local_android_leasing", "persisted_fence", "generation_takeover", "one_shot_exec"}
)

func runVersion(env *registry.Env, _ registry.Input) (registry.Result, error) {
	caps := nativeCapabilities
	if env.Legacy {
		caps = legacyCapabilities
	}
	info := VersionInfo{
		Name:            env.Program,
		Version:         version,
		Go:              runtime.Version(),
		EnvelopeVersion: envelope.Version,
		Capabilities:    append([]string(nil), caps...),
	}
	if bi, found := debug.ReadBuildInfo(); found {
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" {
				info.Commit = s.Value
			}
		}
	}
	return ok(info)
}

func textVersion(d any) string {
	v := d.(VersionInfo)
	if v.Name == registry.LegacyProgram {
		return v.Version
	}
	s := fmt.Sprintf("%s %s (%s", v.Name, v.Version, v.Go)
	if v.Commit != "" {
		s += ", " + v.Commit
	}
	return s + ")"
}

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
	Name     string `json:"name"`
	Markdown string `json:"markdown"`
}

func runSkillShow(env *registry.Env, _ registry.Input) (registry.Result, error) {
	if env.Legacy {
		return ok(SkillDoc{Name: registry.LegacyProgram, Markdown: skill.LegacyAdbSlotDoc})
	}
	return ok(SkillDoc{Name: skill.Name, Markdown: skill.Doc})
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
