package screen_test

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

const crashLine = "[server] ERROR: Video encoding error: MediaCodec.CodecException 0x80001001"

func startStreaming(t *testing.T, transport lend.TransportMode, up *screen.FakeUpstreamForTest, parking *screen.HostParking) (*testScreenPair, *localScreenConn) {
	t.Helper()
	pair := startScreenLendPairWithHandler(t, lend.RightsInteract, transport, up, 0, 0, tunnel.ScreenOpenRequest{}, nil, nil,
		screenPairParking{parking: parking})
	lc := dialLocalScreen(t, pair.proxy.SocketPath())
	lc.waitFor(5*time.Second, "first hello", func(r []screen.RawRecord) bool { return countType(r, screen.RecordHello) >= 1 })
	lc.send(screen.RecordControl, screen.ControlMessage{Op: "stream", StreamGen: "1"})
	lc.waitFor(5*time.Second, "video on gen 1", func(r []screen.RawRecord) bool { return countType(r, screen.RecordVideo) >= 3 })
	return pair, lc
}

func waitLiveOn(lc *localScreenConn, gen string) []screen.RawRecord {
	lc.t.Helper()
	return lc.waitFor(10*time.Second, "live video on gen "+gen, func(r []screen.RawRecord) bool {
		hi := lastHelloIndex(r, gen)
		st := statusStates(r)
		return hi >= 0 && len(videoAfter(r, hi)) > 0 && len(st) > 0 && st[len(st)-1] == screen.StatusLive
	})
}

// A scrcpy-server that dies while its device and lease are healthy is
// restarted: the viewer sees reconnecting then live on the same connection,
// never an End, and the Host keeps the real cause in its own audit log only.
func TestCaptureDeathRestartsOnTheSameLocalConnection(t *testing.T) {
	for _, transport := range []lend.TransportMode{lend.TransportRelay, lend.TransportDirect} {
		t.Run(string(transport), func(t *testing.T) {
			t.Parallel()
			up := screen.StartFakeUpstreamForTest(t, "USB-SCR-CRASH")
			up.SetContinuous(20*time.Millisecond, 512)
			pair, lc := startStreaming(t, transport, up, screen.NewHostParking(5*time.Second))

			up.CrashScrcpyForTest(t, crashLine)
			recs := waitLiveOn(lc, "2")

			if n := countType(recs, screen.RecordEnd); n != 0 {
				t.Fatalf("a recoverable capture death sent %d End records: %s", n, describeRecords(recs))
			}
			if st := statusStates(recs); st[0] != screen.StatusReconnecting {
				t.Fatalf("statuses = %v, want reconnecting first", st)
			}
			if n := up.InstanceCountForTest(); n != 2 {
				t.Fatalf("scrcpy-server launched %d times, want 2", n)
			}
			if pair.bridge.CleanupPending() {
				t.Fatal("a clean restart parked the slot")
			}
			for _, r := range recs {
				if r.Type != screen.RecordVideo && strings.Contains(string(r.Body), "MediaCodec") {
					t.Fatalf("device output reached the Caller: %s", r.Body)
				}
			}
			e := captureEndedAudit(t, pair.stateDir)
			if !strings.Contains(e.Detail, "EOF") || !strings.Contains(e.Detail, "MediaCodec.CodecException 0x80001001") {
				t.Fatalf("audit detail = %q, want the read error and the server output", e.Detail)
			}
			if e.Slot != up.Serial() || e.LeaseID == "" || e.Fence == 0 {
				t.Fatalf("audit entry does not name the lease: %+v", e)
			}
		})
	}
}

func captureEndedAudit(t *testing.T, stateDir string) store.AuditEntry {
	t.Helper()
	raw, err := os.ReadFile(store.AuditLogPath(stateDir))
	if err != nil {
		t.Fatalf("read audit: %v", err)
	}
	for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var e store.AuditEntry
		if err := json.Unmarshal([]byte(l), &e); err != nil {
			t.Fatal(err)
		}
		if e.Event == "screen_capture_ended" {
			return e
		}
	}
	t.Fatalf("no screen_capture_ended entry in %s", raw)
	return store.AuditEntry{}
}

// A capture that keeps dying ends the screen with slot_offline instead of
// restarting for the whole lease.
func TestCaptureDeathRestartsAreBounded(t *testing.T) {
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-LOOP")
	up.SetContinuous(20*time.Millisecond, 512)
	pair, lc := startStreaming(t, lend.TransportDirect, up, screen.NewHostParking(5*time.Second))
	for _, gen := range []string{"2", "3", "4"} {
		up.CrashScrcpyForTest(t, "")
		waitLiveOn(lc, gen)
	}
	up.CrashScrcpyForTest(t, "")
	recs := lc.waitFor(5*time.Second, "terminal end", func(r []screen.RawRecord) bool { return countType(r, screen.RecordEnd) >= 1 })
	for _, r := range recs {
		if r.Type == screen.RecordEnd {
			var end screen.EndMessage
			_ = screen.DecodeJSONRecord(r.Body, &end)
			if end.Code != envelope.CodeSlotOffline {
				t.Fatalf("end code = %q, want slot_offline", end.Code)
			}
		}
	}
	if n := up.InstanceCountForTest(); n != 4 {
		t.Fatalf("scrcpy-server launched %d times, want 4 (1 + 3 restarts)", n)
	}
	_ = pair
}

// Owner Stop right after a capture death wins: no scrcpy-server starts.
func TestCaptureDeathNeverRestartsAfterStop(t *testing.T) {
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-CSTOP")
	up.SetContinuous(20*time.Millisecond, 512)
	pair, _ := startStreaming(t, lend.TransportDirect, up, screen.NewHostParking(5*time.Second))
	if err := pair.bridge.Revoke(envelope.CodePreempted); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	up.CrashScrcpyForTest(t, "")
	time.Sleep(700 * time.Millisecond)
	if n := up.InstanceCountForTest(); n != 1 {
		t.Fatalf("scrcpy-server launched %d times after Stop, want 1", n)
	}
}

// A revoked lease also breaks the video read, sometimes before the capture's
// own barrier hook runs. That is the lease ending, not the device failing:
// nothing is restarted or recorded against the capture.
func TestLeaseEndIsNotRecordedAsCaptureDeath(t *testing.T) {
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-CEND")
	up.SetContinuous(2*time.Millisecond, 512)
	pair, lc := startStreaming(t, lend.TransportDirect, up, screen.NewHostParking(5*time.Second))
	for range 16 {
		// Hooks run in no fixed order: hold the capture's back.
		pair.bridge.RegisterBarrierHook(func() { time.Sleep(15 * time.Millisecond) })
	}
	if err := pair.bridge.Revoke(envelope.CodePreempted); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	<-lc.done
	pair.bridge.WaitCleanup()
	if raw, err := os.ReadFile(store.AuditLogPath(pair.stateDir)); err == nil && strings.Contains(string(raw), "screen_capture_ended") {
		t.Fatalf("a lease end was recorded as a capture failure: %s", raw)
	}
	if n := up.InstanceCountForTest(); n != 1 {
		t.Fatalf("scrcpy-server launched %d times, want 1", n)
	}
}
