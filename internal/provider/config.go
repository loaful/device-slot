package provider

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/tunnel"
)

// ProviderConfigVersion is the only config.json schema version this binary
// reads and writes.
const ProviderConfigVersion = 1

// ProviderConfigKeys are the settable config.json keys, in display order.
var ProviderConfigKeys = []string{"broker", "mux", "direct", "approval_ttl", "notify", "executor", "slot"}

// Arrival-notification modes for config.json "notify" and `provider serve
// --notify`: auto posts a passive desktop notification when the host has a
// desktop; off keeps only the serve log line.
const (
	NotifyAuto = "auto"
	NotifyOff  = "off"
)

// ProviderConfig is <stateDir>/provider/config.json: non-secret defaults for
// `provider serve` and `provider share`. It never holds an acknowledgement,
// confirmation, token, key, grant, or trust bypass; the strict decoder refuses
// any key not declared here.
type ProviderConfig struct {
	Version     int    `json:"version"`
	Broker      string `json:"broker,omitempty"`
	Mux         string `json:"mux,omitempty"`
	Direct      *bool  `json:"direct,omitempty"`
	ApprovalTTL string `json:"approval_ttl,omitempty"`
	Notify      string `json:"notify,omitempty"`
	Executor    string `json:"executor,omitempty"`
	Slot        string `json:"slot,omitempty"`
}

// ProviderConfigPath is the provider defaults file under the state root.
func ProviderConfigPath(stateDir string) string {
	return filepath.Join(ProviderDir(stateDir), "config.json")
}

// ApprovalTTLDuration returns the configured approval TTL, or 0 when unset.
func (c ProviderConfig) ApprovalTTLDuration() time.Duration {
	d, _ := time.ParseDuration(c.ApprovalTTL)
	return d
}

// Validate checks every set field. The broker must be a credential-free
// share-safe URL (CheckShareBrokerURL), so config.json can never carry one.
func (c ProviderConfig) Validate() error {
	if c.Version != ProviderConfigVersion {
		return envelope.New(envelope.CodeInvalidInput, "provider config version %d is not supported (want %d)", c.Version, ProviderConfigVersion)
	}
	if c.Broker != "" {
		if err := CheckShareBrokerURL(c.Broker); err != nil {
			return err
		}
	}
	if c.Mux != "" && c.Mux != string(tunnel.MuxYamux) && c.Mux != string(tunnel.MuxConnPerStream) {
		return envelope.New(envelope.CodeInvalidInput, "provider config mux must be %q or %q", tunnel.MuxYamux, tunnel.MuxConnPerStream)
	}
	if c.ApprovalTTL != "" {
		d, err := time.ParseDuration(c.ApprovalTTL)
		if err != nil || d < 10*time.Second || d > MaxApprovalTTL {
			return envelope.New(envelope.CodeInvalidInput, "provider config approval_ttl must be a duration from 10s to %s", MaxApprovalTTL)
		}
	}
	if c.Notify != "" && c.Notify != NotifyAuto && c.Notify != NotifyOff {
		return envelope.New(envelope.CodeInvalidInput, "provider config notify must be %q or %q", NotifyAuto, NotifyOff)
	}
	for key, v := range map[string]string{"executor": c.Executor, "slot": c.Slot} {
		if v == "" {
			continue
		}
		if why := sanitize.Check(sanitize.ID, v); why != "" {
			return envelope.New(envelope.CodeInvalidInput, "provider config %s %s", key, why)
		}
	}
	return nil
}

// LoadProviderConfig reads config.json strictly. A missing file is the empty
// config (found=false); an unknown key, a second JSON value, or an invalid
// field fails with invalid_input naming the file.
func LoadProviderConfig(stateDir string) (cfg ProviderConfig, found bool, err error) {
	path := ProviderConfigPath(stateDir)
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ProviderConfig{Version: ProviderConfigVersion}, false, nil
	}
	if err != nil {
		return ProviderConfig{}, false, envelope.New(envelope.CodeInternal, "read %s: %v", path, err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return ProviderConfig{}, false, envelope.New(envelope.CodeInvalidInput, "%s is not a valid provider config: %v", path, err).
			WithNextAction("device-slot provider setup")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return ProviderConfig{}, false, envelope.New(envelope.CodeInvalidInput, "%s holds more than one JSON value", path)
	}
	if err := cfg.Validate(); err != nil {
		ae := envelope.As(err)
		return ProviderConfig{}, false, envelope.New(ae.Code, "%s: %s", path, ae.Message).WithNextAction("device-slot provider setup")
	}
	return cfg, true, nil
}

// SaveProviderConfig validates cfg and atomically replaces config.json (0600).
func SaveProviderConfig(stateDir string, cfg ProviderConfig) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(ProviderDir(stateDir), 0o700); err != nil {
		return envelope.New(envelope.CodeInternal, "create provider dir: %v", err)
	}
	if err := writeJSONAtomic0600(ProviderConfigPath(stateDir), cfg); err != nil {
		return envelope.New(envelope.CodeInternal, "write provider config: %v", err)
	}
	return nil
}

// CheckShareBrokerURL refuses a broker URL that must not be shared or stored:
// not http(s)/ws(s), plain http/ws to a non-loopback host, userinfo, a query,
// or a fragment. It checks the raw string before any normalization (the relay
// client keeps userinfo), and its errors never quote the URL, which may carry
// a credential.
func CheckShareBrokerURL(raw string) error {
	bad := func(why string) error {
		return envelope.New(envelope.CodeInvalidInput, "broker URL %s; it is never printed or stored that way", why)
	}
	if why := sanitize.Check(sanitize.URL, raw); why != "" {
		if strings.Contains(why, "userinfo") {
			return bad("embeds userinfo credentials")
		}
		return bad("is not an http(s):// or ws(s):// URL with a host")
	}
	// '?' and '#' are refused raw so an empty query or fragment cannot slip
	// through; '@' is legal in a path, so userinfo is judged on the parse.
	if strings.ContainsAny(raw, "?#") {
		return bad("carries a query or a fragment")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" {
		return bad("is not an http(s):// or ws(s):// URL with a host")
	}
	if u.User != nil {
		return bad("embeds userinfo credentials")
	}
	if u.Hostname() == "" {
		return bad("is not an http(s):// or ws(s):// URL with a host")
	}
	switch u.Scheme {
	case "https", "wss":
	case "http", "ws":
		if !isLoopbackHost(u.Hostname()) {
			return bad("must use https or wss for a non-loopback host")
		}
	default:
		return bad("must use https or wss")
	}
	return nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
