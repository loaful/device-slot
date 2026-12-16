package tunnel

import "context"

// LeaseLink is what a capability driver holds for one lease: the stream
// transport plus the ctl-lane services (terminal RPCs, screen lanes, close
// report). A *Session is a LeaseLink bound to exactly one carrier; the
// lease-scoped coordinator in internal/session is a LeaseLink whose carrier
// may be replaced (v0.9.0 spec §6, §11) while Done stays open until the
// logical session ends.
type LeaseLink interface {
	StreamTransport

	// Path is the committed path of the carrier currently serving.
	Path() PathKind
	// Committed reports the active carrier's committed (path, epoch).
	Committed() (PathKind, uint64, bool)
	// ScreenMux is the carrier-native screen stream mux, nil on relay.
	ScreenMux() ScreenStreamMux
	// OpenCtlScreenConn opens the relay screen record conn of open
	// generation gen on the active carrier's ctl lane.
	OpenCtlScreenConn(gen uint32) (ScreenConn, error)
	// CloseDataLane aborts every data stream of the active carrier.
	CloseDataLane() error

	SetHandlers(onTerminal func(TerminalNotice), onCommit func(PathKind, uint64) error, onProgress func(ClosePhase, uint64), onDataLaneClosed func())
	SetTerminalSyncHook(fn func(TerminalNotice))
	SetScreenStats(fn func() (sessions, txB, rxB, txF, rxF uint64, budgetHit bool))
	TerminalNotice() (TerminalNotice, bool)
	SendTerminal(ctx context.Context, op string, cause CloseCause) error

	RecordCause(cause CloseCause, phase ClosePhase)
	CloseReport() CloseReport
	LocalAttribution() *PathAttribution
}

var _ LeaseLink = (*Session)(nil)
