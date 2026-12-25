package screen_test

import (
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbcap"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/leaseconn"
	"github.com/loaful/device-slot/internal/leaseconn/leasetest"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
)

// testScreenPair is a lease of a fake Android device with its screen served
// as the shipped Host driver serves it, and the Caller's screen.sock.
type testScreenPair struct {
	upstream     *screen.FakeUpstreamForTest
	bridge       *adbbridge.HostBridge
	screen       *screen.HostScreen
	hostSess     *adbcap.HostSession
	remoteSess   *adbcap.RemoteSession
	proxy        *screen.RemoteProxy
	caller, host *leaseconn.Conn
	wire         *leasetest.Wire  // the direct route, nil without one
	relay        *leasetest.Relay // the way to the broker, nil without one
	ticket       *tunnel.Ticket
	stateDir     string
}

type screenPairDevice interface {
	Serial() string
	Dialer() adbbridge.UpstreamDialer
	TransportID() uint64
}

type pairRoutes int

const (
	directOnly pairRoutes = iota
	relayOnly
	directAndRelay
)

type pairOpts struct {
	routes pairRoutes
	rights string                      // default interact
	up     *screen.FakeUpstreamForTest // default a new one
	device screenPairDevice            // instead of up
	ask    tunnel.ScreenOpenRequest
	// handler replaces the Host's screen.
	handler tunnel.ScreenHostHandler
	// relayDelay is one way between the two sides over the broker.
	relayDelay time.Duration
	noProxy    bool
}

func startScreenPair(t *testing.T, o pairOpts) *testScreenPair {
	t.Helper()
	if o.rights == "" {
		o.rights = tunnel.LendRightsInteract
	}
	dev := o.device
	if dev == nil {
		if o.up == nil {
			o.up = screen.StartFakeUpstreamForTest(t, "USB-SCR-LANE")
		}
		dev = o.up
	}
	prof := adbproto.ProfileScreen
	lease := leasetest.NewLease(t, func(tk *tunnel.Ticket) {
		c := &tk.Capabilities
		switch o.rights {
		case tunnel.LendRightsInfo:
			prof, c.AllowScreen, c.AllowScreenInput = adbproto.ProfileInfo, false, false
		case tunnel.LendRightsView:
			c.AllowScreenInput = false
		case tunnel.LendRightsDebug:
			prof = adbproto.ProfileFull
		}
		tk.Rights, c.Profile = o.rights, tunnel.Profile(prof)
		tk.Slot, tk.Serial, tk.TransportID = dev.Serial(), dev.Serial(), dev.TransportID()
	})
	p := &testScreenPair{upstream: o.up, ticket: lease.Ticket, stateDir: screen.ShortTmpDirForTest(t)}
	tk := p.ticket

	var err error
	p.bridge, err = adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID: tk.LeaseID, Slot: tk.Slot, Serial: tk.Serial, Fence: tk.Fence, Profile: prof,
			ExpiresAt: time.Unix(tk.ExpiresAtUnix, 0).UTC(), TransportID: dev.TransportID(),
		},
		Policy: adbcap.PolicyFor(tk.Capabilities), DialUpstream: dev.Dialer(),
		RevSocketRoot: p.stateDir + "/rev", DisableExpiryTimer: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	co := leasetest.Options{Edit: func(c *leaseconn.Config) {
		if !c.Caller {
			c.CheckFence = func(string, uint64) error { return p.bridge.CheckActive() }
		}
	}}
	if o.routes != directOnly {
		p.relay = leasetest.NewBroker(t, nil)
		for _, l := range p.relay.Links() { // the way crosses both
			l.Delay.Store(int64(o.relayDelay / 2))
		}
		co.Relay = p.relay
	}
	if o.routes != relayOnly {
		p.wire = leasetest.NewWire(tunnel.PathDirectLAN)
		co.Wire = p.wire
	}
	p.caller, p.host = lease.Connect(t, co)

	gate := session.NewGate(p.bridge.CheckActive)
	handler := o.handler
	if handler == nil && tk.Capabilities.AllowScreen {
		p.screen = screen.NewHostScreen(screen.HostScreenConfig{Bridge: p.bridge, StateDir: p.stateDir})
		if err := gate.RegisterSink(session.Sink{Name: "screen-capture", Abort: func(reason envelope.Code) error {
			p.screen.Close(reason)
			return nil
		}}); err != nil {
			t.Fatal(err)
		}
		handler = p.screen.Serve
	}
	p.hostSess = adbcap.ServeHostSession(p.bridge, p.host, adbcap.HostSessionOptions{
		Gate: gate, Granted: tk.Grants, AllowScreen: tk.Capabilities.AllowScreen, ScreenRights: tk.Rights, ScreenHandler: handler,
	})
	if p.screen != nil {
		p.screen.Prepare(p.host, tk.Rights)
	}
	p.remoteSess = adbcap.NewRemoteSession(tk, p.caller, adbcap.RemoteSessionOptions{})
	t.Cleanup(func() {
		_ = p.remoteSess.Close()
		_ = p.hostSess.Revoke(envelope.CodeLeaseExpired)
		p.bridge.WaitCleanup()
		_ = p.bridge.Close()
	})
	if tk.Capabilities.AllowScreen && !o.noProxy {
		p.proxy, err = screen.StartRemoteProxy(screen.RemoteProxyConfig{
			Session: p.remoteSess, StateDir: screen.ShortTmpDirForTest(t), LeaseID: tk.LeaseID, OpenRequest: o.ask,
		})
		if err != nil {
			t.Fatalf("StartRemoteProxy: %v", err)
		}
		t.Cleanup(func() { _ = p.proxy.Close() })
	}
	return p
}
