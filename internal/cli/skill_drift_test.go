package cli

import (
	"bytes"
	"compress/gzip"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/skill"
)

var update = flag.Bool("update", false, "rewrite internal/skill/references/commands.md and skills.gz from the registry")

func gzipBytesDeterministic(raw []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(raw); err != nil {
		_ = zw.Close()
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func readSkillReferencesFromDisk(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	refs := make(map[string]string, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		raw, rerr := os.ReadFile(filepath.Join(dir, e.Name()))
		if rerr != nil {
			t.Fatal(rerr)
		}
		refs[e.Name()] = string(raw)
	}
	return refs
}

// TestSkillDoesNotDrift regenerates references/commands.md's commands,
// global-flags, and exit-codes sections from the registry and fails when the
// embedded skill bundle (SKILL.md + ADB_SLOT_SKILL.md + references/*.md) differs.
// After adding or changing a verb or skill doc, run:
//
//	go test ./internal/cli -run TestSkillDoesNotDrift -update
func TestSkillDoesNotDrift(t *testing.T) {
	const refsDir = "../skill/references"
	const cmdsRef = "commands.md"

	cmdsDoc := skill.References[cmdsRef]
	if *update {
		if raw, err := os.ReadFile(filepath.Join(refsDir, cmdsRef)); err == nil {
			cmdsDoc = string(raw)
		}
	}
	for _, s := range Build().SkillSections() {
		if *update {
			var err error
			if cmdsDoc, err = skill.Splice(cmdsDoc, s.Name, s.Body); err != nil {
				t.Fatal(err)
			}
			continue
		}
		got, ok := skill.Section(cmdsDoc, s.Name)
		if !ok {
			t.Fatalf("references/commands.md lacks the generated %q section", s.Name)
		}
		if got != s.Body {
			t.Errorf("references/commands.md section %q drifted from the registry; run go test ./internal/cli -run TestSkillDoesNotDrift -update\n--- embedded\n%s\n--- generated\n%s", s.Name, got, s.Body)
		}
	}
	if *update {
		if err := os.WriteFile(filepath.Join(refsDir, cmdsRef), []byte(cmdsDoc), 0o644); err != nil {
			t.Fatal(err)
		}
		docRaw, err := os.ReadFile("../skill/SKILL.md")
		if err != nil {
			t.Fatal(err)
		}
		legacyRaw, err := os.ReadFile("../skill/ADB_SLOT_SKILL.md")
		if err != nil {
			t.Fatal(err)
		}
		refs := readSkillReferencesFromDisk(t, refsDir)
		bundle := skill.PackBundle(string(docRaw), string(legacyRaw), refs)
		gz, err := gzipBytesDeterministic(bundle)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("../skill/skills.gz", gz, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}

	// Verify the embedded gzip bundle stays byte-for-byte in sync with source markdown files.
	if raw, err := os.ReadFile("../skill/SKILL.md"); err != nil {
		t.Fatal(err)
	} else if string(raw) != skill.Doc {
		t.Fatalf("embedded skills.gz drifted from internal/skill/SKILL.md; run go test ./internal/cli -run TestSkillDoesNotDrift -update")
	}
	if raw, err := os.ReadFile("../skill/ADB_SLOT_SKILL.md"); err != nil {
		t.Fatal(err)
	} else if string(raw) != skill.LegacyAdbSlotDoc {
		t.Fatalf("embedded skills.gz drifted from internal/skill/ADB_SLOT_SKILL.md; run go test ./internal/cli -run TestSkillDoesNotDrift -update")
	}
	diskRefs := readSkillReferencesFromDisk(t, refsDir)
	if len(diskRefs) != len(skill.References) {
		t.Fatalf("embedded references count = %d, disk = %d; run go test ./internal/cli -run TestSkillDoesNotDrift -update", len(skill.References), len(diskRefs))
	}
	for name, diskBody := range diskRefs {
		if embBody, ok := skill.References[name]; !ok || embBody != diskBody {
			t.Fatalf("embedded skills.gz drifted from internal/skill/references/%s; run go test ./internal/cli -run TestSkillDoesNotDrift -update", name)
		}
	}
}

func TestSkillNamesEveryCommand(t *testing.T) {
	var combined strings.Builder
	combined.WriteString(skill.Doc)
	for _, name := range skill.ReferenceNames() {
		combined.WriteByte('\n')
		combined.WriteString(skill.References[name])
	}
	full := combined.String()
	for _, v := range Build().Verbs {
		cmd := v.Command(registry.DefaultProgram)
		if !strings.Contains(full, cmd) {
			t.Errorf("embedded skill bundle never mentions %q", cmd)
		}
	}
	for _, g := range Build().Groups {
		if !strings.Contains(skill.Doc, g.Name) {
			t.Errorf("top-level SKILL.md never mentions command group %q", g.Name)
		}
	}
}
