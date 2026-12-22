package ioscap

import (
	"context"
	"net"
	"testing"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
)

type activeBackend struct{ Backend }

func (activeBackend) CheckActive() error { return nil }

// replacedStream arrives on a carrier that a switch already replaced.
type replacedStream struct{ pipeStream }

func (replacedStream) HoldWork() (func(), bool) { return nil, false }

// An open_screen that arrives late on a replaced carrier is refused before
// it touches the attachment of the carrier that serves now.
func TestLateScreenOpenLeavesTheServingAttachmentAlone(t *testing.T) {
	_, link := newPipeLinkPair()
	attached, end := context.WithCancel(context.Background())
	defer end()
	done := make(chan struct{}) // the serving attachment never ends by itself
	h := &HostSession{
		backend: activeBackend{}, session: link, gate: session.NewGate(nil), dataCtx: context.Background(),
		allowScreen:        true,
		screenHandler:      func(context.Context, *tunnel.ScreenLane, *tunnel.ScreenBudget) error { return nil },
		activeScreenCancel: end, activeScreenDone: done,
	}
	near, far := net.Pipe()
	defer near.Close()
	go h.handleOpenScreen(replacedStream{pipeStream{Conn: far}}, Request{})
	var resp Response
	answered := make(chan error, 1)
	go func() { answered <- readJSONFrame(near, &resp) }()
	select {
	case err := <-answered:
		if err != nil {
			t.Fatal(err)
		}
	case <-attached.Done():
		t.Fatal("the late open ended the serving attachment")
	}
	if resp.OK || resp.Code != envelope.CodeSlotOffline {
		t.Fatalf("response = %+v, want slot_offline", resp)
	}
	if attached.Err() != nil {
		t.Fatal("the late open ended the serving attachment")
	}
}
