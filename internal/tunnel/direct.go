package tunnel

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

// TransportMode selects the remote data-plane transport policy (spec §2).
type TransportMode string

const (
	TransportAuto  TransportMode = "auto"
	TransportP2P   TransportMode = "p2p"
	TransportRelay TransportMode = "relay"
)

// PathKind classifies observed underlay path evidence (spec §2, C7, G3).
type PathKind string

const (
	PathDirect         PathKind = "direct"
	PathRelay          PathKind = "relay"
	PathTailscaleRelay PathKind = "tailscale_relay"
	PathUnknown        PathKind = "unknown"
	PathMixed          PathKind = "mixed"
)

const (
	// DefaultDirectDiscoveryBound bounds how long p2p/auto waits for a direct
	// UDP underlay path to form before failing (p2p) or falling back to the
	// Goal 04 wss relay (auto).
	DefaultDirectDiscoveryBound = 5 * time.Second
	// DefaultPathSampleInterval controls how often PathObserver samples the
	// underlay during an active direct session.
	DefaultPathSampleInterval = 250 * time.Millisecond
	// DefaultDirectKeepAlive bounds how quickly a blackholed direct UDP path is
	// detected so an in-flight install fails promptly without hanging or replaying.
	DefaultDirectKeepAlive = 5 * time.Second

	directAdmissionTimeout = 5 * time.Second
	maxDirectAdmissionSize = 4096
)

// UnderlaySnapshot is one point-in-time observation of the transport underlay
// for a peer. For tsnet, CurAddr is ipnstate.PeerStatus.CurAddr, PeerRelay is
// PeerStatus.PeerRelay, and HomeDERP is PeerStatus.Relay (which remains set
// even on direct UDP paths and is therefore NOT the directness test).
type UnderlaySnapshot struct {
	CurAddr    string    `json:"cur_addr,omitempty"`
	PeerRelay  string    `json:"peer_relay,omitempty"`
	HomeDERP   string    `json:"home_derp,omitempty"`
	Active     bool      `json:"active,omitempty"`
	ObservedAt time.Time `json:"observed_at,omitempty"`
}

// ClassifyUnderlay determines the observed path strictly from underlay
// evidence (spec §2, C7, G3):
//   - PathDirect requires a populated CurAddr AND an empty PeerRelay.
//     HomeDERP (PeerStatus.Relay) stays populated on direct paths and is ignored
//     once directness is confirmed.
//   - PathTailscaleRelay covers both Tailscale peer relays (PeerRelay != "")
//     and DERP relays (CurAddr == "" with HomeDERP != "").
//   - PathUnknown when no endpoint or relay evidence is observed.
func ClassifyUnderlay(s UnderlaySnapshot) PathKind {
	cur := strings.TrimSpace(s.CurAddr)
	peerRelay := strings.TrimSpace(s.PeerRelay)
	homeDERP := strings.TrimSpace(s.HomeDERP)
	if cur != "" && peerRelay == "" {
		return PathDirect
	}
	if peerRelay != "" || homeDERP != "" {
		return PathTailscaleRelay
	}
	return PathUnknown
}

// IsDirect reports whether s proves a direct UDP underlay path.
func (s UnderlaySnapshot) IsDirect() bool {
	return ClassifyUnderlay(s) == PathDirect
}

// PathSwitch records an observed transition between consecutive underlay samples.
type PathSwitch struct {
	At        time.Time `json:"at"`
	From      PathKind  `json:"from"`
	To        PathKind  `json:"to"`
	CurAddr   string    `json:"cur_addr,omitempty"`
	PeerRelay string    `json:"peer_relay,omitempty"`
}

// PathInterval describes a time span between consecutive underlay observations.
// Polling cannot prove which path carried every byte between samples, so gaps
// are explicitly labeled "unknown_between_samples" (same endpoints) or "mixed"
// (different path kinds across the gap) (spec §2, C7).
type PathInterval struct {
	Start     time.Time `json:"start"`
	End       time.Time `json:"end"`
	Path      PathKind  `json:"path"`
	Certainty string    `json:"certainty"` // "observed_sample" | "unknown_between_samples" | "mixed"
}

// TransportReport summarizes how a remote session's transport was negotiated
// and what underlay evidence and switches were observed.
type TransportReport struct {
	Requested              TransportMode     `json:"requested"`
	Selected               TransportMode     `json:"selected,omitempty"`
	FallbackReason         string            `json:"fallback_reason,omitempty"`
	DirectPolicyBlocked    string            `json:"direct_policy_blocked,omitempty"`
	DirectDiscoveryMs      int64             `json:"direct_discovery_ms,omitempty"`
	Underlay               UnderlaySnapshot  `json:"underlay,omitempty"`
	HasUnderlay            bool              `json:"has_underlay,omitempty"`
	RejectedDirectUnderlay *UnderlaySnapshot `json:"rejected_direct_underlay,omitempty"`
	ObservedSwitches       []PathSwitch      `json:"observed_switches,omitempty"`
	Intervals              []PathInterval    `json:"intervals,omitempty"`
	UnknownIntervals       int               `json:"unknown_intervals,omitempty"`
	MixedIntervals         int               `json:"mixed_intervals,omitempty"`
	SampleCount            int               `json:"sample_count,omitempty"`
	UDPSockets             []string          `json:"udp_sockets,omitempty"`
}

func snapshotToMeta(s UnderlaySnapshot) *envelope.UnderlayEvidenceMeta {
	kind := ClassifyUnderlay(s)
	obs := ""
	if !s.ObservedAt.IsZero() {
		obs = s.ObservedAt.UTC().Format(time.RFC3339Nano)
	}
	return &envelope.UnderlayEvidenceMeta{
		Path:       string(kind),
		Direct:     kind == PathDirect,
		CurAddr:    s.CurAddr,
		PeerRelay:  s.PeerRelay,
		HomeDERP:   s.HomeDERP,
		Active:     s.Active,
		ObservedAt: obs,
	}
}

// ToEnvelopeMeta converts r into the wire meta.transport payload (spec §2).
func (r *TransportReport) ToEnvelopeMeta() *envelope.TransportMeta {
	if r == nil {
		return nil
	}
	m := &envelope.TransportMeta{
		Requested:           string(r.Requested),
		Selected:            string(r.Selected),
		FallbackReason:      r.FallbackReason,
		DirectPolicyBlocked: r.DirectPolicyBlocked,
		DirectDiscoveryMs:   r.DirectDiscoveryMs,
		UnknownIntervals:    r.UnknownIntervals,
		MixedIntervals:      r.MixedIntervals,
		SampleCount:         r.SampleCount,
		UDPSockets:          append([]string(nil), r.UDPSockets...),
	}
	if r.Selected == TransportRelay {
		m.Underlay = &envelope.UnderlayEvidenceMeta{
			Path:   string(PathRelay),
			Direct: false,
		}
		if r.RejectedDirectUnderlay != nil {
			m.RejectedDirectUnderlay = snapshotToMeta(*r.RejectedDirectUnderlay)
		}
	} else if r.HasUnderlay {
		m.Underlay = snapshotToMeta(r.Underlay)
	} else if r.RejectedDirectUnderlay != nil {
		m.RejectedDirectUnderlay = snapshotToMeta(*r.RejectedDirectUnderlay)
	}
	for _, sw := range r.ObservedSwitches {
		m.ObservedSwitches = append(m.ObservedSwitches, envelope.PathSwitchMeta{
			At:        sw.At.UTC().Format(time.RFC3339Nano),
			From:      string(sw.From),
			To:        string(sw.To),
			CurAddr:   sw.CurAddr,
			PeerRelay: sw.PeerRelay,
		})
	}
	for _, iv := range r.Intervals {
		m.Intervals = append(m.Intervals, envelope.PathIntervalMeta{
			Start:     iv.Start.UTC().Format(time.RFC3339Nano),
			End:       iv.End.UTC().Format(time.RFC3339Nano),
			Path:      string(iv.Path),
			Certainty: iv.Certainty,
		})
	}
	return m
}

// PathObserver periodically samples the underlay during an active direct
// session, recording observed switches and marking inter-sample gaps as
// unknown_between_samples or mixed. When onNonDirect is set, any non-direct
// observation immediately triggers enforcement (closing the direct transport).
type PathObserver struct {
	probeFn  func(context.Context) (UnderlaySnapshot, error)
	interval time.Duration
	nowFn    func() time.Time

	mu            sync.Mutex
	samples       []UnderlaySnapshot
	onNonDirect   func(UnderlaySnapshot)
	policyBlocked string

	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
}

// SetOnNonDirect installs a callback invoked if a live direct session observes
// a non-direct underlay (e.g. Tailscale DERP or peer relay).
func (p *PathObserver) SetOnNonDirect(fn func(UnderlaySnapshot)) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.onNonDirect = fn
	p.mu.Unlock()
}

// NewPathObserver creates a PathObserver seeded with initial (when non-nil).
func NewPathObserver(
	initial *UnderlaySnapshot,
	probeFn func(context.Context) (UnderlaySnapshot, error),
	interval time.Duration,
	nowFn func() time.Time,
) *PathObserver {
	if nowFn == nil {
		nowFn = time.Now
	}
	if interval <= 0 {
		interval = DefaultPathSampleInterval
	}
	po := &PathObserver{
		probeFn:  probeFn,
		interval: interval,
		nowFn:    nowFn,
		done:     make(chan struct{}),
	}
	if initial != nil {
		cp := *initial
		if cp.ObservedAt.IsZero() {
			cp.ObservedAt = nowFn()
		}
		po.samples = append(po.samples, cp)
	}
	return po
}

// Start launches background polling until Stop() is called or parentCtx ends.
func (p *PathObserver) Start(parentCtx context.Context) {
	if p == nil || p.probeFn == nil {
		return
	}
	ctx, cancel := context.WithCancel(parentCtx)
	p.mu.Lock()
	if p.cancel != nil {
		p.mu.Unlock()
		cancel()
		return
	}
	p.cancel = cancel
	p.mu.Unlock()

	go func() {
		defer close(p.done)
		ticker := time.NewTicker(p.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				p.SampleNow(ctx)
			}
		}
	}()
}

// SampleNow takes one synchronous underlay sample and appends it to the history.
func (p *PathObserver) SampleNow(ctx context.Context) UnderlaySnapshot {
	if p == nil || p.probeFn == nil {
		return UnderlaySnapshot{}
	}
	probeCtx, cancel := context.WithTimeout(ctx, max(p.interval, 500*time.Millisecond))
	snap, err := p.probeFn(probeCtx)
	cancel()
	if err != nil {
		snap = UnderlaySnapshot{ObservedAt: p.nowFn()}
	} else if snap.ObservedAt.IsZero() {
		snap.ObservedAt = p.nowFn()
	}
	p.Record(snap)
	return snap
}

// Record appends an externally obtained sample to the observer's timeline.
func (p *PathObserver) Record(snap UnderlaySnapshot) {
	if p == nil {
		return
	}
	if snap.ObservedAt.IsZero() {
		snap.ObservedAt = p.nowFn()
	}
	var cb func(UnderlaySnapshot)
	p.mu.Lock()
	p.samples = append(p.samples, snap)
	if ClassifyUnderlay(snap) != PathDirect {
		if p.policyBlocked == "" {
			p.policyBlocked = "non_direct_underlay_observed:" + string(ClassifyUnderlay(snap))
		}
		cb = p.onNonDirect
	}
	p.mu.Unlock()
	if cb != nil {
		cb(snap)
	}
}

// Stop stops background polling and waits for the sampler goroutine to exit.
func (p *PathObserver) Stop() {
	if p == nil {
		return
	}
	p.once.Do(func() {
		p.mu.Lock()
		cancel := p.cancel
		p.mu.Unlock()
		if cancel != nil {
			cancel()
			<-p.done
		}
	})
}

// ApplyToReport merges all recorded samples, observed path switches, and
// unknown/mixed inter-sample intervals into dst.
func (p *PathObserver) ApplyToReport(dst *TransportReport) {
	if p == nil || dst == nil {
		return
	}
	p.mu.Lock()
	samples := append([]UnderlaySnapshot(nil), p.samples...)
	policyBlocked := p.policyBlocked
	p.mu.Unlock()

	if policyBlocked != "" && dst.DirectPolicyBlocked == "" {
		dst.DirectPolicyBlocked = policyBlocked
	}
	if len(samples) == 0 {
		return
	}
	dst.SampleCount = len(samples)
	dst.Underlay = samples[len(samples)-1]
	dst.HasUnderlay = true
	dst.ObservedSwitches = nil
	dst.Intervals = nil
	dst.UnknownIntervals = 0
	dst.MixedIntervals = 0

	firstKind := ClassifyUnderlay(samples[0])
	dst.Intervals = append(dst.Intervals, PathInterval{
		Start:     samples[0].ObservedAt,
		End:       samples[0].ObservedAt,
		Path:      firstKind,
		Certainty: "observed_sample",
	})

	for i := 1; i < len(samples); i++ {
		prev := samples[i-1]
		cur := samples[i]
		prevKind := ClassifyUnderlay(prev)
		curKind := ClassifyUnderlay(cur)

		if prevKind != curKind || prev.CurAddr != cur.CurAddr || prev.PeerRelay != cur.PeerRelay {
			dst.ObservedSwitches = append(dst.ObservedSwitches, PathSwitch{
				At:        cur.ObservedAt,
				From:      prevKind,
				To:        curKind,
				CurAddr:   cur.CurAddr,
				PeerRelay: cur.PeerRelay,
			})
		}

		if cur.ObservedAt.After(prev.ObservedAt) {
			if prevKind != curKind {
				dst.MixedIntervals++
				dst.Intervals = append(dst.Intervals, PathInterval{
					Start:     prev.ObservedAt,
					End:       cur.ObservedAt,
					Path:      PathMixed,
					Certainty: "mixed",
				})
			} else {
				dst.UnknownIntervals++
				dst.Intervals = append(dst.Intervals, PathInterval{
					Start:     prev.ObservedAt,
					End:       cur.ObservedAt,
					Path:      prevKind,
					Certainty: "unknown_between_samples",
				})
			}
		}
		dst.Intervals = append(dst.Intervals, PathInterval{
			Start:     cur.ObservedAt,
			End:       cur.ObservedAt,
			Path:      curKind,
			Certainty: "observed_sample",
		})
	}
}

// DirectAdmissionHeader is the unencrypted routing preamble written on a dialed
// direct overlay connection so the host can look up the live active lease
// generation BEFORE running the mutually authenticated E2EE handshake.
// Possession of a tailnet IP never grants access: the host requires BOTH a live
// (lease_id, fence) AND full E2EE key/signature verification.
type DirectAdmissionHeader struct {
	Version  int    `json:"v"`
	LeaseID  string `json:"lease_id"`
	Fence    uint64 `json:"fence"`
	Channel  string `json:"channel"`
	StreamID uint32 `json:"stream_id"`
}

// WriteDirectAdmission writes hdr as a length-prefixed JSON frame on conn.
func WriteDirectAdmission(ctx context.Context, conn net.Conn, hdr DirectAdmissionHeader) error {
	if conn == nil {
		return envelope.New(envelope.CodeInvalidInput, "nil direct conn")
	}
	if hdr.Version == 0 {
		hdr.Version = frameVersion
	}
	raw, err := json.Marshal(hdr)
	if err != nil {
		return envelope.New(envelope.CodeInternal, "marshal direct admission header: %v", err)
	}
	if len(raw) > maxDirectAdmissionSize {
		return envelope.New(envelope.CodeInvalidInput, "direct admission header too large")
	}
	dl := time.Now().Add(directAdmissionTimeout)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
		dl = ctxDL
	}
	_ = conn.SetWriteDeadline(dl)
	doneCh := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(doneCh)
		_ = conn.SetWriteDeadline(time.Unix(1, 0))
	})
	defer func() {
		if !stop() {
			<-doneCh
		}
		_ = conn.SetWriteDeadline(time.Time{})
	}()
	return writeLengthPrefixed(conn, raw)
}

// ReadDirectAdmission reads and validates a DirectAdmissionHeader from conn.
func ReadDirectAdmission(ctx context.Context, conn net.Conn) (DirectAdmissionHeader, error) {
	if conn == nil {
		return DirectAdmissionHeader{}, envelope.New(envelope.CodeInvalidInput, "nil direct conn")
	}
	dl := time.Now().Add(directAdmissionTimeout)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
		dl = ctxDL
	}
	_ = conn.SetReadDeadline(dl)
	doneCh := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(doneCh)
		_ = conn.SetReadDeadline(time.Unix(1, 0))
	})
	defer func() {
		if !stop() {
			<-doneCh
		}
		_ = conn.SetReadDeadline(time.Time{})
	}()
	raw, err := readLengthPrefixed(conn, maxDirectAdmissionSize)
	if err != nil {
		return DirectAdmissionHeader{}, envelope.New(envelope.CodeTicketInvalid, "read direct admission header: %v", err)
	}
	var hdr DirectAdmissionHeader
	if err := json.Unmarshal(raw, &hdr); err != nil {
		return DirectAdmissionHeader{}, envelope.New(envelope.CodeTicketInvalid, "parse direct admission header: %v", err)
	}
	if hdr.Version != frameVersion || hdr.LeaseID == "" || hdr.Fence == 0 || hdr.Channel == "" {
		return DirectAdmissionHeader{}, envelope.New(envelope.CodeTicketInvalid, "malformed direct admission header")
	}
	return hdr, nil
}

// DirectDialer abstracts the caller's direct overlay stack (implemented by
// internal/tsnetdirect in production and fakes in unit tests). Keeping it an
// interface keeps internal/tunnel transitively free of os/exec and listeners.
type DirectDialer interface {
	// EnsureDirectUnderlay drives underlay discovery against targetAddr /
	// hostNodeKey for at most bound and returns the final observed snapshot.
	EnsureDirectUnderlay(ctx context.Context, targetAddr, hostNodeKey string, bound time.Duration) (UnderlaySnapshot, error)
	// DialDirect opens a stream to the host-signed overlay targetAddr.
	DialDirect(ctx context.Context, targetAddr string) (net.Conn, error)
	// ProbeUnderlay returns a fresh point-in-time underlay observation.
	ProbeUnderlay(ctx context.Context, hostNodeKey string) (UnderlaySnapshot, error)
	// UDPSockets reports any locally bound underlay UDP sockets.
	UDPSockets() []string
}

// AutoTransportConfig configures DialAutoTransport across relay, p2p, and auto.
type AutoTransportConfig struct {
	Mode                TransportMode
	Direct              DirectDialer
	Relay               MuxConfig
	PrepareRelay        func(ctx context.Context) error
	DiscoveryBound      time.Duration
	SampleInterval      time.Duration
	DirectKeepAlive     time.Duration
	AllowDisklessDirect bool
	Now                 func() time.Time
}

func (c AutoTransportConfig) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	if c.Relay.Now != nil {
		return c.Relay.Now()
	}
	return time.Now()
}

func (c AutoTransportConfig) discoveryBound() time.Duration {
	if c.DiscoveryBound > 0 {
		return c.DiscoveryBound
	}
	return DefaultDirectDiscoveryBound
}

// DialAutoTransport negotiates the remote data-plane transport according to
// spec §2:
//   - TransportRelay uses the Goal 04 wss relay directly.
//   - TransportP2P waits at most DiscoveryBound for underlay evidence of a
//     direct UDP path (CurAddr != "" && PeerRelay == "") and fails explicitly
//     if none forms or if only a Tailscale-relayed path (DERP / peer relay) is
//     available.
//   - TransportAuto performs the same bounded direct check and falls back to
//     the Goal 04 wss relay whenever a direct path cannot be established —
//     NEVER riding a Tailscale-relayed path.
//   - Diskless callers without AllowDisklessDirect (ephemeral in-memory tsnet)
//     are confined to the Goal 04 wss relay.
func DialAutoTransport(
	ctx context.Context,
	ticket *Ticket,
	auth CallerAuth,
	cfg AutoTransportConfig,
) (StreamTransport, *TransportReport, *PathObserver, error) {
	if err := VerifyTicket(ticket, auth.ExpectedHostPub, cfg.now()); err != nil {
		return nil, nil, nil, err
	}
	mode := cfg.Mode
	if mode == "" {
		mode = TransportRelay
	}
	report := &TransportReport{
		Requested: mode,
	}

	switch mode {
	case TransportRelay:
		tr, err := DialCallerTransport(ctx, ticket, auth, cfg.Relay)
		if err != nil {
			return nil, nil, nil, err
		}
		report.Selected = TransportRelay
		return tr, report, nil, nil

	case TransportP2P, TransportAuto:
		// Diskless callers stay confined to the Goal 04 wss relay unless an
		// ephemeral in-memory tsnet enrollment is explicitly active (spec §2.1).
		if ticket.Diskless && !cfg.AllowDisklessDirect {
			if mode == TransportP2P {
				return nil, nil, nil, envelope.New(
					envelope.CodeCapabilityUnsupported,
					"diskless caller has no ephemeral direct enrollment and is confined to the wss relay",
				).WithDetails(map[string]any{
					"requested": string(mode),
					"reason":    "diskless_caller_confined_to_relay",
				})
			}
			return dialRelayFallback(ctx, ticket, auth, cfg, report, "diskless_caller_confined_to_relay", nil)
		}

		if cfg.Direct == nil || strings.TrimSpace(ticket.DirectAddr) == "" {
			reason := "direct_transport_not_configured"
			if cfg.Direct != nil && strings.TrimSpace(ticket.DirectAddr) == "" {
				reason = "host_direct_endpoint_not_advertised"
			}
			if mode == TransportP2P {
				return nil, nil, nil, envelope.New(
					envelope.CodeCapabilityUnsupported,
					"direct p2p transport unavailable (%s)",
					reason,
				).WithDetails(map[string]any{
					"requested": string(mode),
					"reason":    reason,
				})
			}
			return dialRelayFallback(ctx, ticket, auth, cfg, report, reason, nil)
		}

		bound := cfg.discoveryBound()
		start := cfg.now()
		discCtx, discCancel := context.WithTimeout(ctx, bound)
		snap, discErr := cfg.Direct.EnsureDirectUnderlay(discCtx, ticket.DirectAddr, ticket.DirectNodeKey, bound)
		discCancel()
		elapsed := cfg.now().Sub(start)
		if elapsed < 0 {
			elapsed = 0
		}
		report.DirectDiscoveryMs = elapsed.Milliseconds()
		if snap.ObservedAt.IsZero() {
			snap.ObservedAt = cfg.now()
		}
		kind := ClassifyUnderlay(snap)

		if discErr != nil || kind != PathDirect {
			reason := "direct_discovery_timeout"
			if kind == PathTailscaleRelay {
				reason = "tailscale_relayed_path_rejected"
			} else if discErr != nil && ctx.Err() != nil {
				return nil, nil, nil, ctx.Err()
			} else if discErr != nil && kind == PathUnknown {
				reason = "direct_discovery_failed"
			}
			if mode == TransportP2P {
				return nil, nil, nil, directFailedError(mode, reason, bound, snap, discErr)
			}
			return dialRelayFallback(ctx, ticket, auth, cfg, report, reason, &snap)
		}

		// Underlay proved direct; open the overlay stream to the host-signed
		// DirectAddr and complete the E2EE + fence-bound handshake.
		dialCtx, dialCancel := context.WithTimeout(ctx, handshakeTimeout)
		conn, derr := cfg.Direct.DialDirect(dialCtx, ticket.DirectAddr)
		if derr != nil {
			dialCancel()
			if mode == TransportP2P {
				return nil, nil, nil, directFailedError(mode, "direct_dial_failed", bound, snap, derr)
			}
			return dialRelayFallback(ctx, ticket, auth, cfg, report, "direct_dial_failed", &snap)
		}

		if werr := WriteDirectAdmission(dialCtx, conn, DirectAdmissionHeader{
			Version:  frameVersion,
			LeaseID:  ticket.LeaseID,
			Fence:    ticket.Fence,
			Channel:  "mux-0",
			StreamID: 0,
		}); werr != nil {
			dialCancel()
			_ = conn.Close()
			if mode == TransportP2P {
				return nil, nil, nil, werr
			}
			return dialRelayFallback(ctx, ticket, auth, cfg, report, "direct_admission_failed", &snap)
		}

		enc, herr := HandshakeCallerConn(dialCtx, conn, ticket, auth, "mux-0", 0, cfg.now())
		dialCancel()
		if herr != nil {
			_ = conn.Close()
			if mode == TransportP2P || isAuthOrPolicyFailure(herr) {
				return nil, nil, nil, herr
			}
			return dialRelayFallback(ctx, ticket, auth, cfg, report, "direct_handshake_failed", &snap)
		}

		// Re-check underlay evidence immediately after handshake so a session
		// that silently downgraded onto DERP or a peer relay during handshake
		// is rejected rather than misreported as direct.
		probeCtx, probeCancel := context.WithTimeout(ctx, 2*time.Second)
		postSnap, perr := cfg.Direct.ProbeUnderlay(probeCtx, ticket.DirectNodeKey)
		probeCancel()
		if postSnap.ObservedAt.IsZero() {
			postSnap.ObservedAt = cfg.now()
		}
		if perr != nil || ClassifyUnderlay(postSnap) != PathDirect {
			_ = enc.Close()
			reason := "tailscale_relayed_path_rejected"
			if perr != nil || ClassifyUnderlay(postSnap) == PathUnknown {
				reason = "direct_underlay_unconfirmed"
			}
			if mode == TransportP2P {
				return nil, nil, nil, directFailedError(mode, reason, bound, postSnap, perr)
			}
			return dialRelayFallback(ctx, ticket, auth, cfg, report, reason, &postSnap)
		}

		ka := cfg.DirectKeepAlive
		if ka == 0 {
			ka = DefaultDirectKeepAlive
		} else if ka < 0 {
			ka = 0
		}
		tr, yerr := newYamuxTransportWithKeepAlive(enc, true, cfg.Relay.yamuxWindow(), ka)
		if yerr != nil {
			_ = enc.Close()
			return nil, nil, nil, yerr
		}

		report.Selected = TransportP2P
		report.Underlay = postSnap
		report.HasUnderlay = true
		report.UDPSockets = cfg.Direct.UDPSockets()

		observer := NewPathObserver(&postSnap, func(pctx context.Context) (UnderlaySnapshot, error) {
			return cfg.Direct.ProbeUnderlay(pctx, ticket.DirectNodeKey)
		}, cfg.SampleInterval, cfg.Now)
		observer.SetOnNonDirect(func(_ UnderlaySnapshot) {
			_ = tr.Close()
		})
		observer.ApplyToReport(report)
		return tr, report, observer, nil

	default:
		return nil, nil, nil, envelope.New(envelope.CodeInvalidInput, "unknown transport mode %q", mode)
	}
}

func dialRelayFallback(
	ctx context.Context,
	ticket *Ticket,
	auth CallerAuth,
	cfg AutoTransportConfig,
	report *TransportReport,
	reason string,
	lastSnap *UnderlaySnapshot,
) (StreamTransport, *TransportReport, *PathObserver, error) {
	if lastSnap != nil {
		cp := *lastSnap
		report.RejectedDirectUnderlay = &cp
	}
	report.FallbackReason = reason
	if cfg.PrepareRelay != nil {
		if err := cfg.PrepareRelay(ctx); err != nil {
			return nil, report, nil, err
		}
	}
	tr, err := DialCallerTransport(ctx, ticket, auth, cfg.Relay)
	if err != nil {
		return nil, report, nil, err
	}
	report.Selected = TransportRelay
	return tr, report, nil, nil
}

func isAuthOrPolicyFailure(err error) bool {
	if err == nil {
		return false
	}
	switch envelope.As(err).Code {
	case envelope.CodeTicketInvalid,
		envelope.CodeApprovalBindingFailed,
		envelope.CodeFenceMismatch,
		envelope.CodeLeaseExpired,
		envelope.CodePreempted,
		envelope.CodeSuperseded,
		envelope.CodeCapabilityNotTrusted,
		envelope.CodeCapabilityUnsupported:
		return true
	}
	return false
}

func directFailedError(mode TransportMode, reason string, bound time.Duration, snap UnderlaySnapshot, cause error) error {
	kind := ClassifyUnderlay(snap)
	msg := fmt.Sprintf("direct %s path failed (%s; observed_path=%s, discovery_bound=%s)", mode, reason, kind, bound)
	if cause != nil {
		msg += ": " + cause.Error()
	}
	return envelope.New(envelope.CodeBrokerUnreachable, "%s", msg).WithDetails(map[string]any{
		"requested":          string(mode),
		"reason":             reason,
		"observed_path":      string(kind),
		"cur_addr":           snap.CurAddr,
		"peer_relay":         snap.PeerRelay,
		"home_derp":          snap.HomeDERP,
		"discovery_bound_ms": bound.Milliseconds(),
	})
}

// AcceptHostDirectTransport authenticates an inbound direct overlay stream
// against auth (HostAuth with live CheckFence) and wraps it in a yamux server
// StreamTransport sharing the exact same HostSession & HostBridge pipeline as
// the Goal 04 wss relay.
func AcceptHostDirectTransport(
	ctx context.Context,
	conn net.Conn,
	adm DirectAdmissionHeader,
	auth HostAuth,
	windowSize uint32,
) (StreamTransport, error) {
	if conn == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "nil direct conn")
	}
	if auth.Ticket == nil {
		return nil, envelope.New(envelope.CodeInternal, "missing host ticket for direct admission")
	}
	if adm.Version != frameVersion || adm.LeaseID != auth.Ticket.LeaseID || adm.Fence != auth.Ticket.Fence || adm.Channel != "mux-0" || adm.StreamID != 0 {
		return nil, envelope.New(envelope.CodeFenceMismatch, "direct admission lease/fence/channel mismatch")
	}
	if windowSize == 0 {
		windowSize = DefaultYamuxWindow
	}
	enc, err := HandshakeHostConn(ctx, conn, auth, adm.Channel, adm.StreamID)
	if err != nil {
		return nil, err
	}
	return newYamuxTransportWithKeepAlive(enc, false, windowSize, DefaultDirectKeepAlive)
}
