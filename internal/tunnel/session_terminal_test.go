package tunnel

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// Wrong-generation terminal messages injected directly on the encrypted ctl
// lane MUST be ignored by the Session and never fire terminal handlers or
// populate TerminalNotice (moved from the ADB driver tests in v0.9.0: the
// generation check is a Layer 2 property).
func TestCtlWrongGenerationTerminalMessagesIgnored(t *testing.T) {
	var hostCB, callerCB atomic.Int32
	p := buildPairedDirectSession(t, pairOpts{}, pairOpts{})
	p.hs.session.SetHandlers(func(TerminalNotice) { hostCB.Add(1) }, nil, nil, nil)
	p.rs.session.SetHandlers(func(TerminalNotice) { callerCB.Add(1) }, nil, nil, nil)
	for _, msg := range []CtlMessage{
		{Type: CtlTypeCallerReleased, LeaseID: "sl-wrong", Fence: 5, Cause: CauseCallerReleased},
		{Type: CtlTypeCallerReleased, LeaseID: "sl-term-1", Fence: 99, Cause: CauseCallerReleased},
	} {
		if err := p.rs.session.sendCtlSync(context.Background(), msg); err != nil {
			t.Fatalf("send bad caller_released: %v", err)
		}
	}
	for _, msg := range []CtlMessage{
		{Type: CtlTypeOwnerRevoked, LeaseID: "sl-wrong", Fence: 5, Cause: CauseOwnerRevoked},
		{Type: CtlTypeOwnerRevoked, LeaseID: "sl-term-1", Fence: 99, Cause: CauseOwnerRevoked},
	} {
		if err := p.hs.session.sendCtlSync(context.Background(), msg); err != nil {
			t.Fatalf("send bad owner_revoked: %v", err)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if hostCB.Load() != 0 || callerCB.Load() != 0 {
		t.Fatalf("wrong-gen ctl terminal messages fired callbacks: host=%d caller=%d", hostCB.Load(), callerCB.Load())
	}
	if n, ok := p.rs.session.TerminalNotice(); ok {
		t.Fatalf("wrong-gen owner_revoked recorded TerminalNotice: %+v", n)
	}
	if n, ok := p.hs.session.TerminalNotice(); ok {
		t.Fatalf("wrong-gen caller_released recorded TerminalNotice: %+v", n)
	}
}
