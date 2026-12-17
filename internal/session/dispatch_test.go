package session

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

type pipeStream struct{ net.Conn }

func (pipeStream) CloseWrite() error { return nil }

func grants(caps ...tunnel.CapID) func(tunnel.CapID) bool {
	return func(c tunnel.CapID) bool {
		for _, g := range caps {
			if g == c {
				return true
			}
		}
		return false
	}
}

// dispatchOne sends hdr (or raw bytes when hdr is nil) on a fresh stream and
// reports whether the handler ran and what the opener read back.
func dispatchOne(t *testing.T, d *Dispatcher, hdr *tunnel.StreamHeader, raw []byte) (ran bool, reply []byte) {
	t.Helper()
	a, b := net.Pipe()
	ranCh := make(chan bool, 1)
	go func() {
		d.Dispatch(context.Background(), pipeStream{a})
		ranCh <- false
	}()
	_ = b.SetDeadline(time.Now().Add(2 * time.Second))
	if hdr != nil {
		var err error
		if raw, err = tunnel.AppendStreamHeader(nil, *hdr); err != nil {
			t.Fatal(err)
		}
	}
	// The dispatcher may refuse after a prefix and close: write errors are
	// part of a refusal.
	go func() { _, _ = b.Write(raw) }()
	reply, _ = io.ReadAll(b)
	_ = b.Close()
	<-ranCh
	return len(reply) > 0, reply
}

func TestDispatcherIsDefaultDeny(t *testing.T) {
	newD := func(g *Gate) *Dispatcher {
		d := NewDispatcher(g, grants(tunnel.CapInfo, tunnel.CapScreen), tunnel.DirCallerToHost)
		for _, c := range []tunnel.CapID{tunnel.CapInfo, tunnel.CapADB} {
			if err := d.Handle(c, func(_ context.Context, _ tunnel.StreamHeader, st tunnel.Stream) { _, _ = st.Write([]byte("served")) }); err != nil {
				t.Fatal(err)
			}
		}
		return d
	}
	ok := tunnel.StreamHeader{Epoch: Epoch, OpenID: 1, Cap: tunnel.CapInfo, Kind: tunnel.StreamData, Dir: tunnel.DirCallerToHost}
	d := newD(nil)
	if ran, reply := dispatchOne(t, d, &ok, nil); !ran || string(reply) != "served" {
		t.Fatalf("granted stream: ran=%t reply=%q", ran, reply)
	}

	for _, tc := range []struct {
		name string
		mut  func(*tunnel.StreamHeader)
	}{
		{"not_granted", func(h *tunnel.StreamHeader) { h.Cap = tunnel.CapADB }},
		{"no_handler", func(h *tunnel.StreamHeader) { h.Cap = tunnel.CapScreen }},
		{"wrong_direction", func(h *tunnel.StreamHeader) { h.Dir = tunnel.DirHostToCaller }},
		{"screen_video_kind", func(h *tunnel.StreamHeader) { h.Kind = tunnel.StreamScreenVideo }},
		{"screen_input_kind", func(h *tunnel.StreamHeader) { h.Kind = tunnel.StreamScreenInput }},
		{"ctl_expedited_kind", func(h *tunnel.StreamHeader) { h.Kind = tunnel.StreamCtlExpedited }},
		{"stale_epoch", func(h *tunnel.StreamHeader) { h.Epoch = Epoch + 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := ok
			tc.mut(&h)
			before := d.Refused()
			if ran, reply := dispatchOne(t, d, &h, nil); ran {
				t.Fatalf("refused stream was served: %q", reply)
			}
			if d.Refused() != before+1 {
				t.Fatalf("refusal not counted")
			}
		})
	}
	t.Run("unknown_capability_bytes", func(t *testing.T) {
		raw, _ := tunnel.AppendStreamHeader(nil, ok)
		copy(raw[6:], "cap/xyz!") // same length as cap/info, outside the closed set
		if ran, _ := dispatchOne(t, d, nil, raw); ran {
			t.Fatal("unknown capability was served")
		}
	})
	t.Run("no_header", func(t *testing.T) {
		if ran, _ := dispatchOne(t, d, nil, []byte(`{"op":"device_info"}`)); ran {
			t.Fatal("a stream without a header was served")
		}
	})
	t.Run("gate_stopped", func(t *testing.T) {
		g := NewGate(nil)
		gd := newD(g)
		if err := g.Revoke(envelope.CodePreempted); err != nil {
			t.Fatal(err)
		}
		if ran, _ := dispatchOne(t, gd, &ok, nil); ran {
			t.Fatal("a stream was served after the gate stopped")
		}
	})
	t.Run("register_outside_closed_set", func(t *testing.T) {
		if err := NewDispatcher(nil, nil, tunnel.DirCallerToHost).Handle("cap/unknown", func(context.Context, tunnel.StreamHeader, tunnel.Stream) {}); err == nil {
			t.Fatal("registered a handler outside the closed capability set")
		}
	})
}
