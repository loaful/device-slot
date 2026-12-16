package tunnel_test

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbcap"
	"github.com/loaful/device-slot/internal/tunnel"
)

// v0.9.0 spec §9: an active carrier (an open stream) declares a blackholed
// peer dead after 3 consecutive missed 1 s challenges, 3.0-4.05 s after
// the blackhole, on both sides on their own.
func TestLivenessActiveBlackholeDetectedWithinFourSeconds(t *testing.T) {
	relay := startEmulatedSlowRelay(t, 4<<20, 20*time.Millisecond)
	up := startRelayTestUpstream(t, "USB-RELAY-1")
	_, hSess, cSess, _, rs, _ := dialRelayTestPair(t, relay.BrokerURL(), up.dialer(),
		tunnel.MuxConfig{}, tunnel.MuxConfig{},
		adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
	)
	// An idle open stream makes the carrier active.
	st, err := rs.OpenService(context.Background(), "shell:paused_sink")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	time.Sleep(1500 * time.Millisecond) // healthy and active: never declared dead
	select {
	case <-cSess.Done():
		t.Fatalf("healthy active carrier ended: %+v", cSess.CloseReport())
	default:
	}
	start := time.Now()
	relay.SetBlackhole(true)
	for name, s := range map[string]*tunnel.Session{"caller": cSess, "host": hSess} {
		select {
		case <-s.Done():
		case <-time.After(6 * time.Second):
			t.Fatalf("%s did not detect the blackhole within 6 s", name)
		}
		d := time.Since(start)
		if rep := s.CloseReport(); rep.Cause != tunnel.CauseLivenessLost {
			t.Fatalf("%s cause = %s, want liveness_lost", name, rep.Cause)
		}
		t.Logf("%s detected the blackhole after %v", name, d.Round(time.Millisecond))
		if d < 2900*time.Millisecond || d > 4300*time.Millisecond {
			t.Fatalf("%s detection = %v, want 3.0-4.05 s (+scheduling)", name, d)
		}
	}
}

// An idle carrier (no stream, no screen) keeps the 10 s / 20 s cadence.
func TestLivenessIdleCarrierKeepsTheSlowCadence(t *testing.T) {
	relay := startEmulatedSlowRelay(t, 4<<20, 20*time.Millisecond)
	up := startRelayTestUpstream(t, "USB-RELAY-1")
	_, _, cSess, _, _, _ := dialRelayTestPair(t, relay.BrokerURL(), up.dialer(),
		tunnel.MuxConfig{}, tunnel.MuxConfig{},
		adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
	)
	start := time.Now()
	relay.SetBlackhole(true)
	select {
	case <-cSess.Done():
	case <-time.After(25 * time.Second):
		t.Fatal("idle carrier outlived 20 s of blackhole")
	}
	d := time.Since(start)
	t.Logf("idle detection after %v", d.Round(time.Millisecond))
	if d < 9*time.Second {
		t.Fatalf("idle carrier declared dead after %v: the active cadence ran with nothing open", d)
	}
}

// One busy direction lost while ctl stays healthy: transmitted data with
// no authenticated peer receipt for 4 s is dead.
func TestLivenessBusyDirectionLossDetectedInFourSeconds(t *testing.T) {
	relay := startEmulatedSlowRelay(t, 4<<20, 20*time.Millisecond)
	up := startRelayTestUpstream(t, "USB-RELAY-1")
	_, _, cSess, _, rs, _ := dialRelayTestPair(t, relay.BrokerURL(), up.dialer(),
		tunnel.MuxConfig{}, tunnel.MuxConfig{},
		adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
	)
	st, err := rs.OpenService(context.Background(), "shell:echo pre-drop")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(st)
	_ = st.Close()
	relay.SetChannelDirDrop(tunnel.ChannelData, "c2h", true)
	start := time.Now()
	go func() { _, _ = rs.OpenService(context.Background(), "shell:echo lost-one-way") }()
	select {
	case <-cSess.Done():
	case <-time.After(8 * time.Second):
		t.Fatal("one-way data loss not detected within 8 s")
	}
	d := time.Since(start)
	t.Logf("busy-direction detection after %v (%s)", d.Round(time.Millisecond), cSess.CloseReport().Cause)
	if d > 5*time.Second {
		t.Fatalf("busy-direction detection = %v, want ~4 s", d)
	}
}

// Streams that open and close during a blackhole (a client retrying) never
// postpone detection: outstanding challenges and misses survive the
// active/idle flips.
func TestLivenessFlappingStreamsDoNotPostponeDetection(t *testing.T) {
	relay := startEmulatedSlowRelay(t, 4<<20, 20*time.Millisecond)
	up := startRelayTestUpstream(t, "USB-RELAY-1")
	_, _, cSess, _, _, _ := dialRelayTestPair(t, relay.BrokerURL(), up.dialer(),
		tunnel.MuxConfig{}, tunnel.MuxConfig{},
		adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
	)
	release := cSess.HoldLive()
	time.Sleep(1500 * time.Millisecond)
	start := time.Now()
	relay.SetBlackhole(true)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		held := true
		for {
			select {
			case <-stop:
				release()
				return
			case <-time.After(700 * time.Millisecond):
			}
			if held {
				release()
			} else {
				release = cSess.HoldLive()
			}
			held = !held
		}
	}()
	select {
	case <-cSess.Done():
	case <-time.After(12 * time.Second):
		t.Fatal("flapping activity postponed detection past 12 s")
	}
	d := time.Since(start)
	t.Logf("detected after %v with flapping activity", d.Round(time.Millisecond))
	if d > 6*time.Second {
		t.Fatalf("detection = %v with flapping activity, want <= 6 s", d)
	}
}

// The relay link telemetry's RTT: an active carrier's answered liveness
// challenges measure the round trip (20 ms each way here), on both sides.
func TestLivenessChallengesMeasureCtlRTT(t *testing.T) {
	relay := startEmulatedSlowRelay(t, 4<<20, 20*time.Millisecond)
	up := startRelayTestUpstream(t, "USB-RELAY-1")
	_, hSess, cSess, _, rs, _ := dialRelayTestPair(t, relay.BrokerURL(), up.dialer(),
		tunnel.MuxConfig{}, tunnel.MuxConfig{},
		adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
	)
	st, err := rs.OpenService(context.Background(), "shell:paused_sink")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	time.Sleep(3500 * time.Millisecond)
	for name, s := range map[string]*tunnel.Session{"caller": cSess, "host": hSess} {
		rtt := s.CtlRTT()
		t.Logf("%s ctl rtt %v", name, rtt)
		if rtt < 30*time.Millisecond || rtt > 400*time.Millisecond {
			t.Fatalf("%s ctl rtt = %v, want about 40 ms over a 20 ms one-way relay", name, rtt)
		}
	}
}
