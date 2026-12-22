package adbcap

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
)

type relayLink struct{ tunnel.LeaseLink }

func (relayLink) ScreenMux() tunnel.ScreenStreamMux { return nil }
func (relayLink) Path() tunnel.PathKind             { return tunnel.PathRelay }

// replacedStream arrives on a carrier that a switch already replaced.
type replacedStream struct{ net.Conn }

func (replacedStream) CloseWrite() error        { return nil }
func (replacedStream) HoldWork() (func(), bool) { return nil, false }

// An open_screen that arrives late on a replaced carrier is refused before
// it touches the attachment of the carrier that serves now.
func TestLateScreenOpenLeavesTheServingAttachmentAlone(t *testing.T) {
	bridge, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID: "sl-late-1", Slot: "USB-LATE-1", Serial: "USB-LATE-1", Fence: 1,
			Profile: adbproto.ProfileFull, ExpiresAt: time.Now().Add(time.Minute),
		},
		Policy:             adbproto.FullPolicy(),
		DialUpstream:       func(context.Context) (net.Conn, error) { return nil, errors.New("unused upstream") },
		RevSocketRoot:      t.TempDir(),
		DisableExpiryTimer: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	attached, end := context.WithCancel(context.Background())
	defer end()
	done := make(chan struct{}) // the serving attachment never ends by itself
	h := &HostSession{
		bridge: bridge, session: relayLink{}, gate: session.NewGate(nil), dataCtx: context.Background(),
		allowScreen:        true,
		screenHandler:      func(context.Context, *tunnel.ScreenLane, *tunnel.ScreenBudget) error { return nil },
		activeScreenCancel: end, activeScreenDone: done,
	}
	near, far := net.Pipe()
	defer near.Close()
	go handleHostOpenScreen(h, replacedStream{far}, rpcRequest{})
	var resp rpcResponse
	answered := make(chan error, 1)
	go func() { answered <- readRPC(near, &resp) }()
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
