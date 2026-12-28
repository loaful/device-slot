package screen_test

// Nobody types on a screen that they have not seen (docs/screen-wire.md §4.1):
// each command of the CLI is a connection of its own, and the first one after
// the picture changed is refused, whatever became of the capture meanwhile.

import (
	"context"
	"net"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/tunnel"
)

// answeringHost is a scripted Host that takes shots and accepts the inputs for its
// picture.
type answeringHost struct {
	*scriptedHost
	mu     sync.Mutex // the control stream
	now    screen.HelloMessage
	inputs []string // the ops that reached the Host
}

func startAnsweringHost(t *testing.T, first screen.HelloMessage) *answeringHost {
	t.Helper()
	h := &answeringHost{scriptedHost: startScriptedHost(t)}
	go func() {
		h.show(first)
		h.answer()
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := h.proxy.EnsureReady(ctx); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *answeringHost) say(typ screen.RecordType, v any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if hello, ok := v.(screen.HelloMessage); ok {
		h.now = hello
	}
	_ = screen.WriteJSONRecord(h.conn, typ, v)
}

func (h *answeringHost) show(hello screen.HelloMessage) { h.say(screen.RecordHello, hello) }

func (h *answeringHost) lose() {
	h.say(screen.RecordStatus, screen.StatusMessage{State: screen.StatusReconnecting, Path: string(tunnel.PathRelay), Reason: screen.StatusReasonLaneLost})
}

func (h *answeringHost) reached() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.inputs...)
}

// answer serves the control stream until it ends.
func (h *answeringHost) answer() {
	for done, seq := 0, uint64(1); ; {
		recs, err := h.snapshot()
		for ; done < len(recs); done++ {
			var (
				in  screen.InputMessage
				ctl screen.ControlMessage
			)
			switch r := recs[done]; {
			case r.Type == screen.RecordInput && screen.DecodeJSONRecord(r.Body, &in) == nil:
				h.mu.Lock()
				ack := screen.AckMessage{ID: in.ID, OK: true}
				if in.Epoch != h.now.Epoch || in.StreamGen != h.now.StreamGen {
					ack.OK, ack.Code = false, envelope.CodeSuperseded
				} else {
					h.inputs = append(h.inputs, in.Op)
				}
				h.mu.Unlock()
				h.say(screen.RecordAck, ack)
			case r.Type == screen.RecordControl && screen.DecodeJSONRecord(r.Body, &ctl) == nil && ctl.Op == "shot":
				h.mu.Lock()
				now := h.now
				h.mu.Unlock()
				g := h.group(now, seq, screen.FlagVideoSnapshot)
				_ = screen.WriteJSONRecord(g, screen.RecordAck, screen.AckMessage{OK: true, Code: "ok", Seq: seq, EchoNonce: ctl.Nonce, StreamGen: now.StreamGen})
				_ = g.Finish()
				seq++
			}
		}
		if err != nil {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

// commands are those of the CLI, each a connection of its own.
type commands struct {
	t     *testing.T
	proxy *screen.RemoteProxy
}

func (c commands) run(do func(ctx context.Context, cl *screen.Client) error) error {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(c.t.Context(), 10*time.Second)
	defer cancel()
	cl, err := screen.Dial(ctx, c.proxy.SocketPath())
	if err != nil {
		c.t.Fatal(err)
	}
	defer cl.Close()
	return do(ctx, cl)
}

func (c commands) text() error { c.t.Helper(); return c.run(typeText) }

func (c commands) tap() error {
	c.t.Helper()
	return c.run(func(ctx context.Context, cl *screen.Client) error {
		h := cl.Hello()
		_, err := cl.SendInput(ctx, screen.InputMessage{Op: "touch", Action: "down", Epoch: h.Epoch, X: 10, Y: 20, Width: uint16(h.Width), Height: uint16(h.Height), Pressure: 1})
		return err
	})
}

func (c commands) shot() (got screen.ShotResult) {
	c.t.Helper()
	if err := c.run(func(ctx context.Context, cl *screen.Client) (err error) { got, err = cl.Shot(ctx, false); return err }); err != nil {
		c.t.Fatalf("shot: %v", err)
	}
	return got
}

// probed is the size that "screen ui" prints.
func (c commands) probed() (w, h uint32) {
	c.t.Helper()
	p, err := screen.Probe(c.t.Context(), c.proxy.SocketPath())
	if err != nil || !p.HasHello {
		c.t.Fatalf("probe: %+v, %v", p, err)
	}
	return p.Hello.Width, p.Hello.Height
}

// knows waits until the proxy has heard of hello.
func (c commands) knows(hello screen.HelloMessage) {
	c.t.Helper()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if h := c.proxy.Hello(); h.StreamGen == hello.StreamGen && h.Epoch == hello.Epoch {
			return
		}
		if time.Now().After(end) {
			c.t.Fatalf("the proxy knows %+v, want gen %s epoch %d", c.proxy.Hello(), hello.StreamGen, hello.Epoch)
		}
	}
}

func ofGen(gen string, epoch, w, h uint32) screen.HelloMessage {
	hello := scriptedHello(epoch, w, h)
	hello.StreamGen = gen
	return hello
}

// The device turns, and the capture ends or starts again before, with, or after
// the turn. The size on the way is the present one, whoever asks; the first text
// is refused and does not reach the Host; a shot is what makes the next one good,
// or the refusal is.
func TestTheFirstTextAfterATurnIsRefusedWhateverBecameOfTheCapture(t *testing.T) {
	for _, tc := range []struct {
		name string
		turn func(h *answeringHost)
		last screen.HelloMessage
	}{
		{"it runs on", func(h *answeringHost) { h.show(ofGen("1", 2, 200, 120)) }, ofGen("1", 2, 200, 120)},
		{"it ends after the turn", func(h *answeringHost) {
			h.show(ofGen("1", 2, 200, 120))
			h.lose()
			h.show(ofGen("2", 1, 200, 120))
		}, ofGen("2", 1, 200, 120)},
		{"it ends before the turn", func(h *answeringHost) {
			h.lose()
			h.show(ofGen("2", 1, 200, 120))
		}, ofGen("2", 1, 200, 120)},
		{"the next one turns", func(h *answeringHost) {
			h.lose()
			h.show(ofGen("2", 1, 120, 200))
			h.show(ofGen("2", 2, 200, 120))
		}, ofGen("2", 2, 200, 120)},
		{"another one takes over", func(h *answeringHost) { h.show(ofGen("2", 1, 200, 120)) }, ofGen("2", 1, 200, 120)},
		{"it ends twice", func(h *answeringHost) {
			h.lose()
			h.show(ofGen("2", 1, 200, 120))
			h.lose()
			h.show(ofGen("3", 1, 200, 120))
		}, ofGen("3", 1, 200, 120)},
	} {
		for _, look := range []bool{false, true} {
			name := tc.name
			if look {
				name += ", and a shot is taken"
			}
			t.Run(name, func(t *testing.T) {
				h := startAnsweringHost(t, ofGen("1", 1, 120, 200))
				c := commands{t, h.proxy}
				c.shot()
				if err := c.text(); err != nil {
					t.Fatalf("text for a screen that was seen: %v", err)
				}
				tc.turn(h)
				c.knows(tc.last)
				for range 2 { // who only asks whether the screen is there has seen nothing
					if w, hh := c.probed(); w != 200 || hh != 120 {
						t.Errorf("the screen is there with %dx%d, want 200x120", w, hh)
					}
				}
				if look {
					if s := c.shot(); s.Width != 200 || s.Height != 120 {
						t.Errorf("a shot of %dx%d, want 200x120", s.Width, s.Height)
					}
				} else {
					if err := c.text(); !superseded(err) {
						t.Errorf("the first text after the turn: %v, want superseded", err)
					}
					if n := len(h.reached()); n != 1 {
						t.Errorf("%d texts reached the Host, want only the one before the turn", n)
					}
				}
				if err := c.text(); err != nil {
					t.Errorf("text for the turned screen: %v", err)
				}
			})
		}
	}
}

// A capture that starts again with the same picture is no turn. One that brings
// it in another scale, for another route, shows the screen that was seen: text
// goes on, and a tap does not, whose place is of the picture before.
func TestTheSameScreenInAnotherScale(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first screen.HelloMessage
		next  screen.HelloMessage
		tap   bool // goes on at once
	}{
		{"the same size", ofGen("1", 1, 864, 1920), ofGen("2", 1, 864, 1920), true},
		{"smaller", ofGen("1", 1, 864, 1920), ofGen("2", 1, 456, 1024), false},
		{"larger", ofGen("1", 1, 1024, 464), ofGen("2", 1, 1920, 864), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := startAnsweringHost(t, tc.first)
			c := commands{t, h.proxy}
			c.shot()
			h.lose()
			h.show(tc.next)
			c.knows(tc.next)
			if err := c.text(); err != nil {
				t.Errorf("text for a screen that was seen: %v", err)
			}
			if err := c.tap(); tc.tap && err != nil || !tc.tap && !superseded(err) {
				t.Errorf("the first tap: %v", err)
			}
			if err := c.tap(); err != nil {
				t.Errorf("the second tap: %v", err)
			}
		})
	}
}

// A command that connects between two captures knows the picture before. What it
// types is never executed, and says nothing of the turn: the next command is
// refused all the same.
func TestACommandBetweenTwoCapturesHasNotSeenTheTurn(t *testing.T) {
	h := startAnsweringHost(t, ofGen("1", 1, 120, 200))
	c := commands{t, h.proxy}
	c.shot()
	h.lose()
	if err := c.run(func(ctx context.Context, cl *screen.Client) error {
		h.show(ofGen("2", 1, 200, 120))
		c.knows(ofGen("2", 1, 200, 120))
		return typeText(ctx, cl)
	}); !superseded(err) {
		t.Fatalf("text for the capture before: %v, want superseded", err)
	}
	if err := c.text(); !superseded(err) {
		t.Fatalf("the first text after the turn: %v, want superseded", err)
	}
	if err := c.text(); err != nil {
		t.Fatalf("the second text after the turn: %v", err)
	}
	if n := len(h.reached()); n != 1 {
		t.Fatalf("%d texts reached the Host, want 1", n)
	}
}

// A connection made after the turn gets one hello, the present one, and may type
// for it once it has been refused.
func TestAConnectionMadeAfterATurnIsRefusedOnce(t *testing.T) {
	h := startAnsweringHost(t, ofGen("1", 1, 120, 200))
	c := commands{t, h.proxy}
	c.shot()
	h.show(ofGen("1", 2, 200, 120))
	c.knows(ofGen("1", 2, 200, 120))
	conn := dialLocalScreen(t, h.proxy.SocketPath())
	recs := conn.waitFor(5*time.Second, "a hello", func(r []screen.RawRecord) bool { return len(hellosOf(r)) > 0 })
	var hello screen.HelloMessage
	_ = screen.DecodeJSONRecord(recs[0].Body, &hello)
	conn.send(screen.RecordInput, touchDown(1, ofGen("1", 2, 200, 120)))
	recs = conn.waitFor(5*time.Second, "the refusal", func(r []screen.RawRecord) bool { return lastAck(r).ID == 1 })
	if a := lastAck(recs); a.OK || hello.Epoch != 2 || len(hellosOf(recs)) != 1 {
		t.Fatalf("a hello of epoch %d and the answer %+v (%s), want 2 and a refusal", hello.Epoch, a, describeRecords(recs))
	}
	conn.send(screen.RecordInput, text(2, hello, "hi"))
	recs = conn.waitFor(5*time.Second, "the answer", func(r []screen.RawRecord) bool { return lastAck(r).ID == 2 })
	if a := lastAck(recs); !a.OK {
		t.Fatalf("text after the refusal: %+v", a)
	}
}

// The same on a lease with the Host of a phone, whose scrcpy-server dies as the
// phone turns.
func TestTextAfterATurnThatEndedTheCapture(t *testing.T) {
	for _, tc := range []struct {
		name string
		turn func(s turningScreen, up *screen.FakeUpstreamForTest)
	}{
		{"before it was told", func(turningScreen, *screen.FakeUpstreamForTest) {}},
		{"after it was told", func(s turningScreen, _ *screen.FakeUpstreamForTest) {
			s.turn(200, 120)
			s.at(2)
			time.Sleep(200 * time.Millisecond) // the hello is on its way to a proxy that nobody is connected to
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pair := startScreenPair(t, pairOpts{routes: relayOnly})
			s, c := turningLease(t, pair), commands{t, pair.proxy}
			s.at(1)
			c.shot()
			tc.turn(s, pair.upstream)
			pair.upstream.SizeForTest(200, 120)
			pair.upstream.CrashScrcpyForTest(t)
			c.knows(ofGen("2", 1, 200, 120))
			if err := c.text(); !superseded(err) {
				t.Errorf("the first text after the turn: %v, want superseded", err)
			}
			if err := c.text(); err != nil {
				t.Errorf("the second text after the turn: %v", err)
			}
		})
	}
}

// toldConn is the proxy's end of a connection whose reader is as fast as one can
// be: told runs when the record that shows the turn is in the socket, before the
// proxy gets back from the write.
type toldConn struct {
	*net.UnixConn
	shows screen.RecordType
	once  sync.Once
	told  func()
}

func (c *toldConn) Write(b []byte) (int, error) {
	n, err := c.UnixConn.Write(b) // one record
	if err == nil && screen.RecordType(b[4]) == c.shows {
		c.once.Do(c.told)
	}
	return n, err
}

func (c *toldConn) SyscallConn() (syscall.RawConn, error) {
	raw, err := c.UnixConn.SyscallConn()
	return toldRawConn{raw, c}, err
}

type toldRawConn struct {
	syscall.RawConn
	c *toldConn
}

// Write is for the records that show something alone.
func (r toldRawConn) Write(f func(fd uintptr) bool) error {
	err := r.RawConn.Write(f)
	if err == nil {
		r.c.once.Do(r.c.told)
	}
	return err
}

// Whoever has read a refusal or a picture may type for it at once, over a
// connection of their own, however soon that is.
func TestWhoeverHasReadTheAnswerIsNotRefusedForIt(t *testing.T) {
	turned := ofGen("1", 2, 200, 120)
	for _, tc := range []struct {
		name  string
		shows screen.RecordType
		do    func(h *answeringHost, c *localScreenConn)
	}{
		{"a refusal", screen.RecordAck, func(_ *answeringHost, c *localScreenConn) {
			c.send(screen.RecordInput, text(1, turned, "hi"))
		}},
		{"a shot", screen.RecordVideo, func(_ *answeringHost, c *localScreenConn) {
			c.send(screen.RecordControl, screen.ControlMessage{Op: "shot", StreamGen: "1"})
		}},
		{"a picture", screen.RecordVideo, func(h *answeringHost, c *localScreenConn) {
			c.send(screen.RecordControl, screen.ControlMessage{Op: "stream", StreamGen: "1"})
			h.asked("stream")
			h.group(turned, 9, 0)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := startAnsweringHost(t, ofGen("1", 1, 120, 200))
			c := commands{t, h.proxy}
			c.shot()
			h.show(turned)
			c.knows(turned)

			ln, err := net.Listen("unix", filepath.Join(screen.ShortTmpDirForTest(t), "s"))
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			reader := dialLocalScreen(t, ln.Addr().String())
			defer reader.conn.Close()
			conn, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			next := make(chan error, 1)
			go h.proxy.ServeLocalForTest(&toldConn{UnixConn: conn.(*net.UnixConn), shows: tc.shows, told: func() { next <- c.text() }})
			reader.waitFor(5*time.Second, "a hello", func(r []screen.RawRecord) bool { return len(hellosOf(r)) == 1 })
			tc.do(h, reader)
			select {
			case err := <-next:
				if err != nil {
					t.Fatalf("text after %s that was read: %v", tc.name, err)
				}
			case <-time.After(20 * time.Second):
				t.Fatalf("%s was not written", tc.name)
			}
		})
	}
}
