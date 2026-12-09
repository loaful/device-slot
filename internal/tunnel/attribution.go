package tunnel

import (
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

const (
	// maxAttributionDurationMS caps any single integer duration field carried in
	// zero-secret PathAttribution (24 h) so peers cannot inject absurd values.
	maxAttributionDurationMS int64 = 24 * 60 * 60 * 1000

	// maxAttributionCandidateCount caps any single family x type candidate counter
	// in inbound ctl attribution messages.
	maxAttributionCandidateCount uint16 = 1024
)

// AddressFamily is the closed enum of IP address families reported in
// zero-secret path attribution (v0.7.0 spec §1 D2).
type AddressFamily string

const (
	AddrFamilyUnknown AddressFamily = "unknown"
	AddrFamilyIPv4    AddressFamily = "ipv4"
	AddrFamilyIPv6    AddressFamily = "ipv6"
)

// Valid reports whether f is one of the closed AddressFamily values.
//
//go:noinline
func (f AddressFamily) Valid() bool {
	switch f {
	case AddrFamilyUnknown, AddrFamilyIPv4, AddrFamilyIPv6:
		return true
	default:
		return false
	}
}

// CandidateType is the closed enum of ICE candidate types reported in
// zero-secret path attribution (v0.7.0 spec §1 D2).
type CandidateType string

const (
	CandidateTypeUnknown CandidateType = "unknown"
	CandidateTypeHost    CandidateType = "host"
	CandidateTypeSrflx   CandidateType = "srflx"
	CandidateTypePrflx   CandidateType = "prflx"
	CandidateTypeRelay   CandidateType = "relay"
)

// Valid reports whether t is one of the closed CandidateType values.
//
//go:noinline
func (t CandidateType) Valid() bool {
	switch t {
	case CandidateTypeUnknown, CandidateTypeHost, CandidateTypeSrflx, CandidateTypePrflx, CandidateTypeRelay:
		return true
	default:
		return false
	}
}

// SelectedPairAttribution describes the selected ICE candidate pair using
// strictly closed small enums (never IP addresses, ports, or hostnames).
type SelectedPairAttribution struct {
	LocalType  CandidateType `json:"local_type"`
	RemoteType CandidateType `json:"remote_type"`
	Family     AddressFamily `json:"family"`
}

// UnknownSelectedPair returns a SelectedPairAttribution with every field marked
// "unknown" (used when no ICE pair was selected, e.g. relay or early failure).
func UnknownSelectedPair() SelectedPairAttribution {
	return SelectedPairAttribution{
		LocalType:  CandidateTypeUnknown,
		RemoteType: CandidateTypeUnknown,
		Family:     AddrFamilyUnknown,
	}
}

// Sanitized returns a copy of p with any absent or invalid enum replaced by
// "unknown".
func (p SelectedPairAttribution) Sanitized() SelectedPairAttribution {
	if !p.LocalType.Valid() {
		p.LocalType = CandidateTypeUnknown
	}
	if !p.RemoteType.Valid() {
		p.RemoteType = CandidateTypeUnknown
	}
	if !p.Family.Valid() {
		p.Family = AddrFamilyUnknown
	}
	return p
}

// Validate checks that every enum field in p belongs to its closed allowlist.
func (p SelectedPairAttribution) Validate() error {
	if !p.LocalType.Valid() {
		return envelope.New(envelope.CodeTicketInvalid, "invalid attribution selected_pair.local_type %q", p.LocalType)
	}
	if !p.RemoteType.Valid() {
		return envelope.New(envelope.CodeTicketInvalid, "invalid attribution selected_pair.remote_type %q", p.RemoteType)
	}
	if !p.Family.Valid() {
		return envelope.New(envelope.CodeTicketInvalid, "invalid attribution selected_pair.family %q", p.Family)
	}
	return nil
}

// CandidateTypeCounts counts ICE candidates by candidate type within one
// address family. Fixed integer fields prevent any free-text map keys.
type CandidateTypeCounts struct {
	Host  uint16 `json:"host,omitempty"`
	Srflx uint16 `json:"srflx,omitempty"`
	Prflx uint16 `json:"prflx,omitempty"`
	Relay uint16 `json:"relay,omitempty"`
}

func (c CandidateTypeCounts) sanitized() CandidateTypeCounts {
	if c.Host > maxAttributionCandidateCount {
		c.Host = maxAttributionCandidateCount
	}
	if c.Srflx > maxAttributionCandidateCount {
		c.Srflx = maxAttributionCandidateCount
	}
	if c.Prflx > maxAttributionCandidateCount {
		c.Prflx = maxAttributionCandidateCount
	}
	if c.Relay > maxAttributionCandidateCount {
		c.Relay = maxAttributionCandidateCount
	}
	return c
}

func (c CandidateTypeCounts) validate(label string) error {
	if c.Host > maxAttributionCandidateCount ||
		c.Srflx > maxAttributionCandidateCount ||
		c.Prflx > maxAttributionCandidateCount ||
		c.Relay > maxAttributionCandidateCount {
		return envelope.New(envelope.CodeTicketInvalid, "attribution candidate count %s exceeds %d", label, maxAttributionCandidateCount)
	}
	return nil
}

// Total returns the sum of all candidate type counts in this family.
func (c CandidateTypeCounts) Total() int {
	return int(c.Host) + int(c.Srflx) + int(c.Prflx) + int(c.Relay)
}

// CandidateFamilyCounts groups ICE candidate counts by address family x type.
type CandidateFamilyCounts struct {
	IPv4 CandidateTypeCounts `json:"ipv4,omitzero"`
	IPv6 CandidateTypeCounts `json:"ipv6,omitzero"`
}

func (c CandidateFamilyCounts) sanitized() CandidateFamilyCounts {
	c.IPv4 = c.IPv4.sanitized()
	c.IPv6 = c.IPv6.sanitized()
	return c
}

func (c CandidateFamilyCounts) validate(stage string) error {
	if err := c.IPv4.validate(stage + ".ipv4"); err != nil {
		return err
	}
	return c.IPv6.validate(stage + ".ipv6")
}

// Total returns the sum of IPv4 and IPv6 candidate counts in this stage.
func (c CandidateFamilyCounts) Total() int {
	return c.IPv4.Total() + c.IPv6.Total()
}

// CandidateCounts records ICE candidate counts by family x type across the
// three signaling stages: locally collected, sent to peer, and accepted from
// peer (v0.7.0 spec §1 D2).
type CandidateCounts struct {
	Collected CandidateFamilyCounts `json:"collected,omitzero"`
	Sent      CandidateFamilyCounts `json:"sent,omitzero"`
	Accepted  CandidateFamilyCounts `json:"accepted,omitzero"`
}

// Sanitized clamps every candidate counter to valid bounds.
func (c CandidateCounts) Sanitized() CandidateCounts {
	c.Collected = c.Collected.sanitized()
	c.Sent = c.Sent.sanitized()
	c.Accepted = c.Accepted.sanitized()
	return c
}

// Validate checks that every candidate counter is within valid bounds.
func (c CandidateCounts) Validate() error {
	if err := c.Collected.validate("collected"); err != nil {
		return err
	}
	if err := c.Sent.validate("sent"); err != nil {
		return err
	}
	return c.Accepted.validate("accepted")
}

// PhaseMilestones records zero-secret integer millisecond timings for each
// negotiation phase. Zero / omitted means the phase was not reached.
type PhaseMilestones struct {
	GatherMS          int64 `json:"gather_ms,omitempty"`
	FirstRemoteWaveMS int64 `json:"first_remote_wave_ms,omitempty"`
	ICESelectedMS     int64 `json:"ice_selected_ms,omitempty"`
	QUICMS            int64 `json:"quic_ms,omitempty"`
	LaneAuthMS        int64 `json:"lane_auth_ms,omitempty"`
	CommitMS          int64 `json:"commit_ms,omitempty"`
	WSSetupMS         int64 `json:"ws_setup_ms,omitempty"`
}

func clampDurationMS(v int64) int64 {
	if v < 0 {
		return 0
	}
	if v > maxAttributionDurationMS {
		return maxAttributionDurationMS
	}
	return v
}

func validateDurationMS(v int64, field string) error {
	if v < 0 || v > maxAttributionDurationMS {
		return envelope.New(envelope.CodeTicketInvalid, "attribution %s out of bounds (%d)", field, v)
	}
	return nil
}

// Sanitized clamps all phase milestone durations into [0, maxAttributionDurationMS].
func (m PhaseMilestones) Sanitized() PhaseMilestones {
	m.GatherMS = clampDurationMS(m.GatherMS)
	m.FirstRemoteWaveMS = clampDurationMS(m.FirstRemoteWaveMS)
	m.ICESelectedMS = clampDurationMS(m.ICESelectedMS)
	m.QUICMS = clampDurationMS(m.QUICMS)
	m.LaneAuthMS = clampDurationMS(m.LaneAuthMS)
	m.CommitMS = clampDurationMS(m.CommitMS)
	m.WSSetupMS = clampDurationMS(m.WSSetupMS)
	return m
}

// Validate checks that every phase milestone duration is in [0, maxAttributionDurationMS].
func (m PhaseMilestones) Validate() error {
	if err := validateDurationMS(m.GatherMS, "phases.gather_ms"); err != nil {
		return err
	}
	if err := validateDurationMS(m.FirstRemoteWaveMS, "phases.first_remote_wave_ms"); err != nil {
		return err
	}
	if err := validateDurationMS(m.ICESelectedMS, "phases.ice_selected_ms"); err != nil {
		return err
	}
	if err := validateDurationMS(m.QUICMS, "phases.quic_ms"); err != nil {
		return err
	}
	if err := validateDurationMS(m.LaneAuthMS, "phases.lane_auth_ms"); err != nil {
		return err
	}
	if err := validateDurationMS(m.CommitMS, "phases.commit_ms"); err != nil {
		return err
	}
	return validateDurationMS(m.WSSetupMS, "phases.ws_setup_ms")
}

// PathAttribution is the zero-secret, single-side path negotiation diagnostic
// summary recorded on both Caller and Owner (v0.7.0 spec §1 D2). Every field is
// strictly an integer or a closed small enum: zero IPs, ports, URLs, usernames,
// hostnames, serials, tokens, or peer error strings.
type PathAttribution struct {
	NegotiateMS     int64                   `json:"negotiate_ms"`
	DirectAttemptMS int64                   `json:"direct_attempt_ms,omitempty"`
	Phases          PhaseMilestones         `json:"phases,omitzero"`
	Candidates      CandidateCounts         `json:"candidates,omitzero"`
	SelectedPair    SelectedPairAttribution `json:"selected_pair"`
	FallbackReason  FallbackReason          `json:"fallback_reason,omitempty"`
}

// Sanitized returns a copy of a whose integer fields are bounded and whose enum
// fields are strictly members of their closed allowlists (absent selected-pair
// fields default to "unknown").
func (a PathAttribution) Sanitized() PathAttribution {
	a.NegotiateMS = clampDurationMS(a.NegotiateMS)
	a.DirectAttemptMS = clampDurationMS(a.DirectAttemptMS)
	a.Phases = a.Phases.Sanitized()
	a.Candidates = a.Candidates.Sanitized()
	a.SelectedPair = a.SelectedPair.Sanitized()
	if !a.FallbackReason.Valid() {
		a.FallbackReason = ""
	}
	return a
}

// Validate strictly verifies an inbound PathAttribution payload (e.g. from the
// post-Commit ctl attribution RPC), rejecting any negative/oversized integer or
// non-allowlisted enum string.
func (a PathAttribution) Validate() error {
	if err := validateDurationMS(a.NegotiateMS, "negotiate_ms"); err != nil {
		return err
	}
	if err := validateDurationMS(a.DirectAttemptMS, "direct_attempt_ms"); err != nil {
		return err
	}
	if err := a.Phases.Validate(); err != nil {
		return err
	}
	if err := a.Candidates.Validate(); err != nil {
		return err
	}
	if err := a.SelectedPair.Validate(); err != nil {
		return err
	}
	if !a.FallbackReason.Valid() {
		return envelope.New(envelope.CodeTicketInvalid, "invalid attribution fallback_reason %q", a.FallbackReason)
	}
	return nil
}

// DurationMS converts a positive duration into integer milliseconds, rounding
// any sub-millisecond positive duration up to 1 ms so reached phases remain
// nonzero and distinct from unreached phases (0).
func DurationMS(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	ms := d.Milliseconds()
	if ms == 0 {
		return 1
	}
	return clampDurationMS(ms)
}

func copyPathAttribution(a *PathAttribution) *PathAttribution {
	if a == nil {
		return nil
	}
	cp := a.Sanitized()
	return &cp
}
