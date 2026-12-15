package cli

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

// TestLendGUIStopReturnsOnlyAfterTheAccessBarrier (review S2-4, v0.9.0 spec
// §10.1): the lend page's Stop and the control socket share one entry, the
// worker's revoke handler, and the page's /api/stop handler reports "ended"
// only after its OnStop returns (internal/lendui handleStop). So the GUI
// path acknowledges only when the handler, which runs the gate's access
// barrier, returns.
func TestLendGUIStopReturnsOnlyAfterTheAccessBarrier(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "ds-gs-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	g := &guiLendSession{}
	barrier := make(chan struct{})
	var gotReason envelope.Code
	h, err := g.startControl(dir, "sl-gui-stop", 7, func(reason envelope.Code) error {
		gotReason = reason
		<-barrier
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	done := make(chan error, 1)
	go func() { done <- g.handleStopFromUI(context.Background()) }()
	select {
	case err := <-done:
		t.Fatalf("GUI Stop returned (%v) before the revoke handler's barrier completed", err)
	case <-time.After(150 * time.Millisecond):
	}
	close(barrier)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("GUI Stop: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("GUI Stop did not return after the barrier completed")
	}
	if gotReason != envelope.CodePreempted {
		t.Fatalf("GUI Stop reason = %q, want %q", gotReason, envelope.CodePreempted)
	}
}
