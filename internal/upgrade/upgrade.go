// Package upgrade finds and installs published device-slot releases. It reads
// the GitHub Releases of Repo only when a caller asks (`version --check`,
// `upgrade`), tells a Homebrew-managed install from a standalone binary, and
// compares build versions. It never starts a child process: delegating to
// `brew` and smoke-running a downloaded binary belong to the CLI layer.
package upgrade

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

const (
	// Repo is the GitHub repository whose Releases carry device-slot builds.
	Repo = "loaful/device-slot"
	// Formula is the Homebrew formula that installs device-slot.
	Formula = "loaful/tap/device-slot"
	// BrewUpgradeCommand upgrades a Homebrew-managed install.
	BrewUpgradeCommand = "brew upgrade " + Formula

	// DefaultBase is the production GitHub web origin. Its unauthenticated
	// /releases/latest redirect is not subject to the REST API's 60 requests
	// per hour per IP limit, which shared egress addresses exhaust.
	DefaultBase = "https://github.com"

	maxMetadataBytes = 64 << 10
	metadataTimeout  = 30 * time.Second
)

// Source is where releases are looked up. Tests point Base at a loopback
// httptest server; production uses DefaultSource.
type Source struct {
	Base   string
	Client *http.Client
	// UserAgent identifies the requesting build.
	UserAgent string
}

// DefaultSource is the production GitHub Releases source.
func DefaultSource(userAgent string) *Source {
	return &Source{
		Base:      DefaultBase,
		Client:    &http.Client{},
		UserAgent: userAgent,
	}
}

// releaseTag is the only tag shape accepted from the feed: it is interpolated
// into asset names and download URLs.
var releaseTag = regexp.MustCompile(`^v[0-9]{1,9}\.[0-9]{1,9}\.[0-9]{1,9}$`)

// Latest returns the tag of the newest published release (e.g. "v0.2.0"),
// read from where <Base>/<Repo>/releases/latest redirects:
// <Base>/<Repo>/releases/tag/<tag>. The redirect is not followed.
func (s *Source) Latest(ctx context.Context) (string, error) {
	u := s.releasesURL() + "/latest"
	ctx, cancel := context.WithTimeout(ctx, metadataTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", unreachable("bad release URL %s: %v", u, err)
	}
	if s.UserAgent != "" {
		req.Header.Set("User-Agent", s.UserAgent)
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if s.Client != nil {
		client.Transport, client.Timeout = s.Client.Transport, s.Client.Timeout
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", unreachable("GET %s: %v", u, err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxMetadataBytes))
	resp.Body.Close()
	if resp.StatusCode < 300 || resp.StatusCode > 399 {
		return "", unreachable("GET %s: HTTP %d, want a redirect to the latest release", u, resp.StatusCode)
	}
	loc, err := resp.Location()
	if err != nil {
		return "", unreachable("GET %s: redirect without a usable Location: %v", u, err)
	}
	tag, found := strings.CutPrefix(loc.Path, "/"+Repo+"/releases/tag/")
	if !found || !releaseTag.MatchString(tag) {
		return "", unreachable("GET %s redirected to %s, not to a vX.Y.Z release tag (no published release?)", u, loc.Redacted())
	}
	return tag, nil
}

func (s *Source) releasesURL() string {
	return strings.TrimRight(s.Base, "/") + "/" + Repo + "/releases"
}

func unreachable(format string, a ...any) *envelope.Error {
	return envelope.New(envelope.CodeReleaseUnreachable, format, a...).
		WithHint("check network access to " + DefaultBase + "/" + Repo + "/releases")
}

// Version is a parsed build version: a release "vX.Y.Z", a prerelease
// "vX.Y.Z-<label>" (ordered below vX.Y.Z), or a `git describe` build
// "<tag>-N-g<sha>" that is N commits past its tag.
type Version struct {
	Major, Minor, Patch int
	// Pre is the prerelease label ("rc1", "dev"); empty for a release.
	Pre string
	// Ahead counts commits past the tag (0 for the tag itself).
	Ahead int
}

var (
	buildMeta      = regexp.MustCompile(`^[0-9A-Za-z.-]{1,64}$`)
	describeSuffix = regexp.MustCompile(`-([0-9]{1,9})-g[0-9a-f]{4,40}$`)
	versionCore    = regexp.MustCompile(`^v?([0-9]{1,9})\.([0-9]{1,9})\.([0-9]{1,9})(?:-([0-9A-Za-z][0-9A-Za-z.-]{0,63}))?$`)
)

// ParseVersion parses a release, prerelease, or `git describe` build version.
// Anything else (such as a bare commit hash) has no order and returns false.
func ParseVersion(s string) (Version, bool) {
	s = strings.TrimSpace(s)
	// SemVer build metadata ("+build.42") never affects order.
	if core, meta, found := strings.Cut(s, "+"); found {
		if !buildMeta.MatchString(meta) {
			return Version{}, false
		}
		s = core
	}
	var v Version
	if m := describeSuffix.FindStringSubmatch(s); m != nil {
		v.Ahead, _ = strconv.Atoi(m[1])
		s = strings.TrimSuffix(s, m[0])
	}
	m := versionCore.FindStringSubmatch(s)
	if m == nil {
		return Version{}, false
	}
	v.Major, _ = strconv.Atoi(m[1])
	v.Minor, _ = strconv.Atoi(m[2])
	v.Patch, _ = strconv.Atoi(m[3])
	v.Pre = m[4]
	return v, true
}

// Compare orders versions: negative when a is older than b, 0 when equal,
// positive when a is newer. Within one X.Y.Z, any prerelease sorts below the
// release, and prereleases sort by SemVer precedence (rc.2 before rc.10).
func Compare(a, b Version) int {
	for _, d := range [][2]int{{a.Major, b.Major}, {a.Minor, b.Minor}, {a.Patch, b.Patch}} {
		if d[0] != d[1] {
			return sign(d[0] - d[1])
		}
	}
	switch {
	case a.Pre == b.Pre:
	case a.Pre == "":
		return 1
	case b.Pre == "":
		return -1
	default:
		if c := comparePrerelease(a.Pre, b.Pre); c != 0 {
			return c
		}
	}
	return sign(a.Ahead - b.Ahead)
}

// comparePrerelease compares two prerelease labels identifier by identifier:
// numbers by value and below every word, words as strings. When all of the
// shorter label's identifiers are equal, the longer label is newer.
func comparePrerelease(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := range min(len(as), len(bs)) {
		numA, numB := isNumber(as[i]), isNumber(bs[i])
		switch {
		case numA && numB:
			// Too long for an int is still a number, so compare the digits.
			x, y := strings.TrimLeft(as[i], "0"), strings.TrimLeft(bs[i], "0")
			if len(x) != len(y) {
				return sign(len(x) - len(y))
			}
			if c := strings.Compare(x, y); c != 0 {
				return c
			}
		case numA:
			return -1
		case numB:
			return 1
		default:
			if c := strings.Compare(as[i], bs[i]); c != 0 {
				return c
			}
		}
	}
	return sign(len(as) - len(bs))
}

func isNumber(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

func sign(n int) int {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	}
	return 0
}

// Newer reports whether the release latest supersedes the build current.
// comparable is false when either side has no version order (a bare commit
// hash); newer is then false too, and replacing such a build is the
// caller's call.
func Newer(current, latest string) (newer, comparable bool) {
	l, ok := ParseVersion(latest)
	if !ok {
		return false, false
	}
	c, ok := ParseVersion(current)
	if !ok {
		return false, false
	}
	return Compare(c, l) < 0, true
}

// InstallKind says who owns the installed executable.
type InstallKind string

const (
	// InstallHomebrew is a binary inside a Homebrew Cellar keg: only `brew`
	// may replace it.
	InstallHomebrew InstallKind = "homebrew"
	// InstallStandalone is a binary device-slot may replace in place.
	InstallStandalone InstallKind = "standalone"
)

// Install is the resolved running executable.
type Install struct {
	Kind InstallKind `json:"kind"`
	// Path is the executable with every symlink resolved.
	Path string `json:"path"`
}

// DetectInstall resolves executable through symlinks and classifies it: a path
// with a "Cellar/device-slot" segment pair, in any letter case, belongs to
// Homebrew.
func DetectInstall(executable string) (Install, error) {
	if executable == "" {
		return Install{}, envelope.New(envelope.CodeInternal, "the running executable's path is unknown")
	}
	resolved, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return Install{}, envelope.New(envelope.CodeInternal, "resolving the running executable %s: %v", executable, err)
	}
	resolved = filepath.Clean(resolved)
	kind := InstallStandalone
	parts := strings.Split(filepath.ToSlash(resolved), "/")
	for i := 0; i+1 < len(parts); i++ {
		// Fold case: on a case-insensitive volume the same keg is reachable
		// as cellar/DEVICE-SLOT, and a miss here would let upgrade write it.
		if strings.EqualFold(parts[i], "Cellar") && strings.EqualFold(parts[i+1], "device-slot") {
			kind = InstallHomebrew
			break
		}
	}
	return Install{Kind: kind, Path: resolved}, nil
}

// AssetName is the release tarball for one platform, as scripts/dist.sh names
// it: device-slot_<tag>_<goos>_<goarch>.tar.gz.
func AssetName(tag, goos, goarch string) string {
	return "device-slot_" + tag + "_" + goos + "_" + goarch + ".tar.gz"
}
