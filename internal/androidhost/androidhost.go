// Package androidhost is the hostcap.Driver and hostcap.Discoverer for Android
// physical devices and emulators: device access through adbbridge.HostBridge,
// ADB and screen capabilities through internal/adbcap and internal/screen. Only
// internal/cli (the composition root) and tests wire it into the lend worker.
package androidhost

import (
	"sync"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbcap"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
)

// Driver is the Android (physical and emulator) hostcap.Driver.
type Driver struct{}

var _ hostcap.Driver = Driver{}

// device wraps the HostBridge so Serve can recover it from a hostcap.Device,
// and holds what is lease-scoped rather than carrier-scoped: the parked
// screen capture and the screen budget survive every carrier of the lease
// (v0.9.0 spec §11, §14).
type device struct {
	*adbbridge.HostBridge
	lease *leaseScreen
}

type leaseScreen struct {
	parking *screen.HostParking

	mu         sync.Mutex
	budget     *tunnel.ScreenBudget
	registered map[*session.Gate]bool
}

// screenFor returns the lease budget (created on first use with spec's
// caps) and registers the parked capture as a sink of spec's gate, so an
// Owner Stop closes it even while no lane is attached.
func (l *leaseScreen) screenFor(spec hostcap.ServeSpec) (*tunnel.ScreenBudget, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.budget == nil {
		l.budget = adbcap.NewLeaseScreenBudget(true, spec.RelayScreenMaxFrames, spec.RelayScreenMaxBytes)
	}
	if spec.Gate != nil && !l.registered[spec.Gate] {
		if err := spec.Gate.RegisterSink(session.Sink{
			Name: "screen-capture",
			Abort: func(reason envelope.Code) error {
				l.parking.Close(reason)
				return nil
			},
		}); err != nil {
			return nil, err
		}
		if l.registered == nil {
			l.registered = map[*session.Gate]bool{}
		}
		l.registered[spec.Gate] = true
	}
	return l.budget, nil
}

// Close ends the lease's parked capture (lease end) and the bridge.
func (d device) Close() error {
	d.lease.parking.Close(envelope.CodeLeaseExpired)
	return d.HostBridge.Close()
}

// OpenDevice opens a revocable HostBridge for the grant's device under the
// ADB policy its capabilities map to.
func (Driver) OpenDevice(spec hostcap.DeviceSpec) (hostcap.Device, error) {
	if spec.Ticket == nil {
		return nil, envelope.New(envelope.CodeInternal, "android host driver needs a ticket")
	}
	if spec.DialUpstream == nil {
		return nil, envelope.New(envelope.CodeInternal, "android host driver needs an upstream adb dialer")
	}
	tk := spec.Ticket
	pol := adbcap.PolicyFor(tk.Capabilities)
	b, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID:     tk.LeaseID,
			Slot:        tk.Slot,
			Serial:      tk.Serial,
			Fence:       tk.Fence,
			Profile:     pol.Profile,
			ExpiresAt:   spec.ExpiresAt,
			DeviceProps: spec.DeviceProps,
		},
		Policy:                      pol,
		DialUpstream:                spec.DialUpstream,
		RevSocketRoot:               spec.RevSocketRoot,
		Now:                         spec.Now,
		NowMono:                     spec.NowMono,
		CheckDeadline:               spec.CheckDeadline,
		ExpectedUpstreamTransportID: spec.ExpectedUpstreamTransportID,
		DisableExpiryTimer:          true, // owned by the worker's single-cause supervisor
	})
	if err != nil {
		return nil, err
	}
	return device{HostBridge: b, lease: &leaseScreen{parking: screen.NewHostParking(0)}}, nil
}

// Serve runs the ADB and screen capabilities on the committed transport.
func (Driver) Serve(dev hostcap.Device, transport tunnel.LeaseLink, spec hostcap.ServeSpec) (hostcap.Session, error) {
	d, ok := dev.(device)
	if !ok {
		return nil, envelope.New(envelope.CodeInternal, "android host driver can only serve a device it opened")
	}
	if spec.Ticket == nil {
		return nil, envelope.New(envelope.CodeInternal, "android host driver needs the signed ticket")
	}
	tk := spec.Ticket
	budget, err := d.lease.screenFor(spec)
	if err != nil {
		return nil, err
	}
	screenHandler := spec.ScreenHandler
	var (
		screenPrepare         tunnel.ScreenPrepareFunc
		screenPreparedHandler tunnel.ScreenPreparedHandler
	)
	if screenHandler == nil && tk.Capabilities.AllowScreen {
		hcfg := screen.HostScreenHandlerConfig{
			Bridge:   d.HostBridge,
			StateDir: spec.StateDir,
			Now:      spec.Now,
			Parking:  d.lease.parking,
		}
		screenHandler = screen.NewHostScreenHandler(hcfg)
		screenPrepare = screen.NewHostScreenPrepare(hcfg)
		screenPreparedHandler = screen.NewHostScreenPreparedHandler()
	}
	return adbcap.ServeHostSessionWithOptions(d.HostBridge, transport, adbcap.HostSessionOptions{
		Gate:                  spec.Gate,
		Granted:               tk.Grants,
		RequireCommit:         spec.RequireCommit,
		AllowScreen:           tk.Capabilities.AllowScreen,
		ScreenRights:          tk.Rights,
		RelayScreen:           spec.RelayScreen,
		RelayScreenMaxFrames:  spec.RelayScreenMaxFrames,
		RelayScreenMaxBytes:   spec.RelayScreenMaxBytes,
		ScreenBudget:          budget,
		ScreenHandler:         screenHandler,
		ScreenPrepare:         screenPrepare,
		ScreenPreparedHandler: screenPreparedHandler,
		OnCallerReleased:      spec.OnCallerReleased,
	}), nil
}
