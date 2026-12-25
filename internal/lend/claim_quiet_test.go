package lend

import (
	"context"
	"testing"
	"time"
)

// The timer of a quiet socket may have fired while its callback has not run
// yet. Whoever is about to send the ClaimRequest then waits for it: a claim that
// has been sent is never made again.
func TestTheClaimWaitsForAQuietTimerThatFired(t *testing.T) {
	ctx, giveUp := context.WithCancelCause(context.Background())
	inside, held := make(chan struct{}), make(chan struct{})
	w := watchQuiet(time.Millisecond, func() {
		close(inside)
		<-held
		giveUp(errQuiet)
	})
	<-inside
	met := make(chan bool, 1)
	go func() { met <- w.met() }()
	select {
	case <-met:
		t.Fatal("the claim was decided beside the timer")
	case <-time.After(50 * time.Millisecond):
	}
	close(held)
	if <-met || context.Cause(ctx) != errQuiet {
		t.Fatal("the claim may be sent on a socket that was given up")
	}

	w = watchQuiet(time.Hour, func() { t.Error("a socket that was met was given up") })
	if !w.met() {
		t.Fatal("not met in time")
	}
	w.expire()
	if !w.met() {
		t.Fatal("the decision changed")
	}
}
