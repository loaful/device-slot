package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/execrun"
	"github.com/loaful/device-slot/internal/isolation"
	"github.com/loaful/device-slot/internal/lock"
	"github.com/loaful/device-slot/internal/provider"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/relayproto"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/slot"
	"github.com/loaful/device-slot/internal/tsnetdirect"
	"github.com/loaful/device-slot/internal/tunnel"
)

// --- Caller persistent Ed25519 identity and broker session store (0600) ---

type callerIdentityFile struct {
	Principal   string `json:"principal"`
	PubKey      string `json:"pub_key"`
	PrivKey     string `json:"priv_key"`
	Fingerprint string `json:"fingerprint"`
	CreatedAt   string `json:"created_at"`
}

type callerSessionFile struct {
	BrokerURL string `json:"broker_url"`
	Principal string `json:"principal"`
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
}

func authDir(stateDir string) string { return filepath.Join(stateDir, "auth") }
func authIdentityPath(stateDir string) string {
	return filepath.Join(authDir(stateDir), "identity.json")
}
func authSessionPath(stateDir string) string { return filepath.Join(authDir(stateDir), "session.json") }

func loadCallerIdentity(stateDir string) (callerIdentityFile, ed25519.PublicKey, ed25519.PrivateKey, bool, error) {
	p := authIdentityPath(stateDir)
	raw, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return callerIdentityFile{}, nil, nil, false, nil
	}
	if err != nil {
		return callerIdentityFile{}, nil, nil, false, envelope.New(envelope.CodeInternal, "read caller identity %s: %v", p, err)
	}
	var id callerIdentityFile
	if err := json.Unmarshal(raw, &id); err != nil {
		return callerIdentityFile{}, nil, nil, false, envelope.New(envelope.CodeInvalidInput, "parse caller identity %s: %v", p, err)
	}
	pub, err := base64.StdEncoding.DecodeString(id.PubKey)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return callerIdentityFile{}, nil, nil, false, envelope.New(envelope.CodeInvalidInput, "corrupt caller public key in %s", p)
	}
	priv, err := base64.StdEncoding.DecodeString(id.PrivKey)
	if err != nil || len(priv) != ed25519.PrivateKeySize {
		return callerIdentityFile{}, nil, nil, false, envelope.New(envelope.CodeInvalidInput, "corrupt caller private key in %s", p)
	}
	return id, ed25519.PublicKey(pub), ed25519.PrivateKey(priv), true, nil
}

func ensureCallerIdentity(stateDir, principal string, now time.Time) (callerIdentityFile, ed25519.PublicKey, ed25519.PrivateKey, bool, error) {
	existing, pub, priv, ok, err := loadCallerIdentity(stateDir)
	if err != nil {
		return callerIdentityFile{}, nil, nil, false, err
	}
	if ok && (principal == "" || existing.Principal == principal) {
		return existing, pub, priv, false, nil
	}
	if principal == "" {
		return callerIdentityFile{}, nil, nil, false, envelope.New(envelope.CodeUsageError, "--principal is required to initialize caller identity")
	}
	pub, priv, err = tunnel.GenerateEd25519Keypair()
	if err != nil {
		return callerIdentityFile{}, nil, nil, false, err
	}
	id := callerIdentityFile{
		Principal:   principal,
		PubKey:      base64.StdEncoding.EncodeToString(pub),
		PrivKey:     base64.StdEncoding.EncodeToString(priv),
		Fingerprint: tunnel.KeyFingerprint(pub),
		CreatedAt:   now.UTC().Format(time.RFC3339),
	}
	if err := writeJSONFile0600(authIdentityPath(stateDir), id); err != nil {
		return callerIdentityFile{}, nil, nil, false, err
	}
	return id, pub, priv, true, nil
}

func loadCallerSession(stateDir string) (callerSessionFile, bool, error) {
	p := authSessionPath(stateDir)
	raw, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return callerSessionFile{}, false, nil
	}
	if err != nil {
		return callerSessionFile{}, false, envelope.New(envelope.CodeInternal, "read auth session %s: %v", p, err)
	}
	var s callerSessionFile
	if err := json.Unmarshal(raw, &s); err != nil {
		return callerSessionFile{}, false, envelope.New(envelope.CodeInvalidInput, "parse auth session %s: %v", p, err)
	}
	return s, true, nil
}

func writeJSONFile0600(path string, v any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return envelope.New(envelope.CodeInternal, "create dir %s: %v", dir, err)
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return envelope.New(envelope.CodeInternal, "encode json for %s: %v", path, err)
	}
	raw = append(raw, '\n')
	tmp := fmt.Sprintf("%s.tmp.%d.%d", path, os.Getpid(), time.Now().UnixNano())
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return envelope.New(envelope.CodeInternal, "create temp %s: %v", tmp, err)
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return envelope.New(envelope.CodeInternal, "write temp %s: %v", tmp, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return envelope.New(envelope.CodeInternal, "sync temp %s: %v", tmp, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return envelope.New(envelope.CodeInternal, "close temp %s: %v", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return envelope.New(envelope.CodeInternal, "rename %s: %v", path, err)
	}
	return nil
}

func resolveBrokerURL(env *registry.Env, explicit string) string {
	if explicit != "" {
		return explicit
	}
	if env != nil && env.Getenv != nil {
		return strings.TrimSpace(env.Getenv("DEVICE_SLOT_BROKER"))
	}
	return ""
}

func resolveTsnetControlURL(env *registry.Env, explicit string) string {
	if strings.TrimSpace(explicit) != "" {
		return strings.TrimSpace(explicit)
	}
	if env != nil && env.Getenv != nil {
		return strings.TrimSpace(env.Getenv("DEVICE_SLOT_TSNET_CONTROL_URL"))
	}
	return ""
}

func resolveTsnetAuthKey(env *registry.Env) string {
	if env == nil || env.Getenv == nil {
		return ""
	}
	if v := strings.TrimSpace(env.Getenv("DEVICE_SLOT_TSNET_AUTH_KEY")); v != "" {
		return v
	}
	return strings.TrimSpace(env.Getenv("TS_AUTHKEY"))
}

func parseRemoteTransportMode(raw string) tunnel.TransportMode {
	switch strings.TrimSpace(raw) {
	case string(tunnel.TransportP2P):
		return tunnel.TransportP2P
	case string(tunnel.TransportAuto):
		return tunnel.TransportAuto
	default:
		return tunnel.TransportRelay
	}
}

func resolveApprover(env *registry.Env, explicit string) string {
	if explicit != "" {
		return explicit
	}
	if env != nil && env.Getenv != nil {
		for _, k := range []string{"DEVICE_SLOT_OWNER", "USER", "LOGNAME"} {
			if v := sanitize.SanitizeEnvOwner(strings.TrimSpace(env.Getenv(k))); v != "" {
				return v
			}
		}
	}
	return "host-owner"
}

func loadActiveSessionToken(stateDir, brokerURL, principal string, now time.Time) (string, error) {
	sess, okSess, err := loadCallerSession(stateDir)
	if err != nil || !okSess || sess.Token == "" {
		return "", err
	}
	wantBase, err := relayproto.NormalizeWSURL(brokerURL)
	if err != nil {
		return "", nil
	}
	haveBase, err := relayproto.NormalizeWSURL(sess.BrokerURL)
	if err != nil || haveBase != wantBase {
		return "", nil
	}
	if principal != "" && sess.Principal != "" && sess.Principal != principal {
		return "", nil
	}
	if sess.ExpiresAt != "" {
		if exp, perr := time.Parse(time.RFC3339, sess.ExpiresAt); perr == nil && !now.Before(exp) {
			return "", nil
		}
	}
	return sess.Token, nil
}

func resolveHostPub(env *registry.Env, explicit string) (ed25519.PublicKey, error) {
	raw := strings.TrimSpace(explicit)
	if raw == "" && env != nil && env.Getenv != nil {
		raw = strings.TrimSpace(env.Getenv("DEVICE_SLOT_HOST_PUB"))
	}
	return parseHostPubFlag(raw)
}

func parseHostPubFlag(raw string) (ed25519.PublicKey, error) {
	if raw == "" {
		return nil, nil
	}
	b, err := base64.StdEncoding.DecodeString(raw)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, envelope.New(envelope.CodeInvalidInput, "--host-pub must be a base64-encoded 32-byte Ed25519 public key")
	}
	return ed25519.PublicKey(b), nil
}

// --- Registry group & verb declarations (native device-slot ONLY; never adb-slot) ---

func remoteGroups() []registry.Group {
	return []registry.Group{
		{Name: "broker", Summary: "routing-only WebSocket relay broker: serve or inspect status"},
		{Name: "provider", Summary: "device-host lease authority: enroll executors/principals, approve requests, serve relay, or inspect status"},
		{Name: "auth", Summary: "caller Ed25519 identity and broker session management"},
	}
}

func remoteVerbs(program string) []*registry.Verb {
	return []*registry.Verb{
		// --- broker ---
		{
			Path:       []string{"broker", "serve"},
			Summary:    "run the routing-only WebSocket relay broker on a single HTTP path prefix (zero lease authority)",
			Mutating:   false,
			Idempotent: true,
			Flags: []registry.Flag{
				{Name: "listen", Kind: registry.FlagString, Input: sanitize.Addr, Default: "127.0.0.1:8080", Help: "TCP listen address (e.g. 127.0.0.1:8080)"},
				{Name: "path-prefix", Kind: registry.FlagString, Input: sanitize.Path, Default: "/slot", Help: "URL path prefix served behind a reverse proxy (e.g. /slot)"},
				{Name: "broker-id", Kind: registry.FlagString, Input: sanitize.ID, Help: "optional broker instance identifier"},
				{Name: "state-dir", Kind: registry.FlagString, Input: sanitize.Path, Help: "state directory for persisted broker auth sessions (defaults to <stateDir>)"},
				{Name: "allow-unauthenticated", Kind: registry.FlagBool, Help: "dev/test override: allow named callers without an 'auth login' session token (default enforces caller auth)"},
				{Name: "dry-run", Kind: registry.FlagBool, Help: "preview listen address, auth mode, and state directory without binding a socket"},
			},
			Guardrails: []string{
				"routing-only: sees only AEAD ciphertext on data channels and holds no lease-minting key",
				"persists revocable broker auth sessions under <stateDir>/broker/auth_sessions.json and requires valid caller auth by default (diskless --device-code remains allowed)",
				"disables WebSocket permessage-deflate compression on all endpoints",
				"runs until SIGINT or SIGTERM and drains live connections on exit",
			},
			Examples: []string{
				program + " broker serve --listen 127.0.0.1:8080 --path-prefix /slot",
				program + " broker serve --dry-run",
			},
			Run:  runBrokerServe,
			Text: textBrokerServe,
		},
		{
			Path:         []string{"broker", "status"},
			Summary:      "inspect connected hosts, announced slots, and active relays on a broker",
			GroupDefault: true,
			Mutating:     false,
			Flags: []registry.Flag{
				{Name: "broker", Kind: registry.FlagString, Input: sanitize.URL, Help: "broker base URL (or set DEVICE_SLOT_BROKER)"},
			},
			Guardrails: []string{
				"read-only: performs a single GET /v1/status request and writes nothing to disk",
			},
			Examples: []string{
				program + " broker status --broker https://relay.example.com/slot",
			},
			Run:  runBrokerStatus,
			Text: textBrokerStatus,
		},

		// --- provider ---
		{
			Path:         []string{"provider", "status"},
			Summary:      "inspect host provider daemon status, enrolled executors (including shared_uid audiences), principals, and active remote leases",
			GroupDefault: true,
			Mutating:     false,
			Guardrails: []string{
				"read-only: queries local 0600 host.sock if live or reads <stateDir>/provider/*.json without creating files",
			},
			Examples: []string{
				program + " provider status",
				program + " provider status --pretty",
			},
			Run:  runProviderStatus,
			Text: textProviderStatus,
		},
		{
			Path:       []string{"provider", "setup"},
			Summary:    "show or save this host's provider defaults (broker, mux, direct, approval TTL, share executor and slot) in <stateDir>/provider/config.json",
			Mutating:   true,
			Idempotent: true,
			Flags: []registry.Flag{
				{Name: "broker", Kind: registry.FlagString, Input: sanitize.URL, Help: "default broker URL for provider serve and provider share (https/wss; http/ws only for loopback; no userinfo, query, or fragment)"},
				{Name: "mux", Kind: registry.FlagString, Input: sanitize.Mux, Help: "default data-plane multiplexer: yamux or conn-per-stream"},
				{Name: "direct", Kind: registry.FlagBool, Help: "make provider serve enable the direct UDP transport by default"},
				{Name: "no-direct", Kind: registry.FlagBool, Help: "make provider serve stay relay-only by default"},
				{Name: "approval-ttl", Kind: registry.FlagDuration, MinDur: 10 * time.Second, MaxDur: provider.MaxApprovalTTL, Help: "default approval window for device-code requests (10s..10m; built-in 2m)"},
				{Name: "notify", Kind: registry.FlagString, Input: sanitize.Name, Help: "arrival notifications for provider serve: auto (a passive desktop notification on macOS, plus the log line) or off (log line only); built-in off"},
				{Name: "executor", Kind: registry.FlagString, Input: sanitize.ID, Help: "default executor shown by provider share"},
				{Name: "slot", Kind: registry.FlagString, Input: sanitize.ID, Help: "default slot shown by provider share"},
				{Name: "unset", Kind: registry.FlagString, Input: sanitize.Fields, Help: "comma-separated keys to remove: broker,mux,direct,approval_ttl,notify,executor,slot"},
				{Name: "dry-run", Kind: registry.FlagBool, Help: "show the config that would be written without writing it"},
			},
			Guardrails: []string{
				"with no flags it only reads and prints the config (never creates a file); with flags it validates, then atomically replaces config.json (0600) and reports changed:false when nothing changed",
				"stores only non-secret defaults: never an acknowledgement, confirmation, token, key, grant, or trust bypass; unknown keys in config.json fail closed",
				"a flag or environment variable on provider serve always wins over config.json",
			},
			Examples: []string{
				program + " provider setup",
				program + " provider setup --broker wss://relay.example.com/slot --approval-ttl 5m",
				program + " provider setup --executor shared-ci --slot USB0001 --dry-run",
				program + " provider setup --unset slot",
			},
			Run:  runProviderSetup,
			Text: textProviderSetup,
		},
		{
			Path:     []string{"provider", "share"},
			Summary:  "print the card a Caller needs (broker, host id, pinned host key, executor, slot, approval TTL, exec line) and whether the slot is ready now",
			Mutating: false,
			Flags: []registry.Flag{
				{Name: "executor", Kind: registry.FlagString, Input: sanitize.ID, Help: "executor to share (else config, else the only enrolled one)"},
				{Name: "slot", Kind: registry.FlagString, Input: sanitize.ID, Help: "slot to share (else config, else the executor's only permitted slot)"},
			},
			Guardrails: []string{
				"read-only: asks the running provider over 0600 host.sock, else reads host_key.json, config.json, and executors.json without creating files",
				"ready:true only when the provider is connected to the broker and not draining, the executor is enrolled, and the slot is permitted and free right now; offline cards are ready:false with availability unknown",
				"refuses (exit 2) a broker URL with userinfo, a query, a fragment, or plain http/ws to a non-loopback host, without printing it",
				"never prints a secret, home or state path, pending request, or principal",
			},
			Examples: []string{
				program + " provider share",
				program + " provider share --executor shared-ci --slot USB0001",
			},
			Run:  runProviderShare,
			Text: textProviderShare,
		},
		{
			Path:       []string{"provider", "serve"},
			Summary:    "run the outbound-only device-host lease authority connected to a relay broker",
			Mutating:   true,
			Idempotent: false,
			Flags: []registry.Flag{
				{Name: "broker", Kind: registry.FlagString, Input: sanitize.URL, Help: "broker WebSocket/HTTP base URL (or DEVICE_SLOT_BROKER, else `provider setup --broker`)"},
				{Name: "host", Kind: registry.FlagString, Input: sanitize.ID, Help: "host identifier for the first serve; later serves reuse the id in host_key.json (a fresh host without --host gets host-<hex>)"},
				{Name: "mux", Kind: registry.FlagString, Input: sanitize.Mux, Help: "default data-plane multiplexer: yamux or conn-per-stream (else `provider setup --mux`, else yamux)"},
				{Name: "direct", Kind: registry.FlagBool, Help: "enable direct UDP underlay transport via hardened tsnet (userspace netstack port 7631; zero host TCP listeners; requires dedicated tailnet ACL restricting callers to host:7631); also on when `provider setup --direct` saved it"},
				{Name: "no-direct", Kind: registry.FlagBool, Help: "stay relay-only for this run even when `provider setup --direct` saved direct"},
				{Name: "approval-ttl", Kind: registry.FlagDuration, MinDur: 10 * time.Second, MaxDur: provider.MaxApprovalTTL, Help: "how long a device-code request waits for approval (10s..10m; else `provider setup --approval-ttl`, else 2m)"},
				{Name: "notify", Kind: registry.FlagString, Input: sanitize.Name, Help: "arrival notifications: auto (passive macOS desktop notification plus the log line) or off (log line only); else `provider setup --notify`, else off"},
				{Name: "tsnet-control-url", Kind: registry.FlagString, Input: sanitize.URL, Help: "optional Tailscale control plane URL for --direct (or DEVICE_SLOT_TSNET_CONTROL_URL)"},
				{Name: "tsnet-hostname", Kind: registry.FlagString, Input: sanitize.ID, Help: "tailnet node hostname for --direct (defaults to device-slot-<host>)"},
				{Name: "tsnet-state-dir", Kind: registry.FlagString, Input: sanitize.Path, Help: "state directory for host tsnet node (defaults to <stateDir>/provider/tsnet)"},
				{Name: "tsnet-ephemeral", Kind: registry.FlagBool, Help: "run host tsnet node ephemerally in memory (leaves no persistent node state)"},
				{Name: "dry-run", Kind: registry.FlagBool, Help: "preview host identity, control socket, and physical Android slots without dialing or writing"},
			},
			Guardrails: []string{
				"dials out to the broker and binds zero host TCP/HTTP listeners (local 0600 host.sock AF_UNIX; with --direct, hardened tsnet binds only WireGuard UDP underlay sockets and listens inside userspace netstack on port 7631 with PeerAPI, portmapper, and routing compiled out)",
				"operator prerequisite for --direct: configure a dedicated tailnet ACL restricting only authorized callers to host TCP port 7631 (tailnet ACL limits reachability; lease tickets enforce per-slot authorization)",
				"serves physical Android slots only; refuses emulators and iOS slots fail-closed",
				"shares <stateDir>/pool.lock, fences, and leases with local device-slot commands",
				"each setting comes from its flag, then its environment variable, then <stateDir>/provider/config.json (`provider setup`), then the built-in default",
				"each new approval request is logged to stderr (an approval_pending JSON line under --json) and, on a macOS desktop, raises one passive notification with fixed text, coalesced to at most one per 10s (`--notify off` or `provider setup --notify off` keeps only the log line); it never approves, and never shows the advisory command or the code",
			},
			Examples: []string{
				program + " provider serve",
				program + " provider serve --broker wss://relay.example.com/slot --host mac-mini-01",
				program + " provider serve --broker http://127.0.0.1:8080/slot --dry-run",
			},
			Run:  runProviderServe,
			Text: textProviderServe,
		},
		{
			Path:       []string{"provider", "enroll"},
			Summary:    "enroll an executor profile on this host with either a second-tenant isolation report or explicit trust: shared_uid risk acknowledgement",
			Mutating:   true,
			Idempotent: true,
			Args: []registry.Arg{
				{Name: "executor", Kind: sanitize.ID, Required: true, Help: "executor profile name (e.g. shared-ci or isolated-ci)"},
			},
			Flags: []registry.Flag{
				{Name: "trust", Kind: registry.FlagString, Input: sanitize.Trust, Help: "executor trust mode: shared_uid, distinct_uid, or isolated_network (required)"},
				{Name: "slots", Kind: registry.FlagString, Input: sanitize.IDList, Help: "comma-separated physical slot serials allowed for this executor (required for shared_uid)"},
				{Name: "max-ttl", Kind: registry.FlagDuration, Default: "0s", MinDur: 0, MaxDur: slot.MaxTTL, Help: "maximum lease TTL for this executor (default 30m for shared_uid)"},
				{Name: "isolation-report", Kind: registry.FlagString, Input: sanitize.Path, Help: "path to JSON second-tenant ProbeReport (required for distinct_uid and isolated_network)"},
				{Name: "acknowledge-shared-uid", Kind: registry.FlagBool, Help: "acknowledge that every same-UID user on this executor shares the leased device socket (required for shared_uid)"},
				{Name: "confirm", Kind: registry.FlagString, Input: sanitize.ID, Help: "must repeat <executor> when enrolling trust: shared_uid"},
				{Name: "approver", Kind: registry.FlagString, Input: sanitize.ID, Help: "local operator identity recorded in audit.jsonl"},
				{Name: "dry-run", Kind: registry.FlagBool, Help: "validate enrollment inputs without writing executors.json or audit.jsonl"},
			},
			Confirm: &registry.Confirm{Flag: "confirm", Target: "executor", When: "acknowledge-shared-uid"},
			Guardrails: []string{
				"trust: shared_uid requires --slots, --acknowledge-shared-uid, and --confirm <executor>, and records 'every user of executor <X>' in audit.jsonl",
				"trust: distinct_uid and isolated_network require a recorded --isolation-report proving the requested isolation tier",
				"mandatory audit persistence: fails closed if audit.jsonl cannot be written and synced",
			},
			Examples: []string{
				program + " provider enroll shared-ci --trust shared_uid --slots USB0001 --acknowledge-shared-uid --confirm shared-ci",
				program + " provider enroll ci-runner --trust isolated_network --isolation-report ./probe.json",
			},
			Run:  runProviderEnroll,
			Text: textProviderEnroll,
		},
		{
			Path:       []string{"provider", "unenroll"},
			Summary:    "remove an enrolled executor profile on this host and record the removal in audit.jsonl",
			Mutating:   true,
			Idempotent: true,
			Args: []registry.Arg{
				{Name: "executor", Kind: sanitize.ID, Required: true, Help: "executor profile name to remove"},
			},
			Flags: []registry.Flag{
				{Name: "confirm", Kind: registry.FlagString, Input: sanitize.ID, Help: "must repeat <executor> to authorize unenrollment"},
				{Name: "dry-run", Kind: registry.FlagBool, Help: "preview unenrollment without modifying disk"},
			},
			Confirm: &registry.Confirm{Flag: "confirm", Target: "executor"},
			Guardrails: []string{
				"requires --confirm <executor>; appends mandatory audit entry before removing trust",
			},
			Examples: []string{
				program + " provider unenroll shared-ci --confirm shared-ci",
			},
			Run:  runProviderUnenroll,
			Text: textProviderUnenroll,
		},
		{
			Path:       []string{"provider", "principal"},
			Summary:    "enroll or rotate a verified caller Ed25519 public key on this host",
			Mutating:   true,
			Idempotent: true,
			Args: []registry.Arg{
				{Name: "principal", Kind: sanitize.ID, Required: true, Help: "caller principal name"},
			},
			Flags: []registry.Flag{
				{Name: "pubkey", Kind: registry.FlagString, Input: sanitize.Base64, Help: "base64-encoded 32-byte Ed25519 public key (required)"},
				{Name: "approver", Kind: registry.FlagString, Input: sanitize.ID, Help: "local operator identity"},
				{Name: "dry-run", Kind: registry.FlagBool, Help: "validate key without writing principals.json"},
			},
			Guardrails: []string{
				"host verifies every remote control request signature against principals.json; the broker cannot forge principals",
			},
			Examples: []string{
				program + " provider principal alice --pubkey <base64-ed25519-pub>",
			},
			Run:  runProviderPrincipal,
			Text: textProviderPrincipal,
		},
		{
			Path:       []string{"provider", "approve"},
			Summary:    "inspect or approve a pending device-code request on this host using its out-of-band 80-bit verification code",
			Mutating:   true,
			Idempotent: false,
			Args: []registry.Arg{
				{Name: "request-id", Kind: sanitize.ID, Required: false, Help: "pending approval request id (apr-...); required off a terminal unless --url is given; at a terminal it defaults to the only pending request"},
			},
			Flags: []registry.Flag{
				{Name: "code", Kind: registry.FlagString, Input: sanitize.Code, Help: "out-of-band 80-bit SAS verification code from caller (required off a terminal unless --show-prompt or --url carries it; asked for at a terminal)"},
				{Name: "url", Kind: registry.FlagString, Input: sanitize.SingleLine, Help: "device-slot://approve link from the caller's approval notice; supplies the request id and code and must name this host"},
				{Name: "prompt-token", Kind: registry.FlagString, Input: sanitize.ID, Help: "confirmation token returned by --show-prompt proving mandatory prompt fields were inspected before committing"},
				{Name: "show-prompt", Kind: registry.FlagBool, Help: "display all mandatory approval prompt fields and issue --prompt-token without approving"},
				{Name: "confirm-full-rights", Kind: registry.FlagBool, Help: "explicit consent for full ADB rights on a trust: shared_uid executor"},
				{Name: "gui", Kind: registry.FlagBool, Help: "macOS only: show the prompt in a native dialog (Deny / Cancel / Approve) and decide there; the URL handler opens links this way"},
				{Name: "approver", Kind: registry.FlagString, Input: sanitize.ID, Help: "local approver identity recorded in audit.jsonl"},
			},
			Guardrails: []string{
				"communicates only over local 0600 host.sock; every grant goes through prompt then approve, so all mandatory prompt fields are displayed before granting",
				"--gui (macOS desktop only, else capability_unsupported) shows every prompt field in a native dialog; Cancel is the default and Escape button, and Cancel, Escape, Return, and the timeout send nothing; only a click on Deny denies and only a click on Approve ('Grant shared full access to every user of executor X' for a full-rights grant) approves; one dialog at a time per host",
				"at an interactive terminal (stdin and stderr are terminals, no --json, no --no-input) approves in one step: renders the prompt on stderr, asks for the code if absent, and approves only on a typed 'y' ('full' for a trust: shared_uid full-rights grant); Enter, EOF, timeout, and Ctrl-C send nothing",
				"off a terminal, with --json, or with --no-input keeps the two-step contract: --show-prompt, then --code with --prompt-token",
				"bounded verification attempts: 3 wrong codes permanently lock the request",
				"trust: shared_uid full-rights grants require explicit --confirm-full-rights (or typing 'full' at a terminal)",
			},
			Examples: []string{
				program + " provider approve apr-1234567890ab",
				program + " provider approve --url 'device-slot://approve?v=1&host=mac-mini-01&req=apr-1234567890ab&code=XXXX-XXXX-XXXX-XXXX'",
				program + " provider approve --gui --url 'device-slot://approve?v=1&host=mac-mini-01&req=apr-1234567890ab&code=XXXX-XXXX-XXXX-XXXX'",
				program + " provider approve apr-1234567890ab --show-prompt",
				program + " provider approve apr-1234567890ab --code XXXX-XXXX-XXXX-XXXX --prompt-token ptok-0123456789abcdef --confirm-full-rights",
			},
			Run:  runProviderApprove,
			Text: textProviderApprove,
		},
		{
			Path:       []string{"provider", "deny"},
			Summary:    "deny and lock a pending device-code approval request on this host",
			Mutating:   true,
			Idempotent: true,
			Args: []registry.Arg{
				{Name: "request-id", Kind: sanitize.ID, Required: true, Help: "pending approval request id"},
			},
			Flags: []registry.Flag{
				{Name: "approver", Kind: registry.FlagString, Input: sanitize.ID, Help: "local approver identity recorded in audit.jsonl"},
			},
			Guardrails: []string{
				"communicates only over local 0600 host.sock",
				"the caller's poll fails with lease_not_approved (exit 3, not retryable); the denial is recorded in audit.jsonl",
			},
			Examples: []string{
				program + " provider deny apr-1234567890ab",
			},
			Run:  runProviderDeny,
			Text: textProviderSimpleOp,
		},
		{
			Path:       []string{"provider", "preempt"},
			Summary:    "immediately revoke an active remote lease on this host even if the broker is partitioned",
			Mutating:   true,
			Idempotent: true,
			Args: []registry.Arg{
				{Name: "slot", Kind: sanitize.ID, Required: true, Help: "slot serial to preempt"},
			},
			Flags: []registry.Flag{
				{Name: "reason", Kind: registry.FlagString, Input: sanitize.SingleLine, Default: "host preempt", Help: "audit reason recorded in audit.jsonl"},
				{Name: "approver", Kind: registry.FlagString, Input: sanitize.ID, Help: "local operator identity"},
			},
			Guardrails: []string{
				"runs the synchronous host revocation barrier locally over host.sock without waiting on the broker",
			},
			Examples: []string{
				program + " provider preempt USB0001 --reason maintenance",
			},
			Run:  runProviderPreempt,
			Text: textProviderPreempt,
		},
		{
			Path:       []string{"provider", "drain"},
			Summary:    "stop accepting new remote grants and optionally preempt remaining active leases after grace period",
			Mutating:   true,
			Idempotent: true,
			Flags: []registry.Flag{
				{Name: "grace", Kind: registry.FlagDuration, Default: "0s", MinDur: 0, MaxDur: 10 * time.Minute, Help: "grace period before preempting remaining active leases"},
				{Name: "approver", Kind: registry.FlagString, Input: sanitize.ID, Help: "local operator identity"},
			},
			Guardrails: []string{
				"refuses new remote grants immediately with slot_offline until undrained",
			},
			Examples: []string{
				program + " provider drain --grace 30s",
			},
			Run:  runProviderDrain,
			Text: textProviderDrain,
		},
		{
			Path:       []string{"provider", "undrain"},
			Summary:    "resume accepting remote grants on a drained host provider",
			Mutating:   true,
			Idempotent: true,
			Flags: []registry.Flag{
				{Name: "approver", Kind: registry.FlagString, Input: sanitize.ID, Help: "local operator identity"},
			},
			Guardrails: []string{
				"re-announces available physical Android slots to the broker",
			},
			Examples: []string{
				program + " provider undrain",
			},
			Run:  runProviderUndrain,
			Text: textProviderSimpleOp,
		},
		{
			Path:       []string{"provider", "unpark"},
			Summary:    "verify zero lingering adb reverse mappings on a slot and clear cleanup_pending",
			Mutating:   true,
			Idempotent: true,
			Args: []registry.Arg{
				{Name: "slot", Kind: sanitize.ID, Required: true, Help: "parked slot serial to verify and unpark"},
			},
			Guardrails: []string{
				"fails closed with cleanup_pending if reverse:list-forward still reports any mapping on the handset",
			},
			Examples: []string{
				program + " provider unpark USB0001",
			},
			Run:  runProviderUnpark,
			Text: textProviderSimpleOp,
		},

		// --- auth ---
		{
			Path:         []string{"auth", "status"},
			Summary:      "inspect caller Ed25519 identity fingerprint, public key, and broker session state (never prints secrets)",
			GroupDefault: true,
			Mutating:     false,
			Guardrails: []string{
				"read-only: never prints private keys or raw bearer tokens and creates no files",
			},
			Examples: []string{
				program + " auth status",
			},
			Run:  runAuthStatus,
			Text: textAuthStatus,
		},
		{
			Path:       []string{"auth", "login"},
			Summary:    "initialize caller Ed25519 keypair and optionally authenticate a broker session",
			Mutating:   true,
			Idempotent: true,
			Flags: []registry.Flag{
				{Name: "principal", Kind: registry.FlagString, Input: sanitize.ID, Help: "caller principal name (defaults to existing identity or resolved owner)"},
				{Name: "broker", Kind: registry.FlagString, Input: sanitize.URL, Help: "optional broker URL for signed challenge-response login (or set DEVICE_SLOT_BROKER)"},
				{Name: "ttl", Kind: registry.FlagDuration, Default: "1h", MinDur: time.Minute, MaxDur: 24 * time.Hour, Help: "broker session TTL (1m..24h)"},
				{Name: "dry-run", Kind: registry.FlagBool, Help: "preview identity and session target paths without writing files or dialing"},
			},
			Guardrails: []string{
				"writes private key and session token strictly as 0600 files under <stateDir>/auth/",
				"prints only public key and fingerprint (never private key or bearer token)",
			},
			Examples: []string{
				program + " auth login --principal alice",
				program + " auth login --principal alice --broker https://relay.example.com/slot",
			},
			Run:  runAuthLogin,
			Text: textAuthLogin,
		},
		{
			Path:       []string{"auth", "logout"},
			Summary:    "revoke active broker session token and remove <stateDir>/auth/session.json",
			Mutating:   true,
			Idempotent: true,
			Flags: []registry.Flag{
				{Name: "broker", Kind: registry.FlagString, Input: sanitize.URL, Help: "optional broker URL override"},
				{Name: "dry-run", Kind: registry.FlagBool, Help: "preview logout without revoking or deleting session.json"},
			},
			Guardrails: []string{
				"keeps <stateDir>/auth/identity.json intact; removes only the broker session token",
			},
			Examples: []string{
				program + " auth logout",
			},
			Run:  runAuthLogout,
			Text: textAuthLogout,
		},
	}
}

// --- broker handlers ---

type brokerServeInfo struct {
	ListenAddr        string `json:"listen_addr"`
	HTTPURL           string `json:"http_url,omitempty"`
	WSURL             string `json:"ws_url,omitempty"`
	PathPrefix        string `json:"path_prefix"`
	BrokerID          string `json:"broker_id"`
	StateDir          string `json:"state_dir"`
	RequireCallerAuth bool   `json:"require_caller_auth"`
	DryRun            bool   `json:"dry_run"`
}

func runBrokerServe(env *registry.Env, in registry.Input) (registry.Result, error) {
	listenAddr := in.Str("listen")
	if listenAddr == "" {
		listenAddr = "127.0.0.1:8080"
	}
	prefix := in.Str("path-prefix")
	if prefix == "" {
		prefix = "/slot"
	}
	if !strings.HasPrefix(prefix, "/") {
		prefix = "/" + prefix
	}
	brokerID := in.Str("broker-id")
	if brokerID == "" {
		brokerID = "broker-1"
	}
	brokerStateDir := in.Str("state-dir")
	if brokerStateDir == "" {
		var err error
		brokerStateDir, err = StateDir(env.Legacy, env.Getenv, env.Home)
		if err != nil {
			return registry.Result{}, err
		}
	}
	requireAuth := !in.Bool("allow-unauthenticated")
	if in.Bool("dry-run") {
		return ok(brokerServeInfo{
			ListenAddr:        listenAddr,
			PathPrefix:        prefix,
			BrokerID:          brokerID,
			StateDir:          brokerStateDir,
			RequireCallerAuth: requireAuth,
			DryRun:            true,
		})
	}

	bs, err := broker.NewServer(broker.Config{
		BrokerID:          brokerID,
		PathPrefix:        prefix,
		StateDir:          brokerStateDir,
		RequireCallerAuth: requireAuth,
		Now:               env.Now,
	})
	if err != nil {
		return registry.Result{}, err
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return registry.Result{}, envelope.New(envelope.CodeInternal, "listen broker %s: %v", listenAddr, err)
	}
	httpSrv := &http.Server{
		Handler:           bs.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		if serr := httpSrv.Serve(ln); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			errCh <- serr
		}
		close(errCh)
	}()

	actualAddr := ln.Addr().String()
	info := brokerServeInfo{
		ListenAddr:        actualAddr,
		HTTPURL:           "http://" + actualAddr + prefix,
		WSURL:             "ws://" + actualAddr + prefix,
		PathPrefix:        prefix,
		BrokerID:          brokerID,
		StateDir:          brokerStateDir,
		RequireCallerAuth: requireAuth,
	}
	meta := envelope.MetaFor("broker.serve", env.Now(), true)
	meta.TraceID = env.TraceID
	envelope.Write(env.Streams, env.Format, envelope.Response{Data: info, Meta: meta}, textBrokerServe)

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, unix.SIGINT, unix.SIGTERM)
	defer signal.Stop(sigCh)

	select {
	case <-sigCh:
	case serr := <-errCh:
		if serr != nil {
			_ = bs.Close(context.Background())
			return registry.Result{}, envelope.New(envelope.CodeInternal, "broker serve error: %v", serr)
		}
	}
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = bs.Close(shutCtx)
	_ = httpSrv.Shutdown(shutCtx)
	exitCode := 0
	return registry.Result{RawExit: &exitCode}, nil
}

func textBrokerServe(d any) string {
	info := d.(brokerServeInfo)
	if info.DryRun {
		return fmt.Sprintf("dry-run broker serve on %s prefix=%s id=%s", info.ListenAddr, info.PathPrefix, info.BrokerID)
	}
	return fmt.Sprintf("broker serving %s (%s) id=%s", info.WSURL, info.HTTPURL, info.BrokerID)
}

func runBrokerStatus(env *registry.Env, in registry.Input) (registry.Result, error) {
	brokerURL := resolveBrokerURL(env, in.Str("broker"))
	if brokerURL == "" {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"broker", "status"}, "--broker (or DEVICE_SLOT_BROKER) is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := provider.BrokerStatus(ctx, brokerURL, nil)
	if err != nil {
		return registry.Result{}, err
	}
	return ok(st)
}

func textBrokerStatus(d any) string {
	m, _ := d.(map[string]any)
	raw, _ := json.Marshal(m)
	return "broker status: " + string(raw)
}

// --- provider handlers ---

type providerExecutorSummary struct {
	Name      string               `json:"name"`
	Trust     isolation.TrustLevel `json:"trust"`
	Slots     []string             `json:"slots,omitempty"`
	MaxTTLSec int                  `json:"max_ttl_sec,omitempty"`
	Audience  string               `json:"audience"`
}

type providerStatusResult struct {
	DaemonRunning bool                      `json:"daemon_running"`
	StateDir      string                    `json:"state_dir"`
	ControlSocket string                    `json:"control_socket"`
	Live          *provider.HostStatus      `json:"live,omitempty"`
	HostID        string                    `json:"host_id,omitempty"`
	HostPubKey    string                    `json:"host_pub,omitempty"`
	Executors     []providerExecutorSummary `json:"executors,omitempty"`
	Principals    []string                  `json:"principals,omitempty"`
}

func readProviderOfflineSummary(stateDir string) (hostID, hostPub string, execs []providerExecutorSummary, principals []string, err error) {
	pdir := provider.ProviderDir(stateDir)
	if _, statErr := os.Stat(pdir); errors.Is(statErr, os.ErrNotExist) {
		return "", "", nil, nil, nil
	}
	if hostID, hostPub, err = readOfflineHostIdentity(stateDir); err != nil {
		return "", "", nil, nil, err
	}
	if raw, rerr := os.ReadFile(filepath.Join(pdir, "executors.json")); rerr == nil {
		var list []provider.ExecutorProfile
		if jerr := json.Unmarshal(raw, &list); jerr != nil {
			return "", "", nil, nil, envelope.New(envelope.CodeInvalidInput, "corrupt provider executors.json: %v", jerr)
		}
		sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
		for _, ex := range list {
			aud := "verified caller only"
			if ex.Trust == isolation.TrustSharedUID {
				aud = isolation.SharedUIDAudience(ex.Name)
			}
			execs = append(execs, providerExecutorSummary{
				Name:      ex.Name,
				Trust:     ex.Trust,
				Slots:     append([]string(nil), ex.Slots...),
				MaxTTLSec: ex.MaxTTLSec,
				Audience:  aud,
			})
		}
	} else if !errors.Is(rerr, os.ErrNotExist) {
		return "", "", nil, nil, envelope.New(envelope.CodeInternal, "read provider executors.json: %v", rerr)
	}
	if raw, rerr := os.ReadFile(filepath.Join(pdir, "principals.json")); rerr == nil {
		var list []provider.EnrolledPrincipal
		if jerr := json.Unmarshal(raw, &list); jerr != nil {
			return "", "", nil, nil, envelope.New(envelope.CodeInvalidInput, "corrupt provider principals.json: %v", jerr)
		}
		for _, p := range list {
			principals = append(principals, p.Principal)
		}
		sort.Strings(principals)
	} else if !errors.Is(rerr, os.ErrNotExist) {
		return "", "", nil, nil, envelope.New(envelope.CodeInternal, "read provider principals.json: %v", rerr)
	}
	return hostID, hostPub, execs, principals, nil
}

func runProviderStatus(env *registry.Env, _ registry.Input) (registry.Result, error) {
	stateDir, err := StateDir(env.Legacy, env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	sock := provider.HostControlSocket(stateDir)
	out := providerStatusResult{
		StateDir:      stateDir,
		ControlSocket: sock,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if resp, cerr := provider.CallHostControl(ctx, sock, provider.HostControlReq{Op: "status"}); cerr == nil && resp != nil {
		var st provider.HostStatus
		if jerr := json.Unmarshal(resp.Data, &st); jerr == nil {
			out.DaemonRunning = true
			out.Live = &st
			out.HostID = st.HostID
			out.HostPubKey = st.HostPub
			for _, ex := range st.Executors {
				aud := "verified caller only"
				if ex.Trust == isolation.TrustSharedUID {
					aud = isolation.SharedUIDAudience(ex.Name)
				}
				out.Executors = append(out.Executors, providerExecutorSummary{
					Name:      ex.Name,
					Trust:     ex.Trust,
					Slots:     append([]string(nil), ex.Slots...),
					MaxTTLSec: ex.MaxTTLSec,
					Audience:  aud,
				})
			}
			for _, pr := range st.Principals {
				out.Principals = append(out.Principals, pr.Principal)
			}
			return ok(out)
		}
	}
	hostID, hostPub, execs, principals, err := readProviderOfflineSummary(stateDir)
	if err != nil {
		return registry.Result{}, err
	}
	out.HostID = hostID
	out.HostPubKey = hostPub
	out.Executors = execs
	out.Principals = principals
	return ok(out)
}

func textProviderStatus(d any) string {
	st := d.(providerStatusResult)
	var b strings.Builder
	state := "stopped"
	if st.DaemonRunning {
		state = "running"
	}
	fmt.Fprintf(&b, "provider: %s (host=%s, state=%s)\n", state, st.HostID, st.StateDir)
	for _, ex := range st.Executors {
		fmt.Fprintf(&b, "  executor %s: trust=%s slots=%v audience=%q\n", ex.Name, ex.Trust, ex.Slots, ex.Audience)
	}
	if len(st.Principals) > 0 {
		fmt.Fprintf(&b, "  principals: %s\n", strings.Join(st.Principals, ", "))
	}
	if st.Live != nil {
		for _, sl := range st.Live.Slots {
			if sl.StateError != "" {
				fmt.Fprintf(&b, "  slot %s: %s (%s)\n", sl.Serial, sl.State, sl.StateError)
			} else {
				fmt.Fprintf(&b, "  slot %s: %s\n", sl.Serial, sl.State)
			}
		}
	}
	if st.Live != nil && st.Live.DirectTransport != nil && st.Live.DirectTransport.Enabled {
		dt := st.Live.DirectTransport
		fmt.Fprintf(&b, "  direct: overlay=%s host_tcp_listeners=%d portmapper_off=%v routing_off=%v udp_sockets=%v\n",
			dt.OverlayAddr, dt.HostTCPListeners, dt.PortMapperDisabled, dt.RoutingDisabled, dt.UDPSockets)
	}
	return strings.TrimRight(b.String(), "\n")
}

type providerServeInfo struct {
	HostID          string                     `json:"host_id"`
	HostIDSource    string                     `json:"host_id_source"`
	HostPubKey      string                     `json:"host_pub,omitempty"`
	BrokerURL       string                     `json:"broker_url"`
	MuxMode         string                     `json:"mux"`
	ApprovalTTLSec  int                        `json:"approval_ttl_sec"`
	Notify          string                     `json:"notify"`
	ControlSocket   string                     `json:"control_socket"`
	Connected       bool                       `json:"connected"`
	DirectEnabled   bool                       `json:"direct_enabled,omitempty"`
	DirectTransport *provider.DirectHostStatus `json:"direct_transport,omitempty"`
	Slots           []provider.HostSlot        `json:"slots,omitempty"`
	DryRun          bool                       `json:"dry_run"`
}

func discoverPhysicalAndroidSlots(ctx context.Context, env *registry.Env, adbClient adb.Client, adbPort string) ([]provider.HostSlot, error) {
	adbPath, err := adbClient.FindBinary(env.Getenv, env.Home)
	if err != nil {
		return nil, err
	}
	devs, err := adbClient.Devices(ctx, adbPath, adbPort)
	if err != nil {
		return nil, err
	}
	serials := make([]string, 0, len(devs))
	for s := range devs {
		serials = append(serials, s)
	}
	sort.Strings(serials)
	out := make([]provider.HostSlot, 0, len(serials))
	for _, s := range serials {
		// Physical Android only: emulators and iOS are excluded from remote/lend serving.
		if strings.HasPrefix(s, "emulator-") {
			continue
		}
		d := devs[s]
		out = append(out, provider.HostSlot{
			Serial:      s,
			Platform:    "android",
			Kind:        "physical",
			Online:      d.State == "device",
			DeviceProps: d.Props,
		})
	}
	return out, nil
}

func runProviderServe(env *registry.Env, in registry.Input) (registry.Result, error) {
	stateDir, err := StateDir(env.Legacy, env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	settings, err := resolveServeSettings(env, in, stateDir)
	if err != nil {
		return registry.Result{}, err
	}
	brokerURL, muxMode := settings.BrokerURL, settings.Mux
	hostID := settings.HostID
	adbPort, err := adb.Port(env.Legacy, env.Getenv)
	if err != nil {
		return registry.Result{}, err
	}
	mgr, _, err := managerFor(env)
	if err != nil {
		return registry.Result{}, err
	}
	directEnabled := settings.Direct
	if in.Bool("dry-run") {
		slots, discErr := discoverPhysicalAndroidSlots(context.Background(), env, mgr.ADB, adbPort)
		res := registry.Result{
			Data: providerServeInfo{
				HostID:         hostID,
				HostIDSource:   settings.HostIDSource,
				BrokerURL:      brokerURL,
				MuxMode:        string(muxMode),
				ApprovalTTLSec: int(settings.ApprovalTTL / time.Second),
				Notify:         settings.Notify,
				ControlSocket:  provider.HostControlSocket(stateDir),
				DirectEnabled:  directEnabled,
				Slots:          slots,
				DryRun:         true,
			},
		}
		if discErr != nil {
			res.Warnings = []string{"adb discovery error: " + discErr.Error()}
		}
		return res, nil
	}

	// Refuse an unsupported --direct before anything is written, so a failed
	// first serve leaves no host identity behind.
	if directEnabled && !tsnetdirect.HardenedBuild() {
		return registry.Result{}, envelope.New(
			envelope.CodeCapabilityUnsupported,
			"provider serve --direct requires the hardened tsnet build (-tags %s) so PeerAPI TCP listeners and portmapper are compiled out; rebuild with `make build`",
			tsnetdirect.SelectedBuildTags,
		)
	}

	// Pool-mode hygiene: acquire the lifetime serve.lock (never unlinked) and
	// refuse any connectable lockless host.sock BEFORE invoking adb, initializing
	// identity, starting tsnet, binding host.sock, or connecting to the broker.
	serveLock, err := lock.TryAcquireServe(stateDir)
	if err != nil {
		return registry.Result{}, err
	}
	defer func() { _ = serveLock.Release() }()
	if err := provider.CheckHostControlSocketFree(provider.HostControlSocket(stateDir)); err != nil {
		return registry.Result{}, err
	}

	slots, _ := discoverPhysicalAndroidSlots(context.Background(), env, mgr.ADB, adbPort)

	// Settle the host id before anything is named after it (the tsnet node):
	// the persisted id, the first-serve --host, or a generated host-<hex>.
	idStore, err := provider.OpenStore(stateDir, env.Now)
	if err != nil {
		return registry.Result{}, err
	}
	ident, err := idStore.EnsureHostIdentity(hostID)
	if err != nil {
		return registry.Result{}, err
	}
	hostID = ident.HostID

	var directHost *tsnetdirect.HostNode
	if directEnabled {
		tsHost := in.Str("tsnet-hostname")
		if tsHost == "" {
			tsHost = "device-slot-" + hostID
		}
		tsDir := in.Str("tsnet-state-dir")
		tsEphem := in.Bool("tsnet-ephemeral")
		if tsDir == "" && !tsEphem {
			tsDir = filepath.Join(stateDir, "provider", "tsnet")
		}
		startCtx, startCancel := context.WithTimeout(context.Background(), 30*time.Second)
		var herr error
		directHost, herr = tsnetdirect.StartHostNode(startCtx, tsnetdirect.NodeConfig{
			Hostname:   tsHost,
			ControlURL: resolveTsnetControlURL(env, in.Str("tsnet-control-url")),
			AuthKey:    resolveTsnetAuthKey(env),
			StateDir:   tsDir,
			Ephemeral:  tsEphem,
			Diskless:   tsEphem,
			Now:        env.Now,
		})
		startCancel()
		if herr != nil {
			return registry.Result{}, herr
		}
		defer func() { _ = directHost.Close() }()
	}

	var directHostIface provider.DirectHost
	if directHost != nil {
		directHostIface = directHost
	}
	var desktop MacTools
	if settings.Notify == provider.NotifyAuto {
		desktop = servicesOf(env).mac
	}
	arrivals := newArrivalNotifier(env.Program, hostID, env.Format, env.Streams.Err, desktop, env.Now)
	daemon, err := provider.NewDaemon(provider.DaemonConfig{
		StateDir:     stateDir,
		HostID:       hostID,
		BrokerURL:    brokerURL,
		DirectHost:   directHostIface,
		DialUpstream: adbbridge.DefaultUpstreamDialer(adbPort),
		DiscoverSlots: func(ctx context.Context) ([]provider.HostSlot, error) {
			return discoverPhysicalAndroidSlots(ctx, env, mgr.ADB, adbPort)
		},
		MuxMode:     muxMode,
		ApprovalTTL: settings.ApprovalTTL,
		Now:         env.Now,
		DaemonPID:   mgr.Proc.SelfPID(),
		PIDAlive:    mgr.Proc.Alive,
		ServeLock:   serveLock,

		OnApprovalPending: arrivals.OnPending,
	})
	if err != nil {
		return registry.Result{}, err
	}
	if err := daemon.Start(context.Background()); err != nil {
		return registry.Result{}, err
	}
	defer func() { _ = daemon.Close() }()

	waitCtx, cancelWait := context.WithTimeout(context.Background(), 5*time.Second)
	connected := daemon.WaitBrokerConnected(waitCtx) == nil
	cancelWait()

	var directStatus *provider.DirectHostStatus
	if directHost != nil {
		directStatus = &provider.DirectHostStatus{
			Enabled:            true,
			HardenedBuild:      directHost.HardenedBuild(),
			OverlayAddr:        directHost.OverlayAddr(),
			NodeKey:            directHost.NodeKey(),
			UDPSockets:         directHost.UDPSockets(),
			HostTCPListeners:   directHost.HostTCPListeners(),
			PortMapperDisabled: directHost.PortMapperDisabled(),
			RoutingDisabled:    directHost.RoutingDisabled(),
		}
	}

	info := providerServeInfo{
		HostID:          daemon.HostID(),
		HostIDSource:    settings.HostIDSource,
		HostPubKey:      base64.StdEncoding.EncodeToString(daemon.HostPubKey()),
		BrokerURL:       brokerURL,
		MuxMode:         string(muxMode),
		ApprovalTTLSec:  int(daemon.Approvals().TTL() / time.Second),
		Notify:          settings.Notify,
		ControlSocket:   daemon.ControlSocketPath(),
		Connected:       connected,
		DirectEnabled:   directEnabled,
		DirectTransport: directStatus,
		Slots:           slots,
	}
	meta := envelope.MetaFor("provider.serve", env.Now(), true)
	meta.TraceID = env.TraceID
	envelope.Write(env.Streams, env.Format, envelope.Response{Data: info, Meta: meta}, textProviderServe)

	// The arrival worker starts after the serve envelope, so its log lines
	// follow it, and stops (with any notification in flight) before exit.
	arrivalCtx, stopArrivals := context.WithCancel(context.Background())
	arrivalsDone := make(chan struct{})
	go func() {
		defer close(arrivalsDone)
		arrivals.run(arrivalCtx)
	}()
	defer func() {
		stopArrivals()
		<-arrivalsDone
	}()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, unix.SIGINT, unix.SIGTERM)
	defer signal.Stop(sigCh)
	<-sigCh

	exitCode := 0
	return registry.Result{RawExit: &exitCode}, nil
}

func textProviderServe(d any) string {
	info := d.(providerServeInfo)
	if info.DryRun {
		host := info.HostID
		if host == "" {
			host = "(" + info.HostIDSource + ")"
		}
		return fmt.Sprintf("dry-run provider serve host=%s broker=%s mux=%s approval_ttl=%ds slots=%d", host, info.BrokerURL, info.MuxMode, info.ApprovalTTLSec, len(info.Slots))
	}
	return fmt.Sprintf("provider serving host=%s broker=%s connected=%v socket=%s", info.HostID, info.BrokerURL, info.Connected, info.ControlSocket)
}

type providerEnrollResult struct {
	Profile  provider.ExecutorProfile `json:"profile"`
	Audience string                   `json:"audience"`
	Reloaded bool                     `json:"reloaded,omitempty"`
	DryRun   bool                     `json:"dry_run"`
}

func tryReloadRunningDaemon(stateDir string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := provider.CallHostControl(ctx, provider.HostControlSocket(stateDir), provider.HostControlReq{Op: "reload"})
	return err == nil
}

func runProviderEnroll(env *registry.Env, in registry.Input) (registry.Result, error) {
	execName := in.Arg("executor")
	trustRaw := in.Str("trust")
	if trustRaw == "" {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"provider", "enroll"}, "--trust is required (shared_uid, distinct_uid, or isolated_network)")
	}
	trust := isolation.TrustLevel(trustRaw)
	var slots []string
	if raw := in.Str("slots"); raw != "" {
		slots = strings.Split(raw, ",")
	}
	maxTTLSec := int(in.Duration("max-ttl") / time.Second)
	approver := resolveApprover(env, in.Str("approver"))

	prof := provider.ExecutorProfile{
		Name:      execName,
		Trust:     trust,
		Slots:     slots,
		MaxTTLSec: maxTTLSec,
	}
	switch trust {
	case isolation.TrustSharedUID:
		if !in.Bool("acknowledge-shared-uid") {
			return registry.Result{}, envelope.New(
				envelope.CodeConfirmationRequired,
				"enrolling %q with trust: shared_uid shares leased devices with %s; pass --acknowledge-shared-uid --confirm %s",
				execName, isolation.SharedUIDAudience(execName), execName,
			).WithNextAction(fmt.Sprintf("%s provider enroll %s --trust shared_uid --slots <serial> --acknowledge-shared-uid --confirm %s", env.Program, execName, execName))
		}
		if len(slots) == 0 {
			return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "trust: shared_uid requires --slots <serial[,serial...]> for explicit slot confinement")
		}
		prof.SharedUIDAck = &provider.SharedUIDAcknowledgement{
			AcknowledgedBy: approver,
			AcknowledgedAt: env.Now().UTC().Format(time.RFC3339),
			Executor:       execName,
			Slots:          append([]string(nil), slots...),
			Audience:       isolation.SharedUIDAudience(execName),
			Statement:      fmt.Sprintf("Owner explicitly acknowledged that %s shares the leased device socket.", isolation.SharedUIDAudience(execName)),
		}
	case isolation.TrustDistinctUID, isolation.TrustIsolatedNetwork:
		repPath := in.Str("isolation-report")
		if repPath == "" {
			return registry.Result{}, envelope.New(envelope.CodeExecutorIsolationUnverified, "trust %q requires --isolation-report <path> proving second-tenant isolation", trust)
		}
		if !filepath.IsAbs(repPath) && env.Cwd != "" {
			repPath = filepath.Join(env.Cwd, repPath)
		}
		raw, err := os.ReadFile(repPath)
		if err != nil {
			return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "read isolation report %s: %v", repPath, err)
		}
		var rep isolation.ProbeReport
		if err := json.Unmarshal(raw, &rep); err != nil {
			return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "parse isolation report %s: %v", repPath, err)
		}
		if err := isolation.ValidateReport(&rep, execName, trust); err != nil {
			return registry.Result{}, err
		}
		prof.IsolationReport = &rep
	}

	aud := "verified caller only"
	if trust == isolation.TrustSharedUID {
		aud = isolation.SharedUIDAudience(execName)
	}
	if in.Bool("dry-run") {
		return ok(providerEnrollResult{
			Profile:  prof,
			Audience: aud,
			DryRun:   true,
		})
	}
	stateDir, err := StateDir(env.Legacy, env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	st, err := provider.OpenStore(stateDir, env.Now)
	if err != nil {
		return registry.Result{}, err
	}
	saved, err := st.EnrollExecutor(prof)
	if err != nil {
		return registry.Result{}, err
	}
	reloaded := tryReloadRunningDaemon(stateDir)
	return ok(providerEnrollResult{
		Profile:  saved,
		Audience: aud,
		Reloaded: reloaded,
	})
}

func textProviderEnroll(d any) string {
	r := d.(providerEnrollResult)
	prefix := "enrolled"
	if r.DryRun {
		prefix = "dry-run enroll"
	}
	return fmt.Sprintf("%s executor %s (trust=%s, slots=%v, audience=%q)", prefix, r.Profile.Name, r.Profile.Trust, r.Profile.Slots, r.Audience)
}

type providerUnenrollResult struct {
	Executor string `json:"executor"`
	Removed  bool   `json:"removed"`
	Reloaded bool   `json:"reloaded,omitempty"`
	DryRun   bool   `json:"dry_run"`
}

func runProviderUnenroll(env *registry.Env, in registry.Input) (registry.Result, error) {
	execName := in.Arg("executor")
	stateDir, err := StateDir(env.Legacy, env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	if in.Bool("dry-run") {
		_, _, execs, _, err := readProviderOfflineSummary(stateDir)
		if err != nil {
			return registry.Result{}, err
		}
		found := false
		for _, ex := range execs {
			if ex.Name == execName {
				found = true
				break
			}
		}
		return ok(providerUnenrollResult{Executor: execName, Removed: found, DryRun: true})
	}
	st, err := provider.OpenStore(stateDir, env.Now)
	if err != nil {
		return registry.Result{}, err
	}
	removed, err := st.UnenrollExecutor(execName)
	if err != nil {
		return registry.Result{}, err
	}
	return ok(providerUnenrollResult{
		Executor: execName,
		Removed:  removed,
		Reloaded: tryReloadRunningDaemon(stateDir),
	})
}

func textProviderUnenroll(d any) string {
	r := d.(providerUnenrollResult)
	if r.DryRun {
		return fmt.Sprintf("dry-run unenroll executor %s (currently_enrolled=%v)", r.Executor, r.Removed)
	}
	return fmt.Sprintf("unenrolled executor %s (removed=%v)", r.Executor, r.Removed)
}

type providerPrincipalResult struct {
	Principal   string `json:"principal"`
	PubKey      string `json:"pub_key"`
	Fingerprint string `json:"fingerprint"`
	Reloaded    bool   `json:"reloaded,omitempty"`
	DryRun      bool   `json:"dry_run"`
}

func runProviderPrincipal(env *registry.Env, in registry.Input) (registry.Result, error) {
	name := in.Arg("principal")
	pubRaw := in.Str("pubkey")
	if pubRaw == "" {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"provider", "principal"}, "--pubkey is required")
	}
	pub, err := parseHostPubFlag(pubRaw)
	if err != nil {
		return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "--pubkey must be a base64-encoded 32-byte Ed25519 public key")
	}
	fp := tunnel.KeyFingerprint(pub)
	if in.Bool("dry-run") {
		return ok(providerPrincipalResult{Principal: name, PubKey: pubRaw, Fingerprint: fp, DryRun: true})
	}
	stateDir, err := StateDir(env.Legacy, env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	st, err := provider.OpenStore(stateDir, env.Now)
	if err != nil {
		return registry.Result{}, err
	}
	rec, err := st.EnrollPrincipal(name, pub, resolveApprover(env, in.Str("approver")))
	if err != nil {
		return registry.Result{}, err
	}
	return ok(providerPrincipalResult{
		Principal:   rec.Principal,
		PubKey:      rec.PubKey,
		Fingerprint: fp,
		Reloaded:    tryReloadRunningDaemon(stateDir),
	})
}

func textProviderPrincipal(d any) string {
	r := d.(providerPrincipalResult)
	if r.DryRun {
		return fmt.Sprintf("dry-run enroll principal %s (fp=%s)", r.Principal, r.Fingerprint)
	}
	return fmt.Sprintf("enrolled principal %s (fp=%s)", r.Principal, r.Fingerprint)
}

type providerApproveOutput struct {
	ShowPrompt     bool                      `json:"show_prompt,omitempty"`
	Pending        *provider.PendingApproval `json:"pending,omitempty"`
	Rendered       string                    `json:"rendered,omitempty"`
	PromptToken    string                    `json:"prompt_token,omitempty"`
	NextApproveCmd string                    `json:"next_approve_cmd,omitempty"`
	Approved       *provider.ApproveResult   `json:"approved,omitempty"`
	// Denied is the request id a --gui Deny click denied.
	Denied string `json:"denied,omitempty"`
}

func runProviderApprove(env *registry.Env, in registry.Input) (registry.Result, error) {
	if in.Bool("gui") {
		return runProviderApproveGUI(env, in)
	}
	path := []string{"provider", "approve"}
	reqID := in.Arg("request-id")
	showPrompt := in.Bool("show-prompt")
	code := in.Str("code")
	promptToken := in.Str("prompt-token")
	if showPrompt && (code != "" || promptToken != "") {
		return registry.Result{}, registry.UsageFor(env.Program, path, "--show-prompt cannot be combined with --code or --prompt-token; inspect the prompt first, then commit")
	}
	linkHost := ""
	if in.Given("url") {
		if reqID != "" || code != "" {
			return registry.Result{}, registry.UsageFor(env.Program, path, "--url carries the request id and code; do not also pass <request-id> or --code")
		}
		link, err := provider.ParseApprovalURL(in.Str("url"))
		if err != nil {
			return registry.Result{}, err
		}
		reqID, code, linkHost = link.RequestID, link.Code, link.HostID
		if showPrompt {
			code = ""
		}
	}
	interactive := !showPrompt && promptToken == "" && interactiveApproval(env)
	if !interactive {
		// The two-step contract validates its arguments before touching any
		// state, exactly as before the single-step path existed.
		if reqID == "" {
			return registry.Result{}, registry.UsageFor(env.Program, path, "<request-id> is required off an interactive terminal (or pass --url)")
		}
		if !showPrompt && code == "" {
			return registry.Result{}, registry.UsageFor(env.Program, path, "--code is required unless --show-prompt is set")
		}
		if !showPrompt && promptToken == "" {
			return registry.Result{}, envelope.New(
				envelope.CodeConfirmationRequired,
				"mandatory approval prompt must be displayed before approving request %q; run `%s provider approve %s --show-prompt` first and pass --prompt-token",
				reqID, env.Program, reqID,
			).WithNextAction(fmt.Sprintf("%s provider approve %s --show-prompt", env.Program, reqID))
		}
	}
	stateDir, err := StateDir(env.Legacy, env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	if linkHost != "" {
		if err := checkApprovalLinkHost(stateDir, linkHost); err != nil {
			return registry.Result{}, err
		}
	}
	if interactive {
		return runProviderApproveTTY(env, in, stateDir, reqID, code)
	}
	sock := provider.HostControlSocket(stateDir)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if showPrompt {
		pa, rendered, err := fetchApprovalPrompt(ctx, sock, reqID)
		if err != nil {
			return registry.Result{}, err
		}
		nextCmd := fmt.Sprintf("%s provider approve %s --code <CODE> --prompt-token %s", env.Program, reqID, pa.PromptToken)
		if pa.RequiresFull {
			nextCmd += " --confirm-full-rights"
		}
		return ok(providerApproveOutput{
			ShowPrompt:     true,
			Pending:        &pa,
			Rendered:       rendered,
			PromptToken:    pa.PromptToken,
			NextApproveCmd: nextCmd,
		})
	}
	res, err := commitApproval(ctx, sock, provider.HostControlReq{
		Op:                "approve",
		RequestID:         reqID,
		Code:              code,
		PromptToken:       promptToken,
		Approver:          resolveApprover(env, in.Str("approver")),
		ConfirmFullRights: in.Bool("confirm-full-rights"),
	})
	if err != nil {
		return registry.Result{}, err
	}
	return ok(providerApproveOutput{Approved: &res})
}

// interactiveApproval says whether `provider approve` may ask its questions:
// stdin and stderr are terminals, the output is text (no --json, and stdout is
// a terminal or --pretty was given), and --no-input is off. Anything else keeps
// the two-step --show-prompt / --prompt-token contract unchanged.
func interactiveApproval(env *registry.Env) bool {
	return env.Streams.InTTY && env.Streams.ErrTTY && env.Format == envelope.FormatText && !env.NoInput
}

// checkApprovalLinkHost refuses a link minted for another host before any
// host.sock call. The local host id comes from host_key.json, which the
// running daemon also serves.
func checkApprovalLinkHost(stateDir, linkHost string) error {
	hostID, _, err := readOfflineHostIdentity(stateDir)
	if err != nil {
		return err
	}
	if hostID == "" {
		return envelope.New(envelope.CodeNotFound, "this machine has no provider host identity yet, so the approval link cannot be for it").
			WithNextAction("device-slot provider serve")
	}
	if hostID != linkHost {
		return envelope.New(envelope.CodeInvalidInput, "approval link is for host %q, but this host is %q; open it on the machine that runs that provider", linkHost, hostID)
	}
	return nil
}

func fetchApprovalPrompt(ctx context.Context, sock, reqID string) (provider.PendingApproval, string, error) {
	resp, err := provider.CallHostControl(ctx, sock, provider.HostControlReq{Op: "prompt", RequestID: reqID})
	if err != nil {
		return provider.PendingApproval{}, "", err
	}
	var pa provider.PendingApproval
	if err := json.Unmarshal(resp.Data, &pa); err != nil {
		return provider.PendingApproval{}, "", envelope.New(envelope.CodeInternal, "decode prompt response: %v", err)
	}
	return pa, resp.Rendered, nil
}

func commitApproval(ctx context.Context, sock string, req provider.HostControlReq) (provider.ApproveResult, error) {
	resp, err := provider.CallHostControl(ctx, sock, req)
	if err != nil {
		return provider.ApproveResult{}, err
	}
	var res provider.ApproveResult
	if err := json.Unmarshal(resp.Data, &res); err != nil {
		return provider.ApproveResult{}, envelope.New(envelope.CodeInternal, "decode approve response: %v", err)
	}
	return res, nil
}

// runProviderApproveTTY is the single-step approval at an interactive
// terminal. It still goes through host.sock prompt then approve: the prompt
// is rendered on stderr, the code is asked for when absent, and only a typed
// "y" ("full" for a shared_uid full-rights grant) commits. An empty answer,
// EOF, the approval deadline, or Ctrl-C (the default SIGINT exit) sends
// nothing, so the request stays pending.
func runProviderApproveTTY(env *registry.Env, in registry.Input, stateDir, reqID, code string) (registry.Result, error) {
	sock := provider.HostControlSocket(stateDir)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if reqID == "" {
		picked, err := pickOnlyPendingApproval(ctx, env, sock)
		if err != nil {
			return registry.Result{}, err
		}
		reqID = picked
	}
	pa, rendered, err := fetchApprovalPrompt(ctx, sock, reqID)
	if err != nil {
		return registry.Result{}, err
	}
	cancel()
	errOut := env.Streams.Err
	// The owner must have seen the prompt and the question before an answer
	// counts: a failed write to stderr aborts before anything is approved.
	notShown := func(err error) error {
		return envelope.New(envelope.CodeConfirmationRequired, "could not display the approval prompt for request %q (%v); nothing was sent and the request is still pending", reqID, err).
			WithNextAction(fmt.Sprintf("%s provider approve %s --show-prompt", env.Program, reqID))
	}
	if _, err := fmt.Fprintf(errOut, "%s\n\n", strings.TrimRight(rendered, "\n")); err != nil {
		return registry.Result{}, notShown(err)
	}

	deadline := env.Now().Add(provider.MaxApprovalTTL)
	if t, perr := time.Parse(time.RFC3339, pa.ExpiresAt); perr == nil {
		deadline = t
	}
	answers := newLineReader(env.Streams.In)
	notSent := func(why string) error {
		return envelope.New(envelope.CodeConfirmationRequired, "approval of request %q was not confirmed (%s); nothing was sent and the request is still pending", reqID, why).
			WithNextAction(fmt.Sprintf("%s provider approve %s", env.Program, reqID))
	}

	if code == "" {
		if _, err := fmt.Fprint(errOut, "Verification code from the caller (or paste the approval link): "); err != nil {
			return registry.Result{}, notShown(err)
		}
		answer, why := answers.next(env.Now, deadline)
		if why != "" {
			_, _ = fmt.Fprintln(errOut)
			return registry.Result{}, notSent(why)
		}
		if strings.HasPrefix(answer, provider.ApprovalURLPrefix) {
			link, err := provider.ParseApprovalURL(answer)
			if err != nil {
				return registry.Result{}, err
			}
			if link.RequestID != reqID || link.Code == "" {
				return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "the pasted approval link is for another request or carries no code; nothing was sent")
			}
			if err := checkApprovalLinkHost(stateDir, link.HostID); err != nil {
				return registry.Result{}, err
			}
			answer = link.Code
		}
		if why := sanitize.Check(sanitize.Code, answer); why != "" {
			return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "verification code %s; nothing was sent", why)
		}
		code = answer
	}

	want, question := "y", "Approve this request? Type y to approve; anything else cancels: "
	if pa.RequiresFull {
		want = "full"
		question = fmt.Sprintf("This grants shared full access to %s. Type full to grant it; anything else cancels: ", pa.Prompt.Audience)
	}
	if _, err := fmt.Fprint(errOut, question); err != nil {
		return registry.Result{}, notShown(err)
	}
	answer, why := answers.next(env.Now, deadline)
	if why != "" {
		_, _ = fmt.Fprintln(errOut)
		return registry.Result{}, notSent(why)
	}
	if answer != want {
		return registry.Result{}, notSent("the answer was not " + want)
	}

	commitCtx, commitCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer commitCancel()
	res, err := commitApproval(commitCtx, sock, provider.HostControlReq{
		Op:                "approve",
		RequestID:         reqID,
		Code:              code,
		PromptToken:       pa.PromptToken,
		Approver:          resolveApprover(env, in.Str("approver")),
		ConfirmFullRights: pa.RequiresFull,
	})
	if err != nil {
		return registry.Result{}, err
	}
	return ok(providerApproveOutput{Approved: &res})
}

// pickOnlyPendingApproval resolves an omitted request id at a terminal: the
// only pending request, else exit 2 listing them (or not_found with none).
func pickOnlyPendingApproval(ctx context.Context, env *registry.Env, sock string) (string, error) {
	resp, err := provider.CallHostControl(ctx, sock, provider.HostControlReq{Op: "pending"})
	if err != nil {
		return "", err
	}
	var list []provider.PendingApproval
	if err := json.Unmarshal(resp.Data, &list); err != nil {
		return "", envelope.New(envelope.CodeInternal, "decode pending response: %v", err)
	}
	switch len(list) {
	case 0:
		return "", envelope.New(envelope.CodeNotFound, "no approval request is pending on this host")
	case 1:
		return list[0].RequestID, nil
	}
	ids := make([]string, 0, len(list))
	for _, pa := range list {
		ids = append(ids, pa.RequestID)
	}
	return "", registry.UsageFor(env.Program, []string{"provider", "approve"},
		"%d approval requests are pending (%s); name one: %s provider approve <request-id>", len(ids), strings.Join(ids, ", "), env.Program).
		WithDetails(map[string]any{"request_ids": ids})
}

// lineReader hands out stdin lines one at a time with a deadline. Only a line
// the owner finished with Enter counts: bytes left unterminated at EOF (typing
// "y" then Ctrl-D) are dropped and read as EOF. Its reading goroutine may
// outlive a timed-out question; the command exits right after.
type lineReader struct {
	lines chan string
}

const maxAnswerBytes = 4096

func newLineReader(r io.Reader) *lineReader {
	lr := &lineReader{lines: make(chan string)}
	go func() {
		defer close(lr.lines)
		if r == nil {
			return
		}
		br := bufio.NewReaderSize(r, maxAnswerBytes)
		for {
			line, err := br.ReadSlice('\n')
			if err != nil {
				// EOF before a newline, a read error, or an over-long line:
				// nothing more counts as an answer.
				return
			}
			lr.lines <- string(line[:len(line)-1])
		}
	}()
	return lr
}

// next returns the trimmed next line, or a non-empty reason (EOF, timeout,
// empty answer) why no answer counts.
func (lr *lineReader) next(now func() time.Time, deadline time.Time) (string, string) {
	wait := deadline.Sub(now())
	if wait <= 0 {
		return "", "the approval request expired"
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case line, ok := <-lr.lines:
		if !ok {
			return "", "end of input"
		}
		line = strings.TrimSpace(line)
		if line == "" {
			return "", "empty answer"
		}
		return line, ""
	case <-timer.C:
		return "", "the approval request expired"
	}
}

func textProviderApprove(d any) string {
	o := d.(providerApproveOutput)
	if o.ShowPrompt {
		if o.NextApproveCmd != "" {
			return fmt.Sprintf("%s\nprompt_token: %s\nnext: %s", o.Rendered, o.PromptToken, o.NextApproveCmd)
		}
		return o.Rendered
	}
	if o.Denied != "" {
		return "denied " + o.Denied
	}
	if o.Approved != nil {
		return fmt.Sprintf("approved %s -> lease=%s fence=%d slot=%s expires=%s", o.Approved.RequestID, o.Approved.LeaseID, o.Approved.Fence, o.Approved.Slot, o.Approved.ExpiresAt)
	}
	return "approved"
}

type providerSimpleOpResult struct {
	Op      string `json:"op"`
	Target  string `json:"target,omitempty"`
	Changed bool   `json:"changed"`
}

func textProviderSimpleOp(d any) string {
	r := d.(providerSimpleOpResult)
	if r.Target != "" {
		return fmt.Sprintf("%s %s ok", r.Op, r.Target)
	}
	return r.Op + " ok"
}

func runProviderDeny(env *registry.Env, in registry.Input) (registry.Result, error) {
	reqID := in.Arg("request-id")
	stateDir, err := StateDir(env.Legacy, env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := provider.CallHostControl(ctx, provider.HostControlSocket(stateDir), provider.HostControlReq{
		Op:        "deny",
		RequestID: reqID,
		Approver:  resolveApprover(env, in.Str("approver")),
	}); err != nil {
		return registry.Result{}, err
	}
	return ok(providerSimpleOpResult{Op: "deny", Target: reqID, Changed: true})
}

func runProviderPreempt(env *registry.Env, in registry.Input) (registry.Result, error) {
	slotID := in.Arg("slot")
	stateDir, err := StateDir(env.Legacy, env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := provider.CallHostControl(ctx, provider.HostControlSocket(stateDir), provider.HostControlReq{
		Op:       "preempt",
		Slot:     slotID,
		Approver: resolveApprover(env, in.Str("approver")),
		Reason:   in.Str("reason"),
	})
	if err != nil {
		return registry.Result{}, err
	}
	var pr provider.PreemptResult
	if err := json.Unmarshal(resp.Data, &pr); err != nil {
		return registry.Result{}, envelope.New(envelope.CodeInternal, "decode preempt response: %v", err)
	}
	return ok(pr)
}

func textProviderPreempt(d any) string {
	pr := d.(provider.PreemptResult)
	if !pr.Preempted {
		return fmt.Sprintf("slot %s had no active remote lease", pr.Slot)
	}
	return fmt.Sprintf("preempted slot %s lease=%s fence=%d cleanup_pending=%v", pr.Slot, pr.LeaseID, pr.Fence, pr.CleanupPending)
}

func runProviderDrain(env *registry.Env, in registry.Input) (registry.Result, error) {
	stateDir, err := StateDir(env.Legacy, env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	grace := in.Duration("grace")
	ctx, cancel := context.WithTimeout(context.Background(), grace+15*time.Second)
	defer cancel()
	resp, err := provider.CallHostControl(ctx, provider.HostControlSocket(stateDir), provider.HostControlReq{
		Op:       "drain",
		GraceSec: int(grace / time.Second),
		Approver: resolveApprover(env, in.Str("approver")),
	})
	if err != nil {
		return registry.Result{}, err
	}
	var dr provider.DrainResult
	if err := json.Unmarshal(resp.Data, &dr); err != nil {
		return registry.Result{}, envelope.New(envelope.CodeInternal, "decode drain response: %v", err)
	}
	return ok(dr)
}

func textProviderDrain(d any) string {
	dr := d.(provider.DrainResult)
	return fmt.Sprintf("provider draining=%v preempted=%d", dr.Draining, len(dr.PreemptedSlots))
}

func runProviderUndrain(env *registry.Env, in registry.Input) (registry.Result, error) {
	stateDir, err := StateDir(env.Legacy, env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := provider.CallHostControl(ctx, provider.HostControlSocket(stateDir), provider.HostControlReq{
		Op:       "undrain",
		Approver: resolveApprover(env, in.Str("approver")),
	}); err != nil {
		return registry.Result{}, err
	}
	return ok(providerSimpleOpResult{Op: "undrain", Changed: true})
}

func runProviderUnpark(env *registry.Env, in registry.Input) (registry.Result, error) {
	slotID := in.Arg("slot")
	stateDir, err := StateDir(env.Legacy, env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := provider.CallHostControl(ctx, provider.HostControlSocket(stateDir), provider.HostControlReq{
		Op:   "clear_cleanup_pending",
		Slot: slotID,
	}); err != nil {
		return registry.Result{}, err
	}
	return ok(providerSimpleOpResult{Op: "unpark", Target: slotID, Changed: true})
}

// --- auth handlers ---

type authStatusResult struct {
	Initialized     bool   `json:"initialized"`
	Principal       string `json:"principal,omitempty"`
	PubKey          string `json:"pub_key,omitempty"`
	Fingerprint     string `json:"fingerprint,omitempty"`
	LoggedIn        bool   `json:"logged_in"`
	BrokerURL       string `json:"broker_url,omitempty"`
	SessionExpires  string `json:"session_expires_at,omitempty"`
	IdentityPath    string `json:"identity_path"`
	SessionPath     string `json:"session_path"`
	CreatedIdentity bool   `json:"created_identity,omitempty"`
	DryRun          bool   `json:"dry_run,omitempty"`
}

func runAuthStatus(env *registry.Env, _ registry.Input) (registry.Result, error) {
	stateDir, err := StateDir(env.Legacy, env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	out := authStatusResult{
		IdentityPath: authIdentityPath(stateDir),
		SessionPath:  authSessionPath(stateDir),
	}
	id, _, _, okID, err := loadCallerIdentity(stateDir)
	if err != nil {
		return registry.Result{}, err
	}
	if okID {
		out.Initialized = true
		out.Principal = id.Principal
		out.PubKey = id.PubKey
		out.Fingerprint = id.Fingerprint
	}
	sess, okSess, err := loadCallerSession(stateDir)
	if err != nil {
		return registry.Result{}, err
	}
	if okSess {
		out.LoggedIn = true
		out.BrokerURL = sess.BrokerURL
		out.SessionExpires = sess.ExpiresAt
	}
	return ok(out)
}

func textAuthStatus(d any) string {
	s := d.(authStatusResult)
	if !s.Initialized {
		return "auth: not initialized (run `device-slot auth login --principal <name>`)"
	}
	if s.LoggedIn {
		return fmt.Sprintf("auth: principal=%s fp=%s broker=%s expires=%s", s.Principal, s.Fingerprint, s.BrokerURL, s.SessionExpires)
	}
	return fmt.Sprintf("auth: principal=%s fp=%s pub=%s (no broker session)", s.Principal, s.Fingerprint, s.PubKey)
}

func runAuthLogin(env *registry.Env, in registry.Input) (registry.Result, error) {
	stateDir, err := StateDir(env.Legacy, env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	principal := in.Str("principal")
	if principal == "" {
		if existing, _, _, okID, lerr := loadCallerIdentity(stateDir); lerr == nil && okID {
			principal = existing.Principal
		} else {
			principal = resolveApprover(env, "")
		}
	}
	brokerURL := resolveBrokerURL(env, in.Str("broker"))
	if in.Bool("dry-run") {
		return ok(authStatusResult{
			Principal:    principal,
			BrokerURL:    brokerURL,
			IdentityPath: authIdentityPath(stateDir),
			SessionPath:  authSessionPath(stateDir),
			DryRun:       true,
		})
	}
	id, _, priv, created, err := ensureCallerIdentity(stateDir, principal, env.Now())
	if err != nil {
		return registry.Result{}, err
	}
	out := authStatusResult{
		Initialized:     true,
		Principal:       id.Principal,
		PubKey:          id.PubKey,
		Fingerprint:     id.Fingerprint,
		IdentityPath:    authIdentityPath(stateDir),
		SessionPath:     authSessionPath(stateDir),
		CreatedIdentity: created,
	}
	if brokerURL != "" {
		ttlSec := int(in.Duration("ttl") / time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		sess, err := provider.BrokerLogin(ctx, brokerURL, id.Principal, priv, ttlSec, nil, env.Now())
		if err != nil {
			return registry.Result{}, err
		}
		sf := callerSessionFile{
			BrokerURL: brokerURL,
			Principal: sess.Principal,
			Token:     sess.Token,
			ExpiresAt: sess.ExpiresAt,
		}
		if err := writeJSONFile0600(authSessionPath(stateDir), sf); err != nil {
			return registry.Result{}, err
		}
		out.LoggedIn = true
		out.BrokerURL = brokerURL
		out.SessionExpires = sess.ExpiresAt
	}
	return ok(out)
}

func textAuthLogin(d any) string {
	s := d.(authStatusResult)
	if s.DryRun {
		return fmt.Sprintf("dry-run auth login principal=%s broker=%s", s.Principal, s.BrokerURL)
	}
	if s.LoggedIn {
		return fmt.Sprintf("logged in principal=%s fp=%s broker=%s expires=%s", s.Principal, s.Fingerprint, s.BrokerURL, s.SessionExpires)
	}
	return fmt.Sprintf("identity ready principal=%s fp=%s pub=%s", s.Principal, s.Fingerprint, s.PubKey)
}

type authLogoutResult struct {
	LoggedOut bool   `json:"logged_out"`
	BrokerURL string `json:"broker_url,omitempty"`
	DryRun    bool   `json:"dry_run"`
}

func runAuthLogout(env *registry.Env, in registry.Input) (registry.Result, error) {
	stateDir, err := StateDir(env.Legacy, env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	sess, okSess, err := loadCallerSession(stateDir)
	if err != nil {
		return registry.Result{}, err
	}
	explicitBroker := in.Str("broker")
	if okSess && explicitBroker != "" && sess.BrokerURL != "" {
		wantBase, err1 := relayproto.NormalizeWSURL(explicitBroker)
		haveBase, err2 := relayproto.NormalizeWSURL(sess.BrokerURL)
		if err1 != nil {
			return registry.Result{}, err1
		}
		if err2 != nil || wantBase != haveBase {
			return registry.Result{}, envelope.New(
				envelope.CodeInvalidInput,
				"--broker %q does not match stored session broker %q; omit --broker or pass the matching broker URL",
				explicitBroker, sess.BrokerURL,
			)
		}
	}
	brokerURL := explicitBroker
	if brokerURL == "" {
		brokerURL = sess.BrokerURL
	}
	if in.Bool("dry-run") {
		return ok(authLogoutResult{LoggedOut: okSess, BrokerURL: brokerURL, DryRun: true})
	}
	if okSess && brokerURL != "" && sess.Token != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		lerr := provider.BrokerLogout(ctx, brokerURL, sess.Token, nil)
		cancel()
		if lerr != nil {
			// Keep session.json intact so the caller can retry server-side revocation (S3-05).
			return registry.Result{}, lerr
		}
	}
	if okSess {
		if rerr := os.Remove(authSessionPath(stateDir)); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return registry.Result{}, envelope.New(envelope.CodeInternal, "remove auth session %s: %v", authSessionPath(stateDir), rerr)
		}
	}
	return ok(authLogoutResult{LoggedOut: okSess, BrokerURL: brokerURL})
}

func textAuthLogout(d any) string {
	r := d.(authLogoutResult)
	if r.DryRun {
		return fmt.Sprintf("dry-run auth logout (has_session=%v)", r.LoggedOut)
	}
	if r.LoggedOut {
		return "logged out broker session"
	}
	return "no active broker session"
}

// --- Remote exec (--device-code & authenticated relay) ---

// DeviceCodeNotice is printed to stderr BEFORE polling begins so callers/agents
// always observe the request ID and 80-bit out-of-band verification code first
// (DONE WHEN (d), spec §2.1).
type DeviceCodeNotice struct {
	Event      string `json:"event"`
	RequestID  string `json:"request_id"`
	Code       string `json:"code"`
	Host       string `json:"host"`
	Slot       string `json:"slot"`
	Executor   string `json:"executor"`
	Profile    string `json:"profile"`
	ExpiresAt  string `json:"expires_at"`
	ApproveCmd string `json:"approve_cmd"`
	// ApproveURL is the device-slot://approve link for the host owner. It is
	// built only after the signed offer verified against the pinned host key,
	// and carries identifiers and the SAS only (spec §3).
	ApproveURL string `json:"approve_url,omitempty"`
	// ApproveWebURL is the clickable https link to the broker's approval
	// page: <broker>/open#v=1&host=...&req=...&code=.... The code stays in the
	// fragment, which never reaches the broker. It is empty when the broker
	// URL is not share-safe (userinfo, a query, or plain http off loopback).
	ApproveWebURL string `json:"approve_web_url,omitempty"`
}

func runExecRemote(env *registry.Env, in registry.Input, sel slotSelectors, tail []string, enrolledPkgs []string, chromeDevTools bool) (registry.Result, error) {
	deviceCode := in.Bool("device-code")
	brokerURL := resolveBrokerURL(env, in.Str("broker"))
	hostID := in.Str("host")
	executor := in.Str("executor")
	hostPubRaw := in.Str("host-pub")
	muxMode := tunnel.MuxMode(in.Str("mux"))
	replaceLease := in.Str("replace-lease")
	replaceFence := in.Uint64("replace-fence")
	dryRun := in.Bool("dry-run")

	// Enforce remote BOUNDARIES BEFORE any network or disk I/O:
	// 1. Remote iOS is unsupported (exit 5).
	if sel.platform == slot.PlatformIOS || sel.kind == string(slot.KindSimulator) || sel.deviceSet != "" {
		return registry.Result{}, envelope.New(
			envelope.CodeCapabilityUnsupported,
			"remote iOS leasing is not supported; use local iOS slots only",
		).WithNextAction(env.Program + " exec --help")
	}
	// 2. Remote emulator slots are left out (exit 5).
	if sel.kind == string(slot.KindEmulator) || strings.HasPrefix(sel.serial, "emulator-") {
		return registry.Result{}, envelope.New(
			envelope.CodeCapabilityUnsupported,
			"remote emulator slots are not supported; select a physical Android slot",
		).WithNextAction(env.Program + " exec --help")
	}
	reqTransport := parseRemoteTransportMode(sel.transport)
	discBound := in.Duration("direct-discovery-timeout")
	if discBound <= 0 {
		discBound = tunnel.DefaultDirectDiscoveryBound
	}
	tsnetControlURL := resolveTsnetControlURL(env, in.Str("tsnet-control-url"))
	tsnetAuthKey := resolveTsnetAuthKey(env)
	tsnetStateDir := strings.TrimSpace(in.Str("tsnet-state-dir"))
	tsnetEphemeral := in.Bool("tsnet-ephemeral")
	transportReportPath := strings.TrimSpace(in.Str("transport-report"))
	// 3. Spec §2.1 / Goal 05 S6: diskless --device-code callers do not yet have
	//    a post-approval single-use ephemeral tailnet key issuer, so they stay
	//    confined to the Goal 04 wss relay (p2p fails closed; auto uses relay).
	if deviceCode && reqTransport == tunnel.TransportP2P {
		return registry.Result{}, envelope.New(
			envelope.CodeCapabilityUnsupported,
			"diskless --device-code callers are confined to the wss relay until single-use post-approval tailnet enrollment is provisioned; use --transport auto or --transport relay",
		).WithDetails(map[string]any{
			"requested": string(reqTransport),
			"reason":    "diskless_caller_confined_to_relay",
		}).WithNextAction(env.Program + " exec --help")
	}
	// 4. DONE WHEN (d): off a TTY without --wait (or --wait 0s), --device-code
	//    MUST exit 2 (CodeUsageError) BEFORE any network or disk I/O!
	waitDur := in.Duration("wait")
	if deviceCode && !dryRun {
		if (!env.TTY || env.NoInput) && (!in.Given("wait") || waitDur <= 0) {
			return registry.Result{}, registry.UsageFor(
				env.Program,
				[]string{"exec"},
				"--device-code off a TTY requires an explicit positive --wait <duration> (e.g. --wait 2m)",
			)
		}
		if waitDur <= 0 {
			waitDur = provider.DefaultApprovalTTL
		}
	}

	if brokerURL == "" {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"exec"}, "remote exec requires --broker <url> (or DEVICE_SLOT_BROKER)")
	}
	if hostID == "" {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"exec"}, "remote exec requires --host <host-id>")
	}
	if sel.serial == "" {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"exec"}, "remote exec requires --slot <serial> (or --serial <serial>)")
	}
	if executor == "" {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"exec"}, "remote exec requires --executor <name>")
	}
	if (replaceLease == "") != (replaceFence == 0) {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"exec"}, "--replace-lease and --replace-fence must be supplied together")
	}
	if !deviceCode && (replaceLease != "" || replaceFence != 0) {
		return registry.Result{}, registry.UsageFor(
			env.Program,
			[]string{"exec"},
			"--replace-lease and --replace-fence on exec are only supported with --device-code (host-owner-approved replacement); use '%s lease --takeover' for enrolled same-principal takeover",
			env.Program,
		)
	}
	hostPub, err := resolveHostPub(env, hostPubRaw)
	if err != nil {
		return registry.Result{}, err
	}
	if len(hostPub) == 0 {
		return registry.Result{}, registry.UsageFor(
			env.Program,
			[]string{"exec"},
			"remote exec requires --host-pub <base64-ed25519-pub> (or DEVICE_SLOT_HOST_PUB) to pin the host identity",
		)
	}

	resolvedPath, err := execrun.ResolveExecutable(tail[0], env.Cwd, env.Getenv("PATH"))
	if err != nil {
		return registry.Result{}, err
	}

	ttl := in.Duration("ttl")
	if ttl <= 0 {
		ttl = slot.DefaultTTL
	}
	ttlSec := int(ttl / time.Second)
	profile := adbproto.Profile(in.Str("profile"))
	if profile == "" {
		profile = adbproto.ProfileFull
	}

	if dryRun {
		return registry.Result{
			Data: ExecPreview{
				LeaseResult: slot.LeaseResult{
					Serial:    sel.serial,
					Slot:      sel.serial,
					Platform:  string(slot.PlatformAndroid),
					Kind:      string(slot.KindPhysical),
					Transport: string(reqTransport),
					Profile:   string(profile),
					TTLSec:    ttlSec,
					DryRun:    true,
				},
				Command:          tail,
				Scoped:           true,
				EnrolledPackages: enrolledPkgs,
				ChromeDevTools:   chromeDevTools,
			},
			Transport: &envelope.TransportMeta{
				Requested: string(reqTransport),
			},
		}, nil
	}

	// Pre-flight validate --transport-report file destination before acquiring
	// a remote lease so an existing directory fails fast with exit 2 instead of
	// silently dropping the report at exit (Goal 05 S3).
	if transportReportPath != "" && transportReportPath != "-" {
		dst := transportReportPath
		if !filepath.IsAbs(dst) && env != nil && env.Cwd != "" {
			dst = filepath.Join(env.Cwd, dst)
		}
		if fi, serr := os.Stat(dst); serr == nil && fi.IsDir() {
			return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "--transport-report %q is an existing directory; pass a file path or '-'", transportReportPath)
		}
	}

	var (
		tk         *tunnel.Ticket
		remoteSess *tunnel.RemoteSession
		releaseFn  func()
		callerNode *tsnetdirect.CallerNode
	)
	defer func() {
		if callerNode != nil {
			_ = callerNode.Close()
		}
	}()

	startCallerDirect := func(hostname, defaultStateDir string, diskless bool) (tunnel.DirectDialer, bool, error) {
		if reqTransport != tunnel.TransportAuto && reqTransport != tunnel.TransportP2P {
			return nil, false, nil
		}
		if diskless {
			// Spec §2.1 / Goal 05 S6: diskless --device-code callers stay
			// confined to the Goal 04 wss relay rather than joining a tailnet
			// with an ambient reusable auth key.
			return nil, false, nil
		}
		if tsnetControlURL == "" && tsnetAuthKey == "" && tsnetStateDir == "" {
			return nil, false, nil
		}
		nodeStateDir := tsnetStateDir
		if !tsnetEphemeral && nodeStateDir == "" {
			nodeStateDir = defaultStateDir
		}
		sCtx, sCancel := context.WithTimeout(context.Background(), 20*time.Second)
		cn, cerr := tsnetdirect.StartCallerNode(sCtx, tsnetdirect.NodeConfig{
			Hostname:   hostname,
			ControlURL: tsnetControlURL,
			AuthKey:    tsnetAuthKey,
			StateDir:   nodeStateDir,
			Ephemeral:  tsnetEphemeral,
			Diskless:   tsnetEphemeral,
			Now:        env.Now,
		})
		sCancel()
		if cerr != nil {
			if reqTransport == tunnel.TransportP2P {
				return nil, false, cerr
			}
			return nil, false, nil
		}
		callerNode = cn
		return cn, false, nil
	}

	buildFailureTransportMeta := func(err error) *envelope.TransportMeta {
		tm := &envelope.TransportMeta{Requested: string(reqTransport)}
		ae := envelope.As(err)
		if det, ok := ae.Details.(map[string]any); ok {
			if r, ok := det["reason"].(string); ok {
				tm.FallbackReason = r
			}
			if obsPath, ok := det["observed_path"].(string); ok && obsPath != "" {
				cur, _ := det["cur_addr"].(string)
				pr, _ := det["peer_relay"].(string)
				hd, _ := det["home_derp"].(string)
				tm.RejectedDirectUnderlay = &envelope.UnderlayEvidenceMeta{
					Path:      obsPath,
					Direct:    obsPath == string(tunnel.PathDirect),
					CurAddr:   cur,
					PeerRelay: pr,
					HomeDERP:  hd,
				}
			}
		}
		return tm
	}

	if deviceCode {
		// Diskless device-code flow: ZERO writes to caller HOME or DEVICE_SLOT_STATE_DIR!
		startCtx, startCancel := context.WithTimeout(context.Background(), 15*time.Second)
		ch, serr := provider.StartDeviceCode(startCtx, provider.DeviceCodeRequest{
			BrokerURL:        brokerURL,
			TargetHost:       hostID,
			ExpectedHostPub:  hostPub,
			Slot:             sel.serial,
			Executor:         executor,
			Profile:          profile,
			EnrolledPackages: enrolledPkgs,
			ChromeDevTools:   chromeDevTools,
			TTLSec:           ttlSec,
			OneShotExec:      true,
			ReplaceLeaseID:   replaceLease,
			ReplaceFence:     replaceFence,
			MuxMode:          muxMode,
			Transport:        reqTransport,
			AdvisoryCommand:  strings.Join(tail, " "),
			Now:              env.Now,
			PollInterval:     100 * time.Millisecond,
		})
		startCancel()
		if serr != nil {
			return registry.Result{}, serr
		}
		defer func() { _ = ch.Close() }()

		// DONE WHEN (d): Print approval info (request_id + 80-bit SAS code) to
		// stderr BEFORE starting the polling loop! Always lead with --show-prompt
		// so operators inspect every mandatory decision field before committing (S3-01).
		notice := DeviceCodeNotice{
			Event:      "approval_required",
			RequestID:  ch.RequestID,
			Code:       ch.Code,
			Host:       hostID,
			Slot:       sel.serial,
			Executor:   executor,
			Profile:    string(profile),
			ExpiresAt:  ch.ExpiresAt,
			ApproveCmd: fmt.Sprintf("%s provider approve %s --show-prompt", env.Program, ch.RequestID),
		}
		approvalLink := provider.ApprovalLink{HostID: ch.HostID, RequestID: ch.RequestID, Code: ch.Code}
		if link, lerr := provider.BuildApprovalURL(approvalLink); lerr == nil {
			notice.ApproveURL = link
		}
		if web, werr := provider.BuildApprovalWebURL(brokerURL, approvalLink); werr == nil {
			notice.ApproveWebURL = web
		}
		if env.Format == envelope.FormatJSON {
			// SetEscapeHTML(false) keeps the link's '&' literal, so an agent can
			// post the line's approve_url as is.
			var line bytes.Buffer
			enc := json.NewEncoder(&line)
			enc.SetEscapeHTML(false)
			_ = enc.Encode(notice)
			_, _ = env.Streams.Err.Write(line.Bytes())
		} else {
			_, _ = fmt.Fprintf(env.Streams.Err,
				"approval required: request=%s code=%s host=%s slot=%s executor=%s expires=%s\ninspect prompt on host first: %s\nor approve in one step at the host's terminal: %s provider approve %s\n",
				notice.RequestID, notice.Code, notice.Host, notice.Slot, notice.Executor, notice.ExpiresAt, notice.ApproveCmd, env.Program, notice.RequestID,
			)
			if notice.ApproveWebURL != "" {
				_, _ = fmt.Fprintf(env.Streams.Err, "clickable approval link for the host owner: %s\n", notice.ApproveWebURL)
			}
			if notice.ApproveURL != "" {
				_, _ = fmt.Fprintf(env.Streams.Err, "approval link for the host owner: %s\n", notice.ApproveURL)
			}
		}

		waitCtx, waitCancel := context.WithTimeout(context.Background(), waitDur)
		tk, err = ch.Wait(waitCtx)
		waitCancel()
		if err != nil {
			return registry.Result{}, err
		}

		directDialer, allowDisklessDirect, derr := startCallerDirect("ds-caller-"+tk.LeaseID, "", true)
		if derr != nil {
			rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _ = ch.Release(rctx, tk)
			rcancel()
			return registry.Result{}, derr
		}

		connTimeout := max(15*time.Second, discBound+15*time.Second)
		connCtx, connCancel := context.WithTimeout(context.Background(), connTimeout)
		var connectRep *tunnel.TransportReport
		remoteSess, connectRep, err = ch.ConnectAutoTunnel(connCtx, tk, tunnel.AutoTransportConfig{
			Mode:                reqTransport,
			Direct:              directDialer,
			Relay:               tunnel.MuxConfig{Mode: muxMode, Now: env.Now},
			DiscoveryBound:      discBound,
			AllowDisklessDirect: allowDisklessDirect,
			Now:                 env.Now,
		})
		connCancel()
		if err != nil {
			rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _ = ch.Release(rctx, tk)
			rcancel()
			var failMeta *envelope.TransportMeta
			if connectRep != nil {
				failMeta = connectRep.ToEnvelopeMeta()
			} else {
				failMeta = buildFailureTransportMeta(err)
			}
			if rerr := emitTransportReport(env, transportReportPath, failMeta); rerr != nil {
				emitTransportReportError(env, transportReportPath, rerr)
			}
			return registry.Result{Transport: failMeta}, err
		}
		releaseFn = func() {
			_ = remoteSess.Close()
			rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _ = ch.Release(rctx, tk)
			rcancel()
		}
	} else {
		// Enrolled principal remote flow (relay, auto, or p2p).
		stateDir, serr := StateDir(env.Legacy, env.Getenv, env.Home)
		if serr != nil {
			return registry.Result{}, serr
		}
		id, _, priv, okID, lerr := loadCallerIdentity(stateDir)
		if lerr != nil {
			return registry.Result{}, lerr
		}
		if !okID {
			return registry.Result{}, envelope.New(
				envelope.CodeTicketInvalid,
				"no enrolled caller identity found in %s; run `%s auth login --principal <name>` or use --device-code",
				authIdentityPath(stateDir), env.Program,
			)
		}
		tok, terr := loadActiveSessionToken(stateDir, brokerURL, id.Principal, env.Now())
		if terr != nil {
			return registry.Result{}, terr
		}
		dialCtx, dialCancel := context.WithTimeout(context.Background(), 15*time.Second)
		rc, derr := provider.DialRemoteClient(dialCtx, provider.RemoteClientConfig{
			BrokerURL:       brokerURL,
			Principal:       id.Principal,
			PrivKey:         priv,
			Token:           tok,
			ExpectedHostPub: hostPub,
			Now:             env.Now,
		})
		dialCancel()
		if derr != nil {
			return registry.Result{}, derr
		}
		defer func() { _ = rc.Close() }()

		acqCtx, acqCancel := context.WithTimeout(context.Background(), 15*time.Second)
		req := provider.SignedControlRequest{
			Slot:             sel.serial,
			Executor:         executor,
			Profile:          profile,
			EnrolledPackages: enrolledPkgs,
			ChromeDevTools:   chromeDevTools,
			TTLSec:           ttlSec,
			OneShotExec:      true,
			MuxMode:          muxMode,
			Transport:        reqTransport,
		}
		grant, err := rc.Acquire(acqCtx, hostID, req)
		acqCancel()
		if err != nil {
			return registry.Result{}, err
		}
		tk = grant.Ticket

		directDialer, _, cerr := startCallerDirect("ds-caller-"+id.Principal, filepath.Join(stateDir, "tsnet"), false)
		if cerr != nil {
			rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _ = rc.Release(rctx, hostID, tk.Slot, tk.LeaseID, tk.Fence)
			rcancel()
			return registry.Result{}, cerr
		}

		connTimeout := max(15*time.Second, discBound+15*time.Second)
		connCtx, connCancel := context.WithTimeout(context.Background(), connTimeout)
		var connectRep *tunnel.TransportReport
		remoteSess, connectRep, err = rc.ConnectAutoTunnel(connCtx, tk, tunnel.AutoTransportConfig{
			Mode:           reqTransport,
			Direct:         directDialer,
			Relay:          tunnel.MuxConfig{Mode: muxMode, Now: env.Now},
			DiscoveryBound: discBound,
			Now:            env.Now,
		})
		connCancel()
		if err != nil {
			rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _ = rc.Release(rctx, hostID, tk.Slot, tk.LeaseID, tk.Fence)
			rcancel()
			var failMeta *envelope.TransportMeta
			if connectRep != nil {
				failMeta = connectRep.ToEnvelopeMeta()
			} else {
				failMeta = buildFailureTransportMeta(err)
			}
			if rerr := emitTransportReport(env, transportReportPath, failMeta); rerr != nil {
				emitTransportReportError(env, transportReportPath, rerr)
			}
			return registry.Result{Transport: failMeta}, err
		}
		releaseFn = func() {
			_ = remoteSess.Close()
			rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _ = rc.Release(rctx, hostID, tk.Slot, tk.LeaseID, tk.Fence)
			rcancel()
		}
	}
	released := false
	releaseOnce := func() {
		if released {
			return
		}
		released = true
		releaseFn()
	}
	defer releaseOnce()

	// Create ephemeral per-lease socket directory (0500 once adapter starts)
	// in /tmp so device-code mode NEVER writes into HOME or DEVICE_SLOT_STATE_DIR
	// and never writes any ticket file to disk!
	sockRoot, err := os.MkdirTemp("/tmp", "ds-rem-*")
	if err != nil {
		return registry.Result{}, envelope.New(envelope.CodeInternal, "create ephemeral adapter socket root: %v", err)
	}
	defer func() { _ = os.RemoveAll(sockRoot) }()

	adapterSrv, err := adbadapter.Start(adbadapter.Config{
		Session:  remoteSess,
		Policy:   tk.Capabilities.ToPolicy(),
		StateDir: sockRoot,
	})
	if err != nil {
		return registry.Result{}, err
	}
	defer func() { _ = adapterSrv.Close() }()

	inject := map[string]string{
		"ANDROID_SERIAL":    tk.Serial,
		"ADB_SLOT_LEASE":    tk.LeaseID,
		"DEVICE_SLOT_LEASE": tk.LeaseID,
		"ADB_SERVER_SOCKET": "localfilesystem:" + adapterSrv.SocketPath(),
	}
	strip := make([]string, 0, len(allLeaseEnvKeys)+len(sensitiveExecEnvKeys))
	for _, k := range allLeaseEnvKeys {
		if _, keep := inject[k]; !keep {
			strip = append(strip, k)
		}
	}
	strip = append(strip, sensitiveExecEnvKeys...)

	reportEmitted := false
	emitFinalReport := func() {
		if reportEmitted || transportReportPath == "" || remoteSess == nil {
			return
		}
		reportEmitted = true
		sCtx, sCancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		remoteSess.SampleTransportNow(sCtx)
		sCancel()
		if rerr := emitTransportReport(env, transportReportPath, remoteSess.TransportReport().ToEnvelopeMeta()); rerr != nil {
			emitTransportReportError(env, transportReportPath, rerr)
		}
	}
	defer emitFinalReport()

	cleanup := func() error {
		emitFinalReport()
		_ = adapterSrv.Close()
		releaseOnce()
		_ = os.RemoveAll(sockRoot)
		return nil
	}

	exitCode, runErr := execrun.Run(resolvedPath, execrun.Request{
		Command:   tail,
		BaseEnv:   env.Environ(),
		PathEnv:   env.Getenv("PATH"),
		Cwd:       env.Cwd,
		InjectEnv: inject,
		StripEnv:  strip,
		Streams:   env.Streams,
	}, cleanup)
	if runErr != nil {
		return registry.Result{}, runErr
	}
	return registry.Result{RawExit: &exitCode}, nil
}

func emitTransportReport(env *registry.Env, reportPath string, meta *envelope.TransportMeta) error {
	if reportPath == "" || meta == nil {
		return nil
	}
	if reportPath == "-" {
		raw, err := json.Marshal(map[string]any{
			"event":     "transport_report",
			"transport": meta,
		})
		if err != nil {
			return err
		}
		if env != nil && env.Streams.Err != nil {
			_, err = fmt.Fprintln(env.Streams.Err, string(raw))
		}
		return err
	}
	dst := reportPath
	if !filepath.IsAbs(dst) && env != nil && env.Cwd != "" {
		dst = filepath.Join(env.Cwd, dst)
	}
	return writeJSONFile0600(dst, meta)
}

func emitTransportReportError(env *registry.Env, reportPath string, err error) {
	if env == nil || env.Streams.Err == nil || err == nil {
		return
	}
	raw, merr := json.Marshal(map[string]any{
		"event": "transport_report_error",
		"path":  reportPath,
		"error": err.Error(),
	})
	if merr != nil {
		_, _ = fmt.Fprintf(env.Streams.Err, "transport_report_error: %s: %v\n", reportPath, err)
		return
	}
	_, _ = fmt.Fprintln(env.Streams.Err, string(raw))
}

// --- Remote ls / lease / renew / release helpers ---

func projectRemoteMap(m map[string]any, fields []string) map[string]any {
	if len(fields) == 0 {
		return m
	}
	out := make(map[string]any, len(fields))
	for _, f := range fields {
		if v, ok := m[f]; ok {
			out[f] = v
		}
	}
	return out
}

func runLSRemote(env *registry.Env, brokerURL string, platform slot.Platform, deviceSet string, fields []string, limit int) (registry.Result, error) {
	if platform == slot.PlatformIOS || deviceSet != "" {
		return registry.Result{}, envelope.New(
			envelope.CodeCapabilityUnsupported,
			"remote iOS slots are not supported; omit --broker to list local iOS slots",
		).WithNextAction(env.Program + " ls --help")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stRaw, err := provider.BrokerStatus(ctx, brokerURL, nil)
	if err != nil {
		return registry.Result{}, err
	}
	rawBytes, err := json.Marshal(stRaw)
	if err != nil {
		return registry.Result{}, envelope.New(envelope.CodeInternal, "marshal broker status: %v", err)
	}
	var wire struct {
		OK   bool          `json:"ok"`
		Data broker.Status `json:"data"`
	}
	if err := json.Unmarshal(rawBytes, &wire); err != nil {
		return registry.Result{}, envelope.New(envelope.CodeInternal, "parse broker status: %v", err)
	}

	type remoteEntry struct {
		hostID  string
		hostPub string
		item    slot.SlotItem
	}
	var entries []remoteEntry
	for _, h := range wire.Data.Hosts {
		for _, as := range h.Slots {
			hid := as.HostID
			if hid == "" {
				hid = h.HostID
			}
			plat := slot.Platform(as.Platform)
			if plat == "" {
				plat = slot.PlatformAndroid
			}
			if platform != "" && plat != platform {
				continue
			}
			id := as.ID
			if id == "" {
				id = as.Serial
			}
			caps := make([]slot.Cap, 0, len(as.Capabilities))
			for _, c := range as.Capabilities {
				caps = append(caps, slot.Cap(c))
			}
			devState := "device"
			if as.State == string(slot.StateAbsent) && as.Absent != "" {
				devState = as.Absent
			}
			kind := as.Kind
			if kind == "" {
				kind = string(slot.KindPhysical)
			}
			role := as.Role
			if role == "" {
				role = string(slot.RolePhysical)
			}
			entries = append(entries, remoteEntry{
				hostID:  hid,
				hostPub: h.HostPub,
				item: slot.SlotItem{
					ID:             id,
					Serial:         as.Serial,
					Platform:       plat,
					Role:           role,
					Kind:           kind,
					Label:          as.Label,
					Backend:        "relay:" + hid,
					Capabilities:   caps,
					ADBState:       devState,
					DeviceState:    devState,
					State:          as.State,
					Absent:         slot.AbsentReason(as.Absent),
					Fence:          as.Fence,
					PersistedFence: as.Fence,
					Transport:      "relay",
				},
			})
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].hostID != entries[j].hostID {
			return entries[i].hostID < entries[j].hostID
		}
		return entries[i].item.Serial < entries[j].item.Serial
	})

	total := len(entries)
	truncated := false
	if limit > 0 && len(entries) > limit {
		entries = entries[:limit]
		truncated = true
	}

	rawItems := make([]slot.SlotItem, 0, len(entries))
	items := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		rawItems = append(rawItems, e.item)
		m := map[string]any{
			"id":              e.item.ID,
			"serial":          e.item.Serial,
			"platform":        string(e.item.Platform),
			"role":            e.item.Role,
			"kind":            e.item.Kind,
			"avd":             e.item.AVD,
			"label":           e.item.Label,
			"backend":         e.item.Backend,
			"capabilities":    e.item.Capabilities,
			"adb_state":       e.item.ADBState,
			"device_state":    e.item.DeviceState,
			"state":           e.item.State,
			"owner":           e.item.Owner,
			"pid":             e.item.PID,
			"lease_id":        e.item.LeaseID,
			"expires_at":      e.item.ExpiresAt,
			"fence":           e.item.Fence,
			"persisted_fence": e.item.PersistedFence,
			"transport":       e.item.Transport,
			"host_id":         e.hostID,
		}
		if e.hostPub != "" {
			m["host_pub"] = e.hostPub
		}
		if e.item.Absent != "" {
			m["absent"] = string(e.item.Absent)
		}
		items = append(items, projectRemoteMap(m, fields))
	}

	return ok(lsOutput{
		ListResult: slot.ListResult{
			Source:    "broker:" + brokerURL,
			Items:     items,
			RawItems:  rawItems,
			Total:     total,
			Truncated: truncated,
		},
		legacy: false,
	})
}

func runLeaseRemote(env *registry.Env, in registry.Input, sel slotSelectors) (registry.Result, error) {
	if sel.platform == slot.PlatformIOS || sel.kind == string(slot.KindSimulator) || sel.deviceSet != "" {
		return registry.Result{}, envelope.New(envelope.CodeCapabilityUnsupported, "remote iOS leasing is not supported")
	}
	if sel.kind == string(slot.KindEmulator) || strings.HasPrefix(sel.serial, "emulator-") {
		return registry.Result{}, envelope.New(envelope.CodeCapabilityUnsupported, "remote emulator slots are not supported")
	}
	if in.Bool("export-env") {
		return registry.Result{}, envelope.New(
			envelope.CodeCapabilityUnsupported,
			"remote lease --export-env is not supported because remote leases require a scoped tunnel socket; use '%s exec --broker ... -- <cmd...>'",
			env.Program,
		).WithNextAction(env.Program + " exec --help")
	}
	reqTransport := parseRemoteTransportMode(sel.transport)
	brokerURL := resolveBrokerURL(env, in.Str("broker"))
	hostID := in.Str("host")
	executor := in.Str("executor")
	hostPub, err := resolveHostPub(env, in.Str("host-pub"))
	if err != nil {
		return registry.Result{}, err
	}
	if brokerURL == "" || hostID == "" || sel.serial == "" || executor == "" {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"lease"}, "remote lease requires --broker, --host, --slot, and --executor")
	}
	if len(hostPub) == 0 {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"lease"}, "remote lease requires --host-pub <base64-ed25519-pub> (or DEVICE_SLOT_HOST_PUB)")
	}
	ttl := in.Duration("ttl")
	if ttl <= 0 {
		ttl = slot.DefaultTTL
	}
	ttlSec := int(ttl / time.Second)
	profile := adbproto.Profile(in.Str("profile"))
	if profile == "" {
		profile = adbproto.ProfileFull
	}
	stateDir, err := StateDir(env.Legacy, env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	id, _, priv, okID, err := loadCallerIdentity(stateDir)
	if err != nil {
		return registry.Result{}, err
	}
	if !okID {
		return registry.Result{}, envelope.New(envelope.CodeTicketInvalid, "remote long-lived lease requires an enrolled caller identity; run `%s auth login --principal <name>`", env.Program)
	}
	tok, err := loadActiveSessionToken(stateDir, brokerURL, id.Principal, env.Now())
	if err != nil {
		return registry.Result{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	rc, err := provider.DialRemoteClient(ctx, provider.RemoteClientConfig{
		BrokerURL:       brokerURL,
		Principal:       id.Principal,
		PrivKey:         priv,
		Token:           tok,
		ExpectedHostPub: hostPub,
		Now:             env.Now,
	})
	if err != nil {
		return registry.Result{}, err
	}
	defer func() { _ = rc.Close() }()

	req := provider.SignedControlRequest{
		Slot:           sel.serial,
		Executor:       executor,
		Profile:        profile,
		TTLSec:         ttlSec,
		ReplaceLeaseID: in.Str("replace-lease"),
		ReplaceFence:   in.Uint64("replace-fence"),
		MuxMode:        tunnel.MuxMode(in.Str("mux")),
		Transport:      reqTransport,
	}
	if in.Bool("dry-run") {
		prev, err := rc.Preview(ctx, hostID, req)
		if err != nil {
			return registry.Result{}, err
		}
		selectedTransport := string(prev.Transport)
		if selectedTransport == "" {
			selectedTransport = string(reqTransport)
		}
		return registry.Result{
			Data: leaseOutput{
				LeaseResult: slot.LeaseResult{
					Serial:    prev.Serial,
					Slot:      prev.Slot,
					Platform:  string(slot.PlatformAndroid),
					Kind:      string(slot.KindPhysical),
					Fence:     prev.NextFence,
					Owner:     prev.Principal,
					Principal: prev.Principal,
					Transport: selectedTransport,
					Profile:   string(prev.Profile),
					TTLSec:    prev.TTLSec,
					DryRun:    true,
					Changed:   false,
				},
				exportEnv: false,
				legacy:    env.Legacy,
			},
			// Selected remains unset until a data path is actually negotiated
			// and backed by underlay evidence (spec §2, Goal 05 S3).
			Transport: &envelope.TransportMeta{
				Requested: string(reqTransport),
			},
		}, nil
	}
	var grant *provider.LeaseGrantResponse
	if in.Bool("takeover") {
		grant, err = rc.Takeover(ctx, hostID, req)
	} else {
		grant, err = rc.Acquire(ctx, hostID, req)
	}
	if err != nil {
		return registry.Result{}, err
	}
	tk := grant.Ticket
	return registry.Result{
		Data: leaseOutput{
			LeaseResult: slot.LeaseResult{
				Serial:       tk.Serial,
				Slot:         tk.Slot,
				Platform:     string(slot.PlatformAndroid),
				Kind:         string(slot.KindPhysical),
				LeaseID:      tk.LeaseID,
				Fence:        tk.Fence,
				Owner:        tk.CallerLabel,
				Principal:    tk.Principal,
				Transport:    string(reqTransport),
				Profile:      string(tk.Capabilities.Profile),
				TTLSec:       ttlSec,
				ExpiresEpoch: tk.ExpiresAtUnix,
				ExpiresAt:    time.Unix(tk.ExpiresAtUnix, 0).UTC().Format(time.RFC3339),
				Changed:      true,
			},
			exportEnv: false,
			legacy:    env.Legacy,
		},
		// Selected remains unset until a data path is actually negotiated
		// and backed by underlay evidence (spec §2, Goal 05 S3).
		Transport: &envelope.TransportMeta{
			Requested: string(reqTransport),
		},
	}, nil
}

func runRenewRemote(env *registry.Env, in registry.Input, leaseID string, fence uint64) (registry.Result, error) {
	brokerURL := resolveBrokerURL(env, in.Str("broker"))
	hostID := in.Str("host")
	slotID := in.Arg("serial")
	hostPub, err := resolveHostPub(env, in.Str("host-pub"))
	if err != nil {
		return registry.Result{}, err
	}
	if brokerURL == "" || hostID == "" || slotID == "" || leaseID == "" || fence == 0 || len(hostPub) == 0 {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"renew"}, "remote renew requires <serial>, --broker, --host, --host-pub (or DEVICE_SLOT_HOST_PUB), --lease, and --fence")
	}
	ttlSec := int(in.Duration("ttl") / time.Second)
	if in.Bool("dry-run") {
		return ok(slot.RenewResult{Serial: slotID, LeaseID: leaseID, Fence: fence, TTLSec: ttlSec, DryRun: true})
	}
	stateDir, err := StateDir(env.Legacy, env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	id, _, priv, okID, err := loadCallerIdentity(stateDir)
	if err != nil {
		return registry.Result{}, err
	}
	if !okID {
		return registry.Result{}, envelope.New(envelope.CodeTicketInvalid, "remote renew requires an enrolled caller identity")
	}
	tok, err := loadActiveSessionToken(stateDir, brokerURL, id.Principal, env.Now())
	if err != nil {
		return registry.Result{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	rc, err := provider.DialRemoteClient(ctx, provider.RemoteClientConfig{
		BrokerURL:       brokerURL,
		Principal:       id.Principal,
		PrivKey:         priv,
		Token:           tok,
		ExpectedHostPub: hostPub,
		Now:             env.Now,
	})
	if err != nil {
		return registry.Result{}, err
	}
	defer func() { _ = rc.Close() }()

	ren, err := rc.Renew(ctx, hostID, slotID, leaseID, fence, ttlSec)
	if err != nil {
		return registry.Result{}, err
	}
	return ok(slot.RenewResult{
		Serial:    ren.Slot,
		LeaseID:   ren.LeaseID,
		Fence:     ren.Fence,
		Owner:     id.Principal,
		TTLSec:    ttlSec,
		ExpiresAt: time.Unix(ren.ExpiresAtUnix, 0).UTC().Format(time.RFC3339),
		Changed:   true,
	})
}

func runReleaseRemote(env *registry.Env, in registry.Input, leaseID string, fence uint64) (registry.Result, error) {
	brokerURL := resolveBrokerURL(env, in.Str("broker"))
	hostID := in.Str("host")
	slotID := in.Arg("serial")
	hostPub, err := resolveHostPub(env, in.Str("host-pub"))
	if err != nil {
		return registry.Result{}, err
	}
	if brokerURL == "" || hostID == "" || slotID == "" || leaseID == "" || fence == 0 || len(hostPub) == 0 {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"release"}, "remote release requires <serial>, --broker, --host, --host-pub (or DEVICE_SLOT_HOST_PUB), --lease, and --fence")
	}
	if in.Bool("dry-run") {
		s := slotID
		return ok(slot.ReleaseResult{Serial: &s, LeaseID: leaseID, Fence: fence, DryRun: true})
	}
	stateDir, err := StateDir(env.Legacy, env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	id, _, priv, okID, err := loadCallerIdentity(stateDir)
	if err != nil {
		return registry.Result{}, err
	}
	if !okID {
		return registry.Result{}, envelope.New(envelope.CodeTicketInvalid, "remote release requires an enrolled caller identity")
	}
	tok, err := loadActiveSessionToken(stateDir, brokerURL, id.Principal, env.Now())
	if err != nil {
		return registry.Result{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	rc, err := provider.DialRemoteClient(ctx, provider.RemoteClientConfig{
		BrokerURL:       brokerURL,
		Principal:       id.Principal,
		PrivKey:         priv,
		Token:           tok,
		ExpectedHostPub: hostPub,
		Now:             env.Now,
	})
	if err != nil {
		return registry.Result{}, err
	}
	defer func() { _ = rc.Close() }()

	rel, err := rc.Release(ctx, hostID, slotID, leaseID, fence)
	if err != nil {
		return registry.Result{}, err
	}
	s := rel.Slot
	return ok(slot.ReleaseResult{
		Serial:   &s,
		LeaseID:  rel.LeaseID,
		Fence:    rel.Fence,
		Released: rel.Released,
		Changed:  rel.Released,
	})
}

// --- Doctor read-only provider executor disclosure (shared_uid audience, R6/C1) ---

func appendProviderDoctorChecks(stateDir string, res *slot.DoctorResult) {
	_, _, execs, _, err := readProviderOfflineSummary(stateDir)
	if err != nil {
		res.Checks = append(res.Checks, slot.DoctorCheck{
			Name:   "provider_executors",
			Status: "fail",
			Detail: err.Error(),
		})
		res.Healthy = false
		return
	}
	for _, ex := range execs {
		status := "ok"
		detail := fmt.Sprintf("executor %q enrolled with trust=%s slots=%v audience=%q", ex.Name, ex.Trust, ex.Slots, ex.Audience)
		if ex.Trust == isolation.TrustSharedUID {
			status = "warn"
			detail = fmt.Sprintf("executor %q enrolled with trust: shared_uid (shared lease exposed to %s; confined to slots=%v; host-approved non-renewable exec only)", ex.Name, isolation.SharedUIDAudience(ex.Name), ex.Slots)
		}
		res.Checks = append(res.Checks, slot.DoctorCheck{
			Name:   "provider_executor_" + ex.Name,
			Status: status,
			Detail: detail,
		})
	}

	// Read-only query of live host.sock (when present) to surface direct-path
	// UDP underlay sockets and confirm zero host TCP listeners (spec §2, BOUNDARIES).
	sock := provider.HostControlSocket(stateDir)
	if _, statErr := os.Stat(sock); statErr == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		resp, cerr := provider.CallHostControl(ctx, sock, provider.HostControlReq{Op: "status"})
		cancel()
		if cerr == nil && resp != nil {
			var st provider.HostStatus
			if jerr := json.Unmarshal(resp.Data, &st); jerr == nil && st.DirectTransport != nil && st.DirectTransport.Enabled {
				dt := st.DirectTransport
				status := "ok"
				tcpLabel := fmt.Sprintf("%d", dt.HostTCPListeners)
				if dt.HostTCPListeners < 0 {
					tcpLabel = "unknown"
					status = "warn"
				}
				if dt.HostTCPListeners > 0 || !dt.HardenedBuild || !dt.PortMapperDisabled || !dt.RoutingDisabled {
					status = "fail"
					res.Healthy = false
				}
				sockets := "none"
				if len(dt.UDPSockets) > 0 {
					sockets = strings.Join(dt.UDPSockets, ",")
				}
				res.Checks = append(res.Checks, slot.DoctorCheck{
					Name:   "provider_direct_transport",
					Status: status,
					Detail: fmt.Sprintf("tsnet direct overlay=%s hardened_build=%v measured_host_tcp_listeners=%s host_tcp_listeners=%s portmapper=off routing=off udp_sockets=[%s]", dt.OverlayAddr, dt.HardenedBuild, tcpLabel, tcpLabel, sockets),
				})
			}
		}
	}
}
