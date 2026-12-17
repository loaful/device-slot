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
	host.SendBootPhase(BootPhaseMigration)
	// The wrong direction is ignored.
	_ = host.SendPrepare(PathRelay, 9)
	caller.SendScreenTx(2, 99)
	caller.SendBootPhase(BootPhaseReady)
	select {
	case n := <-hostNotes:
		if n.Type != CtlTypePrepare || n.Path != PathRelay || n.Seq != 3 {
			t.Fatalf("host note %+v", n)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("prepare never reached the Host")
	}
	seenScreenTx := false
	seenBootPhase := false
	for !seenScreenTx || !seenBootPhase {
		select {
		case n := <-callerNotes:
			switch n.Type {
			case CtlTypeScreenTx:
				if n.Gen != 2 || n.Sent != 41 {
					t.Fatalf("caller screen_tx note %+v", n)
				}
				seenScreenTx = true
			case CtlTypeBootPhase:
				if n.BootPhase != BootPhaseMigration {
					t.Fatalf("caller boot_phase note %+v", n)
				}
				seenBootPhase = true
			default:
				t.Fatalf("unexpected caller note %+v", n)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("missing caller notes: screen_tx=%v boot_phase=%v", seenScreenTx, seenBootPhase)
		}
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
		{Type: CtlTypeBootPhase},
		{Type: CtlTypeBootPhase, BootPhase: "bogus"},
		{Type: CtlTypeBootPhase, BootPhase: BootPhaseReady, Path: PathRelay},
		{Type: CtlTypeEcho, Nonce: "a", BootPhase: BootPhaseReady},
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
		{Type: CtlTypeBootPhase, BootPhase: BootPhaseStarting},
		{Type: CtlTypeBootPhase, BootPhase: BootPhaseBooting},
		{Type: CtlTypeBootPhase, BootPhase: BootPhaseMigration},
		{Type: CtlTypeBootPhase, BootPhase: BootPhaseReady},
		{Type: CtlTypeBootPhase, BootPhase: BootPhaseFailed},
	}
	for _, m := range good {
		if err := validateCtlMessage(m); err != nil {
			t.Errorf("rejected %+v: %v", m, err)
		}
	}
}

// TestBootPhaseEarlyBufferRetainsTerminalAfterNineMessages verifies S3-5 Round 2:
// when >8 alternating boot_phase ctl notes arrive before the Caller installs a
// note handler, the bounded buffer retains the initial phase and MUST retain
// the terminal ready/failed state instead of dropping it.
func TestBootPhaseEarlyBufferRetainsTerminalAfterNineMessages(t *testing.T) {
	p := buildPairedDirectSession(t, pairOpts{}, pairOpts{})
	caller, host := p.rs.session, p.hs.session
	defer caller.Close()
	defer host.Close()

	seq := []string{
		BootPhaseStarting,
		BootPhaseBooting,
		BootPhaseMigration,
		BootPhaseBooting,
		BootPhaseMigration,
		BootPhaseBooting,
		BootPhaseMigration,
		BootPhaseBooting,
		BootPhaseReady,
	}
	for _, ph := range seq {
		host.SendBootPhase(ph)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Flush ctl ordering via paired Echo before attaching Caller note handler.
	if _, err := caller.Echo(ctx); err != nil {
		t.Fatalf("Echo: %v", err)
	}

	var got []string
	caller.SetNoteHandler(func(n Note) {
		if n.Type == CtlTypeBootPhase {
			got = append(got, n.BootPhase)
		}
	})
	if len(got) == 0 || len(got) > maxPendingBootNotes {
		t.Fatalf("drained boot_phase len = %d (%v), want 1..%d", len(got), got, maxPendingBootNotes)
	}
	if got[0] != BootPhaseStarting {
		t.Fatalf("first drained phase = %q (%v), want %q", got[0], got, BootPhaseStarting)
	}
	if got[len(got)-1] != BootPhaseReady {
		t.Fatalf("last drained phase = %q (%v), want %q (terminal state dropped)", got[len(got)-1], got, BootPhaseReady)
	}
}
