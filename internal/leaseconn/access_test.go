package leaseconn

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/route"
	"github.com/loaful/device-slot/internal/tunnel"
)

// A lease that lost its right before its transport was up never commits.
func TestALostRightMakesNoLease(t *testing.T) {
	t.Parallel()
	lost := envelope.New(envelope.CodeSuperseded, "the fence moved on")
	for name, tc := range map[string]struct {
		caller, late, deadline bool
	}{
		"host fence":                {},
		"host deadline":             {deadline: true},
		"host fence, at the end":    {late: true},
		"host deadline, at the end": {late: true, deadline: true},
		"caller fence":              {caller: true},
		"caller fence, at the end":  {caller: true, late: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var gone atomic.Bool
			var asked atomic.Int32
			gone.Store(!tc.late)
			p := newPair(t, lend.TransportRelay, func(c *Config) {
				if c.Caller == tc.caller {
					check := func() error {
						if gone.Load() {
							return lost
						}
						if tc.late && !tc.caller {
							gone.Store(true) // the Host began; the Caller's Hello is yet to come
						}
						return nil
					}
					if tc.deadline {
						c.CheckDeadline = check
					} else {
						c.CheckFence = func(string, uint64) error { return check() }
					}
				}
				if !c.Caller && tc.caller && tc.late {
					// The Caller's right ends while the Host confirms.
					c.CheckFence = func(string, uint64) error {
						if asked.Add(1) == 2 {
							gone.Store(true)
						}
						return nil
					}
				}
			})
			cerr, herr := p.handshake(t)
			err := herr
			if tc.caller {
				err = cerr
			}
			if !errors.Is(err, lost) {
				t.Fatalf("caller %v, host %v", cerr, herr)
			}
			if cerr == nil || herr == nil {
				t.Fatalf("one side has a lease that the other refused: caller %v, host %v", cerr, herr)
			}
		})
	}
}

// The Host's right ends while it waits for the Caller's last word.
func TestAHostThatLostItsRightWhileItWaitedHasNoLease(t *testing.T) {
	t.Parallel()
	lost := envelope.New(envelope.CodeLeaseExpired, "the lease is over")
	var gone atomic.Bool
	var asked atomic.Int32
	p := newPair(t, lend.TransportRelay, func(c *Config) {
		if !c.Caller {
			c.CheckDeadline = func() error {
				if gone.Load() {
					return lost
				}
				return nil
			}
			return
		}
		c.CheckFence = func(string, uint64) error {
			if asked.Add(1) == 2 { // the Host has answered, the last word is next
				gone.Store(true)
			}
			return nil
		}
	})
	if _, herr := p.handshake(t); !errors.Is(herr, lost) {
		t.Fatalf("host %v, want its lost right", herr)
	}
}

// What the Host records is the route it knows, not the one the Caller names.
func TestTheHostNamesItsOwnPath(t *testing.T) {
	t.Parallel()
	p := newPair(t, lend.TransportAuto, nil)
	w := newWire(tunnel.PathDirectLAN)
	p.add(t, w)
	p.caller.mu.Lock()
	p.caller.routes[route.Direct] = newWire(tunnel.PathDirectP2P).ends[0]
	p.caller.mu.Unlock()
	p.connect(t)
	if path := p.host.Path(); path != tunnel.PathDirectLAN {
		t.Fatalf("the Host recorded %q", path)
	}
}

// After Owner Stop no ICE round begins, whatever the peer or the network do.
func TestNoRoundAfterTheAccessEnded(t *testing.T) {
	t.Parallel()
	ice := &fakeICE{size: 20}
	var address atomic.Value
	address.Store("a")
	var ended atomic.Bool
	p := newPair(t, lend.TransportAuto, func(c *Config) {
		inner := ice.round(c.Caller)
		c.Round = func(ctx context.Context, r lend.RoundRequest) (lend.UDPRoute, *tunnel.PathAttribution, error) {
			if !c.Caller && ended.Load() {
				t.Error("the Host began a round after the stop")
			}
			return inner(ctx, r)
		}
		c.Addresses = func() string { return address.Load().(string) }
	})
	p.add(t, newWire(tunnel.PathDirectLAN))
	p.connect(t)
	defer p.caller.Busy()()
	ended.Store(true)
	_ = p.host.CloseDataLane()
	address.Store("b")
	p.host.rounds.receive(wave(route.Direct, 9))
	time.Sleep(time.Second)
	if err := p.host.AddRoute(newWire(tunnel.PathDirectP2P).ends[1]); err == nil {
		t.Fatal("a route came in after the stop")
	}
}

// A round waits for the sockets of the one before it. When the lease ends
// meanwhile, it opens none.
func TestAWaitingRoundEndsWithTheAccess(t *testing.T) {
	t.Parallel()
	var begun atomic.Int32
	release := make(chan struct{})
	p := newPair(t, lend.TransportAuto, func(c *Config) {
		c.Round = func(context.Context, lend.RoundRequest) (lend.UDPRoute, *tunnel.PathAttribution, error) {
			if !c.Caller {
				begun.Add(1)
				<-release // slow to give up its sockets
			}
			return nil, nil, errors.New("no route")
		}
	})
	p.add(t, newWire(tunnel.PathDirectLAN))
	p.connect(t)
	p.host.rounds.start(route.Direct, 1)
	for begun.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	second := p.host.rounds.start(route.Direct, 2)
	_ = p.host.CloseDataLane()
	close(release)
	<-second
	if n := begun.Load(); n != 1 {
		t.Fatalf("%d rounds began, the second after the stop", n)
	}
}

func wave(k route.Kind, id uint32) []byte {
	body, _ := json.Marshal(lend.PathCandidates{Attempt: 1, Ufrag: "u", Pwd: "p"})
	return signal(sigWave, k, id, part{}, 1, body)
}

// The Caller numbers the rounds, but cannot make the Host run many at once,
// nor one over a TURN server the Host does not have.
func TestTheHostRunsOneRoundAtATime(t *testing.T) {
	t.Parallel()
	var running, most, runs, turn atomic.Int32
	p := newPair(t, lend.TransportRelay, func(c *Config) {
		if c.Caller {
			return
		}
		c.Round = func(ctx context.Context, r lend.RoundRequest) (lend.UDPRoute, *tunnel.PathAttribution, error) {
			if r.Class == lend.ClassTURN {
				turn.Add(1)
			}
			runs.Add(1)
			most.Store(max(most.Load(), running.Add(1)))
			defer running.Add(-1)
			<-ctx.Done()
			time.Sleep(30 * time.Millisecond) // sockets take a moment to close
			return nil, nil, ctx.Err()
		}
	})
	p.connect(t)
	began := time.Now()
	for id := uint32(1); id <= 200; id++ {
		p.host.rounds.receive(wave(route.Direct, id))
		p.host.rounds.receive(wave(route.TURN, id))
		time.Sleep(10 * time.Millisecond)
	}
	took := time.Since(began)
	if most.Load() != 1 || turn.Load() != 0 || runs.Load() < 2 || int(runs.Load()) > int(took/roundApart)+2 {
		t.Fatalf("%d rounds in %v, %d at once, %d over TURN", runs.Load(), took, most.Load(), turn.Load())
	}
}
