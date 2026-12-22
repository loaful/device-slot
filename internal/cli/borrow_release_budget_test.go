package cli

import (
	"testing"
	"time"
)

// A release that never reaches the Host holds the device for the whole
// recovery grace, so its budget leaves room for a retransmission on the path
// it is sent on, within what `borrow release` waits for.
func TestBorrowReleaseBudgetFollowsThePathRTT(t *testing.T) {
	for _, tc := range []struct{ rtt, min, max time.Duration }{
		{0, 4 * time.Second, 4 * time.Second}, // reconnecting or unmeasured
		{5 * time.Millisecond, time.Second, 1100 * time.Millisecond},
		{430 * time.Millisecond, 2500 * time.Millisecond, 3 * time.Second},
		{900 * time.Millisecond, 4 * time.Second, 4 * time.Second},
		{time.Minute, 4 * time.Second, 4 * time.Second},
	} {
		if got := borrowReleaseBudget(tc.rtt); got < tc.min || got > tc.max {
			t.Errorf("budget for a %v path = %v, want %v to %v", tc.rtt, got, tc.min, tc.max)
		} else if governorStopBound+got >= borrowLeaseReleaseBound {
			t.Errorf("a %v teardown outlasts the %v `borrow release` waits", governorStopBound+got, borrowLeaseReleaseBound)
		}
	}
}
