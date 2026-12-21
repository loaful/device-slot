package cli

import (
	"context"
	"maps"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
)

type callerLinkParams struct {
	ticket  *tunnel.Ticket
	secret  *lend.CallerSecret
	grant   *lend.Grant
	dialer  tunnel.DataChannelDialer
	forced  lend.TransportMode
	leaseDL *tunnel.DualDeadline
	ctlDL   *tunnel.DualDeadline
	now     func() time.Time
	nowMono func() time.Duration
	// direct and neg build direct recovery (forced direct, auto); direct is
	// nil when no direct provider is wired.
	direct lend.DirectProvider
	neg    lend.CallerNegotiateParams
}

// newCallerLink wraps the Caller's activation carrier in the lease-scoped
// session (v0.9.0 spec §6, §8). A lost carrier is replaced within the grace
// window: over the relay ladder (forced relay), over ICE signaled on the
// rendezvous ladder (forced direct: never relay data), or by racing the two
// at 0/700 ms (auto).
func newCallerLink(first *tunnel.Session, p callerLinkParams) *session.Link {
	auth := tunnel.CallerAuth{
		ExpectedHostPub:    p.grant.HostPubKey,
		DisklessX25519Priv: p.secret.CallerDataPriv,
		CheckDeadline:      p.leaseDL.Check,
		CtlCheckDeadline:   p.ctlDL.Check,
		Route:              p.grant.DataRouteID,
	}
	// Callers always sign CallerSig with C (a claim host requires it).
	auth.Ed25519Priv = p.secret.CallerPriv
	cfg := session.LinkConfig{
		Caller:        true,
		LeaseDeadline: func() time.Time { return time.Now().Add(p.leaseDL.Remaining()) },
		Admit:         p.leaseDL.Check,
	}
	ladder := func() tunnel.RelayRecovery {
		a := auth
		return tunnel.RelayRecovery{
			Ticket: p.ticket,
			Caller: &a,
			Mux:    tunnel.MuxConfig{DialData: p.dialer, Now: p.now, NowMono: p.nowMono},
		}
	}
	relay := func(ctx context.Context, r session.Round) (session.Carrier, error) {
		return ladder().Dial(ctx, r.RGens())
	}
	direct := func(ctx context.Context, r session.Round) (session.Carrier, error) {
		return lend.DirectRecovery{
			Ladder:   ladder(),
			Provider: p.direct,
			Params:   lend.CallerRecoveryParams(p.neg),
		}.Dial(ctx, r.RGens(), nil)
	}
	auto := func(ctx context.Context, r session.Round) (session.Carrier, error) {
		return lend.AutoRecovery{
			Direct: lend.DirectRecovery{Ladder: ladder(), Provider: p.direct, Params: lend.CallerRecoveryParams(p.neg)},
			Relay:  ladder(),
			Delay:  session.DefaultRaceDelay,
		}.Dial(ctx, r.RGens(), nil)
	}
	mode := effectiveTransport(p.forced, p.grant)
	cfg.Recover = callerRecoverFor(mode, p.direct != nil, relay, direct, auto)
	if len(governedPaths(mode, p.direct != nil)) > 1 {
		cfg.Candidate = func(ctx context.Context, r session.Round, path tunnel.PathKind) (session.Carrier, error) {
			rr := ladder()
			rr.Names = tunnel.CandidateNames(r.Candidate)
			if path == tunnel.PathRelay {
				return rr.Dial(ctx, r.RGens())
			}
			params := lend.CallerRecoveryParams(p.neg)
			params.Class = lend.CandidateClass(path)
			return lend.DirectRecovery{
				Ladder:   rr,
				Provider: p.direct,
				Params:   params,
			}.Dial(ctx, r.RGens(), nil)
		}
	}
	return session.NewLink(first, cfg)
}

// governedPaths are the paths the governor may move between (v0.9.0 spec
// §9): auto with a direct provider spans direct, the owner's TURN and
// relay (degrade order direct -> TURN -> relay; a TURN candidate on an
// owner without TURN fails at once and the next tier is prepared); forced
// direct stays within the direct tier (direct_p2p -> direct_lan, never
// TURN); forced relay and a lease without a direct provider have nothing
// to govern.
func governedPaths(mode lend.TransportMode, haveDirect bool) []tunnel.PathKind {
	switch {
	case !haveDirect || mode == lend.TransportRelay:
		return nil
	case mode == lend.TransportDirect:
		return []tunnel.PathKind{tunnel.PathDirectLAN, tunnel.PathDirectP2P}
	}
	return []tunnel.PathKind{tunnel.PathDirectLAN, tunnel.PathDirectP2P, tunnel.PathTurnUDP, tunnel.PathRelay}
}

// governorSiblingCapture opens the cross-tier capture gate. It stays false
// until the two-encoder real-hardware spike passed (Goal 02 BOUNDARIES):
// voluntary cross-tier cuts are refused and counted. Tests set it.
var governorSiblingCapture = false

// callerGovernorInputs are the governor's lease-local signals: the screen
// proxy's media-stall clock and discrete input latencies (nil without a
// screen) and the local interface digest (nil without a direct provider).
type callerGovernorInputs struct {
	Media      func() (time.Time, bool)
	KeySerial  func() time.Duration
	Viewing    func() bool
	InputAck   func() (time.Duration, int)
	Interfaces func() string
	// Tally reports and counts the governor's decisions (nil: none).
	Tally *governorTally
}

// borrowPathEvent is one governed path decision on stderr (zero-secret:
// path classes and closed enums only). A refused switch leaves the
// current path serving; refused counts the lease's refusals by reason.
type borrowPathEvent struct {
	Event   string         `json:"event"` // "borrow_path"
	LeaseID string         `json:"lease_id"`
	Action  string         `json:"action"` // "switched", "refused", or "deferred" (glitch_budget)
	Switch  string         `json:"switch"` // degrade, upgrade, stall, severe
	Path    string         `json:"path"`   // the path switched to, or the refused target
	Reason  string         `json:"reason,omitempty"`
	Refused map[string]int `json:"refused,omitempty"`
	// Deferred counts the lease's glitch-budget deferrals (spec §12): the
	// cut waits, warm, for a picture gap within 250 ms.
	Deferred int `json:"deferred,omitempty"`
}

// borrowGovernorSummary is the lease's governed decisions on borrow_ended.
type borrowGovernorSummary struct {
	Switched map[string]int `json:"switched,omitempty"`
	Refused  map[string]int `json:"refused,omitempty"`
	Deferred int            `json:"deferred,omitempty"`
}

// governorTally reports each governed crossing and refusal as a
// borrow_path event, counts them for borrow_ended, and sheds the screen
// backlog when a degrade is refused (spec §9: suppressed switches are
// reported, backlog is shed, and monitoring continues).
type governorTally struct {
	leaseID string
	emit    func(any)
	shed    func()

	mu       sync.Mutex
	switched map[string]int
	refused  map[string]int
	deferred int
}

func newGovernorTally(leaseID string, emit func(any), shed func()) *governorTally {
	return &governorTally{leaseID: leaseID, emit: emit, shed: shed, switched: map[string]int{}, refused: map[string]int{}}
}

func (t *governorTally) onAction(a session.Action) {
	if t == nil || a.Kind != session.ActSuppressed {
		return
	}
	if a.Reason == session.SuppressGlitchBudget {
		t.mu.Lock()
		t.deferred++
		n := t.deferred
		t.mu.Unlock()
		if a.Switch != session.SwitchUpgrade && t.shed != nil {
			t.shed() // the bad path keeps serving: skip its backlog
		}
		if t.emit != nil {
			t.emit(borrowPathEvent{Event: "borrow_path", LeaseID: t.leaseID, Action: "deferred", Switch: string(a.Switch), Path: string(a.Path), Reason: string(a.Reason), Deferred: n})
		}
		return
	}
	t.mu.Lock()
	t.refused[string(a.Reason)]++
	counts := maps.Clone(t.refused)
	t.mu.Unlock()
	if a.Switch != session.SwitchUpgrade && t.shed != nil {
		t.shed() // the bad path keeps serving: skip its backlog
	}
	if t.emit != nil {
		t.emit(borrowPathEvent{Event: "borrow_path", LeaseID: t.leaseID, Action: "refused", Switch: string(a.Switch), Path: string(a.Path), Reason: string(a.Reason), Refused: counts})
	}
}

func (t *governorTally) onSwitch(kind session.SwitchKind, path tunnel.PathKind, _ time.Time) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.switched[string(kind)]++
	t.mu.Unlock()
	if t.emit != nil {
		t.emit(borrowPathEvent{Event: "borrow_path", LeaseID: t.leaseID, Action: "switched", Switch: string(kind), Path: string(path)})
	}
}

// summary is nil when the governor decided nothing.
func (t *governorTally) summary() *borrowGovernorSummary {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.switched) == 0 && len(t.refused) == 0 && t.deferred == 0 {
		return nil
	}
	return &borrowGovernorSummary{Switched: maps.Clone(t.switched), Refused: maps.Clone(t.refused), Deferred: t.deferred}
}

// governorStopBound bounds how long a lease's end waits for the governor to
// return: a Switch in flight runs under its 5 s commit bound, which the
// cancel ends at once.
const governorStopBound = 6 * time.Second

// startCallerGovernor runs the Caller's governor over l for the lease.
func startCallerGovernor(ctx context.Context, l *session.Link, mode lend.TransportMode, haveDirect bool, in callerGovernorInputs) <-chan session.GovernorReport {
	out := make(chan session.GovernorReport, 1)
	paths := governedPaths(mode, haveDirect)
	if len(paths) < 2 {
		close(out)
		return out
	}
	cur := l.Current()
	upgrade := cur != nil && cur.Path() == tunnel.PathRelay
	go func() {
		out <- session.RunGovernor(ctx, l, session.GovernorRun{
			Paths:          paths,
			SiblingCapture: governorSiblingCapture,
			Media:          in.Media,
			KeySerial:      in.KeySerial,
			Viewing:        in.Viewing,
			InputAck:       in.InputAck,
			UpgradeOnStart: upgrade,
			Interfaces:     in.Interfaces,
			OnAction: func(a session.Action) {
				in.Tally.onAction(a)
				if governorObserver != nil {
					governorObserver(a)
				}
			},
			OnSwitch: in.Tally.onSwitch,
			OnBin:    governorBinObserver,
		})
	}()
	return out
}

// interfaceDigest is the governor's local interface-change signal through
// the direct provider (post-Grant, never under forced relay); nil when the
// provider has none.
func interfaceDigest(direct lend.DirectProvider, token lend.GrantedPath) func() string {
	w, ok := direct.(interface {
		LocalInterfaces(lend.GrantedPath) (string, error)
	})
	if !ok || !token.Valid() || token.EffectiveTransport() == lend.TransportRelay {
		return nil
	}
	return func() string {
		d, err := w.LocalInterfaces(token)
		if err != nil {
			return ""
		}
		return d
	}
}

// governorObserver and governorBinObserver observe governor actions and
// bins (tests).
var (
	governorObserver    func(session.Action)
	governorBinObserver func(candidate bool, path tunnel.PathKind, b session.Bin)
)

// effectiveTransport is the lease's negotiated transport mode.
func effectiveTransport(forced lend.TransportMode, grant *lend.Grant) lend.TransportMode {
	if grant != nil && grant.EffectiveTransport.Valid() {
		return grant.EffectiveTransport
	}
	if forced.Valid() {
		return forced
	}
	return lend.TransportAuto
}

// callerRecoverFor picks the Caller's recovery by transport mode. Without a
// direct provider, forced direct has no recovery and auto recovers over
// the relay.
func callerRecoverFor(mode lend.TransportMode, haveDirect bool, relay, direct, auto session.RecoverFunc) session.RecoverFunc {
	switch {
	case mode == lend.TransportRelay:
		return relay
	case mode == lend.TransportDirect && haveDirect:
		return direct
	case mode == lend.TransportDirect:
		return nil
	case haveDirect:
		return auto
	default:
		return relay
	}
}
