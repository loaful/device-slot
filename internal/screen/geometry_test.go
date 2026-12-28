package screen_test

// Who hears that the picture has another size, and when: every connection to a
// screen.sock, with or without a picture of its own (docs/screen-wire.md §4.1).

import (
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/tunnel"
	"github.com/loaful/device-slot/internal/wda"
)

// turningScreen is a screen.sock whose device the test turns.
type turningScreen struct {
	sock string
	turn func(w, h uint32)
	// at waits for the Host's picture of that epoch.
	at func(epoch uint32) screen.HelloMessage
}

var turningScreens = []struct {
	name  string
	start func(t *testing.T) turningScreen
}{
	{"a lease of an Android phone", func(t *testing.T) turningScreen {
		return turningLease(t, startScreenPair(t, pairOpts{routes: relayOnly}))
	}},
	{"an Android phone on this machine", func(t *testing.T) turningScreen {
		sess, up, sock := screen.StartLocalScreenForTest(t)
		return turningScreen{
			sock: sock,
			turn: func(w, h uint32) { up.TurnForTest(t, w, h) },
			at:   func(epoch uint32) screen.HelloMessage { return sess.GeometryForTest(t, epoch) },
		}
	}},
	{"an iPhone in H.264", func(t *testing.T) turningScreen {
		v := &fakeVideo{}
		host := newVideoScreen(t, newFakeMJPEGSource(390, 650), v, nil)
		_, srv := localScreen(t, host)
		return turningScreen{
			sock: srv.SocketPath(),
			turn: func(w, h uint32) { v.encoder(t, 0).frames <- keyFrame(w, h, turnSPS, 2) },
			at:   func(epoch uint32) screen.HelloMessage { return host.GeometryForTest(t, epoch) },
		}
	}},
	{"an iPhone in MJPEG", func(t *testing.T) turningScreen {
		host := newIOSScreen(t, newFakeMJPEGSource(390, 844), 0)
		_, srv := localScreen(t, host)
		show := func(w, h uint32) {
			host.IngestForTest(wda.JPEGFrame{Data: makeTestJPEG(t, int(w), int(h), 7), Width: w, Height: h})
		}
		show(120, 200)
		return turningScreen{
			sock: srv.SocketPath(),
			turn: show,
			at:   func(epoch uint32) screen.HelloMessage { return host.GeometryForTest(t, epoch) },
		}
	}},
}

func turningLease(t *testing.T, pair *testScreenPair) turningScreen {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := pair.proxy.EnsureReady(ctx); err != nil {
		t.Fatal(err)
	}
	return turningScreen{
		sock: pair.proxy.SocketPath(),
		turn: func(w, h uint32) { pair.upstream.TurnForTest(t, w, h) },
		at:   func(epoch uint32) screen.HelloMessage { return pair.screen.GeometryForTest(t, epoch) },
	}
}

func typeText(ctx context.Context, cl *screen.Client) error {
	_, err := cl.SendInput(ctx, screen.InputMessage{Op: "text", Epoch: cl.Hello().Epoch, Text: "hi"})
	return err
}

func superseded(err error) bool {
	return err != nil && envelope.As(err).Code == envelope.CodeSuperseded
}

func hellosOf(recs []screen.RawRecord) (epochs []uint32) {
	for _, r := range recs {
		var h screen.HelloMessage
		if r.Type == screen.RecordHello && screen.DecodeJSONRecord(r.Body, &h) == nil {
			epochs = append(epochs, h.Epoch)
		}
	}
	return epochs
}

// A client that took a picture and never watched: what it types for that
// picture after the device was turned is refused once, and what it needs to go
// on is there without another picture.
func TestTextAfterATurnNeedsNoOtherPicture(t *testing.T) {
	for _, c := range turningScreens {
		t.Run(c.name, func(t *testing.T) {
			s := c.start(t)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cl, err := screen.Dial(ctx, s.sock)
			if err != nil {
				t.Fatal(err)
			}
			defer cl.Close()
			s.at(1)
			if shot, err := cl.Shot(ctx, false); err != nil || shot.Epoch != 1 {
				t.Fatalf("shot of epoch %d, %v", shot.Epoch, err)
			}
			s.turn(200, 120)
			now := s.at(2)
			if err := typeText(ctx, cl); !superseded(err) {
				t.Fatalf("text for a picture from before the turn: %v, want superseded", err)
			}
			if h := cl.Hello(); h.Epoch != now.Epoch || h.Width != 200 || h.Height != 120 {
				t.Fatalf("after the refusal the client knows epoch %d of %dx%d, want %d of 200x120", h.Epoch, h.Width, h.Height, now.Epoch)
			}
			if err := typeText(ctx, cl); err != nil {
				t.Fatalf("text for the new geometry: %v", err)
			}
		})
	}
}

// A connection that asks for nothing at all hears of the turn, once.
func TestATurnIsToldToAnIdleConnection(t *testing.T) {
	for _, c := range turningScreens {
		t.Run(c.name, func(t *testing.T) {
			s := c.start(t)
			conn := dialLocalScreen(t, s.sock)
			conn.waitFor(5*time.Second, "a hello", func(r []screen.RawRecord) bool { return len(hellosOf(r)) == 1 })
			s.at(1)
			s.turn(200, 120)
			conn.waitFor(5*time.Second, "the hello of the turn", func(r []screen.RawRecord) bool { return len(hellosOf(r)) == 2 })
			conn.send(screen.RecordInput, screen.InputMessage{ID: 1, Epoch: 1, Op: "text", Text: "hi", StreamGen: "1"})
			conn.send(screen.RecordInput, screen.InputMessage{ID: 2, Epoch: 2, Op: "text", Text: "hi", StreamGen: "1"})
			recs := conn.waitFor(5*time.Second, "both answers", func(r []screen.RawRecord) bool { return lastAck(r).ID == 2 })
			if e := hellosOf(recs); len(e) != 2 || e[0] != 1 || e[1] != 2 || !lastAck(recs).OK {
				t.Errorf("hellos of epochs %v and the answer %+v, want 1, 2 and ok (%s)", e, lastAck(recs), describeRecords(recs))
			}
		})
	}
}

// Each command of the CLI is a connection of its own. The first one after a
// turn is refused, because nobody who uses the lease was told of it, and the
// next one is not. A keyframe of the same size is no turn.
func TestTextAfterATurnFromAConnectionOfItsOwn(t *testing.T) {
	s := turningLease(t, startScreenPair(t, pairOpts{routes: relayOnly}))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	command := func(do func(cl *screen.Client) error) error {
		cl, err := screen.Dial(ctx, s.sock)
		if err != nil {
			t.Fatal(err)
		}
		defer cl.Close()
		return do(cl)
	}
	text := func(cl *screen.Client) error { return typeText(ctx, cl) }
	first := s.at(1)
	if err := command(func(cl *screen.Client) error { _, err := cl.Shot(ctx, false); return err }); err != nil {
		t.Fatal(err)
	}
	s.turn(first.Width, first.Height)
	s.at(2)
	// The hello is on its way to a proxy that nobody is connected to.
	time.Sleep(200 * time.Millisecond)
	if err := command(text); err != nil {
		t.Fatalf("text after a keyframe of the same size: %v", err)
	}
	idle := dialLocalScreen(t, s.sock) // it hears of the turn and shows it to nobody
	idle.waitFor(5*time.Second, "a hello", func(r []screen.RawRecord) bool { return len(hellosOf(r)) > 0 })
	s.turn(200, 120)
	s.at(3)
	time.Sleep(200 * time.Millisecond)
	// Nor does who only asks whether the screen is there, as "screen ui" does.
	for range 2 {
		if p, err := screen.Probe(ctx, s.sock); err != nil || !p.HasHello {
			t.Fatalf("probe: %+v, %v", p, err)
		}
	}
	if err := command(text); !superseded(err) {
		t.Fatalf("the first text after the turn: %v, want superseded", err)
	}
	if err := command(text); err != nil {
		t.Fatalf("the second text after the turn: %v", err)
	}
}

// scriptedHost is a lane whose Host the test plays.
type scriptedHost struct {
	*localScreenConn // the control stream
	t                *testing.T
	lane             *tunnel.ScreenLane
	link             *screen.PipeLinkForTest
	proxy            *screen.RemoteProxy
}

func (h *scriptedHost) OpenScreen(context.Context, tunnel.ScreenOpenRequest) (*tunnel.ScreenLane, error) {
	return h.lane, nil
}
func (h *scriptedHost) Done() <-chan struct{} { return h.t.Context().Done() }

func startScriptedHost(t *testing.T) *scriptedHost {
	t.Helper()
	lane, ctl, link := screen.NewPipeLaneForTest(tunnel.PathRelay)
	h := &scriptedHost{localScreenConn: recordConn(t, ctl), t: t, lane: lane, link: link}
	var err error
	h.proxy, err = screen.StartRemoteProxy(screen.RemoteProxyConfig{Session: h, ExplicitSocketPath: filepath.Join(screen.ShortTmpDirForTest(t), "screen.sock")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.proxy.Close() })
	return h
}

func scriptedHello(epoch, w, height uint32) screen.HelloMessage {
	return screen.HelloMessage{
		Protocol: screen.WireProtocol, Rights: screen.RightsInteract, Codec: screen.CodecH264, Platform: screen.PlatformAndroid,
		DeviceKind: screen.DeviceKindPhysical, Input: screen.AndroidInputOps(), Epoch: epoch, Width: w, Height: height, StreamGen: "1",
	}
}

// group opens a picture group with its hello and keyframe.
func (h *scriptedHost) group(hello screen.HelloMessage, seq uint64, flags uint8) tunnel.Group {
	h.t.Helper()
	g, err := h.link.OpenGroup(h.t.Context())
	if err != nil {
		h.t.Fatal(err)
	}
	_ = screen.WriteJSONRecord(g, screen.RecordHello, hello)
	h.frame(g, hello.Epoch, seq, flags|screen.FlagVideoKeyFrame)
	return g
}

func (h *scriptedHost) frame(g tunnel.Group, epoch uint32, seq uint64, flags uint8) {
	h.t.Helper()
	if err := screen.WriteVideoRecord(g, screen.VideoFrame{Epoch: epoch, Seq: seq, Flags: flags, AnnexB: []byte{0, 0, 0, 1, 0x65, byte(seq)}}); err != nil {
		h.t.Fatal(err)
	}
}

// input waits for an input.
func (h *scriptedHost) input() (in screen.InputMessage) {
	h.t.Helper()
	h.waitFor(5*time.Second, "an input", func(recs []screen.RawRecord) bool {
		for _, r := range recs {
			if r.Type == screen.RecordInput && screen.DecodeJSONRecord(r.Body, &in) == nil {
				return true
			}
		}
		return false
	})
	return in
}

// asked waits for a control record with that op.
func (h *scriptedHost) asked(op string) (c screen.ControlMessage) {
	h.t.Helper()
	h.waitFor(5*time.Second, op, func(recs []screen.RawRecord) bool {
		for _, r := range recs {
			if r.Type == screen.RecordControl && screen.DecodeJSONRecord(r.Body, &c) == nil && c.Op == op {
				return true
			}
		}
		return false
	})
	return c
}

// A hello on the control stream outruns a shot that is still on its way, as a
// keyframe on a slow relay is. The shot is what was asked for, so it is
// delivered whole, and the new geometry follows it.
func TestAShotOutrunByTheNextGeometryIsDelivered(t *testing.T) {
	h := startScriptedHost(t)
	go func() { _ = screen.WriteJSONRecord(h.conn, screen.RecordHello, scriptedHello(1, 120, 200)) }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cl, err := screen.Dial(ctx, h.proxy.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	idle := dialLocalScreen(t, h.proxy.SocketPath())
	idle.waitFor(5*time.Second, "a hello", func(r []screen.RawRecord) bool { return len(hellosOf(r)) == 1 })

	type result struct {
		shot screen.ShotResult
		err  error
	}
	got := make(chan result, 1)
	go func() {
		shot, err := cl.Shot(ctx, false)
		got <- result{shot, err}
	}()
	c := h.asked("shot")
	g := h.group(scriptedHello(1, 120, 200), 1, screen.FlagVideoSnapshot)
	h.send(screen.RecordHello, scriptedHello(2, 200, 120))
	idle.waitFor(5*time.Second, "the new geometry", func(r []screen.RawRecord) bool { return len(hellosOf(r)) == 2 })
	if err := screen.WriteJSONRecord(g, screen.RecordAck, screen.AckMessage{OK: true, Code: "ok", Seq: 1, EchoNonce: c.Nonce, StreamGen: "1"}); err != nil {
		t.Fatal(err)
	}
	_ = g.Finish()
	r := <-got
	if r.err != nil || r.shot.Epoch != 1 || r.shot.Width != 120 || r.shot.FrameCount != 1 {
		t.Fatalf("shot of epoch %d, %d wide, %d frames: %v; want the picture of epoch 1", r.shot.Epoch, r.shot.Width, r.shot.FrameCount, r.err)
	}
	// The client reads what comes after the shot when it waits for an answer.
	go func() {
		in := h.input()
		h.send(screen.RecordAck, screen.AckMessage{ID: in.ID, Code: envelope.CodeSuperseded, Message: "epoch"})
	}()
	if err := typeText(ctx, cl); !superseded(err) || cl.Hello().Epoch != 2 {
		t.Fatalf("after the shot the client knows epoch %d (%v), want 2", cl.Hello().Epoch, err)
	}
}

// A command that only took that shot has seen the geometry before. It is gone
// when the new one is told, so the next command is refused once all the same.
func TestTheCommandAfterAnOutrunShotIsRefusedOnce(t *testing.T) {
	h := startScriptedHost(t)
	go func() { _ = screen.WriteJSONRecord(h.conn, screen.RecordHello, scriptedHello(1, 120, 200)) }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cl, err := screen.Dial(ctx, h.proxy.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() {
		shot, err := cl.Shot(ctx, false)
		if err == nil && shot.Epoch != 1 {
			t.Errorf("shot of epoch %d, want 1", shot.Epoch)
		}
		_ = cl.Close()
		got <- err
	}()
	c := h.asked("shot")
	h.send(screen.RecordHello, scriptedHello(2, 200, 120))
	h.send(screen.RecordStatus, screen.StatusMessage{State: screen.StatusLive, Path: string(tunnel.PathRelay)})
	g := h.group(scriptedHello(1, 120, 200), 1, screen.FlagVideoSnapshot)
	if err := screen.WriteJSONRecord(g, screen.RecordAck, screen.AckMessage{OK: true, Code: "ok", Seq: 1, EchoNonce: c.Nonce, StreamGen: "1"}); err != nil {
		t.Fatal(err)
	}
	_ = g.Finish()
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	next, err := screen.Dial(ctx, h.proxy.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if err := typeText(ctx, next); !superseded(err) || next.Hello().Epoch != 2 {
		t.Fatalf("text of the next command, for epoch %d: %v; want 2 and superseded: only the picture before was seen", next.Hello().Epoch, err)
	}
}

// Nor does a shot count that nobody received: its command was gone.
func TestAShotThatNobodyReceivedShowsNothing(t *testing.T) {
	h := startScriptedHost(t)
	go func() { _ = screen.WriteJSONRecord(h.conn, screen.RecordHello, scriptedHello(1, 120, 200)) }()
	gone := dialLocalScreen(t, h.proxy.SocketPath())
	gone.waitFor(5*time.Second, "a hello", func(r []screen.RawRecord) bool { return len(hellosOf(r)) == 1 })
	gone.send(screen.RecordControl, screen.ControlMessage{Op: "shot", StreamGen: "1"})
	c := h.asked("shot")
	_ = gone.conn.Close()
	h.send(screen.RecordHello, scriptedHello(2, 200, 120))
	g := h.group(scriptedHello(2, 200, 120), 1, screen.FlagVideoSnapshot)
	if err := screen.WriteJSONRecord(g, screen.RecordAck, screen.AckMessage{OK: true, Code: "ok", Seq: 1, EchoNonce: c.Nonce, StreamGen: "1"}); err != nil {
		t.Fatal(err)
	}
	_ = g.Finish()
	// A shot begins once the one before it is over.
	next := dialLocalScreen(t, h.proxy.SocketPath())
	next.waitFor(5*time.Second, "a hello", func(r []screen.RawRecord) bool { return len(hellosOf(r)) > 0 })
	next.send(screen.RecordControl, screen.ControlMessage{Op: "shot", StreamGen: "1"})
	h.waitFor(5*time.Second, "the second shot", func(r []screen.RawRecord) bool { return countType(r, screen.RecordControl) == 2 })

	last := dialLocalScreen(t, h.proxy.SocketPath())
	last.waitFor(5*time.Second, "the hello", func(r []screen.RawRecord) bool { e := hellosOf(r); return len(e) == 1 && e[0] == 2 })
	if a := last.input(text(1, scriptedHello(2, 200, 120), "hi")); a.Code != envelope.CodeSuperseded {
		t.Fatalf("text of a new connection: %+v, want superseded: nobody received the shot of epoch 2", a)
	}
}

// Whatever comes first, the group or the hello on the control stream, a
// connection that watches hears of a geometry once, before its first frame, and
// the picture before it goes on until then.
func TestAWatcherHearsOfAGeometryWithItsPicture(t *testing.T) {
	h := startScriptedHost(t)
	go func() { _ = screen.WriteJSONRecord(h.conn, screen.RecordHello, scriptedHello(1, 120, 200)) }()
	w := dialLocalScreen(t, h.proxy.SocketPath())
	w.waitFor(5*time.Second, "a hello", func(r []screen.RawRecord) bool { return len(hellosOf(r)) == 1 })
	w.send(screen.RecordControl, screen.ControlMessage{Op: "stream", StreamGen: "1"})
	h.asked("stream")
	videos := func(n int) {
		t.Helper()
		w.waitFor(5*time.Second, "a frame", func(r []screen.RawRecord) bool { return countType(r, screen.RecordVideo) == n })
	}
	heard := func(epoch uint32) { // by a connection that does not watch
		t.Helper()
		var d net.Dialer
		conn, err := d.DialContext(t.Context(), "unix", h.proxy.SocketPath())
		if err != nil {
			t.Fatal(err)
		}
		c := recordConn(t, conn)
		c.waitFor(5*time.Second, "the geometry", func(r []screen.RawRecord) bool {
			e := hellosOf(r)
			return len(e) > 0 && e[len(e)-1] == epoch
		})
	}

	g := h.group(scriptedHello(1, 120, 200), 1, 0)
	videos(1)
	h.send(screen.RecordHello, scriptedHello(2, 200, 120))
	heard(2)
	h.frame(g, 1, 2, 0) // the old picture still moves
	videos(2)
	h.group(scriptedHello(2, 200, 120), 3, 0)
	videos(3)
	h.group(scriptedHello(4, 120, 200), 4, 0) // before what the control stream says
	videos(4)
	h.send(screen.RecordHello, scriptedHello(3, 200, 120))
	h.send(screen.RecordHello, scriptedHello(4, 120, 200))
	heard(4)

	recs, err := w.snapshot()
	if err != nil {
		t.Fatalf("the connection ended: %v (%s)", err, describeRecords(recs))
	}
	var order []uint32 // a hello as its epoch, a frame as 100 and its epoch
	for _, r := range recs {
		switch r.Type {
		case screen.RecordHello:
			order = append(order, hellosOf([]screen.RawRecord{r})...)
		case screen.RecordVideo:
			f, _ := screen.DecodeVideoRecord(r.Body)
			order = append(order, 100+f.Epoch)
		}
	}
	want := []uint32{1, 101, 101, 2, 102, 4, 104}
	if len(order) != len(want) {
		t.Fatalf("got %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("got %v, want %v", order, want)
		}
	}
}
