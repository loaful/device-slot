package cli

import (
	"context"
	"fmt"
	"runtime"
	"runtime/debug"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/upgrade"
)

func versionVerb(program string) *registry.Verb {
	v := &registry.Verb{
		Path:     []string{"version"},
		Summary:  "print the build version",
		Examples: []string{program + " version", program + " version --json"},
		Run:      runVersion,
		Text:     textVersion,
	}
	if program != registry.LegacyProgram {
		v.Summary = "print the build version; --check also looks up the latest release"
		v.Flags = []registry.Flag{
			{Name: "check", Kind: registry.FlagBool, Help: "also look up the latest published release and how this install upgrades (network)"},
		}
		v.Guardrails = []string{
			"without --check: no network, state directory, config, HOME, or PATH",
			"--check makes one HTTPS request, to " + upgrade.DefaultBase + "/" + upgrade.Repo + "/releases/latest (not the rate-limited REST API), and changes nothing",
		}
		v.Examples = append(v.Examples, program+" version --check")
	}
	return v
}

// VersionInfo is `device-slot version`'s data.
type VersionInfo struct {
	Name            string       `json:"name"`
	Version         string       `json:"version"`
	Commit          string       `json:"commit,omitempty"`
	Go              string       `json:"go"`
	EnvelopeVersion int          `json:"envelope_version"`
	Capabilities    []string     `json:"capabilities"`
	Check           *UpdateCheck `json:"check,omitempty"`
}

// UpdateCheck is what `version --check` adds: the latest release and how this
// install would move to it.
type UpdateCheck struct {
	Latest          string `json:"latest"`
	UpdateAvailable bool   `json:"update_available"`
	// Comparable is false when this build has no version order (a bare commit
	// hash); UpdateAvailable is then false and a warning says so.
	Comparable bool             `json:"comparable"`
	Install    *upgrade.Install `json:"install,omitempty"`
	NextAction string           `json:"next_action,omitempty"`
}

var (
	nativeCapabilities = []string{"cli_core", "schema_zero_io", "adb_slot_compat", "local_android_leasing", "local_ios_leasing", "persisted_fence", "generation_takeover", "one_shot_exec", "scoped_adb_adapter", "devtools_proxy", "relay_tunnel", "direct_tsnet_transport", "routing_broker", "device_code_approval", "executor_trust_gate"}
	legacyCapabilities = []string{"cli_core", "schema_zero_io", "adb_slot_compat", "local_android_leasing", "persisted_fence", "generation_takeover", "one_shot_exec"}
)

func runVersion(env *registry.Env, in registry.Input) (registry.Result, error) {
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
	if !in.Bool("check") {
		return ok(info)
	}
	svc := servicesOf(env)
	if svc.releases == nil {
		return registry.Result{}, envelope.New(envelope.CodeInternal, "no release source is configured for this process")
	}
	latest, err := svc.releases.Latest(context.Background())
	if err != nil {
		return registry.Result{}, err
	}
	newer, comparable := upgrade.Newer(version, latest)
	chk := &UpdateCheck{Latest: latest, UpdateAvailable: newer, Comparable: comparable}
	var warnings []string
	if !comparable {
		warnings = append(warnings, fmt.Sprintf("this build (%s) has no release version to compare with %s; `%s upgrade` would replace it", version, latest, env.Program))
	}
	if inst, err := installOf(svc); err != nil {
		warnings = append(warnings, "could not tell how this binary was installed: "+envelope.As(err).Message)
	} else {
		chk.Install = &inst
	}
	if newer {
		chk.NextAction = env.Program + " upgrade"
	}
	info.Check = chk
	return registry.Result{Data: info, Warnings: warnings}, nil
}

// installOf resolves and classifies the running executable.
func installOf(svc cliServices) (upgrade.Install, error) {
	if svc.executable == nil {
		return upgrade.Install{}, envelope.New(envelope.CodeInternal, "the running executable's path is unknown")
	}
	exe, err := svc.executable()
	if err != nil {
		return upgrade.Install{}, envelope.New(envelope.CodeInternal, "locating the running executable: %v", err)
	}
	return upgrade.DetectInstall(exe)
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
	s += ")"
	if c := v.Check; c != nil {
		switch {
		case c.UpdateAvailable:
			s += fmt.Sprintf("\nlatest release: %s (update available; run `%s`)", c.Latest, c.NextAction)
		case !c.Comparable:
			s += fmt.Sprintf("\nlatest release: %s (this build has no release version to compare)", c.Latest)
		default:
			s += fmt.Sprintf("\nlatest release: %s (up to date)", c.Latest)
		}
		if c.Install != nil {
			s += fmt.Sprintf("\ninstalled: %s (%s)", c.Install.Path, c.Install.Kind)
		}
	}
	return s
}
