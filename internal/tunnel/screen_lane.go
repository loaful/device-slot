package tunnel

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

const (

	// DefaultRelayScreenMaxFrames and DefaultRelayScreenMaxBytes match one
	// Cloudflare Worker channel's caps (counting both directions, spec §3.4).
	DefaultRelayScreenMaxFrames uint64 = 200_000
	DefaultRelayScreenMaxBytes  uint64 = 1 << 30 // 1 GiB

	// Reserve 2 frames / 4 KiB so an in-flight inbound frame cannot eat the
	// headroom needed to flush a clean RecordEnd{code: "screen_budget_exhausted"}
	// strictly inside the Worker channel ceiling.
	screenBudgetReserveFrames uint64 = 2
	screenBudgetReserveBytes  uint64 = 4096

	// Minimum handshake floor reserved BEFORE admitting a relay open_screen
	// (>= full 3-frame diskless handshake ~610 B) so failed handshakes never
	// undercharge and reopens with insufficient remainder fail cleanly with
	// screen_budget_exhausted without dialing a new WS.
	MinRelayHandshakeFrames uint64 = 3
	MinRelayHandshakeBytes  uint64 = 1024

	// screenRelayStreamIDBase separates relay screen stream IDs from data(0) and ctl(1).
	screenRelayStreamIDBase uint32 = 100

	// ScreenModeDirect and ScreenModeRelay name a ScreenLane's carrier mode.
	ScreenModeDirect = "direct"
	ScreenModeRelay  = "relay"
)

// ScreenStreamMux is implemented by carrier-native direct QUIC DataMuxes to
// open and accept two dedicated typed screen streams (video h2c; input c2h +
// acks h2c), each with its own HKDF-derived EncryptedConn keys and counters
// (v0.5.0 spec §3.1).
type ScreenStreamMux interface {
	PrepareScreenAccept(gen uint32) (wait func(ctx context.Context) (video, input ScreenConn, err error), cancel func())
	OpenScreenStreams(ctx context.Context, gen uint32) (video, input ScreenConn, err error)
}

// ScreenOpenRequest carries optional caller-requested encoder ceilings for the
// `open_screen` tunnel RPC. Callers may lower values below per-path defaults,
// never raise them (v0.5.0 spec §3.2 step 1, §3.4).
type ScreenOpenRequest struct {
	MaxSize      int `json:"max_size,omitempty"`
	MaxFPS       int `json:"max_fps,omitempty"`
	VideoBitRate int `json:"video_bit_rate,omitempty"`
}

// ScreenLane represents one active dedicated screen data lane between Host and
// Caller. On direct QUIC, Video and Input are two separate typed native QUIC
// streams behind FenceGuards; on relay, Video == Input is one dedicated /v1/data?channel=screen
// WebSocket EncryptedConn without smux.
type ScreenLane struct {
	Video        ScreenConn
	Input        ScreenConn
	Mode         string   // "direct" | "relay"
	Path         PathKind // negotiated carrier path ("direct_lan" | "direct_p2p" | "turn_udp" | "relay")
	Channel      string   // relay channel name ("screen" or "screen-<gen>")
	Gen          uint32
	Rights       string
	MaxSize      int
	MaxFPS       int
	VideoBitRate int
	// OnStalled, when set, declares the carrier this lane rides lost: the
	// Host\'s video direction was busy with no Caller credit for 4 s (spec
	// §9 busy-direction rule; codex S2-6).
	OnStalled func()
	// OnSent, when set, receives the highest video sequence the Host wrote
	// on this lane (at most 4 Hz): the Host confirmation of the Caller's
	// media-stall clock (spec §9).
	OnSent func(seq uint64)
}

// IsRelay reports whether this screen lane rides a dedicated relay WebSocket.
func (l *ScreenLane) IsRelay() bool { return l != nil && l.Mode == ScreenModeRelay }

// UsesRelayEncoderCap reports whether this screen lane must use the
// conservative relay encoder ceiling (both WS relay and turn_udp until Goal 05
// measures a TURN-specific cap, v0.7.0 spec §1 D4).
func (l *ScreenLane) UsesRelayEncoderCap() bool {
	if l == nil {
		return true
	}
	return l.IsRelay() || l.Path == PathTurnUDP
}

// Close terminates both video and input encrypted connections cleanly.
func (l *ScreenLane) Close() error {
	if l == nil {
		return nil
	}
	var err error
	if l.Video != nil {
		err = l.Video.Close()
	}
	if l.Input != nil && l.Input != l.Video {
		if ierr := l.Input.Close(); err == nil {
			err = ierr
		}
	}
	return err
}

// Stats returns cumulative payload bytes and authenticated frame counts across
// this lane's video and input encrypted connections.
func (l *ScreenLane) Stats() (txBytes, rxBytes, txFrames, rxFrames uint64) {
	if l == nil {
		return 0, 0, 0, 0
	}
	if l.Video != nil {
		txBytes += l.Video.TxBytes()
		rxBytes += l.Video.RxBytes()
		txFrames += l.Video.TxFrames()
		rxFrames += l.Video.RxFrames()
	}
	if l.Input != nil && l.Input != l.Video {
		txBytes += l.Input.TxBytes()
		rxBytes += l.Input.RxBytes()
		txFrames += l.Input.TxFrames()
		rxFrames += l.Input.RxFrames()
	}
	return txBytes, rxBytes, txFrames, rxFrames
}

// ScreenBudget enforces the per-lease relay screen ceiling equal to one Worker
// channel's bidirectional caps (200,000 frames, 1 GiB) across ALL screen
// sessions and reopens on the lease (v0.5.0 spec §3.4). Reopening never raises
// or resets the per-lease ceiling.
type ScreenBudget struct {
	mu         sync.Mutex
	maxFrames  uint64
	maxBytes   uint64
	usedFrames uint64
	usedBytes  uint64
	exhausted  bool
}

// NewScreenBudget constructs a per-lease ScreenBudget. Passing zero for both
// limits creates an unbounded tracker (used for direct QUIC paths).
func NewScreenBudget(maxFrames, maxBytes uint64) *ScreenBudget {
	return &ScreenBudget{maxFrames: maxFrames, maxBytes: maxBytes}
}

func (b *ScreenBudget) Exhausted() bool {
	if b == nil || (b.maxFrames == 0 && b.maxBytes == 0) {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.exhausted
}

// Used returns cumulative bidirectional wire frames and wire bytes charged to
// this lease's screen budget across all screen generations.
func (b *ScreenBudget) Used() (frames, wireBytes uint64, exhausted bool) {
	if b == nil {
		return 0, 0, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.usedFrames, b.usedBytes, b.exhausted
}

// ChargeRX records an authenticated inbound wire frame from the peer (counting
// both directions against the single Worker channel cap). Returns true if the
// budget is now exhausted.
func (b *ScreenBudget) ChargeRX(frames, wireBytes uint64) bool {
	if b == nil || (b.maxFrames == 0 && b.maxBytes == 0) {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.usedFrames += frames
	b.usedBytes += wireBytes
	if (b.maxFrames > 0 && b.usedFrames+screenBudgetReserveFrames > b.maxFrames) ||
		(b.maxBytes > 0 && b.usedBytes+screenBudgetReserveBytes > b.maxBytes) {
		b.exhausted = true
	}
	return b.exhausted
}

// AdmitTX checks and reserves exact wire frames and wire bytes for an outgoing
// encrypted message (or handshake) BEFORE writing it, keeping reserve headroom
// for a clean RecordEnd{code:"screen_budget_exhausted"} frame.
func (b *ScreenBudget) AdmitTX(frames, wireBytes uint64) error {
	if b == nil || (b.maxFrames == 0 && b.maxBytes == 0) {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.exhausted ||
		(b.maxFrames > 0 && b.usedFrames+frames+screenBudgetReserveFrames > b.maxFrames) ||
		(b.maxBytes > 0 && b.usedBytes+wireBytes+screenBudgetReserveBytes > b.maxBytes) {
		b.exhausted = true
		return envelope.New(envelope.CodeScreenBudgetExhausted, "per-lease screen channel budget exhausted")
	}
	b.usedFrames += frames
	b.usedBytes += wireBytes
	return nil
}

// TryChargeFinalScreenFrame atomically charges a RecordEnd frame against
// [maxFrames, maxBytes] without reserve padding. When markExhausted is true
// (budget-exhausted termination), b.exhausted is set unconditionally.
func TryChargeFinalScreenFrame(b *ScreenBudget, frames, wireBytes uint64, markExhausted bool) bool {
	if b == nil || (b.maxFrames == 0 && b.maxBytes == 0) {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if markExhausted {
		b.exhausted = true
	}
	if (b.maxFrames > 0 && b.usedFrames+frames > b.maxFrames) ||
		(b.maxBytes > 0 && b.usedBytes+wireBytes > b.maxBytes) {
		b.exhausted = true
		return false
	}
	b.usedFrames += frames
	b.usedBytes += wireBytes
	if (b.maxFrames > 0 && b.usedFrames+screenBudgetReserveFrames > b.maxFrames) ||
		(b.maxBytes > 0 && b.usedBytes+screenBudgetReserveBytes > b.maxBytes) {
		b.exhausted = true
	}
	return true
}

// ReconcileScreenHandshake replaces the reserved relay handshake floor with
// the frames and bytes the handshake actually used.
func ReconcileScreenHandshake(b *ScreenBudget, actualFrames, actualBytes uint64) error {
	if b == nil || (b.maxFrames == 0 && b.maxBytes == 0) {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.usedFrames = b.usedFrames + actualFrames - MinRelayHandshakeFrames
	b.usedBytes = b.usedBytes + actualBytes - MinRelayHandshakeBytes
	if (b.maxFrames > 0 && b.usedFrames+screenBudgetReserveFrames > b.maxFrames) ||
		(b.maxBytes > 0 && b.usedBytes+screenBudgetReserveBytes > b.maxBytes) {
		b.exhausted = true
		return envelope.New(envelope.CodeScreenBudgetExhausted, "per-lease screen channel budget exhausted")
	}
	return nil
}

// ScreenHostHandler serves one accepted dedicated ScreenLane on the Host side.
// Returning nil or an error closes the ScreenLane while keeping the lease alive.
type ScreenHostHandler func(ctx context.Context, lane *ScreenLane, budget *ScreenBudget) error

// ScreenOpenInfo describes one admitted open_screen generation before its
// dedicated lane exists: everything a host needs to prepare the device-side
// screen engine (clamped encoder ceilings, rights, path class) without the lane.
type ScreenOpenInfo struct {
	Mode         string   // "direct" | "relay"
	Path         PathKind // negotiated carrier path
	Gen          uint32
	Rights       string
	MaxSize      int
	MaxFPS       int
	VideoBitRate int
}

// IsRelay reports whether the lane for this generation rides a relay WebSocket.
func (i ScreenOpenInfo) IsRelay() bool { return i.Mode == ScreenModeRelay }

// UsesRelayEncoderCap mirrors ScreenLane.UsesRelayEncoderCap for the lane this
// generation will produce.
func (i ScreenOpenInfo) UsesRelayEncoderCap() bool {
	return i.IsRelay() || i.Path == PathTurnUDP
}

// ScreenPrepareFunc starts host-side device preparation for an admitted
// open_screen generation concurrently with the dedicated lane dial and
// handshake. It runs only after every open_screen admission check passed and
// the {ok:true} reply was written. ctx is cancelled when the lane dial or
// handshake fails, when the lease's data lane closes (RevokeDataBarrier), or
// when the generation is superseded.
//
// On success it returns an opaque prepared value plus abort, which releases
// every device-side effect of prepared. Ownership rule: when the lane is
// established, prepared is handed to ScreenPreparedHandler, which then owns it
// and abort is never called; when the lane is not established, abort is
// called exactly once before the generation's slot is released. abort may be
// nil when prepared holds nothing to release.
type ScreenPrepareFunc func(ctx context.Context, info ScreenOpenInfo) (prepared any, abort func(), err error)

// ScreenPreparedHandler serves one established ScreenLane with the outcome of
// ScreenPrepareFunc. When prepErr is non-nil, prepared is nil and the handler
// is responsible for reporting prepErr to the caller over the lane (for
// example a RecordEnd); when prepErr is nil the handler owns prepared.
type ScreenPreparedHandler func(ctx context.Context, lane *ScreenLane, budget *ScreenBudget, prepared any, prepErr error) error

// RelayScreenChannelName returns "v<a>-<gen>", the relay screen video
// channel of screen generation gen on attempt RelayAttempt (v0.9.0 spec §14).
func RelayScreenChannelName(gen uint32) string {
	return fmt.Sprintf("v%d-%d", RelayAttempt, gen)
}

// DialHostScreenLane dials the dedicated relay /v1/data?channel=screen WS for
// the Host role and completes its independent mutually authenticated handshake
// (NO smux, own HKDF keys and strict consecutive counters).
func DialHostScreenLane(ctx context.Context, dialer DataChannelDialer, auth HostAuth, channel string, gen uint32) (*EncryptedConn, error) {
	if dialer == nil || auth.Ticket == nil {
		return nil, envelope.New(envelope.CodeInternal, "relay host screen dialer or ticket missing")
	}
	ws, err := dialer(ctx, auth.Ticket.LeaseID, channel, "host")
	if err != nil {
		return nil, err
	}
	enc, err := HandshakeHost(ctx, ws, auth, channel, screenRelayStreamIDBase+gen)
	if err != nil {
		_ = ws.CloseNow()
		return nil, err
	}
	return enc, nil
}

// DialCallerScreenLane dials the dedicated relay /v1/data?channel=screen WS for
// the Caller role and completes its independent mutually authenticated handshake
// (NO smux, own HKDF keys and strict consecutive counters).
func DialCallerScreenLane(ctx context.Context, dialer DataChannelDialer, ticket *Ticket, auth CallerAuth, channel string, gen uint32, now time.Time) (*EncryptedConn, error) {
	if dialer == nil || ticket == nil {
		return nil, envelope.New(envelope.CodeInternal, "relay caller screen dialer or ticket missing")
	}
	if now.IsZero() {
		now = time.Now()
	}
	ws, err := dialer(ctx, ticket.LeaseID, channel, "caller")
	if err != nil {
		return nil, err
	}
	enc, err := HandshakeCaller(ctx, ws, ticket, auth, channel, screenRelayStreamIDBase+gen, now)
	if err != nil {
		_ = ws.CloseNow()
		return nil, err
	}
	return enc, nil
}

// RelayScreenAttacher opens a Host's relay screen video lanes for a
// capability driver. It holds the Host's handshake keys and broker dialer
// in unexported fields, so a driver attaches screen lanes without ever
// seeing keys, the dialer, or how lanes are named (v0.9.0 spec §4).
type RelayScreenAttacher struct {
	dial DataChannelDialer
	auth HostAuth
}

// NewRelayScreenAttacher returns nil when either part is missing (no relay
// screen on this lease).
func NewRelayScreenAttacher(dial DataChannelDialer, auth *HostAuth) *RelayScreenAttacher {
	if dial == nil || auth == nil || auth.Ticket == nil {
		return nil
	}
	return &RelayScreenAttacher{dial: dial, auth: *auth}
}

// Channel names generation gen's video lane for the open_screen reply.
func (a *RelayScreenAttacher) Channel(gen uint32) string { return RelayScreenChannelName(gen) }

// RelayScreenVideo is an authenticated relay screen video lane, as a
// driver sees it: a ScreenConn plus its handshake cost for the budget.
type RelayScreenVideo interface {
	ScreenConn
	HandshakeWireStats() (frames, wireBytes uint64)
}

// DialVideo dials and authenticates generation gen's video lane.
func (a *RelayScreenAttacher) DialVideo(ctx context.Context, gen uint32) (RelayScreenVideo, error) {
	enc, err := DialHostScreenLane(ctx, a.dial, a.auth, RelayScreenChannelName(gen), gen)
	if err != nil {
		return nil, err
	}
	return enc, nil
}

// CallerRelayScreenAttacher is the Caller side of RelayScreenAttacher: it
// holds the Caller's handshake keys and the broker dialer in unexported
// fields.
type CallerRelayScreenAttacher struct {
	dial   DataChannelDialer
	ticket *Ticket
	auth   CallerAuth
}

// NewCallerRelayScreenAttacher returns nil when any part is missing.
func NewCallerRelayScreenAttacher(dial DataChannelDialer, ticket *Ticket, auth *CallerAuth) *CallerRelayScreenAttacher {
	if dial == nil || ticket == nil || auth == nil {
		return nil
	}
	return &CallerRelayScreenAttacher{dial: dial, ticket: ticket, auth: *auth}
}

// DialVideo dials generation gen's video lane on the channel the Host
// named, which must be that generation's relay video channel.
func (a *CallerRelayScreenAttacher) DialVideo(ctx context.Context, channel string, gen uint32, now time.Time) (ScreenConn, error) {
	if gen == 0 || channel != RelayScreenChannelName(gen) {
		return nil, envelope.New(envelope.CodeTicketInvalid, "host named a relay screen channel that is not generation %d's", gen)
	}
	enc, err := DialCallerScreenLane(ctx, a.dial, a.ticket, a.auth, channel, gen, now)
	if err != nil {
		return nil, err
	}
	return enc, nil
}
