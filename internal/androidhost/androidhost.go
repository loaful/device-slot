// Package androidhost is the hostcap.Driver for Android physical devices:
// device access through adbbridge.HostBridge, ADB and screen capabilities
// through internal/adbcap and internal/screen. Only internal/cli (the
// composition root) and tests wire it into the lend worker.
package androidhost

import (
	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbcap"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/tunnel"
)

// Driver is the Android physical-device hostcap.Driver.
type Driver struct{}

var _ hostcap.Driver = Driver{}

// device wraps the HostBridge so Serve can recover it from a hostcap.Device.
type device struct{ *adbbridge.HostBridge }

// OpenDevice opens a revocable HostBridge for the grant's device under the
// ADB policy its capabilities map to.
func (Driver) OpenDevice(spec hostcap.DeviceSpec) (hostcap.Device, error) {
	if spec.Ticket == nil {
		return nil, envelope.New(envelope.CodeInternal, "android host driver needs a ticket")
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
	return device{b}, nil
}

// Serve runs the ADB and screen capabilities on the committed transport.
func (Driver) Serve(dev hostcap.Device, transport *tunnel.Session, spec hostcap.ServeSpec) (hostcap.Session, error) {
	d, ok := dev.(device)
	if !ok {
		return nil, envelope.New(envelope.CodeInternal, "android host driver can only serve a device it opened")
	}
	if spec.HostAuth == nil || spec.HostAuth.Ticket == nil {
		return nil, envelope.New(envelope.CodeInternal, "android host driver needs the signed ticket")
	}
	tk := spec.HostAuth.Ticket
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
		HostAuth:              spec.HostAuth,
		RelayDataDialer:       spec.RelayDataDialer,
		RelayScreenMaxFrames:  spec.RelayScreenMaxFrames,
		RelayScreenMaxBytes:   spec.RelayScreenMaxBytes,
		ScreenHandler:         screenHandler,
		ScreenPrepare:         screenPrepare,
		ScreenPreparedHandler: screenPreparedHandler,
		OnCallerReleased:      spec.OnCallerReleased,
	}), nil
}
