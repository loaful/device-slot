// Package skill embeds SKILL.md plus its progressive-disclosure references/
// directory describing this exact binary, and installs them atomically where
// agent harnesses look for skills. Generated sections are verified against the
// command registry by TestSkillDoesNotDrift.
package skill

import (
	"compress/gzip"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/loaful/device-slot/internal/envelope"
)

//go:embed skills.gz
var embeddedSkillsGZ string

// Doc is the embedded device-slot SKILL.md.
var Doc string

// LegacyAdbSlotDoc is the embedded adb-slot compatibility SKILL.md printed
// when the binary is invoked as adb-slot.
var LegacyAdbSlotDoc string

// References holds the embedded progressive-disclosure files under
// device-slot/references/<filename> (keyed by base filename, e.g. "provider.md").
var References map[string]string

func init() {
	r, err := gzip.NewReader(strings.NewReader(embeddedSkillsGZ))
	if err != nil {
		panic("skill: corrupt embedded gzip: " + err.Error())
	}
	defer r.Close()
	const maxSkillBytes = 2 << 20
	b, err := io.ReadAll(io.LimitReader(r, maxSkillBytes+1))
	if err != nil {
		panic("skill: read embedded gzip: " + err.Error())
	}
	if len(b) > maxSkillBytes {
		panic("skill: embedded skill bundle exceeds size limit")
	}
	parts := strings.Split(string(b), "\x00")
	if len(parts) < 2 || len(parts)%2 != 0 {
		panic("skill: corrupt embedded skill bundle")
	}
	Doc, LegacyAdbSlotDoc = parts[0], parts[1]
	refs := make(map[string]string, (len(parts)-2)/2)
	for i := 2; i < len(parts); i += 2 {
		name := parts[i]
		if name == "" || strings.Contains(name, "/") || strings.Contains(name, "\\") || name == "." || name == ".." {
			panic("skill: invalid embedded reference name: " + name)
		}
		refs[name] = parts[i+1]
	}
	References = refs
}

// ReferenceNames returns the sorted filenames embedded under references/.
func ReferenceNames() []string {
	return slices.Sorted(maps.Keys(References))
}

// LookupReference resolves a reference name ("provider", "provider.md", or
// "references/provider.md") against References.
func LookupReference(target string) (name, body string, ok bool) {
	clean := strings.TrimPrefix(strings.TrimSpace(target), "references/")
	if clean == "" {
		return "", "", false
	}
	if !strings.HasSuffix(clean, ".md") {
		clean += ".md"
	}
	b, found := References[clean]
	if !found {
		return "", "", false
	}
	return clean, b, true
}

// PackBundle serializes Doc, LegacyAdbSlotDoc, and sorted References into the
// deterministic null-delimited payload compressed inside skills.gz.
func PackBundle(doc, legacy string, refs map[string]string) []byte {
	names := slices.Sorted(maps.Keys(refs))
	total := len(doc) + 1 + len(legacy)
	for _, n := range names {
		total += 1 + len(n) + 1 + len(refs[n])
	}
	out := make([]byte, 0, total)
	out = append(out, doc...)
	out = append(out, 0)
	out = append(out, legacy...)
	for _, n := range names {
		out = append(out, 0)
		out = append(out, n...)
		out = append(out, 0)
		out = append(out, refs[n]...)
	}
	return out
}

// Name is the skill's directory name.
const Name = "device-slot"

const (
	skillFile     = "SKILL.md"
	referencesDir = "references"
)

func begin(name string) string { return "<!-- BEGIN GENERATED: " + name + " -->\n" }
func end(name string) string   { return "<!-- END GENERATED: " + name + " -->" }

// Section returns the body between a section's markers.
func Section(doc, name string) (string, bool) {
	_, after, ok := strings.Cut(doc, begin(name))
	if !ok {
		return "", false
	}
	body, _, ok := strings.Cut(after, end(name))
	return body, ok
}

// Splice replaces a section's body.
func Splice(doc, name, body string) (string, error) {
	head, after, ok := strings.Cut(doc, begin(name))
	if !ok {
		return "", fmt.Errorf("skill doc has no %q marker", strings.TrimSpace(begin(name)))
	}
	_, tail, ok := strings.Cut(after, end(name))
	if !ok {
		return "", fmt.Errorf("skill doc has no %q marker", end(name))
	}
	return head + begin(name) + body + end(name) + tail, nil
}

// TargetSpec describes a rooted installation destination (<Root>/device-slot/SKILL.md).
type TargetSpec struct {
	Root string
	Path string
}

// Target is one install location and what installing did there.
type Target struct {
	Path    string `json:"path"`
	Status  string `json:"status"`
	Changed bool   `json:"changed"`
	Error   string `json:"error,omitempty"`
}

// CatalogDir is skills-switch's catalog of local shared skills under home.
func CatalogDir(home string) string {
	return filepath.Join(home, ".agents", "resources", "skills", "local", "shared")
}

// EnableCommand is the skills-switch command that projects the catalog copy
// into Claude Code and Codex; installing never runs it.
func EnableCommand(home string) string {
	return "skills-switch --resources " + filepath.Join(home, ".agents", "resources") + " skills enable local-shared/" + Name + "/" + Name + " --scope global --client claude --client codex"
}

// Targets lists where `skill install` writes, anchored to each selected root
// directory, and whether that root is the skills-switch catalog.
func Targets(home, dir string) (specs []TargetSpec, catalog bool, err error) {
	var dirs []string
	switch {
	case dir != "":
		dirs = []string{filepath.Clean(dir)}
	case home == "":
		return nil, false, envelope.New(envelope.CodeUsageError, "HOME is unset, so there is no skills directory to install into; pass --dir").
			WithHint("pass --dir <path> to choose an installation directory").
			WithNextAction("device-slot skill install --help")
	case isDir(CatalogDir(home)):
		dirs, catalog = []string{CatalogDir(home)}, true
	default:
		dirs = []string{filepath.Join(home, ".agents", "skills")}
		if isDir(filepath.Join(home, ".claude", "skills")) {
			dirs = append(dirs, filepath.Join(home, ".claude", "skills"))
		}
	}
	specs = make([]TargetSpec, len(dirs))
	for i, d := range dirs {
		specs[i] = TargetSpec{Root: d, Path: filepath.Join(d, Name, skillFile)}
	}
	return specs, catalog, nil
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// Install writes Doc and References to every target whose content differs,
// confining all tool-appended path segments inside each target's selected Root
// so a symlink in <root>/device-slot, references/, or any markdown file cannot
// escape it. With dryRun it performs the same confinement and diff checks
// without modifying disk.
func Install(specs []TargetSpec, dryRun bool) ([]Target, error) {
	out := make([]Target, 0, len(specs))
	wrote := false
	var firstErr *envelope.Error

	for _, spec := range specs {
		t, written, err := installOne(spec, dryRun)
		if written {
			wrote = true
		}
		if err != nil {
			e := envelope.As(err)
			if firstErr == nil {
				firstErr = e
			}
			t = Target{Path: spec.Path, Status: "failed", Changed: false, Error: e.Message}
		}
		out = append(out, t)
	}
	if firstErr != nil {
		if wrote {
			firstErr.MarkChanged()
		}
		return out, firstErr
	}
	return out, nil
}

type filePlan struct {
	rel     string
	full    string
	content string
	dirty   bool
}

func installOne(spec TargetSpec, dryRun bool) (Target, bool, error) {
	rootInfo, statErr := os.Stat(spec.Root)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return Target{}, false, envelope.New(envelope.CodeInternal, "stat %s: %v", spec.Root, statErr)
	}
	if statErr == nil && !rootInfo.IsDir() {
		return Target{}, false, envelope.New(envelope.CodeInvalidInput, "install root %s is not a directory", spec.Root).
			WithNextAction("device-slot skill install --help")
	}

	// If the root does not exist yet: dry-run reports would_update without creating it.
	if errors.Is(statErr, os.ErrNotExist) {
		if dryRun {
			return Target{Path: spec.Path, Status: "would_update", Changed: true}, false, nil
		}
		if err := os.MkdirAll(spec.Root, 0o755); err != nil {
			return Target{}, false, envelope.New(envelope.CodeInternal, "create %s: %v", spec.Root, err)
		}
	}

	root, err := os.OpenRoot(spec.Root)
	if err != nil {
		return Target{}, false, envelope.New(envelope.CodeInternal, "open root %s: %v", spec.Root, err)
	}
	defer root.Close()

	// Refuse symlink or non-directory at <root>/device-slot and <root>/device-slot/references.
	if err := checkConfinedSubdir(root, spec.Root, Name); err != nil {
		return Target{}, false, err
	}
	if len(References) > 0 {
		if err := checkConfinedSubdir(root, spec.Root, Name+"/"+referencesDir); err != nil {
			return Target{}, false, err
		}
	}

	plans := make([]filePlan, 0, 1+len(References))
	plans = append(plans, filePlan{
		rel:     Name + "/" + skillFile,
		full:    spec.Path,
		content: Doc,
	})
	for _, refName := range ReferenceNames() {
		plans = append(plans, filePlan{
			rel:     Name + "/" + referencesDir + "/" + refName,
			full:    filepath.Join(spec.Root, Name, referencesDir, refName),
			content: References[refName],
		})
	}

	anyChanged := false
	for i := range plans {
		exists, cerr := checkConfinedFile(root, plans[i].full, plans[i].rel)
		if cerr != nil {
			return Target{}, false, cerr
		}
		if !exists {
			plans[i].dirty = true
			anyChanged = true
			continue
		}
		old, rerr := root.ReadFile(plans[i].rel)
		if rerr != nil {
			return Target{}, false, envelope.New(envelope.CodeInternal, "read %s: %v", plans[i].full, rerr)
		}
		if string(old) != plans[i].content {
			plans[i].dirty = true
			anyChanged = true
		}
	}

	if !anyChanged {
		return Target{Path: spec.Path, Status: "unchanged", Changed: false}, false, nil
	}
	if dryRun {
		return Target{Path: spec.Path, Status: "would_update", Changed: true}, false, nil
	}
	for _, p := range plans {
		if !p.dirty {
			continue
		}
		if err := writeAtomicRooted(root, p.rel, []byte(p.content)); err != nil {
			return Target{}, false, envelope.New(envelope.CodeInternal, "write %s: %v", p.full, err)
		}
	}
	return Target{Path: spec.Path, Status: "updated", Changed: true}, true, nil
}

func checkConfinedSubdir(root *os.Root, rootPath, relDir string) error {
	fi, err := root.Lstat(relDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	full := filepath.Join(rootPath, filepath.FromSlash(relDir))
	if err != nil {
		return envelope.New(envelope.CodeInternal, "lstat %s: %v", full, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return envelope.New(envelope.CodeInvalidInput, "refusing to install through symlink %s", full).
			WithHint("remove the symlink or choose a different --dir").
			WithNextAction("device-slot skill install --help")
	}
	if !fi.IsDir() {
		return envelope.New(envelope.CodeInvalidInput, "%s exists and is not a directory", full).
			WithNextAction("device-slot skill install --help")
	}
	return nil
}

func checkConfinedFile(root *os.Root, fullPath, relFile string) (bool, error) {
	fi, err := root.Lstat(relFile)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, envelope.New(envelope.CodeInternal, "lstat %s: %v", fullPath, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return false, envelope.New(envelope.CodeInvalidInput, "refusing to overwrite symlink %s", fullPath).
			WithHint("remove the symlink or choose a different --dir").
			WithNextAction("device-slot skill install --help")
	}
	if fi.IsDir() {
		return false, envelope.New(envelope.CodeInternal, "target %s is a directory, not a file", fullPath)
	}
	return true, nil
}

func writeAtomicRooted(root *os.Root, relFile string, data []byte) error {
	if err := root.Mkdir(Name, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	parent := Name
	base := skillFile
	if idx := strings.LastIndexByte(relFile, '/'); idx >= 0 {
		parent = relFile[:idx]
		base = relFile[idx+1:]
	}
	if parent != Name {
		if err := root.Mkdir(parent, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	tmpRel := parent + "/." + base + "." + hex.EncodeToString(suffix[:])
	f, err := root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = root.Remove(tmpRel)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := root.Rename(tmpRel, relFile); err != nil {
		return err
	}
	cleanup = false
	return nil
}
