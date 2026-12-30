package cli_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/loaful/device-slot/internal/skill"
	"github.com/loaful/device-slot/internal/upgrade"
	"github.com/loaful/device-slot/internal/upgrade/upgradetest"
)

func TestInstallScript(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	scriptPath := filepath.Join(repoRoot, "install.sh")
	scriptBytes, err := os.ReadFile(scriptPath)
	if err != nil {
		t.Fatalf("read install.sh: %v", err)
	}

	// Build one real device-slot binary carrying a known test release tag so
	// install.sh exercises real `version --json` and `skill install --json`.
	const testTag = "v2.9.0"
	realBinPath := filepath.Join(t.TempDir(), "device-slot")
	buildCmd := exec.Command("go", "build", "-trimpath",
		"-ldflags", "-s -w -X github.com/loaful/device-slot/internal/cli.version="+testTag,
		"-o", realBinPath, "./cmd/device-slot")
	buildCmd.Dir = repoRoot
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build device-slot: %v\n%s", err, string(out))
	}
	realBinBytes, err := os.ReadFile(realBinPath)
	if err != nil {
		t.Fatalf("read built binary: %v", err)
	}

	shellBin := "/bin/sh"
	if _, err := os.Stat("/bin/dash"); err == nil {
		// Prefer dash when present to match Ubuntu/Debian WSL's /bin/sh.
		shellBin = "/bin/dash"
	}

	// A test that fails shows each of its runs in full. After "Segmentation fault"
	// a Mac has a report in ~/Library/Logs/DiagnosticReports that names the program:
	// it was dash itself, in a subshell, the one time that this was seen.
	runPiped := func(t *testing.T, env []string, args ...string) (string, string, error) {
		t.Helper()
		shArgs := []string{}
		if len(args) > 0 {
			shArgs = append(shArgs, "-s", "--")
			shArgs = append(shArgs, args...)
		}
		cmd := exec.Command(shellBin, shArgs...)
		cmd.Stdin = bytes.NewReader(scriptBytes)
		cmd.Env = env
		// No controlling terminal, whoever runs the tests.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		t.Cleanup(func() {
			if t.Failed() {
				t.Logf("%s %q: %v\nstdout:\n%s\nstderr:\n%s", shellBin, args, err, &stdout, &stderr)
			}
		})
		return stdout.String(), stderr.String(), err
	}

	baseEnv := func(home, pathVal, shell, releasesBase string, extra ...string) []string {
		env := []string{
			"HOME=" + home,
			"PATH=" + pathVal,
			"SHELL=" + shell,
			"TMPDIR=" + t.TempDir(),
			"DEVICE_SLOT_RELEASES_BASE=" + releasesBase,
		}
		return append(env, extra...)
	}

	cleanSystemPath := "/usr/bin:/bin:/usr/sbin:/sbin:/opt/homebrew/bin:/usr/local/bin"

	t.Run("piped_happy_path_and_idempotent_rerun", func(t *testing.T) {
		srv := upgradetest.Serve(t, upgradetest.Release{
			Tag:    testTag,
			GOOS:   runtime.GOOS,
			GOARCH: runtime.GOARCH,
			Binary: string(realBinBytes),
		})
		home := t.TempDir()
		// Write .bashrc without a trailing newline to test newline-safe append.
		bashrc := filepath.Join(home, ".bashrc")
		zshrc := filepath.Join(home, ".zshrc")
		if err := os.WriteFile(bashrc, []byte("# existing bashrc"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(zshrc, []byte("# existing zshrc\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		env := baseEnv(home, cleanSystemPath, "/bin/bash", srv.URL)
		stdout, stderr, err := runPiped(t, env)
		if err != nil {
			t.Fatalf("install.sh failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if !strings.HasSuffix(stdout, "run: device-slot lend setup --broker <url>\n") {
			t.Fatalf("without a terminal the output must end with the command that saves a broker:\n%s", stdout)
		}
		if srv.Hits("/"+upgrade.Repo+"/releases/latest") != 1 {
			t.Fatalf("latest hits = %d, want 1", srv.Hits("/"+upgrade.Repo+"/releases/latest"))
		}

		installedBin := filepath.Join(home, ".local", "bin", "device-slot")
		fi, err := os.Stat(installedBin)
		if err != nil {
			t.Fatalf("installed binary missing: %v", err)
		}
		if fi.Mode().Perm()&0o111 == 0 {
			t.Fatalf("installed binary mode %v is not executable", fi.Mode())
		}

		verOut, err := exec.Command(installedBin, "version", "--json").CombinedOutput()
		if err != nil || !strings.Contains(string(verOut), `"version":"`+testTag+`"`) {
			t.Fatalf("installed version check failed: err=%v out=%s", err, string(verOut))
		}

		// Non-interactive piped install defaults to binary-only: never touch
		// ~/.agents/skills or ~/.claude/skills without --install-skill or --skill-dir.
		for _, untouched := range []string{
			filepath.Join(home, ".agents"),
			filepath.Join(home, ".claude"),
		} {
			if _, statErr := os.Stat(untouched); !os.IsNotExist(statErr) {
				t.Fatalf("non-interactive default must not touch %s (err=%v)", untouched, statErr)
			}
		}
		if !strings.Contains(stdout, "Skill: skipped (non-interactive binary-only default") {
			t.Fatalf("expected binary-only skill skip summary, got:\n%s", stdout)
		}

		// Verify .bashrc and .zshrc were updated cleanly and actually put device-slot on PATH.
		bashAfter1, err := os.ReadFile(bashrc)
		if err != nil {
			t.Fatal(err)
		}
		zshAfter1, err := os.ReadFile(zshrc)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(bashAfter1), `# existing bashrc`+"\n\n# Added by device-slot installer") {
			t.Fatalf("unexpected .bashrc content:\n%s", string(bashAfter1))
		}
		if !strings.Contains(string(zshAfter1), "# Added by device-slot installer") {
			t.Fatalf("unexpected .zshrc content:\n%s", string(zshAfter1))
		}

		whichCmd := exec.Command(shellBin, "-c", `. "$HOME/.bashrc" && command -v device-slot`)
		whichCmd.Env = []string{"HOME=" + home, "PATH=" + cleanSystemPath}
		whichOut, err := whichCmd.CombinedOutput()
		if err != nil || strings.TrimSpace(string(whichOut)) != installedBin {
			t.Fatalf("sourcing .bashrc did not expose installed device-slot: err=%v out=%q want=%q", err, string(whichOut), installedBin)
		}

		// Second run must be idempotent: zero duplicate PATH blocks and still binary-only.
		stdout2, stderr2, err := runPiped(t, env)
		if err != nil {
			t.Fatalf("second install.sh run failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout2, stderr2)
		}
		if !strings.Contains(stdout2, "Skill: skipped (non-interactive binary-only default") {
			t.Fatalf("expected binary-only skill skip summary on rerun, got:\n%s", stdout2)
		}
		for _, untouched := range []string{
			filepath.Join(home, ".agents"),
			filepath.Join(home, ".claude"),
		} {
			if _, statErr := os.Stat(untouched); !os.IsNotExist(statErr) {
				t.Fatalf("non-interactive rerun must not touch %s (err=%v)", untouched, statErr)
			}
		}
		bashAfter2, _ := os.ReadFile(bashrc)
		zshAfter2, _ := os.ReadFile(zshrc)
		if !bytes.Equal(bashAfter1, bashAfter2) {
			t.Fatalf(".bashrc changed on idempotent rerun:\n--- before\n%s\n--- after\n%s", bashAfter1, bashAfter2)
		}
		if !bytes.Equal(zshAfter1, zshAfter2) {
			t.Fatalf(".zshrc changed on idempotent rerun:\n--- before\n%s\n--- after\n%s", zshAfter1, zshAfter2)
		}
	})

	t.Run("piped_install_skill_opt_in_and_idempotent_rerun", func(t *testing.T) {
		srv := upgradetest.Serve(t, upgradetest.Release{
			Tag:    testTag,
			GOOS:   runtime.GOOS,
			GOARCH: runtime.GOARCH,
			Binary: string(realBinBytes),
		})
		home := t.TempDir()
		env := baseEnv(home, cleanSystemPath, "/bin/bash", srv.URL)

		stdout, stderr, err := runPiped(t, env, "--no-input", "--install-skill")
		if err != nil {
			t.Fatalf("install.sh --no-input --install-skill failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		skillPath := filepath.Join(home, ".agents", "skills", skill.Name, "SKILL.md")
		gotSkill, err := os.ReadFile(skillPath)
		if err != nil || string(gotSkill) != skill.Doc {
			t.Fatalf("installed SKILL.md mismatch: err=%v", err)
		}
		for _, ref := range skill.ReferenceNames() {
			refPath := filepath.Join(home, ".agents", "skills", skill.Name, "references", ref)
			gotRef, rerr := os.ReadFile(refPath)
			if rerr != nil || string(gotRef) != skill.References[ref] {
				t.Fatalf("installed reference %s mismatch: err=%v", ref, rerr)
			}
		}

		// Rerunning with DEVICE_SLOT_INSTALL_SKILL=1 stays idempotent and reports unchanged.
		stdout2, stderr2, err := runPiped(t, append(append([]string{}, env...), "DEVICE_SLOT_INSTALL_SKILL=1"), "--no-input")
		if err != nil {
			t.Fatalf("second opt-in install.sh run failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout2, stderr2)
		}
		if !strings.Contains(stdout2, "(unchanged)") {
			t.Fatalf("expected unchanged skill status on opt-in rerun, got:\n%s", stdout2)
		}

		// Even when both ~/.agents/skills and ~/.claude/skills already exist,
		// plain piped and --no-input reruns must leave both untouched.
		claudeSkillDir := filepath.Join(home, ".claude", "skills", skill.Name)
		if err := os.MkdirAll(claudeSkillDir, 0o755); err != nil {
			t.Fatal(err)
		}
		claudeSkillPath := filepath.Join(claudeSkillDir, "SKILL.md")
		if err := os.WriteFile(skillPath, []byte("custom-agents-marker"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(claudeSkillPath, []byte("custom-claude-marker"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name    string
			args    []string
			wantMsg string
		}{
			{"piped_rerun", nil, "Skill: skipped (non-interactive binary-only default"},
			{"no_input_rerun", []string{"--no-input"}, "Skill: skipped (--no-input binary-only default"},
		} {
			outRun, errRun, rerr := runPiped(t, env, tc.args...)
			if rerr != nil {
				t.Fatalf("%s failed: %v\nstdout:\n%s\nstderr:\n%s", tc.name, rerr, outRun, errRun)
			}
			if !strings.Contains(outRun, tc.wantMsg) {
				t.Fatalf("%s expected %q, got:\n%s", tc.name, tc.wantMsg, outRun)
			}
			if got, err := os.ReadFile(skillPath); err != nil || string(got) != "custom-agents-marker" {
				t.Fatalf("%s modified ~/.agents skill: err=%v got=%q", tc.name, err, string(got))
			}
			if got, err := os.ReadFile(claudeSkillPath); err != nil || string(got) != "custom-claude-marker" {
				t.Fatalf("%s modified ~/.claude skill: err=%v got=%q", tc.name, err, string(got))
			}
		}

		// Opting back in with --install-skill updates both existing targets.
		stdout4, stderr4, err := runPiped(t, env, "--no-input", "--install-skill")
		if err != nil {
			t.Fatalf("--no-input --install-skill rerun failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout4, stderr4)
		}
		if got, err := os.ReadFile(skillPath); err != nil || string(got) != skill.Doc {
			t.Fatalf("--install-skill did not update ~/.agents skill: err=%v", err)
		}
		if got, err := os.ReadFile(claudeSkillPath); err != nil || string(got) != skill.Doc {
			t.Fatalf("--install-skill did not update ~/.claude skill: err=%v", err)
		}
	})

	t.Run("asks", func(t *testing.T) {
		testInstallScriptAsks(t, scriptPath, func(t *testing.T, home, releases string, extra ...string) []string {
			return append([]string{
				"HOME=" + home, "PATH=" + cleanSystemPath, "SHELL=/bin/sh", "TMPDIR=" + t.TempDir(), "DEVICE_SLOT_RELEASES_BASE=" + releases,
			}, extra...)
		})
	})

	t.Run("wsl_detection_and_ubuntu_profile", func(t *testing.T) {
		fakeBin := "#!/bin/sh\n" +
			"if [ \"$1\" = \"version\" ]; then\n" +
			"  printf '{\"ok\":true,\"v\":1,\"data\":{\"version\":\"v2.2.0\"}}\\n'\n" +
			"  exit 0\n" +
			"fi\n" +
			"if [ \"$1\" = \"skill\" ] && [ \"$2\" = \"install\" ]; then\n" +
			"  mkdir -p \"$HOME/.agents/skills/device-slot\"\n" +
			"  printf 'ok\\n' > \"$HOME/.agents/skills/device-slot/SKILL.md\"\n" +
			"  printf '{\"ok\":true,\"v\":1,\"data\":{\"targets\":[{\"path\":\"%s/.agents/skills/device-slot/SKILL.md\",\"status\":\"updated\",\"changed\":true}],\"changed\":true}}\\n' \"$HOME\"\n" +
			"  exit 0\n" +
			"fi\n" +
			"exit 2\n"

		srv := upgradetest.Serve(t, upgradetest.Release{
			Tag:    "v2.2.0",
			GOOS:   "linux",
			GOARCH: "amd64",
			Binary: fakeBin,
		})

		shimDir := t.TempDir()
		unameShim := filepath.Join(shimDir, "uname")
		if err := os.WriteFile(unameShim, []byte("#!/bin/sh\ncase \"$1\" in\n  -s) echo Linux ;;\n  -m) echo x86_64 ;;\n  *) echo Linux ;;\nesac\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		home := t.TempDir()
		ubuntuProfile := "# Ubuntu default profile\nif [ -d \"$HOME/.local/bin\" ] ; then\n    PATH=\"$HOME/.local/bin:$PATH\"\nfi\n"
		if err := os.WriteFile(filepath.Join(home, ".profile"), []byte(ubuntuProfile), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, ".bashrc"), []byte("# Ubuntu bashrc\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		env := baseEnv(home, shimDir+":"+cleanSystemPath, "/bin/bash", srv.URL, "WSL_DISTRO_NAME=Ubuntu")
		stdout, stderr, err := runPiped(t, env)
		if err != nil {
			t.Fatalf("WSL install failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if !strings.Contains(stdout, "WSL (linux/amd64)") || !strings.Contains(stdout, "WSL tip:") {
			t.Fatalf("expected WSL detection output, got:\n%s", stdout)
		}
		gotProfile, _ := os.ReadFile(filepath.Join(home, ".profile"))
		if string(gotProfile) != ubuntuProfile {
			t.Fatalf("Ubuntu .profile already configures $HOME/.local/bin and should not be modified:\n%s", string(gotProfile))
		}
		gotBashrc, _ := os.ReadFile(filepath.Join(home, ".bashrc"))
		if !strings.Contains(string(gotBashrc), "# Added by device-slot installer") {
			t.Fatalf("expected .bashrc to receive PATH block in WSL, got:\n%s", string(gotBashrc))
		}
	})

	t.Run("native_windows_git_bash_refused_with_wsl_hint", func(t *testing.T) {
		srv := upgradetest.Serve(t, upgradetest.Release{
			Tag:    testTag,
			GOOS:   runtime.GOOS,
			GOARCH: runtime.GOARCH,
			Binary: upgradetest.ScriptReporting(testTag),
		})
		shimDir := t.TempDir()
		unameShim := filepath.Join(shimDir, "uname")
		if err := os.WriteFile(unameShim, []byte("#!/bin/sh\ncase \"$1\" in\n  -s) echo MINGW64_NT-10.0-22631 ;;\n  -m) echo x86_64 ;;\n  *) echo MINGW64_NT-10.0-22631 ;;\nesac\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		env := baseEnv(t.TempDir(), shimDir+":"+cleanSystemPath, "/bin/bash", srv.URL)
		_, stderr, err := runPiped(t, env)
		if err == nil {
			t.Fatal("expected native Windows / MINGW to fail")
		}
		if !strings.Contains(stderr, "WSL2") || !strings.Contains(stderr, "wsl -- sh -c") {
			t.Fatalf("expected actionable WSL2 instructions in stderr, got:\n%s", stderr)
		}
		if srv.Downloads() != 0 || srv.Hits("/"+upgrade.Repo+"/releases/latest") != 0 {
			t.Fatalf("native Windows refusal must make zero network calls")
		}
	})

	t.Run("checksum_mismatch_preserves_existing_binary", func(t *testing.T) {
		badSums := strings.Repeat("0", 64) + "  " + upgrade.AssetName(testTag, runtime.GOOS, runtime.GOARCH) + "\n"
		srv := upgradetest.Serve(t, upgradetest.Release{
			Tag:    testTag,
			GOOS:   runtime.GOOS,
			GOARCH: runtime.GOARCH,
			Binary: upgradetest.ScriptReporting(testTag),
			Sums:   &badSums,
		})
		home := t.TempDir()
		binDir := filepath.Join(home, ".local", "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		existing := filepath.Join(binDir, "device-slot")
		if err := os.WriteFile(existing, []byte("keep-me"), 0o755); err != nil {
			t.Fatal(err)
		}

		env := baseEnv(home, cleanSystemPath, "/bin/sh", srv.URL)
		_, stderr, err := runPiped(t, env)
		if err == nil {
			t.Fatal("expected checksum mismatch to fail")
		}
		if !strings.Contains(stderr, "SHA-256 mismatch") {
			t.Fatalf("unexpected stderr:\n%s", stderr)
		}
		got, err := os.ReadFile(existing)
		if err != nil || string(got) != "keep-me" {
			t.Fatalf("existing binary modified after checksum failure: err=%v got=%q", err, string(got))
		}
	})

	t.Run("tarball_path_traversal_rejected", func(t *testing.T) {
		pkg := strings.TrimSuffix(upgrade.AssetName(testTag, runtime.GOOS, runtime.GOARCH), ".tar.gz")
		entries := append(
			upgradetest.DistEntries(testTag, runtime.GOOS, runtime.GOARCH, upgradetest.ScriptReporting(testTag)),
			upgradetest.Entry{Name: "../escape.txt", Body: "evil", Mode: 0o644},
		)
		_ = pkg
		srv := upgradetest.Serve(t, upgradetest.Release{
			Tag:     testTag,
			GOOS:    runtime.GOOS,
			GOARCH:  runtime.GOARCH,
			Entries: entries,
		})
		home := t.TempDir()
		env := baseEnv(home, cleanSystemPath, "/bin/sh", srv.URL)
		_, stderr, err := runPiped(t, env)
		if err == nil {
			t.Fatal("expected path traversal tarball to fail")
		}
		if !strings.Contains(stderr, "unsafe archive entry") {
			t.Fatalf("unexpected stderr:\n%s", stderr)
		}
		if _, statErr := os.Stat(filepath.Join(home, ".local", "bin", "device-slot")); !os.IsNotExist(statErr) {
			t.Fatalf("tarball traversal should not install binary")
		}
	})

	t.Run("failed_smoke_check_preserves_existing_binary", func(t *testing.T) {
		srv := upgradetest.Serve(t, upgradetest.Release{
			Tag:    testTag,
			GOOS:   runtime.GOOS,
			GOARCH: runtime.GOARCH,
			Binary: "#!/bin/sh\necho broken >&2\nexit 1\n",
		})
		home := t.TempDir()
		binDir := filepath.Join(home, ".local", "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		existing := filepath.Join(binDir, "device-slot")
		if err := os.WriteFile(existing, []byte("good-binary"), 0o755); err != nil {
			t.Fatal(err)
		}

		env := baseEnv(home, cleanSystemPath, "/bin/sh", srv.URL)
		_, stderr, err := runPiped(t, env)
		if err == nil {
			t.Fatal("expected smoke-check failure to abort install")
		}
		if !strings.Contains(stderr, "smoke check") {
			t.Fatalf("unexpected stderr:\n%s", stderr)
		}
		got, err := os.ReadFile(existing)
		if err != nil || string(got) != "good-binary" {
			t.Fatalf("existing binary modified after smoke failure: err=%v got=%q", err, string(got))
		}
		entries, _ := os.ReadDir(binDir)
		if len(entries) != 1 {
			t.Fatalf("leftover staging files in %s: %v", binDir, entries)
		}
	})

	t.Run("flags_custom_dir_fish_and_opt_outs", func(t *testing.T) {
		srv := upgradetest.Serve(t, upgradetest.Release{
			Tag:    "v2.3.0",
			GOOS:   runtime.GOOS,
			GOARCH: runtime.GOARCH,
			Binary: string(realBinBytes),
		})
		home := t.TempDir()
		customDir := filepath.Join(home, "my tools", "bin")

		// First: --version without leading v, --no-skill, --no-modify-path.
		env := baseEnv(home, cleanSystemPath, "/usr/bin/fish", srv.URL)
		stdout, stderr, err := runPiped(t, env, "--version", "2.3.0", "--dir", customDir, "--no-skill", "--no-modify-path")
		if err != nil {
			t.Fatalf("custom install failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if srv.Hits("/"+upgrade.Repo+"/releases/latest") != 0 {
			t.Fatalf("--version should skip /releases/latest lookup")
		}
		if _, err := os.Stat(filepath.Join(customDir, "device-slot")); err != nil {
			t.Fatalf("custom dir binary missing: %v", err)
		}
		if _, err := os.Stat(filepath.Join(home, ".agents")); !os.IsNotExist(err) {
			t.Fatalf("--no-skill must not create ~/.agents")
		}
		fishRC := filepath.Join(home, ".config", "fish", "config.fish")
		if _, err := os.Stat(fishRC); !os.IsNotExist(err) {
			t.Fatalf("--no-modify-path must not create fish config")
		}

		// Second: allow fish PATH modification and custom --skill-dir.
		customSkillDir := filepath.Join(home, "custom-skills")
		stdout, stderr, err = runPiped(t, env, "--version=v2.3.0", "--dir", customDir, "--skill-dir", customSkillDir)
		if err != nil {
			t.Fatalf("fish install failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		gotFish, err := os.ReadFile(fishRC)
		if err != nil {
			t.Fatalf("expected fish config to be created: %v", err)
		}
		if !strings.Contains(string(gotFish), "fish_add_path -m '"+customDir+"'") {
			t.Fatalf("unexpected fish config:\n%s", string(gotFish))
		}
		if _, err := os.Stat(filepath.Join(customSkillDir, skill.Name, "SKILL.md")); err != nil {
			t.Fatalf("custom skill dir missing SKILL.md: %v", err)
		}
		for _, untouched := range []string{
			filepath.Join(home, ".agents"),
			filepath.Join(home, ".claude"),
		} {
			if _, statErr := os.Stat(untouched); !os.IsNotExist(statErr) {
				t.Fatalf("--skill-dir must not touch %s (err=%v)", untouched, statErr)
			}
		}

		// Rerunning must not duplicate the fish_add_path entry.
		_, _, err = runPiped(t, env, "--version=v2.3.0", "--dir", customDir, "--skill-dir", customSkillDir)
		if err != nil {
			t.Fatalf("fish rerun failed: %v", err)
		}
		gotFish2, _ := os.ReadFile(fishRC)
		if !bytes.Equal(gotFish, gotFish2) {
			t.Fatalf("fish config changed on idempotent rerun:\n--- before\n%s\n--- after\n%s", gotFish, gotFish2)
		}
	})

	t.Run("path_already_set_skips_rc_writes", func(t *testing.T) {
		srv := upgradetest.Serve(t, upgradetest.Release{
			Tag:    testTag,
			GOOS:   runtime.GOOS,
			GOARCH: runtime.GOARCH,
			Binary: string(realBinBytes),
		})
		home := t.TempDir()
		binDir := filepath.Join(home, ".local", "bin")
		env := baseEnv(home, binDir+":"+cleanSystemPath, "/bin/bash", srv.URL)
		stdout, stderr, err := runPiped(t, env)
		if err != nil {
			t.Fatalf("install failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		if !strings.Contains(stdout, "already on PATH") {
			t.Fatalf("expected already-on-PATH summary, got:\n%s", stdout)
		}
		for _, rc := range []string{".bashrc", ".zshrc", ".profile"} {
			if _, err := os.Stat(filepath.Join(home, rc)); !os.IsNotExist(err) {
				t.Fatalf("rc file %s should not be created when install dir is already on PATH", rc)
			}
		}
	})

	t.Run("help_and_invalid_inputs", func(t *testing.T) {
		home := t.TempDir()
		env := baseEnv(home, cleanSystemPath, "/bin/sh", "https://github.com")
		stdout, stderr, err := runPiped(t, env, "--help")
		if err != nil || !strings.Contains(stdout, "Usage:") {
			t.Fatalf("--help failed: err=%v stdout=%q stderr=%q", err, stdout, stderr)
		}
		for _, tc := range []struct {
			name  string
			args  []string
			extra []string
		}{
			{"bad_version", []string{"--version", "../evil"}, nil},
			{"bad_repo", nil, []string{"DEVICE_SLOT_REPO=a/b/c"}},
			{"bad_scheme", nil, []string{"DEVICE_SLOT_RELEASES_BASE=ftp://example.com"}},
			{"unknown_flag", []string{"--bogus"}, nil},
		} {
			_, _, err := runPiped(t, append(append([]string{}, env...), tc.extra...), tc.args...)
			if err == nil {
				t.Fatalf("%s: expected non-zero exit", tc.name)
			}
		}

		// Conflicting --no-skill and --install-skill must fail before any download.
		srv := upgradetest.Serve(t, upgradetest.Release{
			Tag:    testTag,
			GOOS:   runtime.GOOS,
			GOARCH: runtime.GOARCH,
			Binary: upgradetest.ScriptReporting(testTag),
		})
		conflictEnv := baseEnv(t.TempDir(), cleanSystemPath, "/bin/sh", srv.URL)
		_, conflictErr, err := runPiped(t, conflictEnv, "--no-skill", "--install-skill")
		if err == nil {
			t.Fatal("expected --no-skill --install-skill to fail")
		}
		if !strings.Contains(conflictErr, "--no-skill and --install-skill cannot be used together") {
			t.Fatalf("unexpected conflict stderr:\n%s", conflictErr)
		}
		if srv.Downloads() != 0 || srv.Hits("/"+upgrade.Repo+"/releases/latest") != 0 {
			t.Fatalf("conflicting skill flags must make zero network calls (downloads=%d latest=%d)", srv.Downloads(), srv.Hits("/"+upgrade.Repo+"/releases/latest"))
		}
	})
}
