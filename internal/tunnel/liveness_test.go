package tunnel_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"strings"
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

// High-RTT bufferbloat (750 ms each way => ~1.5 s RTT, past the 1 s active
// challenge deadline but under the 4 s BusyAckTimeout): an active carrier
// delivering authenticated replies survives >6 s without false teardown,
// reports the true ~1.5 s CtlRTT, and still detects a subsequent blackhole:
// the 3-4.3 s bound plus the 3 s StallGrace of a path this long.
func TestLivenessActiveBufferbloat1500msSurvivesOverSixSecondsThenDetectsBlackhole(t *testing.T) {
	relay := startEmulatedSlowRelay(t, 4<<20, 750*time.Millisecond)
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

	time.Sleep(6500 * time.Millisecond)
	for name, s := range map[string]*tunnel.Session{"caller": cSess, "host": hSess} {
		select {
		case <-s.Done():
			t.Fatalf("%s falsely killed under 1.5 s RTT bufferbloat: %+v", name, s.CloseReport())
		default:
		}
		rtt := s.CtlRTT()
		t.Logf("%s bufferbloat ctl rtt %v", name, rtt.Round(time.Millisecond))
		if rtt < 1200*time.Millisecond || rtt > 2200*time.Millisecond {
			t.Fatalf("%s ctl rtt = %v, want ~1.5 s", name, rtt)
		}
	}

	start := time.Now()
	relay.SetBlackhole(true)
	for name, s := range map[string]*tunnel.Session{"caller": cSess, "host": hSess} {
		select {
		case <-s.Done():
		case <-time.After(9 * time.Second):
			t.Fatalf("%s did not detect blackhole after bufferbloat within 9 s", name)
		}
		d := time.Since(start)
		if rep := s.CloseReport(); rep.Cause != tunnel.CauseLivenessLost {
			t.Fatalf("%s cause = %s, want liveness_lost", name, rep.Cause)
		}
		t.Logf("%s detected post-bufferbloat blackhole after %v", name, d.Round(time.Millisecond))
		// Because a challenge sent up to 1.5s before SetBlackhole(true) is also
		// dropped in flight, 3+3 consecutive missed 1s challenges fire in [4.4s, 7.4s].
		if d < 4400*time.Millisecond || d > 7400*time.Millisecond {
			t.Fatalf("%s detection = %v, want ~4.5-7.3 s", name, d)
		}
	}
}

// A bulk upload over a relay path of 10 KB/s is slow, not lost: the peer's
// receipts must keep coming while it runs, so no single record may take the
// busy bound (4 s) to serialize.
func TestLivenessSlowBulkUploadIsNotALoss(t *testing.T) {
	relay := startEmulatedSlowRelay(t, 10_000, 20*time.Millisecond)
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
	start := time.Now()
	payload := make([]byte, 120_000)
	if _, err := st.Write(payload); err != nil {
		t.Fatalf("write after %v: %v", time.Since(start), err)
	}
	if err := st.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
		t.Fatalf("close write: %v", err)
	}
	reply := make(chan error, 1)
	go func() {
		out, rerr := io.ReadAll(st)
		if rerr == nil && !strings.Contains(string(out), " 120000\n") {
			rerr = fmt.Errorf("reply %q", out)
		}
		reply <- rerr
	}()
	select {
	case err := <-reply:
		if err != nil {
			t.Fatalf("upload failed after %v: %v (caller %+v, host %+v)", time.Since(start).Round(time.Millisecond), err, cSess.CloseReport().Cause, hSess.CloseReport().Cause)
		}
	case <-time.After(25 * time.Second):
		t.Fatal("upload did not finish within 25 s")
	}
	t.Logf("120 kB uploaded in %v", time.Since(start).Round(time.Millisecond))
}

// The record size is each sender's own choice: a peer that still sends
// 64 KiB records and one that sends 16 KiB records carry bulk data both ways.
func TestRelayBulkBetweenDifferentRecordSizes(t *testing.T) {
	big := tunnel.MuxConfig{SMux: tunnel.SMuxConfig{MaxFrameSize: 65535}}
	for _, tc := range []struct {
		name         string
		caller, host tunnel.MuxConfig
	}{
		{"old_caller", big, tunnel.MuxConfig{}},
		{"old_host", tunnel.MuxConfig{}, big},
	} {
		t.Run(tc.name, func(t *testing.T) {
			relay := startEmulatedSlowRelay(t, 16<<20, 5*time.Millisecond)
			up := startRelayTestUpstream(t, "USB-RELAY-1")
			_, _, cSess, _, rs, _ := dialRelayTestPair(t, relay.BrokerURL(), up.dialer(),
				tc.host, tc.caller, adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{})
			// The host's upstream echoes the whole upload back, so both
			// senders move bulk data across the other's receive window.
			st, err := rs.OpenService(context.Background(), "shell:mirror")
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer st.Close()
			payload := make([]byte, 4<<20)
			_, _ = rand.Read(payload)
			werr := make(chan error, 1)
			go func() {
				_, err := st.Write(payload)
				if err == nil {
					err = st.(interface{ CloseWrite() error }).CloseWrite()
				}
				werr <- err
			}()
			start := time.Now()
			got, err := io.ReadAll(st)
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("mirrored %d of %d bytes: %v (%s)", len(got), len(payload), err, cSess.CloseReport().Cause)
			}
			if err := <-werr; err != nil {
				t.Fatalf("upload: %v", err)
			}
			t.Logf("4 MiB each way in %v", time.Since(start).Round(time.Millisecond))
		})
	}
}
