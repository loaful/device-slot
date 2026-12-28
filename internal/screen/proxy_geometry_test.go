package screen

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

func videoRecord(epoch uint32, seq uint64) RawRecord {
	b := binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint32(nil, epoch), seq)
	return RawRecord{Type: RecordVideo, Body: append(b, make([]byte, 16)...)}
}

// unixPair is a connection of a screen.sock: its end at the proxy, and the reader's.
func unixPair(t *testing.T) (near, far net.Conn) {
	t.Helper()
	ln, err := net.Listen("unix", filepath.Join(ShortTmpDirForTest(t), "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if far, err = net.Dial("unix", ln.Addr().String()); err != nil {
		t.Fatal(err)
	}
	if near, err = ln.Accept(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = near.Close(), far.Close() })
	return near, far
}

// watcher is a connection that watches a picture of epoch 1 while the picture of
// epoch 2 has just been chosen, before its writer runs.
func watcher(t *testing.T) (*RemoteProxy, *proxyLocal, net.Conn) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	p := newBareProxy(ctx, cancel, RemoteProxyConfig{})
	p.lane, _ = captureLane(tunnel.PathRelay)
	p.pacer = NewCreditPacer(nil)
	near, far := unixPair(t)
	l := newProxyLocal(near)
	beginCaptureLocked(p, HelloMessage{
		Protocol: WireProtocol, Rights: RightsInteract, Codec: CodecH264, Platform: PlatformAndroid, DeviceKind: DeviceKindPhysical,
		Input: AndroidInputOps(), Epoch: 1, Width: 120, Height: 200, StreamGen: "1",
	})
	l.hello, l.greeted = p.hello, true
	p.locals[l], p.streamSubs[l] = struct{}{}, struct{}{}
	return p, l, far
}

// What a connection watches and the hello of the next picture come in the order
// of the picture, also when an input is refused in between.
func TestARefusalDoesNotPutTheNextHelloBeforeTheOldPicture(t *testing.T) {
	p, l, far := watcher(t)
	fanoutProxyStreamRecord(p, videoRecord(1, 1), 1, true)
	next := p.hello
	next.Epoch, next.Width, next.Height = 2, 200, 120
	p.hello, p.shown = next, next
	fanoutProxyStreamRecord(p, helloRecord(next), 0, false)
	fanoutProxyStreamRecord(p, videoRecord(2, 2), 2, true)

	inflight := make(chan proxyInflight, 1)
	inflight <- proxyInflight{origID: 9, ack: &AckMessage{Code: envelope.CodeSuperseded}}
	close(inflight)
	go func() {
		runProxyAckResponder(p.ctx, p, inflight, l)
		ctx, cancel := context.WithCancel(p.ctx)
		defer cancel()
		runProxyLocalWriter(p, l, ctx, cancel)
	}()
	var picture []uint32 // a hello as its epoch, a frame as 100 and its epoch
	_ = far.SetReadDeadline(time.Now().Add(5 * time.Second))
	for len(picture) < 3 {
		rec, err := ReadRawRecord(far)
		if err != nil {
			t.Fatal(err, picture)
		}
		switch rec.Type {
		case RecordHello:
			var h HelloMessage
			_ = DecodeJSONRecord(rec.Body, &h)
			picture = append(picture, h.Epoch)
		case RecordVideo:
			picture = append(picture, 100+binary.BigEndian.Uint32(rec.Body))
		}
	}
	if want := []uint32{101, 2, 102}; !slices.Equal(picture, want) {
		t.Fatalf("the connection got %v, want %v", picture, want)
	}
}

// A picture is seen once it was written to a connection, not while it waits.
func TestAPictureInAQueueIsNotSeen(t *testing.T) {
	p, l, far := watcher(t)
	next := p.hello
	next.Epoch, next.Width, next.Height = 2, 200, 120
	rec := videoRecord(2, 1)
	rec.Body[20] = FlagVideoKeyFrame
	f, err := DecodeVideoRecord(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !showProxyFrame(p, p.lane, pipeGroup{far}, 1, next, rec, f) {
		t.Fatal("the picture was refused")
	}
	refused := func() bool { // a new connection that types
		c := newProxyLocal(nil)
		greetProxyLocal(p, c)
		first, next := p.unseen(c, &InputMessage{Op: "text"}), p.unseen(c, &InputMessage{Op: "text"})
		if (first == nil) != (next == nil) {
			t.Error("the input behind a refused one is taken before the refusal was written")
		}
		return first != nil
	}
	if !refused() {
		t.Fatal("with the picture in a queue a new connection may type for it")
	}
	ctx, cancel := context.WithCancel(p.ctx)
	defer cancel()
	go runProxyLocalWriter(p, l, ctx, cancel)
	_ = far.SetReadDeadline(time.Now().Add(5 * time.Second))
	for range 2 {
		if _, err := ReadRawRecord(far); err != nil {
			t.Fatal(err)
		}
	}
	waitUntil(t, 2*time.Second, func() bool { return !refused() })
}

// A connection that watches takes a shot of the next geometry. The frames of the
// one before are of no use to it any more, those in its queue included, and count
// as consumed only once it cannot get them.
func TestFramesBeforeAShotAreNotCreditedWhileTheyWait(t *testing.T) {
	p, l, _ := watcher(t)
	fanoutProxyStreamRecord(p, videoRecord(1, 10), 10, true)
	<-l.out // the writer handed it to the socket
	l.taken.Store(10)
	l.written.Store(10)
	fanoutProxyStreamRecord(p, videoRecord(1, 11), 11, false)
	l.from = 2 // the shot
	fanoutProxyStreamRecord(p, videoRecord(1, 12), 12, false)
	p.muxMu.Lock()
	defer p.muxMu.Unlock()
	l.noteWatermarkLocked(10, time.Now())
	if w := proxyWatermarkLocked(p); w != 12 || len(l.out) != 0 {
		t.Fatalf("watermark %d with %d frames of the old geometry queued, want 12 and none", w, len(l.out))
	}
}

// A picture of which the reader has only a part shows nothing, and the one who does
// not read holds up nobody else. It is seen as soon as the last of it was read, and
// not when the connection ended before.
func TestAPictureIsSeenOnceItWasReadInFull(t *testing.T) {
	for _, whole := range []bool{true, false} {
		p, l, far := watcher(t)
		next := p.hello
		next.Epoch, next.Width, next.Height = 2, 200, 120
		p.hello, l.hello = next, next
		rec := videoRecord(2, 1)
		rec.Body[20] = FlagVideoKeyFrame
		rec.Body = append(rec.Body, make([]byte, 4<<20)...) // more than a socket holds
		refused := func() bool {
			c := newProxyLocal(nil)
			greetProxyLocal(p, c)
			return p.unseen(c, &InputMessage{Op: "text"}) != nil
		}
		wrote := make(chan error, 1)
		go func() { wrote <- p.show(l, rec, nil) }()
		_ = far.SetReadDeadline(time.Now().Add(10 * time.Second))
		if _, err := io.ReadFull(far, make([]byte, 5)); err != nil {
			t.Fatal(err)
		}
		if !refused() {
			t.Fatal("a picture counts as seen before it was written in full")
		}
		if whole {
			if _, err := io.ReadFull(far, make([]byte, len(rec.Body))); err != nil {
				t.Fatal(err)
			}
			if refused() {
				t.Fatal("a picture that was read does not count as seen")
			}
		} else {
			_ = far.Close()
		}
		if err := <-wrote; (err == nil) != whole {
			t.Fatalf("whole %v: the write ended with %v", whole, err)
		}
		if refused() == whole {
			t.Fatalf("whole %v: refused %v after the write", whole, !whole)
		}
	}
}
