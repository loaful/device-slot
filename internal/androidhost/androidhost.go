// Package androidhost is the hostcap.Driver and hostcap.Discoverer for Android
// physical devices and emulators: device access through adbbridge.HostBridge,
// ADB and screen capabilities through internal/adbcap and internal/screen. Only
// internal/cli (the composition root) and tests wire it into the lend worker.
package androidhost

import (
	"sync/atomic"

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
// and holds the lease's screen, which ends with the lease and not with a lane.
type device struct {
	*adbbridge.HostBridge
	screen *atomic.Pointer[screen.HostScreen]
}

// Close ends the lease's screen and the bridge.
func (d device) Close() error {
	d.screen.Load().Close(envelope.CodeLeaseExpired)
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
	return device{HostBridge: b, screen: new(atomic.Pointer[screen.HostScreen])}, nil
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
	handler := spec.ScreenHandler
	var hs *screen.HostScreen
	if handler == nil && tk.Capabilities.AllowScreen {
		hs = screen.NewHostScreen(screen.HostScreenConfig{Bridge: d.HostBridge, StateDir: spec.StateDir, Now: spec.Now})
		if spec.Gate != nil {
			// An Owner Stop ends the capture even while no lane is open.
			if err := spec.Gate.RegisterSink(session.Sink{
				Name:  "screen-capture",
				Abort: func(reason envelope.Code) error { hs.Close(reason); return nil },
			}); err != nil {
				return nil, err
			}
		}
		d.screen.Store(hs)
		handler = hs.Serve
	}
	sess := adbcap.ServeHostSession(d.HostBridge, transport, adbcap.HostSessionOptions{
		Gate:             spec.Gate,
		Granted:          tk.Grants,
		AllowScreen:      tk.Capabilities.AllowScreen,
		ScreenRights:     tk.Rights,
		ScreenHandler:    handler,
		OnCallerReleased: spec.OnCallerReleased,
	})
	if hs != nil {
		// Beside the Caller's first command, which is served already.
		hs.Prepare(transport, tk.Rights)
	}
	return sess, nil
}
