package screen_test

import (
	"context"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/tunnel"
)

func eventually(t *testing.T, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !is(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never came: " + what)
		}
	}
}

// preparedPair is a lease that was just committed and whose screen nobody has
// opened, with a server that waits.
func preparedPair(t *testing.T, o pairOpts) (*testScreenPair, *screen.FakeUpstreamForTest) {
	t.Helper()
	o.up = screen.StartFakeUpstreamForTest(t, "USB-SCR-PREP")
	o.up.SetContinuous(20*time.Millisecond, 512)
	o.noProxy = true
	pair := startScreenPair(t, o)
	eventually(t, "a server that waits", func() bool { return len(o.up.WaitingForTest()) == 1 })
	return pair, o.up
}

// view opens the screen and returns the arguments of the server whose picture
// came.
func view(t *testing.T, pair *testScreenPair, ask tunnel.ScreenOpenRequest) string {
	t.Helper()
	proxy, err := screen.StartRemoteProxy(screen.RemoteProxyConfig{
		Session: pair.remoteSess, StateDir: screen.ShortTmpDirForTest(t), LeaseID: pair.ticket.LeaseID, OpenRequest: ask,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxy.Close() })
	pair.proxy = proxy
	lc, _ := dialGen1(t, pair)
	watchGen1(lc)
	_, _, args, _ := pair.upstream.LastInstanceInfo()
	return strings.Join(args, " ")
}

// endsClean ends the lease and checks that nothing of its screen is left.
func endsClean(t *testing.T, pair *testScreenPair) {
	t.Helper()
	began := time.Now()
	if err := pair.hostSess.Revoke(envelope.CodePreempted); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > 500*time.Millisecond {
		t.Errorf("the access ended after %v, want at most 500ms", took)
	}
	pair.bridge.WaitCleanup()
	up := pair.upstream
	if _, left, _ := up.Jars(); left != 0 || up.AliveServersForTest() != 0 || journalLen(t, pair) != 0 || pair.bridge.CleanupPending() {
		t.Fatalf("after the lease: %d jars, %d servers, %d journal entries, parked %v", left, up.AliveServersForTest(), journalLen(t, pair), pair.bridge.CleanupPending())
	}
}

// The first picture of a lease comes from the server that was launched when the
// lease was committed, on either tier.
func TestTheFirstPictureTakesThePreparedServer(t *testing.T) {
	for name, routes := range map[string]pairRoutes{"direct": directOnly, "relay": relayOnly} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pair, up := preparedPair(t, pairOpts{routes: routes})
			if n, _ := up.EncodersForTest(); n != 0 || pair.screen.Captures() != 0 {
				t.Fatalf("%d encoders before anybody opened the screen", n)
			}
			waits := up.WaitingForTest()[0]
			if got := view(t, pair, tunnel.ScreenOpenRequest{}); got != waits {
				t.Fatalf("the picture came from\n%s\nand not from the server that waited:\n%s", got, waits)
			}
			if pushes, _, pinned := up.Jars(); pushes != 1 || !pinned {
				t.Fatalf("%d pushes, every server from the pinned jar: %v", pushes, pinned)
			}
			endsClean(t, pair)
		})
	}
}

// Whoever asks for another picture gets it from a server of its own, and the
// one that was prepared goes away.
func TestAnotherAskGivesUpThePreparedServer(t *testing.T) {
	t.Parallel()
	pair, up := preparedPair(t, pairOpts{routes: relayOnly})
	waits := up.WaitingForTest()[0]
	if got := view(t, pair, tunnel.ScreenOpenRequest{MaxSize: 640}); !strings.Contains(got, "max_size=640") {
		t.Fatalf("the picture came from %s", got)
	}
	eventually(t, "the end of the prepared server", func() bool { return !slices.Contains(up.WaitingForTest(), waits) })
	eventually(t, "one server", func() bool { return up.AliveServersForTest() == 1 })
	if pushes, _, _ := up.Jars(); pushes != 1 {
		t.Fatalf("%d pushes", pushes)
	}
	endsClean(t, pair)
}

// The lease moved to its direct route before the screen was opened: the server
// of the relay's tier is not the first picture's, but it waits for the fall.
func TestAPreparedServerOfTheOtherTierWaitsOn(t *testing.T) {
	t.Parallel()
	pair, up := preparedPair(t, pairOpts{routes: directAndRelay})
	pair.wire.Cut.Store(true)
	eventually(t, "the relay", func() bool { return pair.host.Path() == tunnel.PathRelay })
	waits := up.WaitingForTest()[0] // of the direct tier
	if got := view(t, pair, tunnel.ScreenOpenRequest{}); got == waits {
		t.Fatal("the relay shows the picture of the direct tier")
	}
	if !slices.Contains(up.WaitingForTest(), waits) {
		t.Fatal("the direct tier's server was given up")
	}
	launched := up.ServersForTest()
	pair.wire.Cut.Store(false)
	still(up)
	eventually(t, "the direct tier's picture", func() bool {
		_, _, args, _ := up.LastInstanceInfo()
		return strings.Join(args, " ") == waits
	})
	// One more waits now for the next fall.
	eventually(t, "a server for the next fall", func() bool { return up.ServersForTest() == launched+1 })
	endsClean(t, pair)
}

// A lease that never opens a screen leaves nothing on the device and no parked
// slot, however far the preparation got, and its end does not wait for it.
func TestALeaseWithoutAScreenLeavesNothing(t *testing.T) {
	for name, begin := range map[string]func(*testing.T, *screen.FakeUpstreamForTest) (reached func() bool){
		"waiting": func(_ *testing.T, up *screen.FakeUpstreamForTest) func() bool {
			return func() bool { return len(up.WaitingForTest()) == 1 }
		},
		"push": func(t *testing.T, up *screen.FakeUpstreamForTest) func() bool {
			t.Cleanup(up.HoldPushForTest())
			return func() bool { _, left, _ := up.Jars(); return left == 1 }
		},
		"launch": func(t *testing.T, up *screen.FakeUpstreamForTest) func() bool {
			t.Cleanup(up.HoldLaunchForTest())
			return func() bool { pushes, _, _ := up.Jars(); return pushes == 1 }
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			up := screen.StartFakeUpstreamForTest(t, "USB-SCR-NONE")
			reached := begin(t, up)
			pair := startScreenPair(t, pairOpts{up: up, rights: tunnel.LendRightsDebug, noProxy: true})
			eventually(t, name, reached)
			if journalLen(t, pair) == 0 {
				t.Fatal("the device has something that no journal names")
			}
			// The preparation is not in the way of the lease's commands.
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			st, err := pair.bridge.OpenService(ctx, "shell:echo hi")
			if err != nil {
				t.Fatal(err)
			}
			if out, err := io.ReadAll(st); err != nil || string(out) != "ok\n" {
				t.Fatalf("a command beside the preparation: %q, %v", out, err)
			}
			_ = st.Close()
			endsClean(t, pair)
		})
	}
}

// A device that cannot be reached when the lease begins costs the lease
// nothing: nothing got there, so nothing is parked.
func TestAnUnreachableDeviceIsNotParkedByThePreparation(t *testing.T) {
	t.Parallel()
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-GONE")
	up.SetOffline(true)
	pair := startScreenPair(t, pairOpts{up: up, noProxy: true})
	eventually(t, "the attempt", func() bool { return journalLen(t, pair) == 1 }) // the jar's; the server's is dropped
	endsClean(t, pair)
	if pushes, _, _ := up.Jars(); pushes != 0 {
		t.Fatalf("%d pushes to a device that was gone", pushes)
	}
}

// A device that fails the preparation and its cleanup keeps its lease: that the
// server is gone is asked for at the end, and the screen can still be opened.
func TestAFailedPreparationDoesNotEndTheLease(t *testing.T) {
	t.Parallel()
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-FAIL")
	up.SetContinuous(20*time.Millisecond, 512)
	up.RefuseLaunchForTest(true)
	up.RefuseCleanupForTest(true)
	pair := startScreenPair(t, pairOpts{routes: relayOnly, up: up, noProxy: true})
	eventually(t, "the refused launch", func() bool { return up.RefusedForTest() == 1 })
	up.RefuseLaunchForTest(false)
	view(t, pair, tunnel.ScreenOpenRequest{})
	time.Sleep(time.Second) // longer than a cleanup that is refused tries
	if pair.bridge.CleanupPending() {
		t.Fatal("the failed preparation parked the slot of a running lease")
	}
	up.RefuseCleanupForTest(false)
	endsClean(t, pair)
}

// What the preparation put on a device that is gone at the end is in the
// journal, the slot is parked, and recovery takes it off.
func TestAPreparedServerIsRecovered(t *testing.T) {
	t.Parallel()
	pair, up := preparedPair(t, pairOpts{})
	up.SetOffline(true)
	_ = pair.hostSess.Revoke(envelope.CodeLeaseExpired)
	pair.bridge.WaitCleanup()
	if _, left, _ := up.Jars(); left != 1 || !pair.bridge.CleanupPending() {
		t.Fatalf("%d jars, parked %v", left, pair.bridge.CleanupPending())
	}
	up.SetOffline(false)
	if err := screen.ReconcileScreenJournals(context.Background(), up.Dialer(), pair.stateDir, up.Serial()); err != nil {
		t.Fatal(err)
	}
	if _, left, _ := up.Jars(); left != 0 || up.AliveServersForTest() != 0 || journalLen(t, pair) != 0 {
		t.Fatalf("after recovery: %d jars, %d servers, %d journal entries", left, up.AliveServersForTest(), journalLen(t, pair))
	}
}

// A preparation that failed is not in the way of the next one.
func TestAFailedPreparationIsReplaced(t *testing.T) {
	t.Parallel()
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-AGAIN")
	up.RefuseLaunchForTest(true)
	pair := startScreenPair(t, pairOpts{up: up, noProxy: true})
	eventually(t, "the refused launch", func() bool { return up.RefusedForTest() == 1 })
	up.RefuseLaunchForTest(false)
	eventually(t, "a server that waits", func() bool {
		pair.screen.Prepare(pair.host, pair.ticket.Rights) // does nothing until the first has failed
		return len(up.WaitingForTest()) == 1
	})
	endsClean(t, pair)
}
