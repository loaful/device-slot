package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/execrun"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/upgrade"
)

// probeTimeout bounds each `<binary> version --json` smoke run.
const probeTimeout = 30 * time.Second

// maxBrewOutput caps how much of brew's combined output the envelope carries.
const maxBrewOutput = 8 << 10

func upgradeVerb(program string) *registry.Verb {
	return &registry.Verb{
		Path:       []string{"upgrade"},
		Summary:    "upgrade to the latest release: via brew for a Homebrew install, else a checksum-verified atomic replace",
		Mutating:   true,
		Idempotent: true,
		Flags: []registry.Flag{
			{Name: "check", Kind: registry.FlagBool, Help: "only report the latest release and the upgrade plan; change nothing"},
			{Name: "dry-run", Kind: registry.FlagBool, Help: "print the upgrade plan (brew command or download, checksum, and target path); change nothing"},
		},
		Guardrails: []string{
			"reaches the network only when run: the " + upgrade.DefaultBase + "/" + upgrade.Repo + "/releases/latest redirect, then (standalone, not --check/--dry-run) that release's SHA256SUMS and tarball",
			"one upgrade at a time per install directory (flock on the directory); a second one fails with resource_locked",
			"SIGINT/SIGTERM during a standalone replace abort it and restore the previous binary instead of killing the process mid-swap",
			"a binary inside a Homebrew Cellar is never written: upgrade runs `" + upgrade.BrewUpgradeCommand + "`, or fails with that command as next_action when brew is missing",
			"a standalone binary is replaced only after its tarball matches the release's SHA256SUMS, the archive holds no entry outside its package directory, and the new binary reports the release version; a failed post-swap check restores the previous binary",
			"already on the latest release: changed is false and nothing is downloaded",
		},
		Examples: []string{program + " upgrade --check", program + " upgrade --dry-run", program + " upgrade"},
		Run:      runUpgrade,
		Text:     textUpgrade,
	}
}

// UpgradeReport is `device-slot upgrade`'s data.
type UpgradeReport struct {
	Current         string          `json:"current"`
	Latest          string          `json:"latest"`
	UpdateAvailable bool            `json:"update_available"`
	Comparable      bool            `json:"comparable"`
	Install         upgrade.Install `json:"install"`
	// Method is "brew" for a Homebrew install, "replace" for a standalone binary.
	Method       string `json:"method"`
	Command      string `json:"command,omitempty"`
	Asset        string `json:"asset,omitempty"`
	AssetURL     string `json:"asset_url,omitempty"`
	ChecksumsURL string `json:"checksums_url,omitempty"`
	// Installed is the version the executable reports after the upgrade.
	Installed  string `json:"installed,omitempty"`
	Changed    bool   `json:"changed"`
	DryRun     bool   `json:"dry_run"`
	BrewOutput string `json:"brew_output,omitempty"`
}

func runUpgrade(env *registry.Env, in registry.Input) (registry.Result, error) {
	svc := servicesOf(env)
	if svc.releases == nil {
		return registry.Result{}, envelope.New(envelope.CodeInternal, "no release source is configured for this process")
	}
	inst, err := installOf(svc)
	if err != nil {
		return registry.Result{}, err
	}
	// The plan below is made from this exact file; a standalone replace
	// re-checks it under the install lock.
	planned, err := os.Stat(inst.Path)
	if err != nil {
		return registry.Result{}, envelope.New(envelope.CodeInternal, "reading %s: %v", inst.Path, err)
	}
	ctx := context.Background()
	latest, err := svc.releases.Latest(ctx)
	if err != nil {
		return registry.Result{}, err
	}
	newer, comparable := upgrade.Newer(version, latest)
	rep := UpgradeReport{
		Current:         version,
		Latest:          latest,
		UpdateAvailable: newer,
		Comparable:      comparable,
		Install:         inst,
		DryRun:          in.Bool("check") || in.Bool("dry-run"),
	}
	if inst.Kind == upgrade.InstallHomebrew {
		rep.Method, rep.Command = "brew", upgrade.BrewUpgradeCommand
	} else {
		rep.Method = "replace"
		rep.Asset = upgrade.AssetName(latest, runtime.GOOS, runtime.GOARCH)
		rep.AssetURL = svc.releases.AssetURL(latest, rep.Asset)
		rep.ChecksumsURL = svc.releases.AssetURL(latest, upgrade.ChecksumsName)
	}
	var warnings []string
	// A build with no version order (a bare commit hash) is not "older", but
	// running upgrade on it asks to replace it with the latest release.
	replace := newer || !comparable
	if !comparable {
		warnings = append(warnings, fmt.Sprintf("this build (%s) has no release version to compare; upgrade replaces it with %s", version, latest))
	}
	if !replace || rep.DryRun {
		if replace {
			warnings = append(warnings, "dry run: nothing changed")
		}
		return registry.Result{Data: rep, Warnings: warnings}, nil
	}
	if inst.Kind == upgrade.InstallHomebrew {
		return upgradeWithBrew(env, svc, rep, warnings)
	}
	return replaceStandalone(ctx, svc, rep, planned, warnings)
}

// upgradeWithBrew delegates to `brew upgrade` and reports what the executable
// says it is afterwards; device-slot never writes inside the Cellar itself.
func upgradeWithBrew(env *registry.Env, svc cliServices, rep UpgradeReport, warnings []string) (registry.Result, error) {
	pathEnv := env.Getenv("PATH")
	brew, err := execrun.ResolveExecutable("brew", env.Cwd, pathEnv)
	if err != nil {
		return registry.Result{Data: rep, Incomplete: true}, envelope.New(envelope.CodePackageManagerUnavailable,
			"this binary is managed by Homebrew (%s) and brew is not on PATH; device-slot will not replace it", rep.Install.Path).
			WithNextAction(upgrade.BrewUpgradeCommand)
	}
	var out cappedBuffer
	code, err := execrun.Run(brew, execrun.Request{
		Command: []string{"brew", "upgrade", upgrade.Formula},
		BaseEnv: env.Environ(),
		PathEnv: pathEnv,
		Cwd:     env.Cwd,
		Streams: envelope.Streams{Out: &out, Err: &out},
	}, nil)
	rep.BrewOutput = out.String()
	if err != nil || code != 0 {
		msg := fmt.Sprintf("`%s` exited %d", upgrade.BrewUpgradeCommand, code)
		if err != nil {
			msg = fmt.Sprintf("`%s` could not run: %s", upgrade.BrewUpgradeCommand, envelope.As(err).Message)
		}
		return registry.Result{Data: rep, Incomplete: true}, envelope.New(envelope.CodePackageManagerUnavailable, "%s", msg).
			WithDetails(map[string]string{"brew_output": rep.BrewOutput}).
			WithNextAction(upgrade.BrewUpgradeCommand)
	}
	// Probe the stable links brew repoints (opt, then prefix bin); the path
	// this process ran from may be the old keg itself, which proves nothing.
	err = envelope.New(envelope.CodeInternal, "neither %s link answers", strings.Join(upgrade.HomebrewLinkedPaths(rep.Install.Path), " nor "))
	for _, probe := range upgrade.HomebrewLinkedPaths(rep.Install.Path) {
		if _, serr := os.Stat(probe); serr != nil {
			continue
		}
		if rep.Installed, err = probeVersion(context.Background(), probe); err == nil {
			break
		}
	}
	if err != nil {
		// brew succeeded; what it installed is unknown, so the report is
		// incomplete rather than a definitive changed:false.
		warnings = append(warnings, "brew upgrade succeeded but the installed version could not be read: "+envelope.As(err).Message)
		return registry.Result{Data: rep, Warnings: warnings, Incomplete: true}, nil
	}
	rep.Changed = rep.Installed != rep.Current
	if rep.Installed != rep.Latest {
		warnings = append(warnings, fmt.Sprintf("Homebrew installed %s, not the latest release %s: the %s formula may not offer it yet", rep.Installed, rep.Latest, upgrade.Formula))
	}
	return registry.Result{Data: rep, Warnings: warnings}, nil
}

// replaceStandalone downloads, verifies, smoke-runs, and atomically swaps in
// the latest release, restoring the previous binary if the swapped-in one
// fails its check. It holds the install directory's lock throughout, and
// holds SIGINT/SIGTERM: a signal cancels the download or kills the running
// smoke check, which then fails and rolls the swap back, so the process is
// never killed between the swap and its verification.
func replaceStandalone(ctx context.Context, svc cliServices, rep UpgradeReport, planned os.FileInfo, warnings []string) (registry.Result, error) {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigs)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	interrupted := make(chan os.Signal, 1)
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case s := <-sigs:
			interrupted <- s
			cancel()
		case <-done:
		}
	}()
	fail := func(err error) (registry.Result, error) {
		e := envelope.As(err)
		select {
		case s := <-interrupted:
			e = envelope.New(envelope.CodeUpgradeFailed, "interrupted by %v: %s", s, e.Message).WithHint(e.Hint)
		default:
		}
		return registry.Result{Data: rep, Incomplete: true}, e
	}

	dir := filepath.Dir(rep.Install.Path)
	unlock, err := upgrade.LockDir(dir)
	if err != nil {
		return fail(err)
	}
	defer unlock()
	// Another upgrade may have replaced the binary while this one planned
	// (for example while it waited on the network): never act on a stale plan.
	if now, err := os.Stat(rep.Install.Path); err != nil || !os.SameFile(planned, now) {
		return fail(envelope.New(envelope.CodeResourceLocked, "%s changed since this upgrade looked at it (another upgrade?); nothing was replaced", rep.Install.Path).
			WithNextAction(registry.DefaultProgram + " upgrade --check"))
	}
	work, err := os.MkdirTemp(dir, ".device-slot-upgrade-")
	if err != nil {
		return fail(envelope.New(envelope.CodeUpgradeFailed, "cannot write next to %s: %v", rep.Install.Path, err).
			WithHint("rerun as a user who can write " + dir + ", or reinstall device-slot from " + rep.AssetURL))
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.RemoveAll(work)
		}
	}()
	bin, err := svc.releases.Download(ctx, rep.Latest, runtime.GOOS, runtime.GOARCH, work)
	if err != nil {
		return fail(err)
	}
	check := func(path string) error {
		got, err := probeVersion(ctx, path)
		if err != nil {
			return err
		}
		if got != rep.Latest {
			return fmt.Errorf("it reports version %q, want %q", got, rep.Latest)
		}
		return nil
	}
	if err := check(bin); err != nil {
		return fail(envelope.New(envelope.CodeReleaseVerificationFailed,
			"the downloaded %s failed its smoke check: %v", upgrade.BinaryName, err).
			WithHint("nothing was replaced"))
	}
	keep, err = upgrade.Replace(rep.Install.Path, bin, work, check)
	if err != nil {
		return fail(err)
	}
	rep.Installed, rep.Changed = rep.Latest, true
	select {
	case s := <-interrupted:
		warnings = append(warnings, fmt.Sprintf("received %v after the new binary was verified; the upgrade is complete", s))
	default:
	}
	return registry.Result{Data: rep, Warnings: warnings}, nil
}

// probeVersion runs `<path> version --json` with an empty environment and
// returns the version it reports. The child is terminated when ctx ends or
// after probeTimeout.
func probeVersion(ctx context.Context, path string) (string, error) {
	var out, errOut bytes.Buffer
	sig := make(chan os.Signal, 1)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		timer := time.NewTimer(probeTimeout)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
		case <-stop:
			return
		}
		sig <- syscall.SIGTERM
	}()
	code, err := execrun.Run(path, execrun.Request{
		Command: []string{path, "version", "--json"},
		BaseEnv: []string{},
		Streams: envelope.Streams{Out: &out, Err: &errOut},
		Signals: sig,
	}, nil)
	if err != nil {
		return "", err
	}
	if ctx.Err() != nil {
		return "", fmt.Errorf("`%s version --json` was stopped: %v", path, ctx.Err())
	}
	if code != 0 {
		return "", fmt.Errorf("`%s version --json` exited %d", path, code)
	}
	var doc map[string]any
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		return "", fmt.Errorf("`%s version --json` printed no version", path)
	}
	okVal, _ := doc["ok"].(bool)
	data, _ := doc["data"].(map[string]any)
	ver, _ := data["version"].(string)
	if !okVal || ver == "" {
		return "", fmt.Errorf("`%s version --json` printed no version", path)
	}
	return ver, nil
}

// cappedBuffer keeps the last maxBrewOutput bytes written to it.
type cappedBuffer struct{ b []byte }

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.b = append(c.b, p...)
	if over := len(c.b) - maxBrewOutput; over > 0 {
		c.b = append([]byte(nil), c.b[over:]...)
	}
	return len(p), nil
}

func (c *cappedBuffer) String() string { return string(c.b) }

func textUpgrade(d any) string {
	r := d.(UpgradeReport)
	switch {
	case !r.UpdateAvailable && r.Comparable:
		return fmt.Sprintf("%s %s is up to date (latest release %s)", registry.DefaultProgram, r.Current, r.Latest)
	case r.DryRun && r.Method == "brew":
		return fmt.Sprintf("%s -> %s (Homebrew: %s)\nwould run: %s", r.Current, r.Latest, r.Install.Path, r.Command)
	case r.DryRun:
		return fmt.Sprintf("%s -> %s (standalone: %s)\nwould download %s,\nverify it against %s, and replace %s", r.Current, r.Latest, r.Install.Path, r.AssetURL, r.ChecksumsURL, r.Install.Path)
	case r.Changed:
		return fmt.Sprintf("upgraded %s -> %s (%s)", r.Current, r.Installed, r.Install.Path)
	default:
		return fmt.Sprintf("%s ran; %s still reports %s", r.Command, r.Install.Path, r.Installed)
	}
}
