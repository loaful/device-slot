package skill

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/device-slot/internal/envelope"
)

func TestTargetsAndInstall(t *testing.T) {
	home := t.TempDir()
	// Default home targets ~/.agents/skills/device-slot/SKILL.md.
	specs, catalog, err := Targets(home, "")
	if err != nil {
		t.Fatal(err)
	}
	if catalog || len(specs) != 1 || specs[0].Path != filepath.Join(home, ".agents", "skills", Name, "SKILL.md") {
		t.Fatalf("unexpected default targets: specs=%+v catalog=%v", specs, catalog)
	}

	// Empty HOME without --dir must return usage_error with runnable next_action (S6).
	if _, _, err := Targets("", ""); err == nil {
		t.Fatal("expected error with empty HOME and empty --dir")
	} else {
		e := envelope.As(err)
		if e.Code != envelope.CodeUsageError || e.ExitStatus() != 2 || e.NextAction == "" {
			t.Fatalf("got %+v, want usage_error/2 with runnable next_action", e)
		}
	}

	// Catalog directory takes precedence when present.
	if err := os.MkdirAll(CatalogDir(home), 0o755); err != nil {
		t.Fatal(err)
	}
	specs, catalog, err = Targets(home, "")
	if err != nil {
		t.Fatal(err)
	}
	if !catalog || len(specs) != 1 || specs[0].Path != filepath.Join(CatalogDir(home), Name, "SKILL.md") {
		t.Fatalf("unexpected catalog targets: specs=%+v catalog=%v", specs, catalog)
	}

	// Explicit --dir overrides catalog.
	customDir := t.TempDir()
	specs, catalog, err = Targets(home, customDir)
	if err != nil || catalog || len(specs) != 1 {
		t.Fatalf("unexpected custom targets: specs=%+v catalog=%v err=%v", specs, catalog, err)
	}

	// Dry run leaves disk untouched; real install writes once and repeats with changed=false.
	targets, err := Install(specs, true)
	if err != nil || len(targets) != 1 || !targets[0].Changed || targets[0].Status != "would_update" {
		t.Fatalf("dry-run install: targets=%+v err=%v", targets, err)
	}
	if _, err := os.Stat(specs[0].Path); !os.IsNotExist(err) {
		t.Fatalf("dry-run created file: %v", err)
	}

	targets, err = Install(specs, false)
	if err != nil || !targets[0].Changed || targets[0].Status != "updated" {
		t.Fatalf("real install: targets=%+v err=%v", targets, err)
	}
	got, err := os.ReadFile(specs[0].Path)
	if err != nil || string(got) != Doc {
		t.Fatalf("installed doc mismatch: err=%v", err)
	}
	refsRoot := filepath.Join(filepath.Dir(specs[0].Path), "references")
	for _, refName := range ReferenceNames() {
		refBytes, rerr := os.ReadFile(filepath.Join(refsRoot, refName))
		if rerr != nil || string(refBytes) != References[refName] {
			t.Fatalf("installed reference %s mismatch: err=%v", refName, rerr)
		}
	}

	targets, err = Install(specs, false)
	if err != nil || targets[0].Changed || targets[0].Status != "unchanged" {
		t.Fatalf("idempotent install should report changed=false: %+v err=%v", targets, err)
	}

	// Drift in a single references/*.md file must report would_update / updated.
	if len(ReferenceNames()) > 0 {
		firstRef := filepath.Join(refsRoot, ReferenceNames()[0])
		if err := os.WriteFile(firstRef, []byte("stale"), 0o644); err != nil {
			t.Fatal(err)
		}
		targets, err = Install(specs, true)
		if err != nil || !targets[0].Changed || targets[0].Status != "would_update" {
			t.Fatalf("reference drift dry-run: %+v err=%v", targets, err)
		}
		targets, err = Install(specs, false)
		if err != nil || !targets[0].Changed || targets[0].Status != "updated" {
			t.Fatalf("reference drift repair: %+v err=%v", targets, err)
		}
	}
}

func TestInstallRejectsSymlinkEscapeInDryRunAndWrite(t *testing.T) {
	base := t.TempDir()
	requested := filepath.Join(base, "requested")
	elsewhere := filepath.Join(base, "elsewhere")
	if err := os.MkdirAll(requested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(requested, Name)); err != nil {
		t.Fatal(err)
	}

	specs, _, err := Targets(base, requested)
	if err != nil {
		t.Fatal(err)
	}
	for _, dry := range []bool{true, false} {
		targets, err := Install(specs, dry)
		if err == nil {
			t.Fatalf("dry=%v: expected symlink refusal, got nil (targets=%+v)", dry, targets)
		}
		e := envelope.As(err)
		if e.Code != envelope.CodeInvalidInput || e.ExitStatus() != 2 {
			t.Fatalf("dry=%v: got %s/%d, want invalid_input/2", dry, e.Code, e.ExitStatus())
		}
		if _, statErr := os.Stat(filepath.Join(elsewhere, "SKILL.md")); !os.IsNotExist(statErr) {
			t.Fatalf("dry=%v: symlink target received file!", dry)
		}
	}
}

func TestInstallReportsPartialFailureWithAllTargetStatuses(t *testing.T) {
	home := t.TempDir()
	// Create ~/.claude/skills/device-slot/SKILL.md as a directory so the second target fails.
	badTarget := filepath.Join(home, ".claude", "skills", Name, "SKILL.md")
	if err := os.MkdirAll(badTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	specs, _, err := Targets(home, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(specs) != 2 {
		t.Fatalf("expected 2 targets, got %d", len(specs))
	}
	targets, err := Install(specs, false)
	if err == nil {
		t.Fatal("expected partial failure error")
	}
	e := envelope.As(err)
	if !e.Changed {
		t.Fatalf("expected Changed=true after first target succeeded")
	}
	if len(targets) != 2 || targets[0].Status != "updated" || targets[1].Status != "failed" || targets[1].Error == "" {
		t.Fatalf("unexpected partial target statuses: %+v", targets)
	}
}

func TestSpliceAndSection(t *testing.T) {
	doc := "head\n<!-- BEGIN GENERATED: x -->\nold\n<!-- END GENERATED: x -->\ntail\n"
	sec, ok := Section(doc, "x")
	if !ok || sec != "old\n" {
		t.Fatalf("Section = %q, %v", sec, ok)
	}
	out, err := Splice(doc, "x", "new\n")
	if err != nil || !strings.Contains(out, "new\n") || strings.Contains(out, "old\n") {
		t.Fatalf("Splice = %q, %v", out, err)
	}
}
