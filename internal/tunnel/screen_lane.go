package tunnel

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

const (
	// ChannelScreen is the dedicated relay /v1/data channel name for the first
	// screen session on a lease (v0.5.0 spec §3.1, §3.4).
	ChannelScreen = "screen"

	// DefaultRelayScreenMaxFrames and DefaultRelayScreenMaxBytes match one
	// Cloudflare Worker channel's caps (counting both directions, spec §3.4).
	DefaultRelayScreenMaxFrames uint64 = 200_000
	DefaultRelayScreenMaxBytes  uint64 = 1 << 30 // 1 GiB

	// Reserve 1 frame / 512 bytes so the host can always flush a clean
	// RecordEnd{code: "screen_budget_exhausted"} before hitting the Worker cap.
	screenBudgetReserveFrames uint64 = 1
	screenBudgetReserveBytes  uint64 = 512

	// screenRelayStreamIDBase separates relay screen stream IDs from data(0) and ctl(1).
	screenRelayStreamIDBase uint32 = 100

	screenModeDirect = "direct"
	screenModeRelay  = "relay"
)

// ScreenStreamMux is implemented by carrier-native direct QUIC DataMuxes to
// open and accept two dedicated typed screen streams (video h2c; input c2h +
// acks h2c), each with its own HKDF-derived EncryptedConn keys and counters
// (v0.5.0 spec §3.1).
type ScreenStreamMux interface {
	PrepareScreenAccept(gen uint32) (wait func(ctx context.Context) (video, input *EncryptedConn, err error), cancel func())
	OpenScreenStreams(ctx context.Context, gen uint32) (video, input *EncryptedConn, err error)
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
// EncryptedConns; on relay, Video == Input is one dedicated /v1/data?channel=screen
// WebSocket EncryptedConn without smux.
type ScreenLane struct {
	Video        *EncryptedConn
	Input        *EncryptedConn
	Mode         string // "direct" | "relay"
	Channel      string // relay channel name ("screen" or "screen-<gen>")
	Gen          uint32
	Rights       string
	MaxSize      int
	MaxFPS       int
	VideoBitRate int
}

// IsRelay reports whether this screen lane rides a dedicated relay WebSocket.
func (l *ScreenLane) IsRelay() bool { return l != nil && l.Mode == screenModeRelay }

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

// screenTracker holds cumulative closed+active screen lane counters shared
// by HostSession and RemoteSession.
type screenTracker struct {
	mu       sync.Mutex
	sessions uint64
	active   *ScreenLane
	txB      uint64
	rxB      uint64
	txF      uint64
	rxF      uint64
}

func retireScreenTrackerActiveLocked(t *screenTracker) *ScreenLane {
	prev := t.active
	t.active = nil
	if prev != nil {
		txB, rxB, txF, rxF := prev.Stats()
		t.txB += txB
		t.rxB += rxB
		t.txF += txF
		t.rxF += rxF
	}
	return prev
}

func screenTrackerSnapshot(t *screenTracker, budgetHit bool) (sessions, txB, rxB, txF, rxF uint64, hit bool) {
	t.mu.Lock()
	sessions, txB, rxB, txF, rxF, hit = t.sessions, t.txB, t.rxB, t.txF, t.rxF, budgetHit
	if t.active != nil {
		atxB, arxB, atxF, arxF := t.active.Stats()
		txB += atxB
		rxB += arxB
		txF += atxF
		rxF += arxF
	}
	t.mu.Unlock()
	return
}

// ScreenHostHandler serves one accepted dedicated ScreenLane on the Host side.
// Returning nil or an error closes the ScreenLane while keeping the lease alive.
type ScreenHostHandler func(ctx context.Context, lane *ScreenLane, budget *ScreenBudget) error

// RelayScreenChannelName returns "screen" for generation 1 and "screen-<gen>"
// for explicit Caller reopens (valid sanitize.ID, zero broker changes).
func RelayScreenChannelName(gen uint32) string {
	if gen <= 1 {
		return ChannelScreen
	}
	return fmt.Sprintf("%s-%d", ChannelScreen, gen)
}

// DialHostScreenLane dials the dedicated relay /v1/data?channel=screen WS for
// the Host role and completes its independent mutually authenticated handshake
// (NO smux, own HKDF keys and strict consecutive counters).
func DialHostScreenLane(ctx context.Context, dialer DataChannelDialer, auth HostAuth, channel string, gen uint32) (*EncryptedConn, error) {
	if dialer == nil {
		return nil, envelope.New(envelope.CodeInternal, "relay screen dialer not configured")
	}
	if auth.Ticket == nil {
		return nil, envelope.New(envelope.CodeTicketInvalid, "nil host ticket for screen lane")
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
	if dialer == nil {
		return nil, envelope.New(envelope.CodeInternal, "relay screen dialer not configured")
	}
	if ticket == nil {
		return nil, envelope.New(envelope.CodeTicketInvalid, "nil caller ticket for screen lane")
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
