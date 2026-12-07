// Package provider implements the host-side lease authority, enrollment store,
// device-code approval protocol (§2.1), trust: shared_uid enforcement (§5.5.2),
// audit log, outbound-only host daemon, and remote/local control clients.
//
// Security invariants enforced here and verified by internal/archtest:
//   - os/exec and process-start APIs are transitively unreachable.
//   - Zero TCP, UDP, or HTTP listeners exist in this package (outbound WebSocket
//     dials to the broker + owner-private 0600 AF_UNIX host.sock only).
//   - The host is the sole lease authority (spec §2, H6, X1).
package provider

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/isolation"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/tunnel"
)

const (
	// DefaultSharedUIDMaxTTL is the default bounded non-renewable TTL cap for
	// shared_uid enrollments when not specified tighter by the owner.
	DefaultSharedUIDMaxTTL = 10 * time.Minute
	// MaxSharedUIDMaxTTL caps shared_uid deadlines to prevent long-lived shared leases.
	MaxSharedUIDMaxTTL = 1 * time.Hour
)

// ProviderDir returns <stateDir>/provider.
func ProviderDir(stateDir string) string { return filepath.Join(stateDir, "provider") }

// HostControlSocket returns the owner-private AF_UNIX control socket path
// <stateDir>/host.sock used by local `provider approve|preempt|drain|status`.
func HostControlSocket(stateDir string) string { return filepath.Join(stateDir, "host.sock") }

// AuditLogPath returns <stateDir>/provider/audit.jsonl.
func AuditLogPath(stateDir string) string { return filepath.Join(ProviderDir(stateDir), "audit.jsonl") }

// HostIdentity holds the host's persisted Ed25519 identity keypair.
type HostIdentity struct {
	HostID    string `json:"host_id"`
	PubKey    string `json:"pub_key"`  // base64 32B Ed25519 pubkey
	PrivKey   string `json:"priv_key"` // base64 64B Ed25519 privkey (0600)
	CreatedAt string `json:"created_at"`
}

// PublicKey decodes the 32-byte Ed25519 public key.
func (h HostIdentity) PublicKey() (ed25519.PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(h.PubKey)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil, envelope.New(envelope.CodeInternal, "corrupt host public key")
	}
	return ed25519.PublicKey(raw), nil
}

// PrivateKey decodes the 64-byte Ed25519 private key.
func (h HostIdentity) PrivateKey() (ed25519.PrivateKey, error) {
	raw, err := base64.StdEncoding.DecodeString(h.PrivKey)
	if err != nil || len(raw) != ed25519.PrivateKeySize {
		return nil, envelope.New(envelope.CodeInternal, "corrupt host private key")
	}
	return ed25519.PrivateKey(raw), nil
}

// EnrolledPrincipal is one host-authorized caller identity (spec §2).
type EnrolledPrincipal struct {
	Principal  string `json:"principal"`
	PubKey     string `json:"pub_key"` // base64 32B Ed25519 pubkey
	EnrolledAt string `json:"enrolled_at"`
	EnrolledBy string `json:"enrolled_by,omitempty"`
}

// PublicKey decodes the principal's enrolled Ed25519 public key.
func (p EnrolledPrincipal) PublicKey() (ed25519.PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(p.PubKey)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil, envelope.New(envelope.CodeInternal, "corrupt principal %q public key", p.Principal)
	}
	return ed25519.PublicKey(raw), nil
}

// SharedUIDAcknowledgement records the device owner's explicit per-executor,
// per-slot risk acknowledgement required by spec §5.5.2 (G1, R3, C1).
type SharedUIDAcknowledgement struct {
	AcknowledgedBy string   `json:"acknowledged_by"`
	AcknowledgedAt string   `json:"acknowledged_at"`
	Executor       string   `json:"executor"`
	Slots          []string `json:"slots"`
	Audience       string   `json:"audience"`
	Statement      string   `json:"statement"`
}

// ExecutorProfile is one host-side enrolled executor configuration (spec §5.5).
type ExecutorProfile struct {
	Name            string                    `json:"name"`
	Trust           isolation.TrustLevel      `json:"trust"`
	Slots           []string                  `json:"slots,omitempty"`
	MaxTTLSec       int                       `json:"max_ttl_sec,omitempty"`
	IsolationReport *isolation.ProbeReport    `json:"isolation_report,omitempty"`
	SharedUIDAck    *SharedUIDAcknowledgement `json:"shared_uid_ack,omitempty"`
	EnrolledAt      string                    `json:"enrolled_at"`
}

// AllowsSlot reports whether serial is permitted under this executor profile.
// For shared_uid, only explicitly enrolled slots are permitted (R3). For
// isolation-backed profiles, an empty Slots list permits all physical Android
// slots while a non-empty list restricts to that set.
func (e ExecutorProfile) AllowsSlot(serial string) bool {
	if e.Trust == isolation.TrustSharedUID {
		for _, s := range e.Slots {
			if s == serial {
				return true
			}
		}
		return false
	}
	if len(e.Slots) == 0 {
		return true
	}
	for _, s := range e.Slots {
		if s == serial {
			return true
		}
	}
	return false
}

// Audience returns the explicit audience string for prompts, doctor, and audit.
// DeviceCodeMaxTTLSec is the largest exec --ttl a diskless device-code
// request for this executor may ask for: the enrollment cap for shared_uid,
// the global device-code bound otherwise.
func DeviceCodeMaxTTLSec(e ExecutorProfile) int {
	if e.Trust == isolation.TrustSharedUID {
		return e.MaxTTLSec
	}
	return int(MaxSharedUIDMaxTTL / time.Second)
}

func (e ExecutorProfile) Audience(callerLabel string) string {
	if e.Trust == isolation.TrustSharedUID {
		return isolation.SharedUIDAudience(e.Name)
	}
	if callerLabel != "" {
		return callerLabel
	}
	return tunnel.UnverifiedDisklessLabel
}

// AuditEntry is one append-only JSONL record persisted to audit.jsonl (0600).
// For shared_uid grants it records the approver and executor-wide audience and
// explicitly records device_action_attribution="none" (spec §5.5.2, C1).
type AuditEntry struct {
	Timestamp               string   `json:"ts"`
	Event                   string   `json:"event"`
	HostID                  string   `json:"host_id"`
	Approver                string   `json:"approver,omitempty"`
	CallerLabel             string   `json:"caller_label,omitempty"`
	RequestKeyFingerprint   string   `json:"request_key_fp,omitempty"`
	Executor                string   `json:"executor,omitempty"`
	TrustMode               string   `json:"trust_mode,omitempty"`
	Audience                string   `json:"audience,omitempty"`
	Slot                    string   `json:"slot,omitempty"`
	LeaseID                 string   `json:"lease_id,omitempty"`
	Fence                   uint64   `json:"fence,omitempty"`
	Profile                 string   `json:"profile,omitempty"`
	ReplacedLeaseID         string   `json:"replaced_lease_id,omitempty"`
	ReplacedFence           uint64   `json:"replaced_fence,omitempty"`
	EffectiveRights         []string `json:"effective_rights,omitempty"`
	DeviceActionAttribution string   `json:"device_action_attribution"`
	Detail                  string   `json:"detail,omitempty"`
}

// Store persists host identity, enrolled principals, enrolled executor
// profiles, and the append-only audit log under <stateDir>/provider/.
type Store struct {
	stateDir string
	now      func() time.Time

	policyMu   sync.RWMutex
	auditMu    sync.Mutex
	mu         sync.RWMutex
	identity   *HostIdentity
	principals map[string]EnrolledPrincipal
	executors  map[string]ExecutorProfile
}

// WithPolicyReadLock executes fn while preventing concurrent enrollment or
// reload updates from crossing a grant's policy check and commit (S2-02).
func (s *Store) WithPolicyReadLock(fn func() error) error {
	s.policyMu.RLock()
	defer s.policyMu.RUnlock()
	return fn()
}

// OpenStore opens (or initializes read-only in memory without creating files
// until a write occurs) the host provider store under stateDir.
func OpenStore(stateDir string, now func() time.Time) (*Store, error) {
	if stateDir == "" {
		return nil, envelope.New(envelope.CodeInvalidInput, "provider store requires non-empty stateDir")
	}
	if now == nil {
		now = time.Now
	}
	s := &Store{
		stateDir:   stateDir,
		now:        now,
		principals: map[string]EnrolledPrincipal{},
		executors:  map[string]ExecutorProfile{},
	}
	if err := s.loadAll(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) hostKeyPath() string { return filepath.Join(ProviderDir(s.stateDir), "host_key.json") }
func (s *Store) principalsPath() string {
	return filepath.Join(ProviderDir(s.stateDir), "principals.json")
}
func (s *Store) executorsPath() string {
	return filepath.Join(ProviderDir(s.stateDir), "executors.json")
}

func (s *Store) loadAll() error {
	if raw, err := os.ReadFile(s.hostKeyPath()); err == nil {
		var id HostIdentity
		if err := json.Unmarshal(raw, &id); err != nil {
			return envelope.New(envelope.CodeInternal, "parse host_key.json: %v", err)
		}
		if _, err := id.PrivateKey(); err != nil {
			return err
		}
		s.identity = &id
	} else if !errors.Is(err, os.ErrNotExist) {
		return envelope.New(envelope.CodeInternal, "read host_key.json: %v", err)
	}

	if raw, err := os.ReadFile(s.principalsPath()); err == nil {
		var list []EnrolledPrincipal
		if err := json.Unmarshal(raw, &list); err != nil {
			return envelope.New(envelope.CodeInternal, "parse principals.json: %v", err)
		}
		for _, p := range list {
			if p.Principal != "" {
				s.principals[p.Principal] = p
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return envelope.New(envelope.CodeInternal, "read principals.json: %v", err)
	}

	if raw, err := os.ReadFile(s.executorsPath()); err == nil {
		var list []ExecutorProfile
		if err := json.Unmarshal(raw, &list); err != nil {
			return envelope.New(envelope.CodeInternal, "parse executors.json: %v", err)
		}
		for _, e := range list {
			if err := ValidateExecutorProfile(e); err != nil {
				return envelope.New(envelope.CodeInvalidInput, "invalid executor profile %q in executors.json: %v", e.Name, err)
			}
			s.executors[e.Name] = e
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return envelope.New(envelope.CodeInternal, "read executors.json: %v", err)
	}
	return nil
}

// Reload reloads principals.json and executors.json from disk, strictly
// validating every executor profile before swapping in-memory state.
func (s *Store) Reload() error {
	s.policyMu.Lock()
	defer s.policyMu.Unlock()

	nextPrincipals := map[string]EnrolledPrincipal{}
	if raw, err := os.ReadFile(s.principalsPath()); err == nil {
		var list []EnrolledPrincipal
		if err := json.Unmarshal(raw, &list); err != nil {
			return envelope.New(envelope.CodeInternal, "parse principals.json: %v", err)
		}
		for _, p := range list {
			if p.Principal != "" {
				nextPrincipals[p.Principal] = p
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return envelope.New(envelope.CodeInternal, "read principals.json: %v", err)
	}

	nextExecutors := map[string]ExecutorProfile{}
	if raw, err := os.ReadFile(s.executorsPath()); err == nil {
		var list []ExecutorProfile
		if err := json.Unmarshal(raw, &list); err != nil {
			return envelope.New(envelope.CodeInternal, "parse executors.json: %v", err)
		}
		for _, e := range list {
			if err := ValidateExecutorProfile(e); err != nil {
				return envelope.New(envelope.CodeInvalidInput, "invalid executor profile %q in executors.json: %v", e.Name, err)
			}
			nextExecutors[e.Name] = e
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return envelope.New(envelope.CodeInternal, "read executors.json: %v", err)
	}

	s.mu.Lock()
	s.principals = nextPrincipals
	s.executors = nextExecutors
	s.mu.Unlock()
	return nil
}

// EnsureHostIdentity loads the persisted host identity or generates and
// atomically persists a new Ed25519 identity with hostID (if empty, random).
func (s *Store) EnsureHostIdentity(hostID string) (HostIdentity, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.identity != nil {
		if hostID != "" && s.identity.HostID != hostID {
			return HostIdentity{}, envelope.New(envelope.CodeInvalidInput, "host state already initialized for host_id %q, cannot switch to %q", s.identity.HostID, hostID)
		}
		return *s.identity, nil
	}
	if hostID == "" {
		var b [4]byte
		_, _ = rand.Read(b[:])
		hostID = "host-" + hex.EncodeToString(b[:])
	}
	if why := sanitize.Check(sanitize.ID, hostID); why != "" {
		return HostIdentity{}, envelope.New(envelope.CodeInvalidInput, "host_id %s", why)
	}
	pub, priv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		return HostIdentity{}, err
	}
	id := HostIdentity{
		HostID:    hostID,
		PubKey:    base64.StdEncoding.EncodeToString(pub),
		PrivKey:   base64.StdEncoding.EncodeToString(priv),
		CreatedAt: s.now().UTC().Format(time.RFC3339),
	}
	if err := writeJSONAtomic0600(s.hostKeyPath(), id); err != nil {
		return HostIdentity{}, envelope.New(envelope.CodeInternal, "persist host identity: %v", err)
	}
	s.identity = &id
	return id, nil
}

// HostIdentity returns the loaded host identity if initialized.
func (s *Store) HostIdentity() (HostIdentity, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.identity == nil {
		return HostIdentity{}, false
	}
	return *s.identity, true
}

// EnrollPrincipal registers or updates an enrolled caller principal and its
// Ed25519 public key in the host's authoritative allowlist (spec §2).
func (s *Store) EnrollPrincipal(principal string, pub ed25519.PublicKey, enrolledBy string) (EnrolledPrincipal, error) {
	if why := sanitize.Check(sanitize.ID, principal); why != "" {
		return EnrolledPrincipal{}, envelope.New(envelope.CodeInvalidInput, "principal %s", why)
	}
	if len(pub) != ed25519.PublicKeySize {
		return EnrolledPrincipal{}, envelope.New(envelope.CodeInvalidInput, "principal requires a 32-byte ed25519 public key")
	}
	if enrolledBy != "" {
		if why := sanitize.Check(sanitize.ID, enrolledBy); why != "" {
			return EnrolledPrincipal{}, envelope.New(envelope.CodeInvalidInput, "enrolled_by %s", why)
		}
	}
	rec := EnrolledPrincipal{
		Principal:  principal,
		PubKey:     base64.StdEncoding.EncodeToString(pub),
		EnrolledAt: s.now().UTC().Format(time.RFC3339),
		EnrolledBy: enrolledBy,
	}
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.principals[principal] = rec
	if err := s.persistPrincipalsLocked(); err != nil {
		return EnrolledPrincipal{}, err
	}
	return rec, nil
}

// LookupPrincipal returns the enrolled principal record from the host's own
// allowlist (never from broker metadata).
func (s *Store) LookupPrincipal(principal string) (EnrolledPrincipal, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.principals[principal]
	return p, ok
}

// ListPrincipals returns all enrolled principals in deterministic order.
func (s *Store) ListPrincipals() []EnrolledPrincipal {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]EnrolledPrincipal, 0, len(s.principals))
	for _, p := range s.principals {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Principal < out[j].Principal })
	return out
}

func (s *Store) persistPrincipalsLocked() error {
	list := make([]EnrolledPrincipal, 0, len(s.principals))
	for _, p := range s.principals {
		list = append(list, p)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Principal < list[j].Principal })
	if err := writeJSONAtomic0600(s.principalsPath(), list); err != nil {
		return envelope.New(envelope.CodeInternal, "persist principals: %v", err)
	}
	return nil
}

// ValidateExecutorProfile enforces every spec §5.5 / §5.5.2 enrollment rule
// before writing an executor profile to disk.
func ValidateExecutorProfile(p ExecutorProfile) error {
	if why := sanitize.Check(sanitize.ID, p.Name); why != "" {
		return envelope.New(envelope.CodeInvalidInput, "executor name %s", why)
	}
	if !isolation.ValidEnrolledTrust(p.Trust) {
		return envelope.New(envelope.CodeInvalidInput, "executor trust must be shared_uid, distinct_uid, or isolated_network; got %q", p.Trust)
	}
	seenSlots := map[string]bool{}
	for _, sl := range p.Slots {
		if why := sanitize.Check(sanitize.ID, sl); why != "" {
			return envelope.New(envelope.CodeInvalidInput, "enrolled slot %q %s", sl, why)
		}
		if strings.HasPrefix(sl, "emulator-") {
			return envelope.New(envelope.CodeCapabilityUnsupported, "remote emulator slot %q cannot be enrolled (spec §10, Goal 04 BOUNDARIES)", sl)
		}
		if seenSlots[sl] {
			return envelope.New(envelope.CodeInvalidInput, "duplicate enrolled slot %q", sl)
		}
		seenSlots[sl] = true
	}

	switch p.Trust {
	case isolation.TrustSharedUID:
		if len(p.Slots) == 0 {
			return envelope.New(envelope.CodeInvalidInput, "trust: shared_uid enrollment must explicitly name at least one exposed physical slot (spec §5.5.2, R3)")
		}
		if p.MaxTTLSec <= 0 || time.Duration(p.MaxTTLSec)*time.Second > MaxSharedUIDMaxTTL {
			return envelope.New(envelope.CodeInvalidInput, "trust: shared_uid max_ttl_sec must be between 1 and %d seconds", int(MaxSharedUIDMaxTTL/time.Second))
		}
		if err := validateSharedUIDAck(p); err != nil {
			return err
		}

	case isolation.TrustDistinctUID, isolation.TrustIsolatedNetwork:
		if err := isolation.ValidateReport(p.IsolationReport, p.Name, p.Trust); err != nil {
			return err
		}
	}
	return nil
}

func validateSharedUIDAck(p ExecutorProfile) error {
	ack := p.SharedUIDAck
	if ack == nil {
		return envelope.New(
			envelope.CodeConfirmationRequired,
			"enrolling executor %q with trust: shared_uid requires explicit owner acknowledgement naming the executor, exposed slots, and executor-wide audience",
			p.Name,
		)
	}
	if why := sanitize.Check(sanitize.ID, ack.AcknowledgedBy); why != "" {
		return envelope.New(envelope.CodeConfirmationRequired, "shared_uid acknowledgement requires valid acknowledged_by (%s)", why)
	}
	if strings.TrimSpace(ack.AcknowledgedAt) == "" {
		return envelope.New(envelope.CodeConfirmationRequired, "shared_uid acknowledgement requires acknowledged_at timestamp")
	}
	if ack.Executor != p.Name {
		return envelope.New(envelope.CodeConfirmationRequired, "shared_uid acknowledgement executor %q does not match %q", ack.Executor, p.Name)
	}
	wantAudience := isolation.SharedUIDAudience(p.Name)
	if ack.Audience != wantAudience {
		return envelope.New(envelope.CodeConfirmationRequired, "shared_uid acknowledgement audience must be %q, got %q", wantAudience, ack.Audience)
	}
	if strings.TrimSpace(ack.Statement) == "" {
		return envelope.New(envelope.CodeConfirmationRequired, "shared_uid acknowledgement requires a non-empty risk statement")
	}
	if !sameStringSet(ack.Slots, p.Slots) {
		return envelope.New(envelope.CodeConfirmationRequired, "shared_uid acknowledgement slots %v do not match enrolled slots %v", ack.Slots, p.Slots)
	}
	return nil
}

func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	ac := append([]string(nil), a...)
	bc := append([]string(nil), b...)
	sort.Strings(ac)
	sort.Strings(bc)
	for i := range ac {
		if ac[i] != bc[i] {
			return false
		}
	}
	return true
}

// EnrollExecutor validates and persists a host-side executor profile and
// appends an audit entry. Unacknowledged shared_uid or unproven isolation
// profiles are rejected fail-closed without touching disk.
func (s *Store) EnrollExecutor(p ExecutorProfile) (ExecutorProfile, error) {
	p.Slots = append([]string(nil), p.Slots...)
	sort.Strings(p.Slots)
	if p.SharedUIDAck != nil {
		ackCopy := *p.SharedUIDAck
		ackCopy.Slots = append([]string(nil), ackCopy.Slots...)
		sort.Strings(ackCopy.Slots)
		p.SharedUIDAck = &ackCopy
	}
	if p.Trust == isolation.TrustSharedUID && p.MaxTTLSec == 0 {
		p.MaxTTLSec = int(DefaultSharedUIDMaxTTL / time.Second)
	}
	if err := ValidateExecutorProfile(p); err != nil {
		return ExecutorProfile{}, err
	}
	p.EnrolledAt = s.now().UTC().Format(time.RFC3339)

	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()

	hostID := ""
	if s.identity != nil {
		hostID = s.identity.HostID
	}
	approver := ""
	audience := ""
	if p.SharedUIDAck != nil {
		approver = p.SharedUIDAck.AcknowledgedBy
		audience = p.SharedUIDAck.Audience
	} else if p.IsolationReport != nil {
		approver = p.IsolationReport.TestedBy
		audience = "isolated tenants of executor " + p.Name
	}

	// Mandatory durable audit BEFORE persisting enrollment so an audit write
	// failure leaves zero unlogged enrollment on disk or in memory (S2-05).
	if err := s.appendAuditLocked(AuditEntry{
		Timestamp:               s.now().UTC().Format(time.RFC3339),
		Event:                   "enroll_executor",
		HostID:                  hostID,
		Approver:                approver,
		Executor:                p.Name,
		TrustMode:               string(p.Trust),
		Audience:                audience,
		Slot:                    strings.Join(p.Slots, ","),
		DeviceActionAttribution: "none",
		Detail:                  "enrolled executor profile on host",
	}); err != nil {
		return ExecutorProfile{}, envelope.New(envelope.CodeInternal, "persist mandatory enrollment audit entry: %v", err)
	}

	prev, hadPrev := s.executors[p.Name]
	s.executors[p.Name] = p
	if err := s.persistExecutorsLocked(); err != nil {
		if hadPrev {
			s.executors[p.Name] = prev
		} else {
			delete(s.executors, p.Name)
		}
		return ExecutorProfile{}, err
	}
	return p, nil
}

// UnenrollExecutor removes an executor profile from the host store.
func (s *Store) UnenrollExecutor(name string) (bool, error) {
	if why := sanitize.Check(sanitize.ID, name); why != "" {
		return false, envelope.New(envelope.CodeInvalidInput, "executor name %s", why)
	}
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	old, ok := s.executors[name]
	if !ok {
		return false, nil
	}
	hostID := ""
	if s.identity != nil {
		hostID = s.identity.HostID
	}
	if err := s.appendAuditLocked(AuditEntry{
		Timestamp:               s.now().UTC().Format(time.RFC3339),
		Event:                   "unenroll_executor",
		HostID:                  hostID,
		Executor:                name,
		TrustMode:               string(old.Trust),
		DeviceActionAttribution: "none",
		Detail:                  "unenrolled executor profile",
	}); err != nil {
		return false, envelope.New(envelope.CodeInternal, "persist mandatory unenrollment audit entry: %v", err)
	}
	delete(s.executors, name)
	if err := s.persistExecutorsLocked(); err != nil {
		s.executors[name] = old
		return false, err
	}
	return true, nil
}

// LookupExecutor returns the host-enrolled executor profile, or ok=false
// (meaning TrustUnverified, fail closed with executor_isolation_unverified).
func (s *Store) LookupExecutor(name string) (ExecutorProfile, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.executors[name]
	return e, ok
}

// ListExecutors returns all enrolled executor profiles in deterministic order.
func (s *Store) ListExecutors() []ExecutorProfile {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ExecutorProfile, 0, len(s.executors))
	for _, e := range s.executors {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (s *Store) persistExecutorsLocked() error {
	list := make([]ExecutorProfile, 0, len(s.executors))
	for _, e := range s.executors {
		list = append(list, e)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	if err := writeJSONAtomic0600(s.executorsPath(), list); err != nil {
		return envelope.New(envelope.CodeInternal, "persist executors: %v", err)
	}
	return nil
}

// AppendAudit appends one JSONL audit entry to <stateDir>/provider/audit.jsonl.
func (s *Store) AppendAudit(entry AuditEntry) error {
	return s.appendAuditLocked(entry)
}

func (s *Store) appendAuditLocked(entry AuditEntry) error {
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	if entry.Timestamp == "" {
		entry.Timestamp = s.now().UTC().Format(time.RFC3339)
	}
	if entry.DeviceActionAttribution == "" {
		entry.DeviceActionAttribution = "none"
	}
	dir := ProviderDir(s.stateDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	f, err := os.OpenFile(AuditLogPath(s.stateDir), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// ReadAudit reads all persisted audit entries in append order.
func (s *Store) ReadAudit() ([]AuditEntry, error) {
	raw, err := os.ReadFile(AuditLogPath(s.stateDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "read audit log: %v", err)
	}
	var out []AuditEntry
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var e AuditEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			return nil, envelope.New(envelope.CodeInternal, "parse audit entry: %v", err)
		}
		out = append(out, e)
	}
	return out, nil
}

func writeJSONAtomic0600(path string, v any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := f.Name()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if df, err := os.Open(dir); err == nil {
		_ = df.Sync()
		_ = df.Close()
	}
	return nil
}
