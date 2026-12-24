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
			var gone, committed atomic.Bool
			gone.Store(!tc.late)
			p := newPair(t, route.RelayOnly, func(c *Config) {
				if c.Caller == tc.caller {
					check := func() error {
						if gone.Load() {
							return lost
						}
						return nil
					}
					if tc.deadline {
						c.CheckDeadline = check
					} else {
						c.CheckFence = func(string, uint64) error { return check() }
					}
				}
				if !c.Caller {
					c.OnCommit = func(tunnel.PathKind) error {
						committed.Store(true)
						gone.Store(true) // the Caller's right ends while the Host confirms
						return nil
					}
				}
			})
			if tc.late && !tc.caller {
				go func() { // after the Host began, before the Caller's Hello
					eventually(t, "the Host's connections", 5*time.Second, func() bool {
						return p.host.lanes[route.Interactive].conn.Load() != nil
					})
					gone.Store(true)
				}()
				p.net.delay.Store(int64(50 * time.Millisecond))
			}
			cerr, herr := p.handshake(t)
			err := herr
			if tc.caller {
				err = cerr
			}
			if !errors.Is(err, lost) {
				t.Fatalf("caller %v, host %v", cerr, herr)
			}
			if !tc.caller && (committed.Load() || cerr == nil) {
				t.Fatalf("committed %t, caller %v", committed.Load(), cerr)
			}
		})
	}
}

// What the Host records is the route it knows, not the one the Caller names.
func TestTheHostNamesItsOwnPath(t *testing.T) {
	t.Parallel()
	got := make(chan tunnel.PathKind, 1)
	p := newPair(t, route.Auto, func(c *Config) {
		c.OnCommit = func(path tunnel.PathKind) error { got <- path; return nil }
	})
	w := newWire(tunnel.PathDirectLAN)
	p.add(t, w)
	p.caller.mu.Lock()
	p.caller.paths[route.Direct] = tunnel.PathDirectP2P
	p.caller.mu.Unlock()
	p.connect(t)
	if path := <-got; path != tunnel.PathDirectLAN {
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
	p := newPair(t, route.Auto, func(c *Config) {
		inner := ice.round(c.Caller)
		c.Round = func(ctx context.Context, r RoundRequest) (UDP, *tunnel.PathAttribution, error) {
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

func wave(k route.Kind, id uint32) []byte {
	body, _ := json.Marshal(lend.PathCandidates{Attempt: 1, Ufrag: "u", Pwd: "p"})
	return signal(sigWave, k, id, part{}, 1, body)
}

// The Caller numbers the rounds, but cannot make the Host run many at once,
// nor one over a TURN server the Host does not have.
func TestTheHostRunsOneRoundAtATime(t *testing.T) {
	t.Parallel()
	var running, most, runs, turn atomic.Int32
	p := newPair(t, route.RelayOnly, func(c *Config) {
		if c.Caller {
			return
		}
		c.Round = func(ctx context.Context, r RoundRequest) (UDP, *tunnel.PathAttribution, error) {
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
	for id := uint32(1); id <= 200; id++ {
		p.host.rounds.receive(wave(route.Direct, id))
		p.host.rounds.receive(wave(route.TURN, id))
		time.Sleep(10 * time.Millisecond)
	}
	if most.Load() != 1 || turn.Load() != 0 || runs.Load() < 2 || runs.Load() > 6 {
		t.Fatalf("%d rounds in 2 s, %d at once, %d over TURN", runs.Load(), most.Load(), turn.Load())
	}
}
