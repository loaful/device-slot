package tunnel

import (
	"context"
	"testing"
	"time"
)

// Paired echoes work on an uncommitted carrier (a candidate is measured
// before Commit), prepare reaches only the Host, and screen_tx only the
// Caller.
func TestGovernanceEchoAndNotesBeforeCommit(t *testing.T) {
	p := buildPairedDirectSession(t, pairOpts{}, pairOpts{})
	caller, host := p.rs.session, p.hs.session
	defer caller.Close()
	defer host.Close()
	if _, _, ok := caller.Committed(); ok {
		t.Fatal("fixture carrier is already committed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for i := 0; i < 3; i++ {
		rtt, err := caller.Echo(ctx)
		if err != nil || rtt <= 0 || rtt > 2*time.Second {
			t.Fatalf("caller echo %d: rtt=%v err=%v", i, rtt, err)
		}
		if _, err := host.Echo(ctx); err != nil {
			t.Fatalf("host echo %d: %v", i, err)
		}
	}
	hostNotes := make(chan Note, 4)
	callerNotes := make(chan Note, 4)
	host.SetNoteHandler(func(n Note) { hostNotes <- n })
	caller.SetNoteHandler(func(n Note) { callerNotes <- n })
	if err := caller.SendPrepare(PathRelay, 3); err != nil {
		t.Fatal(err)
	}
	host.SendScreenTx(2, 41)
	// The wrong direction is ignored.
	_ = host.SendPrepare(PathRelay, 9)
	caller.SendScreenTx(2, 99)
	select {
	case n := <-hostNotes:
		if n.Type != CtlTypePrepare || n.Path != PathRelay || n.Seq != 3 {
			t.Fatalf("host note %+v", n)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("prepare never reached the Host")
	}
	select {
	case n := <-callerNotes:
		if n.Type != CtlTypeScreenTx || n.Gen != 2 || n.Sent != 41 {
			t.Fatalf("caller note %+v", n)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("screen_tx never reached the Caller")
	}
	if _, err := caller.Echo(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case n := <-hostNotes:
		t.Fatalf("a Host-sent prepare was delivered: %+v", n)
	case n := <-callerNotes:
		t.Fatalf("a Caller-sent screen_tx was delivered: %+v", n)
	default:
	}
}

func TestGovernanceCtlMessagesValidate(t *testing.T) {
	bad := []CtlMessage{
		{Type: CtlTypeEcho},
		{Type: CtlTypeEcho, Nonce: "a", Epoch: 2},
		{Type: CtlTypePrepare, Path: PathRelay},
		{Type: CtlTypePrepare, Path: "nope", Attempt: 1},
		{Type: CtlTypeScreenTx, Gen: 1},
		{Type: CtlTypeScreenTx, Gen: 1, Bytes: 4, Path: PathRelay},
		{Type: CtlTypeProgress, Gen: 3},
	}
	for _, m := range bad {
		if validateCtlMessage(m) == nil {
			t.Errorf("accepted %+v", m)
		}
	}
	good := []CtlMessage{
		{Type: CtlTypeEcho, Nonce: "a"},
		{Type: CtlTypeEchoAck, Nonce: "a"},
		{Type: CtlTypePrepare, Path: PathDirectLAN, Attempt: 1},
		{Type: CtlTypeScreenTx, Gen: 1, Bytes: 4},
	}
	for _, m := range good {
		if err := validateCtlMessage(m); err != nil {
			t.Errorf("rejected %+v: %v", m, err)
		}
	}
}
