package adbcap

import (
	"testing"

	"github.com/loaful/device-slot/internal/tunnel"
)

// notifyingLink is a lease link that reports carrier replacements.
type notifyingLink struct {
	tunnel.LeaseLink
	ch chan struct{}
}

func (l notifyingLink) CarrierChanged() <-chan struct{} { return l.ch }

// The Caller's screen proxy holds the RemoteSession, not the link: the
// session forwards the link's carrier notification, so a cut wakes a
// suspended proxy at once instead of after its reconnect backoff (spec §12
// glitch budget; D1loss25open measured 320-420 ms without it).
func TestRemoteSessionForwardsCarrierChanged(t *testing.T) {
	ch := make(chan struct{})
	r := &RemoteSession{session: notifyingLink{ch: ch}}
	var notifier interface{ CarrierChanged() <-chan struct{} } = r
	if got := notifier.CarrierChanged(); got != (<-chan struct{})(ch) {
		t.Fatal("RemoteSession does not forward the link's CarrierChanged")
	}
	if got := (&RemoteSession{}).CarrierChanged(); got != nil {
		t.Fatal("a session without a multi-carrier link must return nil")
	}
}
