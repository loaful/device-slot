package tunnel

import (
	"context"
	"net"
	"testing"
	"time"
)

// TestNetFrameConnCancelDuringBlockedReadDoesNotPoison verifies S5: cancelling
// a blocked netFrameConn.ReadMessage with a deadline never leaves a stale
// Unix(1,0) deadline behind for subsequent reads, and setting normal deadline
// before context.AfterFunc prevents immediate-cancel overwrite races.
func TestNetFrameConnCancelDuringBlockedReadDoesNotPoison(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	rx := newNetFrameConn(c1)
	tx := newNetFrameConn(c2)

	readCtx, cancelRead := context.WithTimeout(context.Background(), 2*time.Second)
	go func() {
		time.Sleep(40 * time.Millisecond)
		cancelRead()
	}()
	start := time.Now()
	_, err := rx.ReadMessage(readCtx)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected ReadMessage to fail on cancellation")
	}
	if elapsed > time.Second {
		t.Fatalf("ReadMessage cancellation took too long: %s", elapsed)
	}

	// Subsequent message exchange on the SAME netFrameConn MUST succeed cleanly.
	errCh := make(chan error, 1)
	go func() {
		errCh <- tx.WriteMessage(context.Background(), []byte("after-cancel-ok"))
	}()
	got, err := rx.ReadMessage(context.Background())
	if err != nil {
		t.Fatalf("ReadMessage after cancel failed (possible poisoned deadline): %v", err)
	}
	if werr := <-errCh; werr != nil {
		t.Fatalf("WriteMessage after cancel: %v", werr)
	}
	if string(got) != "after-cancel-ok" {
		t.Fatalf("got %q, want after-cancel-ok", string(got))
	}
}
