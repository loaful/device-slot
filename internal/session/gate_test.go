package session

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

const gateWait = 2 * time.Second

func TestGateCheckActiveFailsAfterStop(t *testing.T) {
	g := NewGate(nil)
	if err := g.CheckActive(); err != nil {
		t.Fatalf("live gate: %v", err)
	}
	_ = g.Revoke(envelope.CodePreempted)
	err := g.CheckActive()
	if err == nil {
		t.Fatal("CheckActive admitted payload after the Stop tombstone")
	}
	if c := envelope.As(err).Code; c != envelope.CodePreempted {
		t.Fatalf("code = %s, want %s", c, envelope.CodePreempted)
	}
}

func TestGateCheckActiveRunsLeasePredicate(t *testing.T) {
	want := envelope.New(envelope.CodeLeaseExpired, "expired")
	g := NewGate(func() error { return want })
	if err := g.CheckActive(); !errors.Is(err, want) {
		t.Fatalf("CheckActive = %v, want the lease predicate's error", err)
	}
	if _, err := g.Acquire(); !errors.Is(err, want) {
		t.Fatalf("Acquire = %v, want the lease predicate's error", err)
	}
}

// A Stop that lands while Acquire runs the (unlocked) lease predicate must
// still refuse the permit: the tombstone is rechecked under the lock.
func TestGateAcquireRacingStopIsRefused(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	g := NewGate(func() error {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
		return nil
	})
	res := make(chan error, 1)
	go func() {
		_, err := g.Acquire()
		res <- err
	}()
	<-entered
	revoked := make(chan struct{})
	go func() { _ = g.Revoke(envelope.CodePreempted); close(revoked) }()
	select {
	case <-revoked:
	case <-time.After(gateWait):
		t.Fatal("Revoke waited on a permit that was never granted")
	}
	close(release)
	if err := <-res; err == nil {
		t.Fatal("Acquire granted a permit after the barrier completed")
	}
}

func TestGateRevokeJoinsEveryPermit(t *testing.T) {
	g := NewGate(nil)
	p, err := g.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = g.Revoke(envelope.CodePreempted); close(done) }()
	select {
	case <-done:
		t.Fatal("barrier completed while a writer permit was still held")
	case <-time.After(100 * time.Millisecond):
	}
	p.Release()
	p.Release() // idempotent
	select {
	case <-done:
	case <-time.After(gateWait):
		t.Fatal("barrier did not complete after the last permit was released")
	}
	select {
	case <-g.Done():
	default:
		t.Fatal("Done not closed after the barrier")
	}
}

func TestGateSealAdmissionRefusesNewPermitsOnly(t *testing.T) {
	g := NewGate(nil)
	p, err := g.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	g.SealAdmission()
	if _, err := g.Acquire(); err == nil {
		t.Fatal("sealed gate granted a permit")
	}
	if err := g.CheckActive(); err != nil {
		t.Fatalf("sealing must not stop the gate: %v", err)
	}
	p.Release()
}

func TestGateAttachCarrierRefusedAfterStop(t *testing.T) {
	g := NewGate(nil)
	_ = g.Revoke(envelope.CodePreempted)
	if err := g.AttachCarrier(func() {}); err == nil {
		t.Fatal("a carrier attached after the barrier snapshot")
	}
}

func TestGateRegisterSinkRefusedAfterStop(t *testing.T) {
	g := NewGate(nil)
	_ = g.Revoke(envelope.CodePreempted)
	aborted := false
	if err := g.RegisterSink(Sink{Name: "late", Abort: func(envelope.Code) error { aborted = true; return nil }}); err == nil {
		t.Fatal("a sink registered after the barrier snapshot")
	}
	_ = g.Revoke(envelope.CodePreempted)
	if aborted {
		t.Fatal("late sink ran")
	}
}

func TestGateRevokeOrder(t *testing.T) {
	g := NewGate(nil)
	var order []string
	add := func(name string) {
		if err := g.RegisterSink(Sink{
			Name:    name,
			Quiesce: func() { order = append(order, "quiesce:"+name) },
			Abort:   func(envelope.Code) error { order = append(order, "abort:"+name); return nil },
		}); err != nil {
			t.Fatal(err)
		}
	}
	add("device")
	add("driver")
	if err := g.AttachCarrier(func() { order = append(order, "carrier") }); err != nil {
		t.Fatal(err)
	}
	if err := g.Revoke(envelope.CodePreempted); err != nil {
		t.Fatal(err)
	}
	want := []string{"quiesce:device", "quiesce:driver", "carrier", "abort:driver", "abort:device"}
	if len(order) != len(want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("order = %v, want %v", order, want)
		}
	}
	if err := g.Revoke(envelope.CodeInternal); err != nil || len(order) != len(want) {
		t.Fatalf("second Revoke re-ran the barrier: %v", order)
	}
}

func TestGateRevokeReportsFirstSinkError(t *testing.T) {
	g := NewGate(nil)
	first := envelope.New(envelope.CodeCleanupPending, "device")
	_ = g.RegisterSink(Sink{Name: "device", Abort: func(envelope.Code) error { return first }})
	_ = g.RegisterSink(Sink{Name: "driver", Abort: func(envelope.Code) error { return envelope.New(envelope.CodeInternal, "driver") }})
	if err := g.Revoke(envelope.CodePreempted); envelope.As(err).Message != "driver" {
		t.Fatalf("Revoke = %v, want the first abort's error (driver aborts first)", err)
	}
}
