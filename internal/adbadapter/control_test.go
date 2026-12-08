package adbadapter_test

import (
	"context"
	"fmt"
	"os"
	"sync/atomic"
	"testing"

	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/envelope"
)

func shortControlDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "ds-ctl-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestControlServerReopenGenerationBoundAndHeadlessRefusal(t *testing.T) {
	stateDir := shortControlDir(t)

	var mintCount atomic.Int32
	var revoked atomic.Bool
	srv, err := adbadapter.StartControlServerWithOptions(stateDir, "sl-reopen-1", 7, adbadapter.ControlOptions{
		OnRevoke: func(envelope.Code) error {
			revoked.Store(true)
			return nil
		},
		OnReopen: func() (string, error) {
			n := mintCount.Add(1)
			return fmt.Sprintf("http://127.0.0.1:43210/#boot=token_%d_0123456789abcdef0123456789abcdef", n), nil
		},
	})
	if err != nil {
		t.Fatalf("StartControlServerWithOptions: %v", err)
	}
	defer srv.Close()

	// Each reopen call mints a fresh URL.
	u1, err := adbadapter.RequestControlReopen(context.Background(), stateDir, "sl-reopen-1", 7)
	if err != nil {
		t.Fatalf("first RequestControlReopen: %v", err)
	}
	u2, err := adbadapter.RequestControlReopen(context.Background(), stateDir, "sl-reopen-1", 7)
	if err != nil {
		t.Fatalf("second RequestControlReopen: %v", err)
	}
	if u1 == u2 || u1 == "" || u2 == "" {
		t.Fatalf("reopen must mint distinct URLs: u1=%q u2=%q", u1, u2)
	}

	// Wrong fence fails closed with fence_mismatch without minting.
	before := mintCount.Load()
	if _, err := adbadapter.RequestControlReopen(context.Background(), stateDir, "sl-reopen-1", 6); err == nil || envelope.As(err).Code != envelope.CodeFenceMismatch {
		t.Fatalf("stale fence reopen = %v, want fence_mismatch", err)
	}
	if mintCount.Load() != before {
		t.Fatalf("stale fence invoked OnReopen")
	}

	// Revoke still works on the same socket.
	if err := adbadapter.RequestControlRevoke(context.Background(), stateDir, "sl-reopen-1", 7, envelope.CodePreempted); err != nil {
		t.Fatalf("RequestControlRevoke: %v", err)
	}
	if !revoked.Load() {
		t.Fatalf("OnRevoke not called")
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen fails once closed.
	if _, err := adbadapter.RequestControlReopen(context.Background(), stateDir, "sl-reopen-1", 7); err == nil || envelope.As(err).Code != envelope.CodeResourceLocked {
		t.Fatalf("post-close reopen = %v, want resource_locked", err)
	}

	// Headless ControlServer (OnReopen == nil) refuses reopen with capability_unsupported.
	headless, err := adbadapter.StartControlServer(stateDir, "sl-headless-1", 2, func(envelope.Code) error { return nil })
	if err != nil {
		t.Fatalf("StartControlServer headless: %v", err)
	}
	defer headless.Close()
	if _, err := adbadapter.RequestControlReopen(context.Background(), stateDir, "sl-headless-1", 2); err == nil || envelope.As(err).Code != envelope.CodeCapabilityUnsupported {
		t.Fatalf("headless reopen = %v, want capability_unsupported", err)
	}
}
