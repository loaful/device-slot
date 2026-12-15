// Package session is the Layer 2 session coordinator (v0.9.0 spec §4, §6.2,
// §10): the per-lease delivery gate with its writer permits and registered
// sinks, and the Host-side Owner Stop access barrier. Goal 01 runs a single
// epoch, so the gate carries no epoch registry yet.
//
// session never reaches a platform driver (ADB, screen, iOS): drivers
// register their sinks and take writer permits here (internal/archtest).
package session

import (
	"sync"

	"github.com/loaful/device-slot/internal/envelope"
)

// Sink is a device-facing writer a driver registers with the gate. The
// barrier calls every Quiesce (bounded by the sink) in registration order,
// then aborts the carrier's data streams, then calls every Abort in reverse
// registration order; Abort must force-close the sink and join its own
// writers before returning.
type Sink struct {
	Name    string
	Quiesce func()
	Abort   func(reason envelope.Code) error
}

// Gate is the per-lease delivery gate (spec §6.2): one short lock, never
// held over blocking work. Its predicate is the Layer 1 lease check plus the
// Stop tombstone; every admission takes a writer permit under the same lock,
// so the barrier can join every writer admitted before the tombstone.
type Gate struct {
	check func() error

	mu       sync.Mutex
	stopped  bool
	reason   envelope.Code
	sealed   bool
	inflight int
	idle     *sync.Cond
	sinks    []Sink
	carriers []func()

	revokeOnce sync.Once
	revokeErr  error
	done       chan struct{}
}

// NewGate returns a gate whose predicate is check (live lease, fence,
// deadline; nil means always live until Stop).
func NewGate(check func() error) *Gate {
	g := &Gate{check: check, done: make(chan struct{})}
	g.idle = sync.NewCond(&g.mu)
	return g
}

func (g *Gate) stoppedErr() error {
	code := g.reason
	if code == "" {
		code = envelope.CodePreempted
	}
	return envelope.New(code, "access revoked")
}

// CheckActive reports whether the gate admits payload: it fails fast once
// the Stop tombstone is set, and otherwise runs the lease predicate.
func (g *Gate) CheckActive() error {
	g.mu.Lock()
	stopped := g.stopped
	var err error
	if stopped {
		err = g.stoppedErr()
	}
	g.mu.Unlock()
	if stopped {
		return err
	}
	if g.check != nil {
		return g.check()
	}
	return nil
}

// Permit is one admitted in-flight writer. Release is idempotent.
type Permit struct {
	g    *Gate
	once *sync.Once
}

// Release ends the writer; the barrier's join waits for every unreleased
// permit.
func (p Permit) Release() {
	if p.g == nil {
		return
	}
	p.once.Do(func() {
		p.g.mu.Lock()
		p.g.inflight--
		if p.g.inflight == 0 {
			p.g.idle.Broadcast()
		}
		p.g.mu.Unlock()
	})
}

// Acquire admits one writer: it refuses after the tombstone or after
// SealAdmission, and otherwise runs the lease predicate outside the lock and
// rechecks the tombstone before counting the permit.
func (g *Gate) Acquire() (Permit, error) {
	if err := g.CheckActive(); err != nil {
		return Permit{}, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stopped {
		return Permit{}, g.stoppedErr()
	}
	if g.sealed {
		return Permit{}, envelope.New(envelope.CodeLeaseExpired, "admission ended")
	}
	g.inflight++
	return Permit{g: g, once: &sync.Once{}}, nil
}

// SealAdmission refuses every new permit without stopping the gate (the
// Caller released, or teardown began); in-flight writers continue.
func (g *Gate) SealAdmission() {
	g.mu.Lock()
	g.sealed = true
	g.mu.Unlock()
}

// RegisterSink adds a driver sink. It is refused after the tombstone so a
// sink can never appear after the barrier's snapshot.
func (g *Gate) RegisterSink(s Sink) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stopped {
		return g.stoppedErr()
	}
	g.sinks = append(g.sinks, s)
	return nil
}

// AttachCarrier registers the data-lane abort of a carrier that is about to
// serve. It is refused after the tombstone: a carrier that finished its
// setup after Stop must be closed by its caller and never serve.
func (g *Gate) AttachCarrier(abortData func()) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stopped {
		return g.stoppedErr()
	}
	g.carriers = append(g.carriers, abortData)
	return nil
}

// Stopped reports whether the tombstone is set.
func (g *Gate) Stopped() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.stopped
}

// Done is closed once the access barrier completed.
func (g *Gate) Done() <-chan struct{} { return g.done }

// Revoke runs the access barrier once (spec §10.2): set the tombstone and
// seal admission under the lock, quiesce every sink, abort every attached
// carrier's data streams, abort every sink (each joins its own writers),
// then join every writer permit. When Revoke returns, the barrier is
// complete: no permit is outstanding and no sink accepts a write. It is
// safe to call from the Stop handler itself; concurrent and later calls
// wait for and return the first result.
func (g *Gate) Revoke(reason envelope.Code) error {
	g.revokeOnce.Do(func() {
		g.mu.Lock()
		g.stopped = true
		g.sealed = true
		g.reason = reason
		sinks := append([]Sink(nil), g.sinks...)
		carriers := append([]func(){}, g.carriers...)
		g.mu.Unlock()

		for _, s := range sinks {
			if s.Quiesce != nil {
				s.Quiesce()
			}
		}
		for _, abort := range carriers {
			abort()
		}
		// Abort in reverse registration order, like defer: a driver
		// registered on top of the device access aborts before it.
		for i := len(sinks) - 1; i >= 0; i-- {
			if a := sinks[i].Abort; a != nil {
				if err := a(reason); err != nil && g.revokeErr == nil {
					g.revokeErr = err
				}
			}
		}
		g.mu.Lock()
		for g.inflight > 0 {
			g.idle.Wait()
		}
		g.mu.Unlock()
		close(g.done)
	})
	return g.revokeErr
}
