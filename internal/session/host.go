package session

import (
	"context"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

// Host coordinates one committed Host-side Session: the gate every driver
// admits through, the access barrier, and the terminal-only owner_revoked
// notice that follows it (spec §10).
type Host struct {
	gate *Gate
	tr   tunnel.LeaseLink
}

// AttachHost binds gate to the committed transport tr and attaches tr's
// data lanes as the carrier the barrier aborts. It fails once the gate is
// stopped; the caller then closes tr, which never serves.
func AttachHost(tr tunnel.LeaseLink, gate *Gate) (*Host, error) {
	if err := gate.AttachCarrier(func() {
		if tr != nil {
			_ = tr.CloseDataLane()
		}
	}); err != nil {
		return nil, err
	}
	return &Host{gate: gate, tr: tr}, nil
}

// Gate returns the gate drivers register sinks and take permits on.
func (h *Host) Gate() *Gate { return h.gate }

// EndAdmission refuses every new writer permit.
func (h *Host) EndAdmission() { h.gate.SealAdmission() }

// RecordCause sets the authoritative close cause on the transport.
func (h *Host) RecordCause(cause tunnel.CloseCause, phase tunnel.ClosePhase) {
	if h.tr != nil {
		h.tr.RecordCause(cause, phase)
	}
}

// CloseReport returns the transport's zero-secret close report.
func (h *Host) CloseReport() tunnel.CloseReport {
	if h.tr == nil {
		return tunnel.CloseReport{Cause: tunnel.CauseTransportError, Phase: tunnel.PhaseTeardown}.Sanitized()
	}
	return h.tr.CloseReport()
}

// RevokeAccess runs (or waits for) the access barrier (spec §10.2). The
// ctl lane stays open for NotifyOwnerRevoked.
func (h *Host) RevokeAccess(reason envelope.Code) error {
	return h.gate.Revoke(reason)
}

// NotifyOwnerRevoked sends the generation-bound owner_revoked notice on the
// ctl lane and waits, bounded by ctx, for the Caller's terminal_ack. It
// carries no payload and runs only after RevokeAccess.
func (h *Host) NotifyOwnerRevoked(ctx context.Context, cause string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if h.tr == nil {
		return envelope.New(envelope.CodeInternal, "host session has no ctl lane")
	}
	c := tunnel.CloseCause(cause)
	if !c.Valid() {
		c = tunnel.CauseOwnerRevoked
	}
	return h.tr.SendTerminal(ctx, tunnel.CtlTypeOwnerRevoked, c)
}
