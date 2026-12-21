package lend

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/store"
)

const (
	// ConfigVersion is the schema version of <stateDir>/lend/config.json.
	ConfigVersion = 1

	// DefaultOwnerMaxTTL is the default upper bound on a single lend granted by
	// this host (spec §6). Hard cap is MaxLeaseTTL (2h).
	DefaultOwnerMaxTTL = 30 * time.Minute

	// DefaultSimWDAPort and DefaultSimMJPEGPort are the fixed per-host loopback
	// ports used by simulator WebDriverAgent runners (v1.0.0 spec §§2.4, 5).
	DefaultSimWDAPort   = 8100
	DefaultSimMJPEGPort = 9100

	// DefaultWDAVersion is the pinned upstream appium/WebDriverAgent release tag.
	DefaultWDAVersion = "v16.15.3"

	// DefaultWDABundlePrefix is the default reverse-DNS prefix for Provider WDA
	// runner bundle IDs (`com.loaful.device-slot.wda.<lower-team>`).
	DefaultWDABundlePrefix = "com.loaful.device-slot.wda"

	maxConfigBytes = 64 * 1024
)

var (
	appleTeamIDRe     = regexp.MustCompile(`^[A-Z0-9]{10}$`)
	wdaBundleIDRe     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]{0,62}(\.[A-Za-z0-9][A-Za-z0-9-]{0,62})+$`)
	wdaVersionRe      = regexp.MustCompile(`^v[0-9]{1,9}\.[0-9]{1,9}\.[0-9]{1,9}(?:-[0-9A-Za-z][0-9A-Za-z.-]{0,31})?$`)
	wdaGenerationIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,79}$`)
)

// IOSWDAConfig holds non-secret iOS WebDriverAgent preparation identifiers in
// <stateDir>/lend/config.json under version 1 (v1.0.0 spec §2.4). No
// certificate, private key, thumbprint, or readiness boolean is ever persisted.
type IOSWDAConfig struct {
	AppleTeamID  string `json:"apple_team_id,omitempty"`
	WDABundleID  string `json:"wda_bundle_id,omitempty"`
	WDAVersion   string `json:"wda_version,omitempty"`
	Generation   string `json:"generation,omitempty"`
	SimWDAPort   int    `json:"sim_wda_port,omitempty"`
	SimMJPEGPort int    `json:"sim_mjpeg_port,omitempty"`
}

// ValidateAppleTeamID checks that raw is a 10-character [A-Z0-9] Apple Team ID.
func ValidateAppleTeamID(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if !appleTeamIDRe.MatchString(s) {
		return "", envelope.New(envelope.CodeInvalidInput, "apple_team_id must be exactly 10 uppercase alphanumeric characters ([A-Z0-9])")
	}
	return s, nil
}

// ValidateWDABundleID checks that raw is a safe reverse-DNS bundle identifier
// (excluding com.apple.*) suitable for PRODUCT_BUNDLE_IDENTIFIER.
func ValidateWDABundleID(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if len(s) == 0 || len(s) > 128 || !wdaBundleIDRe.MatchString(s) {
		return "", envelope.New(envelope.CodeInvalidInput, "wda_bundle_id %q must be a valid reverse-DNS bundle identifier", sanitize.Strip(raw))
	}
	if strings.HasPrefix(strings.ToLower(s), "com.apple.") {
		return "", envelope.New(envelope.CodeInvalidInput, "wda_bundle_id cannot use the reserved com.apple.* namespace")
	}
	return s, nil
}

// DefaultWDABundleIDForTeam returns `com.loaful.device-slot.wda.<lower-team>`
// when teamID is non-empty, or `com.loaful.device-slot.wda.sim` otherwise.
func DefaultWDABundleIDForTeam(teamID string) string {
	t := strings.ToLower(strings.TrimSpace(teamID))
	if t == "" {
		return DefaultWDABundlePrefix + ".sim"
	}
	return DefaultWDABundlePrefix + "." + t
}

// ValidateWDAVersion checks that raw is a pinned tag such as "v16.15.3".
func ValidateWDAVersion(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if !wdaVersionRe.MatchString(s) {
		return "", envelope.New(envelope.CodeInvalidInput, "wda_version %q must match vX.Y.Z", sanitize.Strip(raw))
	}
	return s, nil
}

// ValidateWDAGeneration checks that raw is a safe opaque build generation
// directory identifier (no path separators or dots; S3-9).
func ValidateWDAGeneration(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if !wdaGenerationIDRe.MatchString(s) {
		return "", envelope.New(envelope.CodeInvalidInput, "ios_wda.generation %q must be a safe alphanumeric generation identifier", sanitize.Strip(raw))
	}
	return s, nil
}

// ValidateSimWDAPorts validates fixed per-host simulator WDA and MJPEG ports,
// applying defaults (8100 / 9100) when zero and refusing equal or out-of-range
// ports.
func ValidateSimWDAPorts(wdaPort, mjpegPort int) (int, int, error) {
	if wdaPort == 0 {
		wdaPort = DefaultSimWDAPort
	}
	if mjpegPort == 0 {
		mjpegPort = DefaultSimMJPEGPort
	}
	if wdaPort < 1 || wdaPort > 65535 {
		return 0, 0, envelope.New(envelope.CodeInvalidInput, "sim_wda_port %d outside [1, 65535]", wdaPort)
	}
	if mjpegPort < 1 || mjpegPort > 65535 {
		return 0, 0, envelope.New(envelope.CodeInvalidInput, "sim_mjpeg_port %d outside [1, 65535]", mjpegPort)
	}
	if wdaPort == mjpegPort {
		return 0, 0, envelope.New(envelope.CodeInvalidInput, "sim_wda_port and sim_mjpeg_port (%d) must be distinct", wdaPort)
	}
	return wdaPort, mjpegPort, nil
}

// Normalize validates and canonicalizes an IOSWDAConfig.
func (c IOSWDAConfig) Normalize() (IOSWDAConfig, error) {
	var out IOSWDAConfig
	if strings.TrimSpace(c.AppleTeamID) != "" {
		team, err := ValidateAppleTeamID(c.AppleTeamID)
		if err != nil {
			return IOSWDAConfig{}, err
		}
		out.AppleTeamID = team
	}
	if strings.TrimSpace(c.WDABundleID) != "" {
		bid, err := ValidateWDABundleID(c.WDABundleID)
		if err != nil {
			return IOSWDAConfig{}, err
		}
		out.WDABundleID = bid
	}
	if strings.TrimSpace(c.WDAVersion) != "" {
		ver, err := ValidateWDAVersion(c.WDAVersion)
		if err != nil {
			return IOSWDAConfig{}, err
		}
		out.WDAVersion = ver
	}
	if strings.TrimSpace(c.Generation) != "" {
		gen, err := ValidateWDAGeneration(c.Generation)
		if err != nil {
			return IOSWDAConfig{}, err
		}
		out.Generation = gen
	}
	if c.SimWDAPort != 0 || c.SimMJPEGPort != 0 {
		wp, mp, err := ValidateSimWDAPorts(c.SimWDAPort, c.SimMJPEGPort)
		if err != nil {
			return IOSWDAConfig{}, err
		}
		out.SimWDAPort = wp
		out.SimMJPEGPort = mp
	}
	return out, nil
}

// EffectiveSimWDAPort returns the configured simulator WDA HTTP port or 8100.
func (c *IOSWDAConfig) EffectiveSimWDAPort() int {
	if c == nil || c.SimWDAPort == 0 {
		return DefaultSimWDAPort
	}
	return c.SimWDAPort
}

// EffectiveSimMJPEGPort returns the configured simulator MJPEG port or 9100.
func (c *IOSWDAConfig) EffectiveSimMJPEGPort() int {
	if c == nil || c.SimMJPEGPort == 0 {
		return DefaultSimMJPEGPort
	}
	return c.SimMJPEGPort
}

// EffectiveWDAVersion returns the configured pinned WDA tag or DefaultWDAVersion.
func (c *IOSWDAConfig) EffectiveWDAVersion() string {
	if c == nil || c.WDAVersion == "" {
		return DefaultWDAVersion
	}
	return c.WDAVersion
}

// EffectiveGeneration returns the committed build generation ID, or "" for
// configs predating the generation field.
func (c *IOSWDAConfig) EffectiveGeneration() string {
	if c == nil {
		return ""
	}
	return c.Generation
}

// EffectiveWDABundleID returns the configured WDA bundle ID or the default for
// the configured team ID.
func (c *IOSWDAConfig) EffectiveWDABundleID() string {
	if c != nil && c.WDABundleID != "" {
		return c.WDABundleID
	}
	if c != nil && c.AppleTeamID != "" {
		return DefaultWDABundleIDForTeam(c.AppleTeamID)
	}
	return DefaultWDABundleIDForTeam("")
}

// LendDir returns <stateDir>/lend.
//
//go:noinline
func LendDir(stateDir string) string { return filepath.Join(stateDir, "lend") }

// ConfigPath returns <stateDir>/lend/config.json (0600, strict, versioned).
func ConfigPath(stateDir string) string { return filepath.Join(LendDir(stateDir), "config.json") }

// HistoryPath returns <stateDir>/lend/history.jsonl (0600, append-only).
func HistoryPath(stateDir string) string { return store.LendHistoryPath(stateDir) }

// DispatchLockFilename is the inode-stable flock file inside <stateDir>/lend
// serializing creation and cleanup of per-rid deduplication lock files.
const DispatchLockFilename = "dispatch.lock"

// ConfigLockFilename is the inode-stable flock file inside <stateDir>/lend
// serializing mutating load/merge/save transactions on lend/config.json.
const ConfigLockFilename = "config.lock"

// RIDLockFilename returns the per-invitation deduplication lock filename inside
// <stateDir>/lend.
func RIDLockFilename(rid string) string { return "rid-" + rid + ".lock" }

// Config holds cross-platform click-to-lend provider settings persisted in
// <stateDir>/lend/config.json (0600, atomic, strict, versioned). It never
// shares storage with v1's strict provider/config.json (spec §3).
type Config struct {
	Version    int           `json:"version"`
	Brokers    []string      `json:"brokers,omitempty"`
	ADBPath    string        `json:"adb_path,omitempty"`
	MaxTTLSec  int           `json:"max_ttl_sec,omitempty"`
	KeepAwake  *bool         `json:"keep_awake,omitempty"`
	Transport  TransportMode `json:"transport,omitempty"`
	STUNURI    string        `json:"stun_uri,omitempty"`
	STUN       *bool         `json:"stun,omitempty"`
	TURNURI    string        `json:"turn_uri,omitempty"`
	TURNSecret string        `json:"turn_secret,omitempty"`
	IOSWDA     *IOSWDAConfig `json:"ios_wda,omitempty"`
}

// HasTURN reports whether an owner-side TURN/UDP server URI and shared secret
// are both configured.
//
//go:noinline
func (c Config) HasTURN() bool {
	return c.TURNURI != "" && c.TURNSecret != ""
}

// Redacted returns a copy of c with sensitive owner TURN settings (turn_uri
// and turn_secret) cleared so CLI JSON/text outputs, dry-run previews, and logs
// never echo TURN endpoints or secrets.
func (c Config) Redacted() Config {
	out := c
	out.Brokers = append([]string(nil), c.Brokers...)
	if c.KeepAwake != nil {
		v := *c.KeepAwake
		out.KeepAwake = &v
	}
	if c.STUN != nil {
		v := *c.STUN
		out.STUN = &v
	}
	if c.IOSWDA != nil {
		cp := *c.IOSWDA
		out.IOSWDA = &cp
	}
	out.TURNURI = ""
	out.TURNSecret = ""
	return out
}

// EffectiveTransport returns the configured owner transport policy (default auto).
//
//go:noinline
func (c Config) EffectiveTransport() TransportMode {
	if c.Transport == "" {
		return TransportAuto
	}
	return c.Transport
}

// EffectiveSTUN reports whether STUN gathering is enabled on this host (default true).
//
//go:noinline
func (c Config) EffectiveSTUN() bool {
	if c.STUN == nil {
		return true
	}
	return *c.STUN
}

// EffectiveSTUNURI returns the configured local STUN server URI (default stun:stun.cloudflare.com:3478).
//
//go:noinline
func (c Config) EffectiveSTUNURI() string {
	if c.STUNURI == "" {
		return DefaultSTUNURI
	}
	return c.STUNURI
}

// EffectiveKeepAwake returns the configured default for the macOS lend page
// keep-awake checkbox (true when unset, spec §8).
//
//go:noinline
func (c Config) EffectiveKeepAwake() bool {
	if c.KeepAwake == nil {
		return true
	}
	return *c.KeepAwake
}

// EffectiveMaxTTL returns the configured owner max TTL, or DefaultOwnerMaxTTL
// when unset.
//
//go:noinline
func (c Config) EffectiveMaxTTL() time.Duration {
	if c.MaxTTLSec <= 0 {
		return DefaultOwnerMaxTTL
	}
	d := time.Duration(c.MaxTTLSec) * time.Second
	if d > MaxLeaseTTL {
		return MaxLeaseTTL
	}
	return d
}

// Normalize validates and canonicalizes c without modifying the caller's slice.
func (c Config) Normalize() (Config, error) {
	if c.Version == 0 {
		c.Version = ConfigVersion
	}
	if c.Version != ConfigVersion {
		return Config{}, envelope.New(envelope.CodeInvalidInput, "unsupported lend config version %d (want %d)", c.Version, ConfigVersion)
	}
	var err error
	if c.Brokers, err = normalizeBrokerList(c.Brokers); err != nil {
		return Config{}, err
	}

	c.ADBPath = strings.TrimSpace(c.ADBPath)
	if c.ADBPath != "" {
		if why := sanitize.Check(sanitize.Path, c.ADBPath); why != "" {
			return Config{}, envelope.New(envelope.CodeInvalidInput, "lend config adb_path %s", why)
		}
		if !filepath.IsAbs(c.ADBPath) {
			return Config{}, envelope.New(envelope.CodeInvalidInput, "lend config adb_path must be an absolute path")
		}
		c.ADBPath = filepath.Clean(c.ADBPath)
	}

	if c.MaxTTLSec != 0 {
		minSec := int(MinLeaseTTL / time.Second)
		maxSec := int(MaxLeaseTTL / time.Second)
		if c.MaxTTLSec < minSec || c.MaxTTLSec > maxSec {
			return Config{}, envelope.New(envelope.CodeInvalidInput, "lend config max_ttl_sec %d outside [%d, %d]", c.MaxTTLSec, minSec, maxSec)
		}
	}
	if c.KeepAwake != nil {
		v := *c.KeepAwake
		c.KeepAwake = &v
	}
	if c.Transport != "" {
		tm, err := ParseTransportMode(string(c.Transport))
		if err != nil {
			return Config{}, err
		}
		c.Transport = tm
	}
	if strings.TrimSpace(c.STUNURI) != "" {
		normSTUN, err := ValidateSTUNURI(c.STUNURI)
		if err != nil {
			return Config{}, err
		}
		c.STUNURI = normSTUN
	} else {
		c.STUNURI = ""
	}
	if c.STUN != nil {
		v := *c.STUN
		c.STUN = &v
	}
	hasTURNURI := c.TURNURI != ""
	hasTURNSec := c.TURNSecret != ""
	if hasTURNURI != hasTURNSec {
		return Config{}, envelope.New(envelope.CodeInvalidInput, "lend config requires both turn_uri and turn_secret together (or neither)")
	}
	if hasTURNURI {
		normTURN, err := ValidateTURNURI(c.TURNURI)
		if err != nil {
			return Config{}, err
		}
		normSec, err := ValidateTURNSecret(c.TURNSecret)
		if err != nil {
			return Config{}, err
		}
		c.TURNURI = normTURN
		c.TURNSecret = normSec
	} else {
		c.TURNURI = ""
		c.TURNSecret = ""
	}
	if c.IOSWDA != nil {
		normWDA, err := c.IOSWDA.Normalize()
		if err != nil {
			return Config{}, err
		}
		c.IOSWDA = &normWDA
	}
	return c, nil
}

func normalizeBrokerList(rawList []string) ([]string, error) {
	seen := make(map[string]struct{}, len(rawList))
	var out []string
	for _, raw := range rawList {
		canon, err := NormalizeBrokerURL(raw)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[canon]; dup {
			continue
		}
		seen[canon] = struct{}{}
		out = append(out, canon)
	}
	sort.Strings(out)
	return out, nil
}

// LoadConfig reads and strictly validates <stateDir>/lend/config.json.
// Returns (default Config{Version: 1}, false, nil) when the file does not exist
// without creating any directory or file. Symlinks, unknown keys, duplicate
// keys, unsupported versions, and invalid broker URLs fail loudly with
// invalid_input.
func LoadConfig(stateDir string) (Config, bool, error) {
	if stateDir == "" {
		return Config{}, false, envelope.New(envelope.CodeInvalidInput, "lend config requires stateDir")
	}
	path := ConfigPath(stateDir)
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return Config{Version: ConfigVersion}, false, nil
	}
	if err != nil {
		return Config{}, true, envelope.New(envelope.CodeInvalidInput, "stat lend config %s: %v", path, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return Config{}, true, envelope.New(envelope.CodeInvalidInput, "lend config %s must be a regular file", path)
	}
	if fi.Size() > maxConfigBytes {
		return Config{}, true, envelope.New(envelope.CodeInvalidInput, "lend config %s exceeds %d bytes", path, maxConfigBytes)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, true, envelope.New(envelope.CodeInvalidInput, "read lend config %s: %v", path, err)
	}
	if err := checkNoDuplicateJSONKeys(raw); err != nil {
		return Config{}, true, envelope.New(envelope.CodeInvalidInput, "invalid lend config %s: %s", path, envelope.As(err).Message)
	}
	if err := checkRetiredConfigKeys(raw, path); err != nil {
		return Config{}, true, err
	}
	var cfg Config
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, true, envelope.New(envelope.CodeInvalidInput, "parse lend config %s: %v", path, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Config{}, true, envelope.New(envelope.CodeInvalidInput, "trailing data in lend config %s", path)
	}
	if cfg.Version != ConfigVersion {
		return Config{}, true, envelope.New(envelope.CodeInvalidInput, "unsupported lend config version %d in %s (want %d)", cfg.Version, path, ConfigVersion)
	}
	norm, err := cfg.Normalize()
	if err != nil {
		return Config{}, true, err
	}
	return norm, true, nil
}

// MarshalConfig encodes a normalized Config to deterministic indented JSON.
func MarshalConfig(cfg Config) ([]byte, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return nil, err
	}
	raw, err := json.MarshalIndent(norm, "", "  ")
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "marshal lend config: %v", err)
	}
	return append(raw, '\n'), nil
}

// SaveConfig atomically writes <stateDir>/lend/config.json with mode 0600
// (inside a 0700 directory) and fsyncs both the file and parent directory.
// Returns changed=false without rewriting when the on-disk file already has
// identical canonical bytes and 0600 permissions.
// retiredConfigKeys were removed with `device-slot share`; a config still
// carrying one fails loading with a hint naming the key (no migration).
var retiredConfigKeys = []string{"share_enabled", "share_brokers"}

func checkRetiredConfigKeys(raw []byte, path string) error {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil // the strict decode reports the syntax error
	}
	for _, k := range retiredConfigKeys {
		if _, ok := top[k]; ok {
			return envelope.New(envelope.CodeInvalidInput, "lend config %s carries retired key %q: device-slot share was removed", path, k).
				WithHint(fmt.Sprintf("delete the %q key from %s; the rest of the config is unchanged", k, path))
		}
	}
	return nil
}

func SaveConfig(stateDir string, cfg Config) (bool, error) {
	if stateDir == "" {
		return false, envelope.New(envelope.CodeInvalidInput, "lend config requires stateDir")
	}
	raw, err := MarshalConfig(cfg)
	if err != nil {
		return false, err
	}
	path := ConfigPath(stateDir)
	if fi, serr := os.Lstat(path); serr == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return false, envelope.New(envelope.CodeInvalidInput, "refusing to overwrite non-regular lend config %s", path)
		}
		if cur, rerr := os.ReadFile(path); rerr == nil && bytes.Equal(cur, raw) && fi.Mode().Perm() == 0o600 {
			return false, nil
		}
	} else if !errors.Is(serr, os.ErrNotExist) {
		return false, envelope.New(envelope.CodeInternal, "stat lend config %s: %v", path, serr)
	}

	dir := LendDir(stateDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, envelope.New(envelope.CodeInternal, "create lend config dir %s: %v", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return false, envelope.New(envelope.CodeInternal, "chmod lend config dir %s: %v", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return false, envelope.New(envelope.CodeInternal, "create temp lend config: %v", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanupTmp()
		return false, envelope.New(envelope.CodeInternal, "chmod temp lend config: %v", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		cleanupTmp()
		return false, envelope.New(envelope.CodeInternal, "write temp lend config: %v", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanupTmp()
		return false, envelope.New(envelope.CodeInternal, "sync temp lend config: %v", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return false, envelope.New(envelope.CodeInternal, "close temp lend config: %v", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return false, envelope.New(envelope.CodeInternal, "install lend config %s: %v", path, err)
	}
	if df, derr := os.Open(dir); derr == nil {
		_ = df.Sync()
		_ = df.Close()
	}
	return true, nil
}
