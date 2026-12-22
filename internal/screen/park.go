package screen

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

// DefaultParkTTL bounds how long a lease-scoped capture stays parked with no
// screen lane attached. A later reopen starts a new capture, so a long
// outage does not keep the phone encoding for nobody.
const DefaultParkTTL = 30 * time.Second

// DefaultReconnectBudget bounds how long the Caller retries a lost screen
// lane: the lease's carrier-recovery grace (session.DefaultGrace).
const DefaultReconnectBudget = 2 * time.Minute

// A capture the device side ended (scrcpy-server died, its stream broke) is
// restarted at most maxCaptureRestarts times per captureRestartWindow, so a
// device that cannot hold a capture ends the screen instead of looping.
const (
	maxCaptureRestarts   = 3
	captureRestartWindow = time.Minute
)

// parkTier is what a parked capture must match to be reattached: the same
// rights and the same resolved encoder envelope (the direct tier versus the
// shared relay/TURN cap, spec §11), never the carrier itself.
type parkTier struct {
	rights  Rights
	encoder EncoderOptions
}

// HostParking owns the one lease-scoped scrcpy capture of a remote lease on
// the Host (v0.9.0 spec §11). A capture outlives its screen lane: when the
// lane is lost (a carrier switch or reconnect) the capture is parked, and the
// next screen open of the same lease and tier reattaches it under a new
// stream generation, starting from a fresh IDR. Stop, lease end, a device or
// scrcpy failure, a tier change, or the park TTL end the capture.
//
// HostParking is created per lease alongside the device access (Layer 3) so
// a new carrier never resets it; it is Stop-owned through Close, which the
// driver registers as a gate sink.
type HostParking struct {
	ttl time.Duration

	acqMu sync.Mutex // serializes acquire across carriers

	mu       sync.Mutex
	closed   bool
	sess     *Session
	tier     parkTier
	attached bool
	timer    *time.Timer
	parkSeq  uint64
	gen      uint64
	starts   uint64
	resumes  uint64
	restarts []time.Time // admitted restarts within captureRestartWindow
}

// NewHostParking returns an empty parking for one lease; ttl <= 0 uses
// DefaultParkTTL.
func NewHostParking(ttl time.Duration) *HostParking {
	if ttl <= 0 {
		ttl = DefaultParkTTL
	}
	return &HostParking{ttl: ttl}
}

// Close ends the parking for good (Owner Stop, lease end): no capture is
// attached or started afterwards. A capture it still holds is closed off the
// caller's goroutine, so the access barrier never waits on screen
// housekeeping (spec §10.3), but the close is registered with the bridge's
// deferred cleanup before Close returns: the lease owner's WaitCleanup
// always joins it before the slot is released.
func (hp *HostParking) Close(reason envelope.Code) {
	if hp == nil {
		return
	}
	hp.mu.Lock()
	if hp.closed {
		hp.mu.Unlock()
		return
	}
	hp.closed = true
	sess := hp.sess
	hp.sess, hp.attached = nil, false
	if hp.timer != nil {
		hp.timer.Stop()
		hp.timer = nil
	}
	hp.mu.Unlock()
	if sess != nil {
		if reason == "" {
			reason = envelope.CodePreempted
		}
		sess.closeInCleanup(reason)
	}
}

// Stats reports how many captures this lease started and how many times a
// parked capture was reattached (tests and telemetry; zero secrets).
func (hp *HostParking) Stats() (starts, resumes uint64) {
	hp.mu.Lock()
	defer hp.mu.Unlock()
	return hp.starts, hp.resumes
}

// Parked reports whether a capture is parked with no lane attached.
func (hp *HostParking) Parked() bool {
	hp.mu.Lock()
	defer hp.mu.Unlock()
	return hp.sess != nil && !hp.attached
}

// hostAttach is one attachment of the lease's capture to a screen lane: what
// the prepared handler serves and then releases.
type hostAttach struct {
	hp       *HostParking
	sess     *Session
	reattach bool

	restartOnce sync.Once
	restart     bool
}

// restarts reports whether this attachment's capture was ended by the device
// side while the lease can still start another one. The lane then closes with
// no End, so the Caller reconnects as for any lost lane and its next open
// starts the capture through acquire, after the old one's device cleanup is
// verified. The answer is fixed once the capture is lost.
func (a *hostAttach) restarts() bool {
	if a == nil || !a.sess.lostCapture() {
		return false
	}
	a.restartOnce.Do(func() {
		a.restart = a.sess.bridge.CheckActive() == nil && a.hp.admitRestart(time.Now())
	})
	return a.restart
}

func (hp *HostParking) admitRestart(now time.Time) bool {
	hp.mu.Lock()
	defer hp.mu.Unlock()
	hp.restarts = slices.DeleteFunc(hp.restarts, func(t time.Time) bool { return now.Sub(t) >= captureRestartWindow })
	if hp.closed || len(hp.restarts) >= maxCaptureRestarts {
		return false
	}
	hp.restarts = append(hp.restarts, now)
	return true
}

func sessionEnded(s *Session) bool {
	select {
	case <-s.Done():
		return true
	default:
		return false
	}
}

// acquire attaches the parked capture when it matches tier, or starts a new
// one (closing a mismatched or ended capture first and waiting for its
// deferred device cleanup, since the journal admits one capture per serial).
// Every attachment advances the lease's stream generation.
func (hp *HostParking) acquire(ctx context.Context, cfg HostScreenHandlerConfig, tier parkTier, start func(ctx context.Context) (*Session, error)) (*hostAttach, error) {
	hp.acqMu.Lock()
	defer hp.acqMu.Unlock()

	hp.mu.Lock()
	if hp.closed {
		hp.mu.Unlock()
		return nil, envelope.New(envelope.CodePreempted, "screen capture is closed")
	}
	old := hp.sess
	if old != nil && !hp.attached && hp.tier == tier && !sessionEnded(old) && cfg.Bridge.CheckActive() == nil {
		if hp.timer != nil {
			hp.timer.Stop()
			hp.timer = nil
		}
		hp.attached = true
		hp.gen++
		hp.resumes++
		old.setStreamGen(hp.gen)
		hp.mu.Unlock()
		return &hostAttach{hp: hp, sess: old, reattach: true}, nil
	}
	hp.sess, hp.attached = nil, false
	if hp.timer != nil {
		hp.timer.Stop()
		hp.timer = nil
	}
	hp.mu.Unlock()

	if old != nil {
		// A tier change or an ended capture restarts under the target cap
		// (hard recovery; voluntary cross-tier cuts are gated elsewhere).
		old.CloseDeferringDeviceCleanup(envelope.CodeSlotOffline)
		if err := cfg.Bridge.WaitCleanupContext(ctx); err != nil {
			return nil, envelope.New(envelope.CodePreempted, "lease closed during screen restart")
		}
		if cfg.Bridge.CleanupPending() {
			return nil, envelope.New(envelope.CodeCleanupPending, "slot %s is parked as cleanup_pending", cfg.Bridge.LeaseInfo().Serial)
		}
	}

	sess, err := start(ctx)
	if err != nil {
		return nil, err
	}
	hp.mu.Lock()
	if hp.closed {
		hp.mu.Unlock()
		sess.CloseDeferringDeviceCleanup(envelope.CodePreempted)
		return nil, envelope.New(envelope.CodePreempted, "screen capture is closed")
	}
	hp.sess, hp.tier, hp.attached = sess, tier, true
	hp.gen++
	hp.starts++
	sess.setStreamGen(hp.gen)
	hp.mu.Unlock()
	return &hostAttach{hp: hp, sess: sess}, nil
}

// release ends one attachment. With park set (the lane was lost while the
// capture and the lease stay healthy) the capture is parked for the TTL;
// otherwise it is closed with endCode.
func (a *hostAttach) release(park bool, endCode envelope.Code) {
	hp, sess := a.hp, a.sess
	if endCode == "" {
		endCode = envelope.CodeLeaseExpired
	}
	hp.mu.Lock()
	if hp.sess != sess {
		hp.mu.Unlock()
		sess.CloseDeferringDeviceCleanup(endCode)
		return
	}
	if park && !hp.closed && !sessionEnded(sess) && sess.bridge.CheckActive() == nil {
		hp.attached = false
		hp.parkSeq++
		seq := hp.parkSeq
		hp.timer = time.AfterFunc(hp.ttl, func() { hp.expire(sess, seq) })
		hp.mu.Unlock()
		return
	}
	hp.sess, hp.attached = nil, false
	hp.mu.Unlock()
	sess.CloseDeferringDeviceCleanup(endCode)
}

func (hp *HostParking) expire(sess *Session, seq uint64) {
	hp.mu.Lock()
	if hp.sess != sess || hp.attached || hp.parkSeq != seq {
		hp.mu.Unlock()
		return
	}
	hp.sess, hp.timer = nil, nil
	// Registered under mu: a Close that returns after this point has the
	// cleanup to join, and one that ran first left nothing to expire.
	sess.closeInCleanup(envelope.CodeLeaseExpired)
	hp.mu.Unlock()
}
