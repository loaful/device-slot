package tunnel

import (
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

// FenceCheck verifies that (leaseID, fence) is still the live active
// generation before admitting or decrypting a tunnel frame (spec §4, X1).
type FenceCheck func(leaseID string, fence uint64) error

// DeadlineCheck verifies that the lease has not expired on either the wall
// clock or the monotonic clock before reading or writing any tunnel frame
// (v0.3.0 spec §8).
type DeadlineCheck func() error

//go:noinline
func runDeadlineCheck(fn DeadlineCheck) error {
	if fn == nil {
		return nil
	}
	return fn()
}

// DualDeadline tracks a lease or offer deadline on BOTH the wall clock
// (stripped of any monotonic reading so OS sleep/wake jumps are caught) AND
// the monotonic clock (catching backward wall-clock steps).
type DualDeadline struct {
	leaseID     string
	expiresWall time.Time
	createdAt   time.Time
	createdMono time.Duration
	ttl         time.Duration
	nowWall     func() time.Time
	nowMono     func() time.Duration
}

// NewDualDeadline builds a wall+monotonic deadline bounded by both expiresWall
// and ttl elapsed from creation. nowWall and nowMono default to time.Now().
func NewDualDeadline(leaseID string, expiresWall time.Time, ttl time.Duration, nowWall func() time.Time, nowMono func() time.Duration) *DualDeadline {
	if nowWall == nil {
		nowWall = time.Now
	}
	created := nowWall()
	var createdMono time.Duration
	if nowMono != nil {
		createdMono = nowMono()
	}
	wall := expiresWall.UTC().Round(0)
	if ttl <= 0 && !wall.IsZero() {
		ttl = wall.Sub(created.UTC().Round(0))
	}
	return &DualDeadline{
		leaseID:     leaseID,
		expiresWall: wall,
		createdAt:   created,
		createdMono: createdMono,
		ttl:         ttl,
		nowWall:     nowWall,
		nowMono:     nowMono,
	}
}

// IsExpired reports whether either the wall-clock deadline or the monotonic
// elapsed TTL has been reached.
func (d *DualDeadline) IsExpired() bool {
	if d == nil || d.expiresWall.IsZero() {
		return false
	}
	now := d.nowWall()
	if !now.UTC().Round(0).Before(d.expiresWall) {
		return true
	}
	if d.ttl > 0 {
		var elapsed time.Duration
		if d.nowMono != nil {
			elapsed = d.nowMono() - d.createdMono
		} else {
			elapsed = now.Sub(d.createdAt)
		}
		if elapsed >= d.ttl {
			return true
		}
	}
	return false
}

// Remaining returns the smaller of the remaining wall-clock and monotonic
// durations, or 0 once expired.
func (d *DualDeadline) Remaining() time.Duration {
	if d == nil || d.expiresWall.IsZero() {
		return 0
	}
	now := d.nowWall()
	wallRem := d.expiresWall.Sub(now.UTC().Round(0))
	if wallRem <= 0 {
		return 0
	}
	rem := wallRem
	if d.ttl > 0 {
		var elapsed time.Duration
		if d.nowMono != nil {
			elapsed = d.nowMono() - d.createdMono
		} else {
			elapsed = now.Sub(d.createdAt)
		}
		monoRem := d.ttl - elapsed
		if monoRem < rem {
			rem = monoRem
		}
	}
	if rem <= 0 {
		return 0
	}
	return rem
}

// Check returns CodeLeaseExpired if the deadline has passed on either clock.
func (d *DualDeadline) Check() error {
	if d.IsExpired() {
		if d.leaseID != "" {
			return envelope.New(envelope.CodeLeaseExpired, "lease %s expired", d.leaseID)
		}
		return envelope.New(envelope.CodeLeaseExpired, "lease deadline expired")
	}
	return nil
}

// WithGrace derives a bounded DualDeadline anchored at the same creation
// instant on both wall and monotonic clocks, extended by grace. Used by the
// independent ctl lane so authenticated terminal notices and acks can complete
// immediately after the data barrier closes on lease expiry (spec §5.3).
func (d *DualDeadline) WithGrace(grace time.Duration) *DualDeadline {
	if d == nil || d.expiresWall.IsZero() {
		return nil
	}
	if grace < 0 {
		grace = 0
	}
	return &DualDeadline{
		leaseID:     d.leaseID,
		expiresWall: d.expiresWall.Add(grace),
		createdAt:   d.createdAt,
		createdMono: d.createdMono,
		ttl:         d.ttl + grace,
		nowWall:     d.nowWall,
		nowMono:     d.nowMono,
	}
}
