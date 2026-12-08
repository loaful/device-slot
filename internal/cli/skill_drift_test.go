package cli

import (
	"bytes"
	"compress/gzip"
	"flag"
	"os"
	"strings"
	"testing"

	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/skill"
)

var update = flag.Bool("update", false, "rewrite internal/skill/SKILL.md's generated sections from the registry")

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

// TestSkillDoesNotDrift regenerates SKILL.md's commands, global-flags, and
// exit-codes sections from the registry and fails when the embedded file
// differs. After adding or changing a verb, run:
//
//	go test ./internal/cli -run TestSkillDoesNotDrift -update
func TestSkillDoesNotDrift(t *testing.T) {
	doc := skill.Doc
	if *update {
		if raw, err := os.ReadFile("../skill/SKILL.md"); err == nil {
			doc = string(raw)
		}
	}
	for _, s := range Build().SkillSections() {
		if *update {
			var err error
			if doc, err = skill.Splice(doc, s.Name, s.Body); err != nil {
				t.Fatal(err)
			}
			continue
		}
		got, ok := skill.Section(doc, s.Name)
		if !ok {
			t.Fatalf("SKILL.md lacks the generated %q section", s.Name)
		}
		if got != s.Body {
			t.Errorf("SKILL.md section %q drifted from the registry; run go test ./internal/cli -run TestSkillDoesNotDrift -update\n--- embedded\n%s\n--- generated\n%s", s.Name, got, s.Body)
		}
	}
	if *update {
		if err := os.WriteFile("../skill/SKILL.md", []byte(doc), 0o644); err != nil {
			t.Fatal(err)
		}
		legacyRaw, err := os.ReadFile("../skill/ADB_SLOT_SKILL.md")
		if err != nil {
			t.Fatal(err)
		}
		bundle := make([]byte, 0, len(doc)+1+len(legacyRaw))
		bundle = append(bundle, doc...)
		bundle = append(bundle, 0)
		bundle = append(bundle, legacyRaw...)
		gz, err := gzipBytesDeterministic(bundle)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("../skill/skills.gz", gz, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	// Verify the embedded gzip bundle stays byte-for-byte in sync with the source markdown files.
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
}

func TestSkillNamesEveryCommand(t *testing.T) {
	for _, v := range Build().Verbs {
		cmd := v.Command(registry.DefaultProgram)
		if !strings.Contains(skill.Doc, cmd) {
			t.Errorf("SKILL.md never mentions %q", cmd)
		}
	}
}
