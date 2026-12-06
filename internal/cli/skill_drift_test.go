package cli

import (
	"flag"
	"os"
	"strings"
	"testing"

	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/skill"
)

var update = flag.Bool("update", false, "rewrite internal/skill/SKILL.md's generated sections from the registry")

// TestSkillDoesNotDrift regenerates SKILL.md's commands, global-flags, and
// exit-codes sections from the registry and fails when the embedded file
// differs. After adding or changing a verb, run:
//
//	go test ./internal/cli -run TestSkillDoesNotDrift -update
func TestSkillDoesNotDrift(t *testing.T) {
	doc := skill.Doc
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
