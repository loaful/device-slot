package lend

import (
	"context"
	"errors"
	"testing"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
)

// The recovery classifier is the activation rule: only a reachability
// failure or the round's own cancellation may fall back (codex S2-11).
func TestClassifyRecoveryErrKeepsOnlyReachabilityRecoverable(t *testing.T) {
	live := context.Background()
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	cases := []struct {
		name  string
		ctx   context.Context
		err   error
		fatal bool
	}{
		{"pin", live, envelope.New(envelope.CodeApprovalBindingFailed, "direct QUIC accept rejected by TLS pin or ALPN policy"), true},
		{"plain", live, errors.New("unexpected"), true},
		{"reachability", live, &DirectFallbackError{Reason: tunnel.FallbackICETimeout, Err: errors.New("ice")}, false},
		// The peer's pair ended (its attempt failed and closed the lane)
		// before this side completed anything: reachability, not a pin.
		{"signaling-lost", live, envelope.New(envelope.CodeBrokerUnreachable, "read lend signaling message: connection closed"), false},
		{"deadline", live, context.DeadlineExceeded, false},
		{"own-cancel", gone, envelope.New(envelope.CodeApprovalBindingFailed, "closed while cancelled"), false},
	}
	for _, c := range cases {
		if got := session.IsFatal(classifyRecoveryErr(c.ctx, c.err)); got != c.fatal {
			t.Errorf("%s: fatal = %t, want %t", c.name, got, c.fatal)
		}
	}
}
