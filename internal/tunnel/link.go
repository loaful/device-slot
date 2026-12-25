package tunnel

import (
	"context"
	"io"
	"time"

	"github.com/loaful/device-slot/internal/route"
)

// What the control stream of a lease says: why one side ends the lease, that
// the other has heard it, how a side found its first route, and how far a
// simulator's boot is.
const (
	CtlTypeOwnerRevoked   = "owner_revoked"
	CtlTypeCallerReleased = "caller_released"
	CtlTypeTerminalAck    = "terminal_ack"
	CtlTypeAttribution    = "attribution"
	CtlTypeBootPhase      = "boot_phase"
)

// The phases of a simulator's boot.
const (
	BootPhaseStarting  = "starting"
	BootPhaseBooting   = "booting"
	BootPhaseMigration = "migration"
	BootPhaseReady     = "ready"
	BootPhaseFailed    = "failed"
)

// ValidBootPhase reports whether p is one of the phases above.
func ValidBootPhase(p string) bool {
	switch p {
	case BootPhaseStarting, BootPhaseBooting, BootPhaseMigration, BootPhaseReady, BootPhaseFailed:
		return true
	default:
		return false
	}
}

// DefaultCtlTerminalGrace is how long the control stream outlives the access
// to the device, to say why it ended.
const DefaultCtlTerminalGrace = 5 * time.Second

// TerminalNotice is an authenticated owner_revoked or caller_released message.
type TerminalNotice struct {
	Op      string
	LeaseID string
	Fence   uint64
	Cause   CloseCause
}

// Stream is one bidirectional byte stream with an idempotent half-close.
type Stream interface {
	io.ReadWriteCloser
	CloseWrite() error
	SetDeadline(time.Time) error
}

// StreamTransport carries the streams of a lease. A stream lives until one
// side ends it or the lease ends, whatever its packets travel over.
type StreamTransport interface {
	// OpenStream opens a stream of class: route.Interactive for control,
	// input, shells and short calls, route.Bulk for transfers.
	OpenStream(ctx context.Context, class route.Class) (Stream, error)
	AcceptStream(ctx context.Context) (Stream, error)
	Close() error
	Done() <-chan struct{}
}

// LeaseLink is what a capability driver holds for one lease.
type LeaseLink interface {
	StreamTransport
	ScreenLink

	// Prepare begins to make the connection that streams of class need, which
	// their first one would otherwise wait for. The Host has nothing to begin.
	Prepare(class route.Class)

	// CloseDataLane ends every stream and group. The control stream stays, to
	// say why.
	CloseDataLane() error

	OnTerminal(func(TerminalNotice))
	SetTerminalSyncHook(func(TerminalNotice))
	TerminalNotice() (TerminalNotice, bool)
	SendTerminal(ctx context.Context, op string, cause CloseCause) error

	SetScreenStats(fn func() ScreenStats)
	RecordCause(cause CloseCause, phase ClosePhase)
	CloseReport() CloseReport
	LocalAttribution() *PathAttribution
}
