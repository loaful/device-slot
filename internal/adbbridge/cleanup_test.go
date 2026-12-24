package adbbridge

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// Cleanups may be registered while the lease owner waits, from goroutines it
// knows nothing of; a cleanup that registers another keeps it waiting. Run
// with -race: a WaitGroup reports its reuse here.
func TestWaitCleanupWhileCleanupsAreRegistered(t *testing.T) {
	b := &HostBridge{}
	b.WaitCleanup() // of none
	var done atomic.Int64
	for range 200 {
		started := make(chan struct{})
		go func() {
			b.GoCleanup(func() {
				b.GoCleanup(func() { done.Add(1) })
				done.Add(1)
			})
			close(started)
		}()
		b.WaitCleanup()
		<-started
		b.WaitCleanup()
	}
	if n := done.Load(); n != 400 {
		t.Fatalf("%d of 400 cleanups were joined", n)
	}
	hold := make(chan struct{})
	b.GoCleanup(func() { <-hold })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if b.WaitCleanupContext(ctx) == nil {
		t.Fatal("a cleanup that runs was not waited for")
	}
	close(hold)
	b.WaitCleanup()
}
