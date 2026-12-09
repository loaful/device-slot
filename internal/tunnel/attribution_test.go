package tunnel

import (
	"context"
	"encoding/json"
	"io"
	"regexp"
	"testing"
	"time"
)

func TestFallbackReasonExactD2Allowlist(t *testing.T) {
	wantValid := []FallbackReason{
		"",
		FallbackForcedRelay,
		FallbackNoCandidates,
		FallbackSTUNUnreachable,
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
	// Verify temporary alias resolves to the exact split enum string.
	if FallbackQUICTimeout != FallbackQUICHandshakeTimeout || string(FallbackQUICTimeout) != "quic_handshake_timeout" {
		t.Fatalf("FallbackQUICTimeout = %q, want quic_handshake_timeout", FallbackQUICTimeout)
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

func TestCtlAttributionDecodeStrictness(t *testing.T) {
	validAttr := PathAttribution{
		NegotiateMS:     420,
		DirectAttemptMS: 310,
		Phases: PhaseMilestones{
			GatherMS:          20,
			FirstRemoteWaveMS: 45,
			ICESelectedMS:     110,
			QUICMS:            120,
			LaneAuthMS:        80,
			CommitMS:          15,
			WSSetupMS:         95,
		},
		Candidates: CandidateCounts{
			Collected: CandidateFamilyCounts{
				IPv4: CandidateTypeCounts{Host: 2, Srflx: 1},
				IPv6: CandidateTypeCounts{Host: 1},
			},
			Sent: CandidateFamilyCounts{
				IPv4: CandidateTypeCounts{Host: 2, Srflx: 1},
			},
			Accepted: CandidateFamilyCounts{
				IPv4: CandidateTypeCounts{Host: 1, Srflx: 1},
			},
		},
		SelectedPair: SelectedPairAttribution{
			LocalType:  CandidateTypeHost,
			RemoteType: CandidateTypeSrflx,
			Family:     AddrFamilyIPv4,
		},
		FallbackReason: FallbackQUICFailed,
	}
	raw, err := marshalCtlMessage(CtlMessage{
		Type:        CtlTypeAttribution,
		LeaseID:     "sl-attr-1",
		Fence:       7,
		Attribution: &validAttr,
	})
	if err != nil {
		t.Fatalf("marshalCtlMessage: %v", err)
	}
	got, err := decodeCtlMessage(raw)
	if err != nil {
		t.Fatalf("decodeCtlMessage: %v", err)
	}
	if got.Attribution == nil || *got.Attribution != validAttr {
		t.Fatalf("decoded attribution mismatch:\ngot:  %+v\nwant: %+v", got.Attribution, validAttr)
	}

	rejectCases := []struct {
		name string
		raw  string
	}{
		{
			name: "missing_attribution",
			raw:  `{"type":"attribution","lease_id":"sl-1","fence":1}`,
		},
		{
			name: "unknown_field_ip",
			raw:  `{"type":"attribution","lease_id":"sl-1","fence":1,"attribution":{"negotiate_ms":10,"ip":"198.51.100.1","selected_pair":{"local_type":"unknown","remote_type":"unknown","family":"unknown"}}}`,
		},
		{
			name: "unknown_field_error_text",
			raw:  `{"type":"attribution","lease_id":"sl-1","fence":1,"attribution":{"negotiate_ms":10,"error":"dial udp 198.51.100.1:443 failed","selected_pair":{"local_type":"unknown","remote_type":"unknown","family":"unknown"}}}`,
		},
		{
			name: "nested_duplicate_key",
			raw:  `{"type":"attribution","lease_id":"sl-1","fence":1,"attribution":{"negotiate_ms":10,"negotiate_ms":20,"selected_pair":{"local_type":"unknown","remote_type":"unknown","family":"unknown"}}}`,
		},
		{
			name: "invalid_fallback_reason",
			raw:  `{"type":"attribution","lease_id":"sl-1","fence":1,"attribution":{"negotiate_ms":10,"fallback_reason":"quic_timeout","selected_pair":{"local_type":"unknown","remote_type":"unknown","family":"unknown"}}}`,
		},
		{
			name: "invalid_family",
			raw:  `{"type":"attribution","lease_id":"sl-1","fence":1,"attribution":{"negotiate_ms":10,"selected_pair":{"local_type":"host","remote_type":"srflx","family":"ip4-custom"}}}`,
		},
		{
			name: "negative_duration",
			raw:  `{"type":"attribution","lease_id":"sl-1","fence":1,"attribution":{"negotiate_ms":-5,"selected_pair":{"local_type":"unknown","remote_type":"unknown","family":"unknown"}}}`,
		},
		{
			name: "oversized_candidate_count",
			raw:  `{"type":"attribution","lease_id":"sl-1","fence":1,"attribution":{"negotiate_ms":5,"candidates":{"collected":{"ipv4":{"host":9999}}},"selected_pair":{"local_type":"unknown","remote_type":"unknown","family":"unknown"}}}`,
		},
		{
			name: "attribution_with_unrelated_nonce",
			raw:  `{"type":"attribution","lease_id":"sl-1","fence":1,"nonce":"abc","attribution":{"negotiate_ms":5,"selected_pair":{"local_type":"unknown","remote_type":"unknown","family":"unknown"}}}`,
		},
		{
			name: "attribution_with_unrelated_path",
			raw:  `{"type":"attribution","lease_id":"sl-1","fence":1,"path":"relay","attribution":{"negotiate_ms":5,"selected_pair":{"local_type":"unknown","remote_type":"unknown","family":"unknown"}}}`,
		},
		{
			name: "attribution_with_unrelated_cause",
			raw:  `{"type":"attribution","lease_id":"sl-1","fence":1,"cause":"caller_released","attribution":{"negotiate_ms":5,"selected_pair":{"local_type":"unknown","remote_type":"unknown","family":"unknown"}}}`,
		},
		{
			name: "commit_with_unexpected_attribution",
			raw:  `{"type":"commit","lease_id":"sl-1","fence":1,"path":"relay","epoch":1,"attribution":{"negotiate_ms":5,"selected_pair":{"local_type":"unknown","remote_type":"unknown","family":"unknown"}}}`,
		},
		{
			name: "challenge_with_unexpected_attribution",
			raw:  `{"type":"challenge","nonce":"abc","attempt":1,"attribution":{"negotiate_ms":5,"selected_pair":{"local_type":"unknown","remote_type":"unknown","family":"unknown"}}}`,
		},
		{
			name: "caller_released_with_unexpected_attribution",
			raw:  `{"type":"caller_released","lease_id":"sl-1","fence":1,"attribution":{"negotiate_ms":5,"selected_pair":{"local_type":"unknown","remote_type":"unknown","family":"unknown"}}}`,
		},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decodeCtlMessage([]byte(tc.raw)); err == nil {
				t.Fatalf("decodeCtlMessage unexpectedly accepted %s", tc.name)
			}
		})
	}
}

func TestSessionCtlAttributionRoundTripAndGuards(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	p := buildPairedDirectSession(t, HostSessionOptions{RequireCommit: true}, RemoteSessionOptions{})
	defer func() {
		_ = p.rs.Close()
		_ = p.hs.Close()
	}()

	hostSess := p.hs.session
	callerSess := p.rs.session

	// Pre-Commit attribution MUST be ignored by Host.
	preAttr := PathAttribution{
		NegotiateMS:  999,
		SelectedPair: UnknownSelectedPair(),
	}
	if err := callerSess.sendCtlSync(ctx, CtlMessage{
		Type:        CtlTypeAttribution,
		LeaseID:     callerSess.leaseID,
		Fence:       callerSess.fence,
		Attribution: &preAttr,
	}); err != nil {
		t.Fatalf("send pre-commit attribution: %v", err)
	}

	// Complete Commit/CommitAck.
	if err := callerSess.SendCommit(ctx, callerSess.Path(), 1); err != nil {
		t.Fatalf("SendCommit: %v", err)
	}
	if _, _, err := hostSess.WaitCommit(ctx); err != nil {
		t.Fatalf("WaitCommit: %v", err)
	}
	if got := hostSess.PeerAttribution(); got != nil {
		t.Fatalf("pre-commit attribution was not ignored: %+v", got)
	}

	// Wrong generation attribution MUST be ignored.
	wrongGen := PathAttribution{NegotiateMS: 777, SelectedPair: UnknownSelectedPair()}
	if err := callerSess.sendCtlSync(ctx, CtlMessage{
		Type:        CtlTypeAttribution,
		LeaseID:     callerSess.leaseID,
		Fence:       callerSess.fence + 1,
		Attribution: &wrongGen,
	}); err != nil {
		t.Fatalf("send wrong-gen attribution: %v", err)
	}

	// Set Host's own attribution separately from Caller's.
	hostAttr := PathAttribution{
		NegotiateMS:     240,
		DirectAttemptMS: 220,
		Phases: PhaseMilestones{
			GatherMS:          15,
			FirstRemoteWaveMS: 30,
			ICESelectedMS:     90,
			QUICMS:            75,
			LaneAuthMS:        40,
			CommitMS:          12,
		},
		Candidates: CandidateCounts{
			Collected: CandidateFamilyCounts{IPv4: CandidateTypeCounts{Host: 2, Srflx: 1}},
			Sent:      CandidateFamilyCounts{IPv4: CandidateTypeCounts{Host: 2, Srflx: 1}},
			Accepted:  CandidateFamilyCounts{IPv4: CandidateTypeCounts{Host: 1, Srflx: 1}},
		},
		SelectedPair: SelectedPairAttribution{
			LocalType:  CandidateTypeHost,
			RemoteType: CandidateTypeSrflx,
			Family:     AddrFamilyIPv4,
		},
	}
	hostSess.SetLocalAttribution(hostAttr)

	// Caller sends its post-Commit attribution over ctl.
	callerAttr := PathAttribution{
		NegotiateMS:     310,
		DirectAttemptMS: 295,
		Phases: PhaseMilestones{
			GatherMS:          22,
			FirstRemoteWaveMS: 35,
			ICESelectedMS:     105,
			QUICMS:            85,
			LaneAuthMS:        45,
			CommitMS:          14,
		},
		Candidates: CandidateCounts{
			Collected: CandidateFamilyCounts{IPv4: CandidateTypeCounts{Host: 1, Srflx: 1}},
			Sent:      CandidateFamilyCounts{IPv4: CandidateTypeCounts{Host: 1, Srflx: 1}},
			Accepted:  CandidateFamilyCounts{IPv4: CandidateTypeCounts{Host: 2, Srflx: 1}},
		},
		SelectedPair: SelectedPairAttribution{
			LocalType:  CandidateTypeSrflx,
			RemoteType: CandidateTypeHost,
			Family:     AddrFamilyIPv4,
		},
	}
	if err := callerSess.SendAttribution(ctx, callerAttr); err != nil {
		t.Fatalf("SendAttribution: %v", err)
	}

	// Second post-Commit attribution MUST NOT overwrite the first.
	secondAttr := PathAttribution{NegotiateMS: 5555, SelectedPair: UnknownSelectedPair()}
	_ = callerSess.sendCtlSync(ctx, CtlMessage{
		Type:        CtlTypeAttribution,
		LeaseID:     callerSess.leaseID,
		Fence:       callerSess.fence,
		Attribution: &secondAttr,
	})

	gotPeer, ok := hostSess.WaitPeerAttribution(ctx)
	if !ok {
		t.Fatal("WaitPeerAttribution returned false")
	}
	if gotPeer != callerAttr {
		t.Fatalf("host PeerAttribution mismatch:\ngot:  %+v\nwant: %+v", gotPeer, callerAttr)
	}

	hostRep := hostSess.CloseReport()
	if hostRep.NegotiateMS != hostAttr.NegotiateMS || hostRep.DirectAttemptMS != hostAttr.DirectAttemptMS {
		t.Fatalf("host CloseReport durations mismatch: %+v", hostRep)
	}
	if hostRep.Attribution == nil || *hostRep.Attribution != hostAttr {
		t.Fatalf("host CloseReport.Attribution mismatch: %+v", hostRep.Attribution)
	}
	if hostRep.PeerAttribution == nil || *hostRep.PeerAttribution != callerAttr {
		t.Fatalf("host CloseReport.PeerAttribution mismatch: %+v", hostRep.PeerAttribution)
	}

	callerRep := callerSess.CloseReport()
	if callerRep.Attribution == nil || *callerRep.Attribution != callerAttr {
		t.Fatalf("caller CloseReport.Attribution mismatch: %+v", callerRep.Attribution)
	}
	if callerRep.PeerAttribution != nil {
		t.Fatalf("caller CloseReport.PeerAttribution should be nil, got %+v", callerRep.PeerAttribution)
	}
}

func TestSessionTeardownNeverBlocksWithoutPeerAttribution(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	p := buildPairedDirectSession(t, HostSessionOptions{RequireCommit: true}, RemoteSessionOptions{})
	if err := p.rs.session.SendCommit(ctx, p.rs.session.Path(), 1); err != nil {
		t.Fatalf("SendCommit: %v", err)
	}
	if _, _, err := p.hs.session.WaitCommit(ctx); err != nil {
		t.Fatalf("WaitCommit: %v", err)
	}

	// Tear down immediately without Caller ever sending attribution.
	start := time.Now()
	if err := p.rs.NotifyCallerReleased(ctx, "done"); err != nil {
		t.Fatalf("NotifyCallerReleased: %v", err)
	}
	_ = p.rs.Close()
	_ = p.hs.Close()
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("teardown took %s without peer attribution", elapsed)
	}
	rep := p.hs.CloseReport()
	if rep.PeerAttribution != nil {
		t.Fatalf("expected nil PeerAttribution when omitted, got %+v", rep.PeerAttribution)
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

func TestCtlAttributionRoleAndPostCommitEnforcement(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	p := buildPairedDirectSession(t, HostSessionOptions{RequireCommit: true}, RemoteSessionOptions{})
	defer func() {
		_ = p.rs.Close()
		_ = p.hs.Close()
	}()

	attr := PathAttribution{NegotiateMS: 42, SelectedPair: UnknownSelectedPair()}

	// Caller cannot SendAttribution or EnqueueAttribution before Commit.
	if err := p.rs.session.SendAttribution(ctx, attr); err == nil {
		t.Fatal("Caller SendAttribution succeeded before Commit")
	}
	if err := p.rs.session.EnqueueAttribution(attr); err == nil {
		t.Fatal("Caller EnqueueAttribution succeeded before Commit")
	}

	// Commit session.
	if err := p.rs.session.SendCommit(ctx, p.rs.session.Path(), 1); err != nil {
		t.Fatalf("SendCommit: %v", err)
	}
	if _, _, err := p.hs.session.WaitCommit(ctx); err != nil {
		t.Fatalf("WaitCommit: %v", err)
	}

	// Host cannot SendAttribution or EnqueueAttribution (Caller-only).
	if err := p.hs.session.SendAttribution(ctx, attr); err == nil {
		t.Fatal("Host SendAttribution succeeded; must be Caller-only")
	}
	if err := p.hs.session.EnqueueAttribution(attr); err == nil {
		t.Fatal("Host EnqueueAttribution succeeded; must be Caller-only")
	}

	// Even if a misbehaving Host injects a raw CtlTypeAttribution on ctl,
	// Caller's ctlReadLoop MUST ignore it (Owner-only receive).
	if err := p.hs.session.sendCtlSync(ctx, CtlMessage{
		Type:        CtlTypeAttribution,
		LeaseID:     p.hs.session.leaseID,
		Fence:       p.hs.session.fence,
		Attribution: &attr,
	}); err != nil {
		t.Fatalf("host raw attribution write: %v", err)
	}
	// Follow with a synchronous challenge/ack barrier (SendProgress) to ensure
	// Caller's ctlReadLoop has drained the preceding record.
	if err := p.rs.session.EnqueueAttribution(attr); err != nil {
		t.Fatalf("Caller EnqueueAttribution: %v", err)
	}
	if _, ok := p.hs.session.WaitPeerAttribution(ctx); !ok {
		t.Fatal("Host did not receive Caller EnqueueAttribution")
	}
	if got := p.rs.session.PeerAttribution(); got != nil {
		t.Fatalf("Caller accepted Host-sent attribution: %+v", got)
	}
}

func TestEnqueueAttributionStalledPeerDoesNotBlockStartupOrTeardown(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	p := buildPairedDirectSession(t, HostSessionOptions{RequireCommit: true}, RemoteSessionOptions{})
	defer func() {
		_ = p.rs.Close()
		_ = p.hs.Close()
	}()

	if err := p.rs.session.SendCommit(ctx, p.rs.session.Path(), 1); err != nil {
		t.Fatalf("SendCommit: %v", err)
	}
	if _, _, err := p.hs.session.WaitCommit(ctx); err != nil {
		t.Fatalf("WaitCommit: %v", err)
	}

	// Simulate peer stopping reads on ctl right after CommitAck: block writes on
	// Caller's ctl transport until the conn is closed.
	p.cCtl.SetOnWrite(func(_ []byte) (int, error, bool) {
		<-p.cCtl.closedCh
		return 0, io.ErrClosedPipe, true
	})

	start := time.Now()
	if err := p.rs.session.EnqueueAttribution(PathAttribution{
		NegotiateMS:  123,
		SelectedPair: UnknownSelectedPair(),
	}); err != nil {
		t.Fatalf("EnqueueAttribution: %v", err)
	}
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Fatalf("EnqueueAttribution blocked startup for %s", d)
	}
	if got := p.rs.session.LocalAttribution(); got == nil || got.NegotiateMS != 123 {
		t.Fatalf("LocalAttribution not recorded immediately: %+v", got)
	}

	// Terminal release remains strictly bounded and teardown completes cleanly.
	termCtx, termCancel := context.WithTimeout(ctx, 120*time.Millisecond)
	termStart := time.Now()
	err := p.rs.NotifyCallerReleased(termCtx, "done")
	termCancel()
	if err == nil {
		t.Fatal("expected bounded timeout on stalled ctl peer")
	}
	if d := time.Since(termStart); d > 500*time.Millisecond {
		t.Fatalf("NotifyCallerReleased exceeded bound on stalled ctl: %s", d)
	}

	closeStart := time.Now()
	_ = p.rs.Close()
	_ = p.hs.Close()
	if d := time.Since(closeStart); d > 1*time.Second {
		t.Fatalf("Close() stalled after stalled attribution: %s", d)
	}
}

func TestForbidCommitIfUncommittedAtomicity(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Case 1: Forbid before Commit -> returns true, subsequent Commit rejected.
	p1 := buildPairedDirectSession(t, HostSessionOptions{RequireCommit: true}, RemoteSessionOptions{})
	if !p1.hs.session.ForbidCommitIfUncommitted() {
		t.Fatal("expected ForbidCommitIfUncommitted=true before Commit")
	}
	cctx, ccancel := context.WithTimeout(ctx, 150*time.Millisecond)
	err := p1.rs.session.SendCommit(cctx, p1.rs.session.Path(), 1)
	ccancel()
	if err == nil {
		t.Fatal("expected SendCommit to fail after Host ForbidCommitIfUncommitted")
	}
	if _, _, committed := p1.hs.session.Committed(); committed {
		t.Fatal("Host unexpectedly marked committed after ForbidCommitIfUncommitted")
	}
	_ = p1.rs.Close()
	_ = p1.hs.Close()

	// Case 2: Commit wins first -> ForbidCommitIfUncommitted returns false.
	p2 := buildPairedDirectSession(t, HostSessionOptions{RequireCommit: true}, RemoteSessionOptions{})
	if err := p2.rs.session.SendCommit(ctx, p2.rs.session.Path(), 1); err != nil {
		t.Fatalf("SendCommit: %v", err)
	}
	if _, _, err := p2.hs.session.WaitCommit(ctx); err != nil {
		t.Fatalf("WaitCommit: %v", err)
	}
	if p2.hs.session.ForbidCommitIfUncommitted() {
		t.Fatal("ForbidCommitIfUncommitted returned true after Commit already won")
	}
	_ = p2.rs.Close()
	_ = p2.hs.Close()
}
