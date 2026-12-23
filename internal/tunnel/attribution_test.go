package tunnel

import (
	"encoding/json"
	"regexp"
	"testing"
)

func TestFallbackReasonExactD2Allowlist(t *testing.T) {
	wantValid := []FallbackReason{
		"",
		FallbackForcedRelay,
		FallbackNoCandidates,
		FallbackSTUNUnreachable,
		FallbackTURNUnreachable,
		FallbackICETimeout,
		FallbackICEPairAborted,
		FallbackQUICHandshakeTimeout,
		FallbackQUICFailed,
		FallbackLaneHandshakeFailed,
		FallbackUDPBlocked,
	}
	for _, r := range wantValid {
		if !r.Valid() {
			t.Fatalf("FallbackReason %q should be valid", r)
		}
	}

	wantInvalid := []FallbackReason{
		"quic_timeout",
		"pin_failed",
		"approval_binding_failed",
		"fence_mismatch",
		"lease_expired",
		"198.51.100.42",
		"https://broker.example.test",
		"peer error text",
		"alice",
	}
	for _, r := range wantInvalid {
		if r.Valid() {
			t.Fatalf("FallbackReason %q MUST be rejected", r)
		}
	}
}

func TestPathAttributionSanitizeAndValidate(t *testing.T) {
	tainted := PathAttribution{
		NegotiateMS:     -10,
		DirectAttemptMS: maxAttributionDurationMS + 99,
		Phases: PhaseMilestones{
			GatherMS:          -1,
			FirstRemoteWaveMS: 12,
			ICESelectedMS:     maxAttributionDurationMS + 1,
			QUICMS:            34,
			LaneAuthMS:        56,
			CommitMS:          78,
			WSSetupMS:         -5,
		},
		Candidates: CandidateCounts{
			Collected: CandidateFamilyCounts{
				IPv4: CandidateTypeCounts{Host: maxAttributionCandidateCount + 5, Srflx: 2},
			},
		},
		SelectedPair: SelectedPairAttribution{
			LocalType:  CandidateType("198.51.100.7"),
			RemoteType: CandidateType("https://evil.example/path"),
			Family:     AddressFamily("2001:db8::9"),
		},
		FallbackReason: FallbackReason("alice@198.51.100.7:54321"),
	}
	if err := tainted.Validate(); err == nil {
		t.Fatal("Validate accepted tainted PathAttribution")
	}

	clean := tainted.Sanitized()
	if err := clean.Validate(); err != nil {
		t.Fatalf("Sanitized PathAttribution failed Validate: %v", err)
	}
	if clean.NegotiateMS != 0 || clean.DirectAttemptMS != maxAttributionDurationMS {
		t.Fatalf("unexpected clamped durations: %+v", clean)
	}
	if clean.Phases.GatherMS != 0 || clean.Phases.WSSetupMS != 0 || clean.Phases.ICESelectedMS != maxAttributionDurationMS {
		t.Fatalf("unexpected clamped phases: %+v", clean.Phases)
	}
	if clean.Candidates.Collected.IPv4.Host != maxAttributionCandidateCount || clean.Candidates.Collected.IPv4.Srflx != 2 {
		t.Fatalf("unexpected clamped candidate counts: %+v", clean.Candidates)
	}
	if clean.SelectedPair != UnknownSelectedPair() {
		t.Fatalf("SelectedPair = %+v, want all unknown", clean.SelectedPair)
	}
	if clean.FallbackReason != "" {
		t.Fatalf("FallbackReason = %q, want empty after scrub", clean.FallbackReason)
	}
}

func TestCloseReportZeroSecretSentinelScrub(t *testing.T) {
	rep := CloseReport{
		Cause:           CloseCause("203.0.113.77"),
		Phase:           ClosePhase("https://sentineluser:secret@relay.example.invalid:8443/path"),
		Path:            PathKind("2001:db8:cafe::1"),
		FallbackReason:  FallbackReason("sentineluser@198.51.100.88:54321"),
		WSCloseCode:     99999,
		SetupMS:         12,
		NegotiateMS:     340,
		DirectAttemptMS: 280,
		Attribution: &PathAttribution{
			NegotiateMS:     340,
			DirectAttemptMS: 280,
			SelectedPair: SelectedPairAttribution{
				LocalType:  CandidateType("198.51.100.88"),
				RemoteType: CandidateType("2001:db8:cafe::2"),
				Family:     AddressFamily("stun:stun.example.invalid:3478"),
			},
			FallbackReason: FallbackReason("sentineluser"),
		},
		PeerAttribution: &PathAttribution{
			NegotiateMS: 355,
			SelectedPair: SelectedPairAttribution{
				LocalType:  CandidateType("http://198.51.100.99:9000"),
				RemoteType: CandidateType("sentineluser"),
				Family:     AddressFamily("198.51.100.99:54321"),
			},
		},
	}.Sanitized()

	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("marshal CloseReport: %v", err)
	}
	text := string(raw)

	sentinelPatterns := []*regexp.Regexp{
		regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`),
		regexp.MustCompile(`(?i)\b[0-9a-f]{1,4}:[0-9a-f:]*:[0-9a-f]{1,4}\b`),
		regexp.MustCompile(`[0-9A-Za-z\]]:\d{2,5}\b|\b(?:54321|8443|3478|9000)\b`),
		regexp.MustCompile(`(?i)(?:https?|wss?|stun|turn)://|stun:[a-z0-9.-]+`),
		regexp.MustCompile(`(?i)sentineluser`),
	}
	for _, re := range sentinelPatterns {
		if m := re.FindString(text); m != "" {
			t.Fatalf("CloseReport leaked sentinel match %q for %s in %s", m, re, text)
		}
	}
}
