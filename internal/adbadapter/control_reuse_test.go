package adbadapter_test

import (
	"context"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/envelope"
)

// TestRequestControlRevokeWaitsForReusable (review S2-5): every releasing
// consumer (lend stop, takeover, generic release, expired reap) goes through
// RequestControlRevoke. It reports the access barrier early (onAccess) but
// returns success only once the holder reports the slot reusable, and a
// parked slot comes back as the holder's error with access_revoked.
func TestRequestControlRevokeWaitsForReusable(t *testing.T) {
	stateDir := shortControlDir(t)
	srv, err := adbadapter.StartControlServer(stateDir, "sl-reuse-1", 4, func(envelope.Code) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	release := make(chan error, 1)
	srv.SetAwaitReusable(func(ctx context.Context) error {
		select {
		case err := <-release:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	})

	accessed := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- adbadapter.RequestControlRevokeAccess(context.Background(), stateDir, "sl-reuse-1", 4, envelope.CodePreempted, func() { close(accessed) })
	}()
	select {
	case <-accessed:
	case <-time.After(5 * time.Second):
		t.Fatal("access barrier was never reported")
	}
	select {
	case err := <-done:
		t.Fatalf("revoke returned (%v) before the holder reported the slot reusable", err)
	case <-time.After(150 * time.Millisecond):
	}
	release <- nil
	if err := <-done; err != nil {
		t.Fatalf("revoke after reusable: %v", err)
	}

	go func() {
		done <- adbadapter.RequestControlRevoke(context.Background(), stateDir, "sl-reuse-1", 4, envelope.CodePreempted)
	}()
	release <- envelope.New(envelope.CodeCleanupPending, "slot parked")
	err = <-done
	ae := envelope.As(err)
	if err == nil || ae.Code != envelope.CodeCleanupPending {
		t.Fatalf("parked slot: err = %v, want cleanup_pending", err)
	}
	if d, _ := ae.Details.(map[string]any); d["access_revoked"] != true {
		t.Fatalf("parked slot error details = %v, want access_revoked", ae.Details)
	}
}
