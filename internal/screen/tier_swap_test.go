package screen_test

import (
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/screen"
)

// swapPair is a lease on its direct route, with a server of the relay tier
// waiting on the device.
func swapPair(t *testing.T) (*testScreenPair, *localScreenConn, *screen.FakeUpstreamForTest) {
	t.Helper()
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-SWAP")
	up.SetContinuous(20*time.Millisecond, 512)
	pair := startScreenPair(t, pairOpts{routes: directAndRelay, up: up})
	lc, _ := dialGen1(t, pair)
	watchGen1(lc)
	waitServers(t, up, 2)
	return pair, lc, up
}

// waitServers waits until want servers are on the device and one of them
// encodes. While one capture takes over from another both do, and the two are
// as many as a capture and a server that waits.
func waitServers(t *testing.T, up *screen.FakeUpstreamForTest, want int) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		servers := up.AliveServersForTest()
		encode, _ := up.EncodersForTest()
		if servers == want && encode == 1 {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("%d servers on the device and %d encoders, want %d and 1", servers, encode, want)
		}
	}
}

// still stops the picture's motion, which lets it get sharper at once.
func still(up *screen.FakeUpstreamForTest) { up.SetContinuous(time.Hour, 512) }

func waitVideoOf(lc *localScreenConn, gen string) []screen.RawRecord {
	lc.t.Helper()
	return lc.waitFor(10*time.Second, "video of gen "+gen, func(r []screen.RawRecord) bool {
		i := lastHelloIndex(r, gen)
		return i >= 0 && len(videoAfter(r, i)) > 0
	})
}

// While the picture is one that the relay cannot carry, a server of the relay
// tier waits without an encoder; the fall takes it, and the end of the lease
// leaves neither on the device.
func TestAServerWaitsForTheFall(t *testing.T) {
	t.Parallel()
	pair, lc, up := swapPair(t)
	if _, most := up.EncodersForTest(); most != 1 {
		t.Fatalf("%d encoders ran beside a waiting server", most)
	}
	waiting := up.ServersForTest()
	pair.wire.Cut.Store(true)
	waitLiveOn(lc, "2")
	if n := up.ServersForTest(); n != waiting {
		t.Fatalf("the fall launched a server: %d after %d", n, waiting)
	}
	waitServers(t, up, 1)
	pair.wire.Cut.Store(false)
	still(up)
	waitVideoOf(lc, "3")
	waitServers(t, up, 2) // ready for the next fall
	if err := pair.hostSess.Revoke(envelope.CodePreempted); err != nil {
		t.Fatal(err)
	}
	pair.bridge.WaitCleanup()
	if _, left, _ := up.Jars(); left != 0 || up.AliveServersForTest() != 0 || journalLen(t, pair) != 0 || pair.bridge.CleanupPending() {
		t.Fatalf("after Stop: %d jars, %d servers, %d journal entries, parked %v", left, up.AliveServersForTest(), journalLen(t, pair), pair.bridge.CleanupPending())
	}
}

// A waiting server that died costs time, not the picture.
func TestTheFallSurvivesADeadWaitingServer(t *testing.T) {
	t.Parallel()
	pair, lc, up := swapPair(t)
	if n := up.KillWaitingForTest(); n != 1 {
		t.Fatalf("killed %d waiting servers", n)
	}
	pair.wire.Cut.Store(true)
	recs, _ := waitLiveOn(lc, "2")
	if n := countType(recs, screen.RecordEnd); n != 0 {
		t.Fatalf("the screen ended: %s", describeRecords(recs))
	}
}

// The sharper capture takes over from the running one: the viewer gets its
// hello and its keyframe and hears of no gap, and one encoder is left.
func TestTheSharperPictureTakesOver(t *testing.T) {
	t.Parallel()
	pair, lc, up := swapPair(t)
	pair.wire.Cut.Store(true)
	before, _ := waitLiveOn(lc, "2")
	pair.wire.Cut.Store(false)
	still(up)
	recs := waitVideoOf(lc, "3")
	if st := statusStates(recs); len(st) != len(statusStates(before)) {
		t.Fatalf("the takeover showed a gap: %v", st)
	}
	if f := videoAfter(recs, lastHelloIndex(recs, "3"))[0]; f.Flags&(screen.FlagVideoKeyFrame|screen.FlagVideoConfig) == 0 {
		t.Fatalf("gen 3 does not begin with a keyframe: %s", describeRecords(recs))
	}
	waitServers(t, up, 2) // the capture and the one that waits
	if _, most := up.EncodersForTest(); most != 2 {
		t.Fatalf("%d encoders ran at once in the takeover, want 2", most)
	}
}

// A device that runs one encoder gets the sharper picture all the same, after
// the running one has ended, and is not asked for two a second time.
func TestOneEncoderDeviceStillChangesTiers(t *testing.T) {
	t.Parallel()
	pair, lc, up := swapPair(t)
	up.SetOneEncoder()
	pair.wire.Cut.Store(true)
	recs, gen := waitLiveOnNewer(lc, "1")
	for round := range 2 {
		ran := up.InstanceCountForTest()
		pair.wire.Cut.Store(false)
		still(up)
		recs, gen = waitLiveOnNewer(lc, gen)
		// It is asked for two once, and refuses: at the first change to the
		// sharper picture, or at the fall before it, whose capture starts while
		// the one before is ending.
		if n := up.InstanceCountForTest() - ran; n > 2-round {
			t.Fatalf("change %d to the sharper picture started %d captures, want at most %d", round+1, n, 2-round)
		}
		if n := countType(recs, screen.RecordEnd); n != 0 {
			t.Fatalf("the screen ended: %s", describeRecords(recs))
		}
		if round == 0 {
			up.SetContinuous(20*time.Millisecond, 512)
			pair.wire.Cut.Store(true)
			_, gen = waitLiveOnNewer(lc, gen)
		}
	}
}

// waitLiveOnNewer waits for video of a capture after the one of gen. A capture
// may say hello more than once, so the number of hellos tells nothing.
func waitLiveOnNewer(lc *localScreenConn, gen string) ([]screen.RawRecord, string) {
	lc.t.Helper()
	recs := lc.waitFor(15*time.Second, "video of the next capture", func(r []screen.RawRecord) bool {
		g := helloGens(r)
		if len(g) == 0 || g[len(g)-1] == gen {
			return false
		}
		st := statusStates(r)
		return len(videoAfter(r, lastHelloIndex(r, g[len(g)-1]))) > 0 && (len(st) == 0 || st[len(st)-1] == screen.StatusLive)
	})
	g := helloGens(recs)
	return recs, g[len(g)-1]
}

// The direct route dies again while the sharper capture is still starting:
// the running one goes on as if nothing had been tried, and the one that came
// too late is ended.
func TestLateSharperCaptureIsEnded(t *testing.T) {
	t.Parallel()
	pair, lc, up := swapPair(t)
	pair.wire.Cut.Store(true)
	waitLiveOn(lc, "2")
	waitServers(t, up, 1)
	up.SetBindDelay(1500 * time.Millisecond)
	launched := up.ServersForTest()
	pair.wire.Cut.Store(false)
	still(up)
	for end := time.Now().Add(10 * time.Second); up.ServersForTest() == launched; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no sharper capture was started")
		}
	}
	pair.wire.Cut.Store(true)
	for end := time.Now().Add(10 * time.Second); up.InstanceCountForTest() != 3; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the sharper capture never came up")
		}
	}
	waitServers(t, up, 1)
	up.SetContinuous(20*time.Millisecond, 512)
	recs, _ := lc.snapshot()
	n := countType(recs, screen.RecordVideo)
	recs = lc.waitFor(5*time.Second, "video of the running capture", func(r []screen.RawRecord) bool { return countType(r, screen.RecordVideo) >= n+10 })
	if g := helloGens(recs); g[len(g)-1] != "2" || countType(recs, screen.RecordEnd) != 0 {
		t.Fatalf("the capture that ran was given up: %s", describeRecords(recs))
	}
}
