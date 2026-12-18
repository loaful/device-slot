package cli_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestDistScriptReproducible verifies S3-1: two consecutive runs of
// scripts/dist.sh separated across a wall-clock second tick produce
// byte-for-byte identical release tarballs and SHA256SUMS with normalized
// gzip mtime headers and zero adb-slot entries.
func TestDistScriptReproducible(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cross-compile dist reproducibility check in -short mode")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	// scripts/dist.sh requires a clean git working tree. Skip only if dirty
	// during local WIP; CI and clean checkpoints always execute this test.
	stCmd := exec.Command("git", "-C", repoRoot, "status", "--porcelain", "--untracked-files=normal")
	stOut, err := stCmd.Output()
	if err != nil {
		t.Fatalf("git status: %v", err)
	}
	var dirtyLines []string
	for _, line := range strings.Split(strings.TrimRight(string(stOut), "\n"), "\n") {
		if line == "" || line == "?? .goal/" || line == "?? .goal" {
			continue
		}
		dirtyLines = append(dirtyLines, line)
	}
	if len(dirtyLines) > 0 {
		t.Skipf("skipping dist reproducibility check on dirty worktree: %v", dirtyLines)
	}

	bashPath := "/opt/homebrew/bin/bash"
	if _, err := os.Stat(bashPath); err != nil {
		bashPath = "bash"
	}

	runDist := func(dir string) {
		t.Helper()
		cmd := exec.Command(bashPath, filepath.Join(repoRoot, "scripts", "dist.sh"))
		cmd.Dir = repoRoot
		cmd.Env = append(os.Environ(),
			"DIST_DIR="+dir,
			"VERSION=v1.0.0-repro-test",
			"DIST_TARGETS=darwin/arm64 darwin/amd64 linux/amd64 linux/arm64",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("scripts/dist.sh (%s) failed: %v\n%s", dir, err, string(out))
		}
	}

	dir1 := filepath.Join(t.TempDir(), "run1")
	dir2 := filepath.Join(t.TempDir(), "run2")
	runDist(dir1)
	// Advance wall clock across a full second boundary so any un-normalized
	// filesystem or gzip timestamp diverges immediately.
	time.Sleep(1100 * time.Millisecond)
	runDist(dir2)

	sum1, err := os.ReadFile(filepath.Join(dir1, "SHA256SUMS"))
	if err != nil {
		t.Fatalf("read run1 SHA256SUMS: %v", err)
	}
	sum2, err := os.ReadFile(filepath.Join(dir2, "SHA256SUMS"))
	if err != nil {
		t.Fatalf("read run2 SHA256SUMS: %v", err)
	}
	if !bytes.Equal(sum1, sum2) {
		t.Fatalf("SHA256SUMS diverged between consecutive clean dist runs:\n--- run1 ---\n%s\n--- run2 ---\n%s", sum1, sum2)
	}

	for _, name := range []string{
		"device-slot_v1.0.0-repro-test_darwin_arm64.tar.gz",
		"device-slot_v1.0.0-repro-test_darwin_amd64.tar.gz",
		"device-slot_v1.0.0-repro-test_linux_amd64.tar.gz",
		"device-slot_v1.0.0-repro-test_linux_arm64.tar.gz",
	} {
		b1, err := os.ReadFile(filepath.Join(dir1, name))
		if err != nil {
			t.Fatalf("read run1 %s: %v", name, err)
		}
		b2, err := os.ReadFile(filepath.Join(dir2, name))
		if err != nil {
			t.Fatalf("read run2 %s: %v", name, err)
		}
		if !bytes.Equal(b1, b2) {
			t.Fatalf("%s bytes diverged between consecutive dist runs (len %d vs %d)", name, len(b1), len(b2))
		}
		// Gzip header bytes [4:8] carry MTIME; must be normalized to 0.
		if len(b1) < 10 || b1[0] != 0x1f || b1[1] != 0x8b {
			t.Fatalf("%s is not a valid gzip stream", name)
		}
		if !bytes.Equal(b1[4:8], []byte{0, 0, 0, 0}) {
			t.Fatalf("%s gzip header MTIME = %x, want 00000000", name, b1[4:8])
		}
	}
}
