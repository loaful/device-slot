package screen_test

import (
	"context"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/store"
)

func jarPair(t *testing.T) (*testScreenPair, *localScreenConn, *screen.FakeUpstreamForTest) {
	t.Helper()
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-JAR")
	up.SetContinuous(20*time.Millisecond, 512)
	pair, lc := startStreaming(t, directOnly, up)
	return pair, lc, up
}

func journalLen(t *testing.T, pair *testScreenPair) int {
	t.Helper()
	recs, err := store.ReadScreenJournalsForSerial(pair.stateDir, pair.upstream.Serial())
	if err != nil {
		t.Fatal(err)
	}
	return len(recs)
}

// A lease pushes the server's jar once, however many captures it runs, and
// takes it off the device at its end.
func TestOneJarServesTheLease(t *testing.T) {
	t.Parallel()
	pair, lc, up := jarPair(t)
	for _, gen := range []string{"2", "3"} {
		up.CrashScrcpyForTest(t, "")
		waitLiveOn(lc, gen)
	}
	if pushes, left, pinned := up.Jars(); pushes != 1 || left != 1 || !pinned {
		t.Fatalf("%d pushes, %d jars on the device, pinned %v; want one of each for 3 captures", pushes, left, pinned)
	}
	if err := pair.hostSess.Revoke(envelope.CodeLeaseExpired); err != nil {
		t.Fatal(err)
	}
	pair.bridge.WaitCleanup()
	if _, left, _ := up.Jars(); left != 0 || up.AliveServersForTest() != 0 || journalLen(t, pair) != 0 || pair.bridge.CleanupPending() {
		t.Fatalf("after the lease: %d jars, %d servers, %d journal entries, parked %v", left, up.AliveServersForTest(), journalLen(t, pair), pair.bridge.CleanupPending())
	}
}

// The jar that stays on the device is not trusted: one that was altered or
// removed there is replaced before the next server starts from it.
func TestAlteredJarNeverRuns(t *testing.T) {
	for name, change := range map[string]func([]byte) []byte{
		"altered":   func(b []byte) []byte { b[len(b)/2] ^= 1; return b },
		"truncated": func(b []byte) []byte { return b[:len(b)-1] },
		"removed":   func([]byte) []byte { return nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, lc, up := jarPair(t)
			up.ChangeJars(change)
			up.CrashScrcpyForTest(t, "")
			waitLiveOn(lc, "2")
			if pushes, left, pinned := up.Jars(); pushes != 2 || left != 1 || !pinned {
				t.Fatalf("%d pushes, %d jars on the device, every server from the pinned jar: %v", pushes, left, pinned)
			}
		})
	}
}

// What a Host could not take off the device is in the journal, the servers and
// the jar they share, and crash recovery takes all of it off.
func TestCrashRecoveryRemovesTheKeptJar(t *testing.T) {
	t.Parallel()
	pair, lc, up := jarPair(t)
	up.CrashScrcpyForTest(t, "")
	waitLiveOn(lc, "2")
	up.SetOffline(true)
	_ = pair.hostSess.Revoke(envelope.CodeLeaseExpired)
	pair.bridge.WaitCleanup()
	if _, left, _ := up.Jars(); left != 1 || journalLen(t, pair) == 0 || !pair.bridge.CleanupPending() {
		t.Fatalf("an unreachable device: %d jars, %d journal entries, parked %v", left, journalLen(t, pair), pair.bridge.CleanupPending())
	}
	up.SetOffline(false)
	if err := screen.ReconcileScreenJournals(context.Background(), up.Dialer(), pair.stateDir, up.Serial()); err != nil {
		t.Fatal(err)
	}
	if _, left, _ := up.Jars(); left != 0 || up.AliveServersForTest() != 0 || journalLen(t, pair) != 0 {
		t.Fatalf("after recovery: %d jars, %d servers, %d journal entries", left, up.AliveServersForTest(), journalLen(t, pair))
	}
}

// Between two captures the jar alone is on the device, and it is in the
// journal all the same.
func TestKeptJarIsJournaledWithoutACapture(t *testing.T) {
	t.Parallel()
	pair, lc, up := jarPair(t)
	_ = lc.conn.Close()
	_ = pair.proxy.Close()
	for end := time.Now().Add(5 * time.Second); up.AliveServersForTest() != 0 || pair.screen.RunningForTest(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the capture outlived its lane")
		}
	}
	pair.bridge.WaitCleanup()
	if _, left, _ := up.Jars(); left != 1 || journalLen(t, pair) != 1 {
		t.Fatalf("%d jars and %d journal entries, want one of each", left, journalLen(t, pair))
	}
}
