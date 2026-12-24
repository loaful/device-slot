package lend_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbcap"
	"github.com/loaful/device-slot/internal/androidhost"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/leaseconn/leasetest"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/tunnel"
)

// refusingDriver opens real Android device access but refuses to serve it,
// standing in for a driver/device mismatch.
type refusingDriver struct {
	androidhost.Driver
	dev    atomic.Pointer[hostcap.Device]
	served atomic.Int32
}

func (d *refusingDriver) OpenDevice(spec hostcap.DeviceSpec) (hostcap.Device, error) {
	dev, err := d.Driver.OpenDevice(spec)
	if err == nil {
		d.dev.Store(&dev)
	}
	return dev, err
}

func (d *refusingDriver) Serve(hostcap.Device, tunnel.LeaseLink, hostcap.ServeSpec) (hostcap.Session, error) {
	d.served.Add(1)
	return nil, envelope.New(envelope.CodeInternal, "driver refuses this device")
}

// A driver that cannot serve the committed session ends the grant: the
// device access is revoked, the pool lease is released, and the grant is
// never reported active.
func TestWorkerDriverServeFailureRevokesAndReleases(t *testing.T) {
	_, brokerURL := startTestLendBroker(t)
	stateDir := shortWorkerDir(t, "ds-lw-drv-")
	upstream := startFakeWorkerUpstream(t, "USB-DRV-1", nil)
	devices := []lend.DeviceOption{{Serial: "USB-DRV-1", State: "device", Model: "Pixel_Drv"}}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, time.Minute, "", lend.CallerOfferOptions{})
	if err != nil {
		t.Fatal(err)
	}
	wsCaller, err := lend.DialLendCaller(ctx, sec, time.Now().UTC(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer wsCaller.CloseNow()
	callerDone := make(chan *lend.BootstrapResult, 1)
	go func() {
		g, _, gerr := offer.ServeBootstrapConnWithSignaling(ctx, lend.WSToNetConn(ctx, wsCaller), nil)
		if gerr != nil {
			t.Errorf("ServeBootstrapConn: %v", gerr)
			close(callerDone)
			return
		}
		callerDone <- g
	}()

	drv := &refusingDriver{}
	var activated atomic.Int32
	wDone := make(chan lend.WorkerResult, 1)
	go func() {
		res, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
			HostDriver:        drv,
			OpenLease:         leasetest.Open,
			Transport:         lend.TransportRelay,
			StateDir:          stateDir,
			ConfiguredBrokers: []string{brokerURL},
			DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return devices, nil },
			DialUpstream:      upstream.dialer(),
			StartControl:      startTestControl,
			OnGrantActivated:  func(lend.ActiveLendInfo) { activated.Add(1) },
			Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-DRV-1", Rights: lend.RightsDebug, TTL: time.Minute}, nil
			}),
		})
		_ = werr // the worker may report the failed grant as an error; the result is what is checked
		wDone <- res
	}()

	g, ok := <-callerDone
	if !ok {
		t.Fatal("caller bootstrap failed")
	}
	// The Caller learns of the end while it connects, or just after.
	leaseDL, ctlDL := leaseDeadlines(g.Grant.Ticket, nil, nil)
	neg, nerr := lend.Negotiate(ctx, lend.NegotiateParams{
		Boot: g, Key: sec.CallerPriv, Broker: brokerURL, Open: leasetest.Open, LeaseDL: leaseDL, CtlDL: ctlDL,
		Limit: 5 * time.Second,
	})
	if nerr != nil && envelope.As(nerr).Code != envelope.CodeBrokerUnreachable {
		t.Fatalf("Negotiate: %v", nerr)
	}

	var res lend.WorkerResult
	select {
	case res = <-wDone:
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not end after the driver refused to serve")
	}
	if drv.served.Load() != 1 {
		t.Fatalf("Serve called %d times, want 1", drv.served.Load())
	}
	if res.TerminalCause != string(tunnel.CauseTransportError) {
		t.Fatalf("terminal cause = %q, want %q", res.TerminalCause, tunnel.CauseTransportError)
	}
	if n := activated.Load(); n != 0 {
		t.Fatalf("OnGrantActivated called %d times for a grant no driver served", n)
	}
	dev := drv.dev.Load()
	if dev == nil {
		t.Fatal("driver never opened device access")
	}
	if err := (*dev).CheckActive(); err == nil {
		t.Fatal("device access still active after the failed serve")
	}
	if nerr == nil {
		rs := adbcap.NewRemoteSession(g.Grant.Ticket, neg.Lease, adbcap.RemoteSessionOptions{})
		defer neg.Lease.Close()
		defer rs.Close()
		if _, err := rs.OpenService(ctx, "shell:echo never"); err == nil {
			t.Fatal("caller opened a device service on a grant no driver served")
		}
	}
	assertZeroLeftoverLendSocketsAndLocks(t, stateDir)
}
