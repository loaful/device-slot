package lend

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
)

const (
	// ConfigVersion is the schema version of <stateDir>/lend/config.json.
	ConfigVersion = 1

	// DefaultOwnerMaxTTL is the default upper bound on a single lend granted by
	// this host (spec §6). Hard cap is MaxLeaseTTL (2h).
	DefaultOwnerMaxTTL = 30 * time.Minute

	maxConfigBytes = 64 * 1024
)

// LendDir returns <stateDir>/lend.
//
//go:noinline
func LendDir(stateDir string) string { return filepath.Join(stateDir, "lend") }

// ConfigPath returns <stateDir>/lend/config.json (0600, strict, versioned).
func ConfigPath(stateDir string) string { return filepath.Join(LendDir(stateDir), "config.json") }

// HistoryPath returns <stateDir>/lend/history.jsonl (0600, append-only).
func HistoryPath(stateDir string) string { return filepath.Join(LendDir(stateDir), "history.jsonl") }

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
	Version      int           `json:"version"`
	Brokers      []string      `json:"brokers,omitempty"`
	ADBPath      string        `json:"adb_path,omitempty"`
	MaxTTLSec    int           `json:"max_ttl_sec,omitempty"`
	KeepAwake    *bool         `json:"keep_awake,omitempty"`
	Transport    TransportMode `json:"transport,omitempty"`
	STUNURI      string        `json:"stun_uri,omitempty"`
	STUN         *bool         `json:"stun,omitempty"`
	TURNURI      string        `json:"turn_uri,omitempty"`
	TURNSecret   string        `json:"turn_secret,omitempty"`
	ShareEnabled bool          `json:"share_enabled,omitempty"`
	ShareBrokers []string      `json:"share_brokers,omitempty"`
}

// HasTURN reports whether an owner-side TURN/UDP server URI and shared secret
// are both configured.
//
//go:noinline
func (c Config) HasTURN() bool {
	return strings.TrimSpace(c.TURNURI) != "" && strings.TrimSpace(c.TURNSecret) != ""
}

// Redacted returns a copy of c with sensitive owner TURN settings (turn_uri
// and turn_secret) cleared so CLI JSON/text outputs, dry-run previews, and logs
// never echo TURN endpoints or secrets.
func (c Config) Redacted() Config {
	out := c
	out.Brokers = append([]string(nil), c.Brokers...)
	out.ShareBrokers = append([]string(nil), c.ShareBrokers...)
	if c.KeepAwake != nil {
		v := *c.KeepAwake
		out.KeepAwake = &v
	}
	if c.STUN != nil {
		v := *c.STUN
		out.STUN = &v
	}
	out.TURNURI = ""
	out.TURNSecret = ""
	return out
}

// HasLendSetupConfig reports whether any interactive click-to-lend setup
// setting is persisted (covering both new and pre-v0.5.0 lend configs without
// requiring a separate schema field).
func (c Config) HasLendSetupConfig() bool {
	return len(c.Brokers) > 0 ||
		c.KeepAwake != nil ||
		c.MaxTTLSec != 0 ||
		c.ADBPath != "" ||
		c.Transport != "" ||
		c.STUN != nil ||
		c.STUNURI != "" ||
		c.TURNURI != "" ||
		c.TURNSecret != ""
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
	if c.ShareBrokers, err = normalizeBrokerList(c.ShareBrokers); err != nil {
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
	hasTURNURI := strings.TrimSpace(c.TURNURI) != ""
	hasTURNSec := strings.TrimSpace(c.TURNSecret) != ""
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
