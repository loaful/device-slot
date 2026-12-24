package cli

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// Direct may answer while the relay's handshake is under way. Whichever of the
// two the lease begins on, direct then serves it, and no socket to the broker
// stays or comes back.
func TestDirectFoundDuringTheRelaysHandshakeLeavesNoRelay(t *testing.T) {
	t.Parallel()
	for _, late := range []time.Duration{900, 1300, 1600, 1900} {
		t.Run(strconv.Itoa(int(late)), func(t *testing.T) {
			t.Parallel()
			l := startLab(t, labConfig{RTT: 40 * time.Millisecond, HostRound: func() { time.Sleep(late * time.Millisecond) }})
			if l.dials() == 0 {
				t.Fatal("the relay was never dialed: the case tests nothing")
			}
			cold := func() bool {
				return l.open() == 0 && strings.HasPrefix(l.serving(labCaller), "direct") && strings.HasPrefix(l.serving(labHost), "direct")
			}
			for end := labNow() + 20*time.Second; !cold(); time.Sleep(20 * time.Millisecond) {
				if labNow() > end {
					t.Fatalf("began on %s: the Caller is on %s, the Host on %s, %d broker sockets", l.hold.Path, l.serving(labCaller), l.serving(labHost), l.open())
				}
			}
			dials := l.dials()
			time.Sleep(3 * time.Second)
			if l.open() != 0 || l.dials() != dials {
				t.Errorf("began on %s: %d broker sockets, %d new dials while direct serves", l.hold.Path, l.open(), l.dials()-dials)
			}
			t.Logf("began on %s", l.hold.Path)
		})
	}
}
