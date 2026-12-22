package session

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/tunnel"
)

const (
	networkPoll = 250 * time.Millisecond
	silencePoll = 100 * time.Millisecond

	// A probe after a network change is lost after probeBase plus four
	// round trips, at most probeMax.
	probeBase = 500 * time.Millisecond
	probeMax  = 3 * time.Second
)

// probeBound is how long the probe may stay unanswered. gone means that the
// carrier's own local address went away. Without that, silence is the only
// evidence, and the probe waits as long as the loss bound of a busy carrier:
// a short stall is no loss, whatever other address came or went meanwhile.
func probeBound(rtt time.Duration, gone bool) time.Duration {
	switch {
	case !gone:
		return probeMax + tunnel.StallGrace(rtt)
	case rtt <= 0:
		return 2 * probeBase
	}
	return min(probeBase+4*rtt, probeMax)
}

// ownAddressGone reports that the digest known had a local address of c that
// cur lacks. An address the digest never had (a local proxy, a relayed
// allocation) proves nothing.
func ownAddressGone(c Carrier, known, cur string) bool {
	return slices.ContainsFunc(c.LocalAddrs(), func(a netip.Addr) bool {
		return hasAddress(known, a) && !hasAddress(cur, a)
	})
}

func hasAddress(digest string, a netip.Addr) bool {
	want := tunnel.AddressToken(a)
	for entry := range strings.SplitSeq(digest, ",") {
		if token, _, _ := strings.Cut(entry, "."); token == want {
			return true
		}
	}
	return false
}

// watchNetwork reacts to a change of the local addresses. A change proves
// nothing about the serving carrier (a second interface, a rotated IPv6
// address), so the carrier is probed and declared lost only when it does not
// answer. While no address is left there is nothing to recover over; coming
// back under the same address leaves the carrier to its own loss bounds,
// because it may well have survived.
func (l *Link) watchNetwork() {
	defer l.wg.Done()
	tick := time.NewTicker(networkPoll)
	defer tick.Stop()
	known := l.cfg.Network()
	for {
		select {
		case <-l.ctx.Done():
			return
		case <-tick.C:
		}
		cur := l.cfg.Network()
		if cur == "" || cur == known {
			continue
		}
		before := known
		known = cur
		// A recovery already under way redials by itself.
		if c, live, _ := l.current(); live {
			gone := ownAddressGone(c, before, cur)
			l.wg.Add(1)
			go func() {
				defer l.wg.Done()
				l.probe(c, gone)
			}()
		}
	}
}

func (l *Link) probe(c Carrier, gone bool) {
	bound := probeBound(c.CtlRTT(), gone)
	ctx, cancel := context.WithTimeout(l.ctx, bound)
	defer cancel()
	if _, err := c.Echo(ctx); err == nil || l.ctx.Err() != nil {
		return
	}
	if c.LastAuthRXAge() < bound/2 {
		return // the peer is still heard: the echo is only late
	}
	l.declareLost(c)
}

// declareLost ends c as lost if it still serves.
func (l *Link) declareLost(c Carrier) {
	if cur, live, _ := l.current(); live && cur == c {
		c.DeclareLivenessLost()
	}
}

// listenForWake waits on the peer's wake lane while the serving carrier is
// silent. A peer that changed network knows at once that the carrier is
// gone; this side would otherwise learn it only from its own loss bounds.
func (l *Link) listenForWake() {
	defer l.wg.Done()
	tick := time.NewTicker(silencePoll)
	defer tick.Stop()
	for {
		select {
		case <-l.ctx.Done():
			return
		case <-tick.C:
		}
		if c, live, _ := l.current(); live && c.Silent() {
			l.awaitWake(c, tick.C)
		}
	}
}

// awaitWake listens until the peer woke this side, or c is heard again or no
// longer serves.
func (l *Link) awaitWake(c Carrier, tick <-chan time.Time) {
	ctx, cancel := context.WithCancel(l.ctx)
	defer cancel()
	l.mu.Lock()
	round := Round{RGen: l.rgen, Unconfirmed: l.unconf}
	l.mu.Unlock()
	woke := make(chan error, 1)
	go func() { woke <- l.cfg.AwaitWake(ctx, round) }()
	for {
		select {
		case <-ctx.Done():
			return
		case err := <-woke:
			if err == nil {
				l.declareLost(c)
			}
			return
		case <-tick:
			if cur, live, _ := l.current(); !live || cur != c || !c.Silent() {
				return
			}
		}
	}
}
