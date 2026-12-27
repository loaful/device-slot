package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/leaseconn"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

// From the Owner's click to the first picture: 1.5 s on a direct route, 4.5 s
// over the relay, whether it was asked for or UDP does not pass.
func TestLabFirstPicture(t *testing.T) {
	if testing.Short() {
		t.Skip("takes 11 s")
	}
	for name, c := range map[string]struct {
		cfg   labConfig
		paths string
		bound time.Duration
	}{
		"direct":       {labConfig{}, "direct_lan direct_p2p", 1500 * time.Millisecond},
		"no UDP":       {labConfig{NoUDP: true}, "relay", 4500 * time.Millisecond},
		"forced relay": {labConfig{Transport: lend.TransportRelay}, "relay", 4500 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			l := startLab(t, c.cfg)
			v, err := l.view()
			if err != nil {
				t.Fatal(err)
			}
			defer v.conn.Close()
			select {
			case <-v.first:
			case <-time.After(guard(15 * time.Second)):
				t.Fatal("no picture in time")
			}
			v.mu.Lock()
			took := v.shown[0] - l.clicked
			v.mu.Unlock()
			t.Logf("first picture after %v", took)
			if took > c.bound {
				t.Errorf("first picture after %v, want at most %v", took, c.bound)
			}
			l.release()
			if h := l.history(); !strings.Contains(c.paths, h.Path) || h.Path == "" {
				t.Errorf("the lease began on %q, want one of %s", h.Path, c.paths)
			}
			if n := l.dials(); c.paths != "relay" && n != 0 {
				t.Errorf("%d dials to the relay beside a direct route", n)
			}
		})
	}
}

// The screen is prepared when the lease begins, if its rights have one, and a
// lease that ends without anybody looking leaves nothing of it on the phone.
func TestLabScreenNobodyOpens(t *testing.T) {
	for _, tc := range []struct {
		rights lend.Rights
		want   int // jar and server
	}{{lend.RightsInfo, 0}, {lend.RightsView, 2}, {lend.RightsDebug, 2}} {
		t.Run(string(tc.rights), func(t *testing.T) {
			l := startLab(t, labConfig{Rights: tc.rights})
			if tc.want == 0 {
				time.Sleep(500 * time.Millisecond) // for a preparation that should not come
			}
			for end := time.Now().Add(guard(10 * time.Second)); l.dev.screenLeft() != tc.want; time.Sleep(5 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("%d servers and jars on the phone, want %d", l.dev.screenLeft(), tc.want)
				}
			}
			if n := l.dev.encoders.Load(); n != 0 {
				t.Errorf("%d encoders were started", n)
			}
			l.release()
			recs, err := store.ReadScreenJournalsForSerial(l.ownerState, labSerial)
			if left := l.dev.screenLeft(); left != 0 || len(recs) != 0 || err != nil {
				t.Errorf("%d servers and jars and %d journal entries left, %v", left, len(recs), err)
			}
		})
	}
}

// A direct route that only comes late does not keep the lease waiting, and it
// is taken when it is there.
func TestLabLateDirectRoute(t *testing.T) {
	if testing.Short() {
		t.Skip("takes 17 s")
	}
	for _, late := range []time.Duration{710 * time.Millisecond, 2 * time.Second, 5 * time.Second} {
		t.Run(late.String(), func(t *testing.T) {
			begun := make(chan struct{})
			var once sync.Once
			l := beginLab(t, labConfig{NoUDP: true, HostRound: func() { once.Do(func() { close(begun) }) }})
			<-begun
			time.AfterFunc(late, func() { l.router.blocked.Store(false) })
			<-l.held
			if l.holdErr != "" {
				t.Fatal(l.holdErr)
			}
			w := l.load(labLoadConfig{})
			l.waitServing("direct", 45*time.Second)
			time.Sleep(500 * time.Millisecond)
			out := w.finish()
			if len(out.Broken)+len(out.Hashes)+out.Repeated != 0 {
				t.Errorf("the change broke something: %+v", out)
			}
			w.v.mu.Lock()
			took := w.v.shown[0] - l.clicked
			w.v.mu.Unlock()
			if took > 4500*time.Millisecond {
				t.Errorf("first picture after %v", took)
			}
		})
	}
}

// A Caller with another key than the Owner approved gets no lease, and that is
// not taken for a route that does not work: nothing is tried over the relay.
func TestLabWrongCallerKey(t *testing.T) {
	_, rogue, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	// The borrower also takes the relay when direct is slow, as it is on a busy
	// machine. Without that, only the refusal could send it there.
	l := beginLab(t, labConfig{RelayAfter: -1, Edit: func(c *leaseconn.Config) {
		if c.Caller {
			c.Key = rogue
		}
	}})
	select {
	case <-l.held:
	case <-time.After(time.Minute):
		t.Fatal("no answer within a minute")
	}
	if l.holdErr != string(envelope.CodeApprovalBindingFailed) {
		t.Errorf("borrow ended with %q, want %s", l.holdErr, envelope.CodeApprovalBindingFailed)
	}
	l.release()
	if n := l.relay.Caller.Dials.Load(); n != 0 {
		t.Errorf("the borrower dialed the relay %d times after a wrong key", n)
	}
	// The Owner's side hears nothing more once the borrower has left. On a busy
	// machine it may look for the room before it learns why, but only while its
	// own direct route is silent.
	l.mu.Lock()
	direct := false
	for _, e := range l.events[labHost] {
		direct = direct || e.What == "serve" && e.Slot == "direct"
		if e.What == "dial" && (e.Peer || !direct) {
			t.Errorf("the Owner's side dialed the relay beside a direct route that answers: %+v", l.events[labHost])
		}
	}
	l.mu.Unlock()
	if h := l.history(); h.Path != "" || h.OwnerAttribution != nil && h.OwnerAttribution.FallbackReason != "" {
		t.Errorf("the Owner's history says path %q, %+v", h.Path, h.OwnerAttribution)
	}
}

// slowActiveEvent is an Owner's terminal that takes a second for the event
// that the lease is active.
type slowActiveEvent struct{}

func (slowActiveEvent) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(`"lend_active"`)) {
		time.Sleep(time.Second)
	}
	return len(p), nil
}

// An Owner Stop while the lease is still being made ends the access as fast as
// later: when the first round begins, during the handshake, and while the
// screen starts, or has just started. Neither the Owner's slow terminal nor the phone's slow
// cleanup is waited for.
func TestLabOwnerStopDuringSetup(t *testing.T) {
	for _, at := range []string{"round", "route", "handshake", "screen", "running"} {
		for _, dead := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/dead=%t", at, dead), func(t *testing.T) {
				if testing.Short() && at == "handshake" {
					t.Skip("takes 22 s")
				}
				reached := make(chan struct{})
				var once sync.Once
				hit := func() { once.Do(func() { close(reached) }) }
				cfg := labConfig{OwnerErr: slowActiveEvent{}, CleanupDelay: 750 * time.Millisecond}
				switch at {
				case "round":
					cfg.HostRound = hit
				case "route":
					cfg.Seen = func(s labSide, what string) {
						if s == labHost && what == "serve" {
							hit()
						}
					}
				case "handshake":
					cfg.RTT = 200 * time.Millisecond // so that it lasts
					cfg.Seen = func(s labSide, what string) {
						if s == labHost && what == "serve" {
							time.AfterFunc(250*time.Millisecond, hit)
						}
					}
				case "screen":
					cfg.AtVideo = func() { hit(); time.Sleep(time.Second) } // it does not get further
				case "running":
					cfg.AtVideo = func() { time.AfterFunc(time.Second, hit) }
				}
				l := beginLab(t, cfg)
				viewed := make(chan struct{})
				if cfg.AtVideo != nil {
					go func() {
						defer close(viewed)
						<-l.held
						if l.holdErr != "" {
							return
						}
						if v, err := l.view(); err == nil {
							<-v.done
							_ = v.conn.Close()
						}
					}()
				} else {
					close(viewed)
				}
				select {
				case <-reached:
				case <-time.After(guard(20 * time.Second)):
					t.Fatalf("the lease never got to the %s", at)
				}
				if dead {
					l.router.blocked.Store(true)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				click, barrier, err := l.stop(ctx)
				if err != nil {
					t.Fatalf("stop: %v", err)
				}
				if took := barrier - click; took > 500*time.Millisecond {
					t.Errorf("too slow: stop took %v", took)
				}
				time.Sleep(500 * time.Millisecond)
				if _, after := l.sinks.around(barrier); after != 0 {
					t.Errorf("%d device actions after the stop", after)
				}
				l.release()
				<-viewed
				if h := l.history(); h.Cause != lend.CauseOwnerRevoked {
					t.Errorf("the Owner's history names %q", h.Cause)
				}
			})
		}
	}
}

// A stop in the middle of the commit, where only the Caller holds the lease yet,
// and one right after it, where the Host has served nothing: the Caller hears
// that the Owner stopped it, as it does later.
func TestLabOwnerStopAtTheCommit(t *testing.T) {
	for _, tc := range []struct {
		at     string
		caller bool
		check  int32 // the fence check of that side at which the Owner stops
	}{
		{"answered", true, 2},
		{"committed", false, 3},
	} {
		t.Run(tc.at, func(t *testing.T) {
			var (
				l       *lab
				made    = make(chan struct{})
				ended   = make(chan struct{})
				stopped = make(chan error, 1)
				checks  atomic.Int32
			)
			l = beginLab(t, labConfig{Transport: lend.TransportRelay, Stopped: func() { close(ended) }, Edit: func(c *leaseconn.Config) {
				if c.Caller != tc.caller {
					return
				}
				check := c.CheckFence
				c.CheckFence = func(id string, fence uint64) error {
					var err error
					if check != nil {
						err = check(id, fence)
					}
					if checks.Add(1) == tc.check {
						<-made
						go func() {
							ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
							defer cancel()
							_, _, err := l.stop(ctx)
							stopped <- err
						}()
						<-ended // the rest of the stop waits for this handshake
					}
					return err
				}
			}})
			close(made)
			select {
			case err := <-stopped:
				if err != nil {
					t.Fatalf("stop: %v", err)
				}
			case <-time.After(guard(20 * time.Second)):
				t.Fatal("the lease never got to its commit")
			}
			select {
			case <-l.callerDone:
			case <-time.After(guard(20 * time.Second)):
				t.Fatal("borrow went on after the stop")
			}
			l.release()
			l.mu.Lock()
			defer l.mu.Unlock()
			var ends []any
			for _, ev := range l.stderr {
				if ev["event"] == "borrow_ended" {
					ends = append(ends, ev["cause"])
				}
			}
			if len(ends) != 1 || ends[0] != string(tunnel.CauseOwnerRevoked) {
				t.Errorf("the borrower was told %v; %q, %v", ends, l.holdErr, l.stderr)
			}
			if h := l.history(); h.Cause != lend.CauseOwnerRevoked {
				t.Errorf("the Owner's history names %q", h.Cause)
			}
		})
	}
}

// The Owner stopped first: the Caller that lets go the moment its access ends
// does not turn the lease into one it released, however slow the Owner's
// terminal is.
func TestLabStopIsTheOwnersWhenTheCallerLetsGo(t *testing.T) {
	for _, tr := range []lend.TransportMode{lend.TransportDirect, lend.TransportRelay} {
		t.Run(string(tr), func(t *testing.T) {
			var l *lab
			letGo := make(chan struct{})
			l = startLab(t, labConfig{Transport: tr, OwnerErr: slowActiveEvent{}, Stopped: func() {
				go func() { defer close(letGo); l.callerRelease() }()
			}})
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if _, _, err := l.stop(ctx); err != nil {
				t.Fatal(err)
			}
			<-letGo
			l.release()
			if h := l.history(); h.Cause != lend.CauseOwnerRevoked {
				t.Errorf("the Owner's history names %q", h.Cause)
			}
		})
	}
}

// `lend stop` returns once the phone is verified clean, which the end of the
// access does not wait for.
func TestLabLendStopWaitsForTheCleanup(t *testing.T) {
	const cleanup = 750 * time.Millisecond
	for _, tr := range []lend.TransportMode{lend.TransportDirect, lend.TransportRelay} {
		t.Run(string(tr), func(t *testing.T) {
			l := startLab(t, labConfig{Transport: tr, CleanupDelay: cleanup})
			w := l.load(labLoadConfig{NoTransfers: true})
			journal := func() int {
				recs, err := store.ReadScreenJournalsForSerial(l.ownerState, labSerial)
				if err != nil {
					t.Fatal(err)
				}
				return len(recs)
			}
			if journal() == 0 {
				t.Fatal("a running screen has no journal entry")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			rec, err := l.lease(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			began := time.Now()
			rc := Execute(BuildFor("device-slot"), Process{
				Argv0: "device-slot", Args: []string{"lend", "stop", "--lease", rec.LeaseID, "--fence", strconv.FormatUint(rec.Fence, 10), "--json"},
				Getenv: func(k string) string { return l.ownerEnv[k] }, Environ: func() []string { return nil },
				Home: l.ownerHome, Cwd: l.ownerHome, ADB: l.ownerADB,
				Streams: envelope.Streams{In: strings.NewReader(""), Out: &out, Err: io.Discard},
			})
			took, left := time.Since(began), journal()
			if rc != 0 {
				t.Fatalf("lend stop: exit %d, %s", rc, out.String())
			}
			if left != 0 || took < cleanup {
				t.Errorf("lend stop returned after %v with %d screens not verified", took, left)
			}
			w.abandon()
			l.release()
		})
	}
}

// Whoever asks for a service and leaves before the answer gets nothing done on
// the phone, whether or not some input came first.
func TestLabAbandonedOpenNeverReachesThePhone(t *testing.T) {
	if testing.Short() {
		t.Skip("takes 10 s")
	}
	for _, tr := range []lend.TransportMode{lend.TransportDirect, lend.TransportRelay} {
		t.Run(string(tr), func(t *testing.T) {
			l := startLab(t, labConfig{Transport: tr})
			for i, early := range []bool{false, true} {
				service := fmt.Sprintf("%s%d", labPingService, 900+i)
				waiting, release := l.sinks.hold()
				c, err := net.Dial("unix", strings.TrimPrefix(l.hold.ADBServerSocket, "localfilesystem:"))
				if err == nil {
					err = adbproto.SendRequest(c, "host:transport:"+l.hold.Serial)
				}
				if err == nil {
					err = adbproto.WriteMessage(c, service) // the answer is not waited for
				}
				if err != nil {
					release()
					t.Fatal(err)
				}
				select {
				case <-waiting:
				case <-time.After(guard(10 * time.Second)):
					release()
					t.Fatal("the Host never asked the phone")
				}
				if early {
					if _, err := c.Write([]byte("early input\n")); err != nil {
						t.Error(err)
					}
					time.Sleep(50 * time.Millisecond)
				}
				_ = c.Close()
				time.Sleep(500 * time.Millisecond) // the relay takes 200 ms
				release()
				time.Sleep(500 * time.Millisecond)
				if n := l.sinks.opened(service); n != 0 {
					t.Errorf("early input %t: the abandoned service reached the phone", early)
				}
			}
			before := l.sinks.opened(labPingService)
			if err := l.command(950); err != nil {
				t.Fatal(err)
			}
			if n := l.sinks.opened(labPingService) - before; n != 1 {
				t.Errorf("a served command was asked for %d times", n)
			}
		})
	}
}
