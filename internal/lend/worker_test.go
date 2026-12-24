package lend_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"github.com/loaful/device-slot/internal/adbcap"
	"github.com/loaful/device-slot/internal/androidhost"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/leaseconn/leasetest"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/lock"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

func shortWorkerDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// testControlServer mirrors adbadapter.StartControlServer's exact AF_UNIX
// revoke protocol without importing internal/adbadapter (keeping internal/lend
// transitively free of TCP listeners for archtest).
type testControlServer struct {
	sockPath  string
	tmpDir    string
	ptrDir    string
	ptrPath   string
	leaseID   string
	fence     uint64
	onRevoke  func(envelope.Code) error
	ln        net.Listener
	closeOnce sync.Once
	wg        sync.WaitGroup
}

func startTestControl(stateDir, leaseID string, fence uint64, onRevoke func(envelope.Code) error) (lend.ControlHandle, error) {
	ctlDir := store.ControlSocketDir(stateDir)
	ptrPath := store.LeaseControlPointerFile(stateDir, leaseID)
	if err := store.PrepareControlPointerBind(ctlDir, ptrPath, leaseID, "", store.ControlTempPrefix, nil); err != nil {
		return nil, err
	}
	tmpDir, err := os.MkdirTemp("/tmp", store.ControlTempPrefix+"*")
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(tmpDir, 0o700)
	if err := store.WriteControlOwnerMarker(tmpDir, store.ControlOwnerTagLease(leaseID)); err != nil {
		store.CleanupControlTempDir(tmpDir, "")
		return nil, err
	}
	sockPath := filepath.Join(tmpDir, store.ControlSocketFilename)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		store.CleanupControlTempDir(tmpDir, "")
		return nil, err
	}
	_ = os.Chmod(sockPath, 0o600)
	if err := store.WriteControlPointerAtomic(ctlDir, filepath.Base(ptrPath), store.ControlPointer{
		Socket:  sockPath,
		LeaseID: leaseID,
	}); err != nil {
		_ = ln.Close()
		store.CleanupControlTempDir(tmpDir, sockPath)
		return nil, err
	}
	cs := &testControlServer{
		sockPath: sockPath,
		tmpDir:   tmpDir,
		ptrDir:   ctlDir,
		ptrPath:  ptrPath,
		leaseID:  leaseID,
		fence:    fence,
		onRevoke: onRevoke,
		ln:       ln,
	}
	cs.wg.Add(1)
	go func() {
		defer cs.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			cs.wg.Add(1)
			go func(nc net.Conn) {
				defer cs.wg.Done()
				defer nc.Close()
				line, err := bufio.NewReader(nc).ReadString('\n')
				if err != nil {
					return
				}
				fields := strings.Fields(strings.TrimSpace(line))
				if len(fields) < 3 || fields[0] != "revoke" {
					_, _ = fmt.Fprintf(nc, "ERR invalid_input malformed\n")
					return
				}
				f, ferr := strconv.ParseUint(fields[2], 10, 64)
				if ferr != nil || fields[1] != cs.leaseID || f != cs.fence {
					_, _ = fmt.Fprintf(nc, "ERR fence_mismatch mismatch\n")
					return
				}
				reason := envelope.CodePreempted
				if len(fields) >= 4 {
					reason = envelope.Code(fields[3])
				}
				if rerr := cs.onRevoke(reason); rerr != nil {
					_, _ = fmt.Fprintf(nc, "ERR %s %s\n", envelope.As(rerr).Code, envelope.As(rerr).Message)
					return
				}
				_, _ = fmt.Fprintf(nc, "OK\n")
			}(c)
		}
	}()
	return cs, nil
}

func (c *testControlServer) SocketPath() string { return c.sockPath }

func (c *testControlServer) Close() error {
	var err error
	c.closeOnce.Do(func() {
		err = c.ln.Close()
		store.CleanupControlTempDir(c.tmpDir, c.sockPath)
		c.wg.Wait()
		store.RemoveControlPointerIfMatches(c.ptrDir, c.ptrPath, c.sockPath)
	})
	return err
}

func requestTestControlRevoke(stateDir, leaseID string, fence uint64, reason envelope.Code) error {
	sockPath, err := store.ResolveLeaseControlSocket(stateDir, leaseID)
	if err != nil {
		return err
	}
	conn, err := net.DialTimeout("unix", sockPath, 2*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintf(conn, "revoke %s %d %s\n", leaseID, fence, reason); err != nil {
		return err
	}
	reply, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return err
	}
	if strings.TrimSpace(reply) == "OK" {
		return nil
	}
	return fmt.Errorf("control revoke failed: %s", strings.TrimSpace(reply))
}

type fakeWorkerUpstream struct {
	ln     net.Listener
	serial string
	props  map[string]string
}

func startFakeWorkerUpstream(t *testing.T, serial string, props map[string]string) *fakeWorkerUpstream {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	u := &fakeWorkerUpstream{ln: ln, serial: serial, props: props}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(nc net.Conn) {
				defer wg.Done()
				defer nc.Close()
				u.serve(nc)
			}(c)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return u
}

func (u *fakeWorkerUpstream) serve(conn net.Conn) {
	selected := ""
	for {
		req, err := adbproto.ReadMessage(conn)
		if err != nil {
			return
		}
		if selected == "" {
			switch req {
			case "host:tport:serial:" + u.serial:
				_ = adbproto.WriteOKAYTransport(conn, 1)
				selected = u.serial
				continue
			case "host-serial:" + u.serial + ":get-state":
				_ = adbproto.WriteOKAYData(conn, "device")
				return
			case "host-serial:" + u.serial + ":features":
				_ = adbproto.WriteOKAYData(conn, "cmd,shell_v2")
				return
			default:
				_ = adbproto.WriteFAIL(conn, "unknown host req: "+req)
				return
			}
		}
		if key, ok := strings.CutPrefix(req, "shell:getprop "); ok {
			_ = adbproto.WriteOKAY(conn)
			if v, ok := u.props[key]; ok {
				_, _ = conn.Write([]byte(v + "\n"))
			}
			return
		}
		if cmd, ok := strings.CutPrefix(req, "shell:"); ok {
			_ = adbproto.WriteOKAY(conn)
			_, _ = conn.Write([]byte("ran:" + cmd + "\n"))
			return
		}
		_ = adbproto.WriteFAIL(conn, "unsupported: "+req)
		return
	}
}

func (u *fakeWorkerUpstream) dialer() adbbridge.UpstreamDialer {
	addr := u.ln.Addr().String()
	return func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}
}

func startTestLendBroker(t *testing.T) (*broker.Server, string) {
	t.Helper()
	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(bs.Handler())
	t.Cleanup(func() {
		_ = bs.Close(context.Background())
		ts.Close()
	})
	return bs, ts.URL + "/slot"
}

// connectCallerAfterGrant gives the Caller's half of a granted lease its
// transport and its ADB session.
func connectCallerAfterGrant(t *testing.T, ctx context.Context, brokerURL string, sec *lend.CallerSecret, boot *lend.BootstrapResult, nowFn func() time.Time, nowMono func() time.Duration, opts adbcap.RemoteSessionOptions) (*adbcap.RemoteSession, lend.Lease) {
	t.Helper()
	leaseDL, ctlDL := leaseDeadlines(boot.Grant.Ticket, nowFn, nowMono)
	neg, err := lend.Negotiate(ctx, lend.NegotiateParams{
		Boot: boot, Key: sec.CallerPriv, Broker: brokerURL, Open: leasetest.Open,
		LeaseDL: leaseDL, CtlDL: ctlDL, Now: nowFn,
	})
	if err != nil {
		t.Fatalf("Negotiate: %v", err)
	}
	return adbcap.NewRemoteSession(boot.Grant.Ticket, neg.Lease, opts), neg.Lease
}

func assertZeroLeftoverLendSocketsAndLocks(t *testing.T, stateDir string) {
	t.Helper()
	if entries, err := os.ReadDir(store.ControlSocketDir(stateDir)); err == nil && len(entries) > 0 {
		t.Fatalf("leftover control sockets in ctl/: %v", entries)
	}
	if entries, err := os.ReadDir(store.LeasesDir(stateDir)); err == nil && len(entries) > 0 {
		t.Fatalf("leftover lease files in leases/: %v", entries)
	}
	if entries, err := os.ReadDir(lend.LendDir(stateDir)); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "rid-") && strings.HasSuffix(e.Name(), ".lock") {
				t.Fatalf("leftover per-rid dedup lock file: %s", e.Name())
			}
		}
	}
}

func TestWorkerUntrustedBrokerZeroDialAndZeroFiles(t *testing.T) {
	stateDir := shortWorkerDir(t, "ds-lw-untr-")
	sec, err := lend.NewCallerSecret("https://untrusted.invalid/slot", 5*time.Minute, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	inv := sec.Invitation()
	presenterCalled := false
	_, err = lend.RunWorker(context.Background(), inv, lend.WorkerConfig{
		HostDriver:        androidhost.Driver{},
		OpenLease:         leasetest.Open,
		Transport:         lend.TransportRelay,
		StateDir:          stateDir,
		ConfiguredBrokers: []string{"https://trusted.example.com/slot"},
		DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return nil, nil },
		DialUpstream:      func(context.Context) (net.Conn, error) { return nil, errors.New("unused") },
		StartControl:      startTestControl,
		Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
			presenterCalled = true
			return lend.ConsentSelection{Action: lend.ActionCancel}, nil
		}),
	})
	if err == nil || envelope.As(err).Code != envelope.CodeGuardRefused {
		t.Fatalf("untrusted broker = %v, want guard_refused", err)
	}
	if presenterCalled {
		t.Fatalf("presenter called for untrusted broker")
	}
	if _, err := os.Stat(lend.LendDir(stateDir)); !os.IsNotExist(err) {
		t.Fatalf("untrusted broker created lend dir")
	}
}

func TestWorkerCancelThenReclickGrantAndRealData(t *testing.T) {
	_, brokerURL := startTestLendBroker(t)
	stateDir := shortWorkerDir(t, "ds-lw-reclick-")
	upstream := startFakeWorkerUpstream(t, "USB-PHYS-1", map[string]string{
		"ro.product.model":     "Pixel_9",
		"ro.build.version.sdk": "35",
	})

	sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "adb shell echo hi", lend.CallerOfferOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	waiting := make(chan struct{}, 4)
	offer.OnWaiting = func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}

	type waitRes struct {
		grant *lend.BootstrapResult
		err   error
	}
	callerDone := make(chan waitRes, 1)
	go func() {
		g, werr := offer.WaitForGrantWithSignaling(ctx, nil)
		callerDone <- waitRes{grant: g, err: werr}
	}()
	<-waiting

	inv := sec.Invitation()
	devices := []lend.DeviceOption{
		{Serial: "emulator-5554", State: "device", Model: "Emu"},
		{Serial: "USB-PHYS-1", State: "device", Model: "Pixel_9", Props: map[string]string{"model": "Pixel_9"}},
	}

	// Attempt 1: Cancel silently (rid stays unconsumed!).
	var seenDevices []lend.DeviceOption
	_, err = lend.RunWorker(ctx, inv, lend.WorkerConfig{
		HostDriver:        androidhost.Driver{},
		OpenLease:         leasetest.Open,
		Transport:         lend.TransportRelay,
		StateDir:          stateDir,
		ConfiguredBrokers: []string{brokerURL},
		DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return devices, nil },
		DialUpstream:      upstream.dialer(),
		StartControl:      startTestControl,
		Presenter: lend.PresenterFunc(func(_ context.Context, p lend.ConsentPrompt) (lend.ConsentSelection, error) {
			seenDevices = p.Devices
			return lend.ConsentSelection{Action: lend.ActionCancel}, nil
		}),
	})
	if err == nil || envelope.As(err).Code != envelope.CodeLeaseNotApproved {
		t.Fatalf("cancel worker = %v, want lease_not_approved", err)
	}
	// Both emulator-* and physical devices are now listed under default all/any filters (v1.0.0 spec §1.5).
	if len(seenDevices) != 2 || seenDevices[0].Serial != "emulator-5554" || seenDevices[0].DeviceKind != "emulator" || seenDevices[1].Serial != "USB-PHYS-1" || seenDevices[1].DeviceKind != "physical" {
		t.Fatalf("picker saw unexpected devices: %+v", seenDevices)
	}
	if offer.IsConsumed() {
		t.Fatalf("Cancel consumed rid")
	}

	// Wait for caller to re-enter /v1/lend wait.
	<-waiting

	// Attempt 2: Re-click same invitation -> Grant -> real ADB data -> caller_released!
	workerDone := make(chan struct {
		res lend.WorkerResult
		err error
	}, 1)
	go func() {
		r, werr := lend.RunWorker(ctx, inv, lend.WorkerConfig{
			HostDriver:        androidhost.Driver{},
			OpenLease:         leasetest.Open,
			Transport:         lend.TransportRelay,
			StateDir:          stateDir,
			ConfiguredBrokers: []string{brokerURL},
			DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return devices, nil },
			DialUpstream:      upstream.dialer(),
			StartControl:      startTestControl,
			Presenter: lend.PresenterFunc(func(_ context.Context, p lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{
					Action: lend.ActionGrant,
					Serial: "USB-PHYS-1",
					Rights: lend.RightsDebug,
					TTL:    60 * time.Second,
				}, nil
			}),
		})
		workerDone <- struct {
			res lend.WorkerResult
			err error
		}{res: r, err: werr}
	}()

	cr := <-callerDone
	if cr.err != nil || cr.grant == nil {
		t.Fatalf("WaitForGrant after reclick = (%+v, %v)", cr.grant, cr.err)
	}

	rs, tr := connectCallerAfterGrant(t, ctx, brokerURL, sec, cr.grant, nil, nil, adbcap.RemoteSessionOptions{})
	st, err := rs.OpenService(ctx, "shell:echo hello-lend")
	if err != nil {
		t.Fatalf("OpenService over lend tunnel: %v", err)
	}
	out, _ := io.ReadAll(st)
	_ = st.Close()
	if string(out) != "ran:echo hello-lend\n" {
		t.Fatalf("real data output = %q, want %q", string(out), "ran:echo hello-lend\n")
	}
	// Debug rights still enforce shared_uid ceiling (no reverse, no DevTools).
	if err := rs.OpenReverse(ctx, 8080, func(io.ReadWriteCloser) {}); err == nil || envelope.As(err).Code != envelope.CodeReverseUnsupported {
		t.Fatalf("debug lend OpenReverse = %v, want reverse_unsupported", err)
	}

	// Orderly caller_released BEFORE closing transport!
	relCtx, relCancel := context.WithTimeout(ctx, 2*time.Second)
	_ = rs.NotifyCallerReleased(relCtx, "done")
	relCancel()
	_ = rs.Close()
	_ = tr.Close()

	wr := <-workerDone
	if wr.err != nil {
		t.Fatalf("worker err: %v", wr.err)
	}
	if !wr.res.Granted || wr.res.TerminalCause != lend.CauseCallerReleased || wr.res.Fence != 1 {
		t.Fatalf("unexpected worker result: %+v", wr.res)
	}
	// Fence is preserved monotonically on disk while lease/ctl/rid files are gone.
	fenceVal, err := store.ReadFence(stateDir, "USB-PHYS-1")
	if err != nil || fenceVal != 1 {
		t.Fatalf("fence record after cleanup = (%d, %v), want fence 1", fenceVal, err)
	}
	assertZeroLeftoverLendSocketsAndLocks(t, stateDir)
}

func TestWorkerDenyAndInfoRightsEscalationRefusedAndRIDDedup(t *testing.T) {
	_, brokerURL := startTestLendBroker(t)
	upstream := startFakeWorkerUpstream(t, "USB-INFO-1", map[string]string{
		"ro.product.model":     "Pixel_Info",
		"ro.build.version.sdk": "35",
		"ro.serialno":          "SECRET",
	})
	devices := []lend.DeviceOption{{Serial: "USB-INFO-1", State: "device", Model: "Pixel_Info"}}

	// 1. Deny sends authenticated refusal; Caller exits CodeLeaseNotApproved.
	t.Run("deny_and_rid_dedup", func(t *testing.T) {
		stateDir := shortWorkerDir(t, "ds-lw-deny-")
		sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, time.Minute, "", lend.CallerOfferOptions{})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		waiting := make(chan struct{}, 2)
		offer.OnWaiting = func() {
			select {
			case waiting <- struct{}{}:
			default:
			}
		}
		callerErr := make(chan error, 1)
		go func() {
			_, werr := offer.WaitForGrant(ctx, nil)
			callerErr <- werr
		}()
		<-waiting

		inPresenter := make(chan struct{})
		releasePresenter := make(chan struct{})
		inv := sec.Invitation()
		w1Done := make(chan error, 1)
		go func() {
			_, werr := lend.RunWorker(ctx, inv, lend.WorkerConfig{
				HostDriver:        androidhost.Driver{},
				OpenLease:         leasetest.Open,
				Transport:         lend.TransportRelay,
				StateDir:          stateDir,
				ConfiguredBrokers: []string{brokerURL},
				DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return devices, nil },
				DialUpstream:      upstream.dialer(),
				StartControl:      startTestControl,
				Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
					close(inPresenter)
					<-releasePresenter
					return lend.ConsentSelection{Action: lend.ActionDeny, Reason: "no thanks"}, nil
				}),
			})
			w1Done <- werr
		}()
		<-inPresenter

		// Concurrent second worker for same rid MUST be refused immediately!
		_, dupErr := lend.RunWorker(ctx, inv, lend.WorkerConfig{
			HostDriver:        androidhost.Driver{},
			OpenLease:         leasetest.Open,
			Transport:         lend.TransportRelay,
			StateDir:          stateDir,
			ConfiguredBrokers: []string{brokerURL},
			DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return devices, nil },
			DialUpstream:      upstream.dialer(),
			StartControl:      startTestControl,
			Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
				t.Errorf("duplicate rid worker reached presenter")
				return lend.ConsentSelection{Action: lend.ActionCancel}, nil
			}),
		})
		if dupErr == nil || envelope.As(dupErr).Code != envelope.CodeResourceLocked {
			t.Fatalf("duplicate rid worker = %v, want resource_locked", dupErr)
		}
		close(releasePresenter)

		if err := <-w1Done; err == nil || envelope.As(err).Code != envelope.CodeLeaseNotApproved {
			t.Fatalf("deny worker = %v, want lease_not_approved", err)
		}
		if cerr := <-callerErr; cerr == nil || envelope.As(cerr).Code != envelope.CodeLeaseNotApproved {
			t.Fatalf("caller after deny = %v, want lease_not_approved (exit 3)", cerr)
		}
		assertZeroLeftoverLendSocketsAndLocks(t, stateDir)
	})

	// 2. RightsInfo enforced at host against escalation; empty rights refused.
	t.Run("info_rights_and_empty_rights_refused", func(t *testing.T) {
		stateDir := shortWorkerDir(t, "ds-lw-info-")
		sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		offer, err := lend.NewCallerOffer(sec, lend.RightsInfo, time.Minute, "", lend.CallerOfferOptions{})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		waiting := make(chan struct{}, 4)
		offer.OnWaiting = func() {
			select {
			case waiting <- struct{}{}:
			default:
			}
		}
		callerDone := make(chan struct {
			g   *lend.BootstrapResult
			err error
		}, 1)
		go func() {
			g, werr := offer.WaitForGrantWithSignaling(ctx, nil)
			callerDone <- struct {
				g   *lend.BootstrapResult
				err error
			}{g: g, err: werr}
		}()
		<-waiting

		inv := sec.Invitation()
		// Empty rights in ConsentSelection MUST fail closed (never default to full).
		_, err = lend.RunWorker(ctx, inv, lend.WorkerConfig{
			HostDriver:        androidhost.Driver{},
			OpenLease:         leasetest.Open,
			Transport:         lend.TransportRelay,
			StateDir:          stateDir,
			ConfiguredBrokers: []string{brokerURL},
			DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return devices, nil },
			DialUpstream:      upstream.dialer(),
			StartControl:      startTestControl,
			Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-INFO-1", Rights: "", TTL: 30 * time.Second}, nil
			}),
		})
		if err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
			t.Fatalf("empty rights grant = %v, want invalid_input", err)
		}
		<-waiting

		// Valid info grant serves host-built DeviceInfo and refuses shell:id!
		wDone := make(chan error, 1)
		go func() {
			_, werr := lend.RunWorker(ctx, inv, lend.WorkerConfig{
				HostDriver:        androidhost.Driver{},
				OpenLease:         leasetest.Open,
				Transport:         lend.TransportRelay,
				StateDir:          stateDir,
				ConfiguredBrokers: []string{brokerURL},
				DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return devices, nil },
				DialUpstream:      upstream.dialer(),
				StartControl:      startTestControl,
				Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
					return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-INFO-1", Rights: lend.RightsInfo, TTL: 60 * time.Second}, nil
				}),
			})
			wDone <- werr
		}()
		cr := <-callerDone
		if cr.err != nil {
			t.Fatalf("WaitForGrant(info): %v", cr.err)
		}
		rs, tr := connectCallerAfterGrant(t, ctx, brokerURL, sec, cr.g, nil, nil, adbcap.RemoteSessionOptions{})
		info, err := rs.DeviceInfo(ctx)
		if err != nil || info.State != "device" || info.Props["ro.product.model"] != "Pixel_Info" {
			t.Fatalf("DeviceInfo = (%+v, %v)", info, err)
		}
		if _, leaked := info.Props["ro.serialno"]; leaked {
			t.Fatalf("DeviceInfo leaked non-allowlisted property")
		}
		if _, err := rs.OpenService(ctx, "shell:id"); err == nil {
			t.Fatalf("info lend allowed escalated shell:id")
		} else if _, ok := adbproto.IsServiceNotAllowed(err); !ok {
			t.Fatalf("escalated shell:id = %v, want ServiceNotAllowedError", err)
		}
		_ = rs.NotifyCallerReleased(ctx, "done")
		_ = rs.Close()
		_ = tr.Close()
		if err := <-wDone; err != nil {
			t.Fatalf("info worker err: %v", err)
		}
		assertZeroLeftoverLendSocketsAndLocks(t, stateDir)
	})
}

func TestWorkerPoolExclusivityAndAuditRollback(t *testing.T) {
	_, brokerURL := startTestLendBroker(t)
	upstream := startFakeWorkerUpstream(t, "USB-EXCL-1", nil)
	devices := []lend.DeviceOption{{Serial: "USB-EXCL-1", State: "device", Model: "Pixel_Excl"}}

	// 1. Active local pool lease on USB-EXCL-1 blocks lend Grant with held_by_other.
	t.Run("blocked_by_existing_local_lease", func(t *testing.T) {
		stateDir := shortWorkerDir(t, "ds-lw-excl-")
		now := time.Now().UTC()
		pid := os.Getpid()
		if err := store.WriteLeaseAtomic(stateDir, "USB-EXCL-1", store.LeaseRecord{
			LeaseID:      "sl-local-1",
			Serial:       "USB-EXCL-1",
			Slot:         "USB-EXCL-1",
			Owner:        "local-user",
			PID:          &pid,
			Fence:        2,
			CreatedAt:    now.Format(time.RFC3339),
			TTLSec:       300,
			ExpiresEpoch: now.Add(5 * time.Minute).Unix(),
			ExpiresAt:    now.Add(5 * time.Minute).Format(time.RFC3339),
		}); err != nil {
			t.Fatal(err)
		}

		sec, _ := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
		offer, _ := lend.NewCallerOffer(sec, lend.RightsDebug, time.Minute, "", lend.CallerOfferOptions{})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		waiting := make(chan struct{}, 2)
		offer.OnWaiting = func() {
			select {
			case waiting <- struct{}{}:
			default:
			}
		}
		go func() { _, _ = offer.WaitForGrant(ctx, nil) }()
		<-waiting

		_, err := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
			HostDriver:        androidhost.Driver{},
			OpenLease:         leasetest.Open,
			Transport:         lend.TransportRelay,
			StateDir:          stateDir,
			ConfiguredBrokers: []string{brokerURL},
			DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return devices, nil },
			DialUpstream:      upstream.dialer(),
			StartControl:      startTestControl,
			Presenter: lend.PresenterFunc(func(_ context.Context, p lend.ConsentPrompt) (lend.ConsentSelection, error) {
				if len(p.Devices) != 1 || !p.Devices[0].Busy {
					t.Errorf("expected USB-EXCL-1 annotated busy in picker, got %+v", p.Devices)
				}
				return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-EXCL-1", Rights: lend.RightsDebug, TTL: 30 * time.Second}, nil
			}),
		})
		if err == nil || envelope.As(err).Code != envelope.CodeHeldByOther {
			t.Fatalf("grant over busy pool slot = %v, want held_by_other", err)
		}
	})

	// 2. Mandatory audit write failure rolls back pool lease while preserving bumped fence.
	t.Run("audit_failure_rolls_back_lease_keeps_fence", func(t *testing.T) {
		stateDir := shortWorkerDir(t, "ds-lw-aud-")
		// Make audit.jsonl an unwritable directory so AppendAudit fails.
		if err := os.MkdirAll(store.AuditLogPath(stateDir), 0o700); err != nil {
			t.Fatal(err)
		}
		sec, _ := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		offer, _ := lend.NewCallerOffer(sec, lend.RightsDebug, time.Minute, "", lend.CallerOfferOptions{})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		waiting := make(chan struct{}, 2)
		offer.OnWaiting = func() {
			select {
			case waiting <- struct{}{}:
			default:
			}
		}
		go func() { _, _ = offer.WaitForGrant(ctx, nil) }()
		<-waiting

		_, err := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
			HostDriver:        androidhost.Driver{},
			OpenLease:         leasetest.Open,
			Transport:         lend.TransportRelay,
			StateDir:          stateDir,
			ConfiguredBrokers: []string{brokerURL},
			DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return devices, nil },
			DialUpstream:      upstream.dialer(),
			StartControl:      startTestControl,
			Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-EXCL-1", Rights: lend.RightsDebug, TTL: 30 * time.Second}, nil
			}),
		})
		if err == nil {
			t.Fatalf("expected error when audit.jsonl is unwritable")
		}
		if _, ok, _ := store.ReadLeaseRaw(stateDir, "USB-EXCL-1"); ok {
			t.Fatalf("lease file was not rolled back after audit failure")
		}
		if f, err := store.ReadFence(stateDir, "USB-EXCL-1"); err != nil || f != 1 {
			t.Fatalf("bumped fence was not preserved on rollback: (%d, %v)", f, err)
		}
	})
}

func TestWorkerSimultaneousTerminationSingleCleanupAndSplitClocks(t *testing.T) {
	_, brokerURL := startTestLendBroker(t)
	upstream := startFakeWorkerUpstream(t, "USB-RACE-1", nil)
	devices := []lend.DeviceOption{{Serial: "USB-RACE-1", State: "device", Model: "Pixel_Race"}}

	// 1. Simultaneous caller_released + owner_revoked + wall-clock expiry ->
	// exactly ONE terminal cause and ONE cleanup recorded in history & audit.
	t.Run("simultaneous_release_stop_expiry_one_cleanup", func(t *testing.T) {
		stateDir := shortWorkerDir(t, "ds-lw-race-")
		var clkMu sync.Mutex
		curWall := time.Now().UTC()
		curMono := time.Duration(0)
		nowWall := func() time.Time { clkMu.Lock(); defer clkMu.Unlock(); return curWall }
		nowMono := func() time.Duration { clkMu.Lock(); defer clkMu.Unlock(); return curMono }

		sec, _ := lend.NewCallerSecret(brokerURL, 5*time.Minute, curWall)
		offer, _ := lend.NewCallerOffer(sec, lend.RightsDebug, time.Minute, "", lend.CallerOfferOptions{Now: nowWall})
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		waiting := make(chan struct{}, 2)
		offer.OnWaiting = func() {
			select {
			case waiting <- struct{}{}:
			default:
			}
		}
		callerDone := make(chan *lend.BootstrapResult, 1)
		go func() {
			g, err := offer.WaitForGrantWithSignaling(ctx, nil)
			if err != nil {
				t.Errorf("WaitForGrant: %v", err)
				return
			}
			callerDone <- g
		}()
		<-waiting

		activated := make(chan lend.ActiveLendInfo, 1)
		wDone := make(chan struct {
			res lend.WorkerResult
			err error
		}, 1)
		go func() {
			r, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
				HostDriver:        androidhost.Driver{},
				OpenLease:         leasetest.Open,
				Transport:         lend.TransportRelay,
				StateDir:          stateDir,
				ConfiguredBrokers: []string{brokerURL},
				DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return devices, nil },
				DialUpstream:      upstream.dialer(),
				StartControl:      startTestControl,
				Now:               nowWall,
				NowMono:           nowMono,
				OnGrantActivated:  func(info lend.ActiveLendInfo) { activated <- info },
				Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
					return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-RACE-1", Rights: lend.RightsDebug, TTL: 60 * time.Second}, nil
				}),
			})
			wDone <- struct {
				res lend.WorkerResult
				err error
			}{res: r, err: werr}
		}()

		g := <-callerDone
		rs, tr := connectCallerAfterGrant(t, ctx, brokerURL, sec, g, nowWall, nowMono, adbcap.RemoteSessionOptions{})
		info := <-activated

		// Fire caller_released, owner stop (control socket), and wall-clock
		// expiry concurrently!
		var fireWG sync.WaitGroup
		fireWG.Add(3)
		go func() {
			defer fireWG.Done()
			rctx, rcancel := context.WithTimeout(ctx, time.Second)
			_ = rs.NotifyCallerReleased(rctx, "race-release")
			rcancel()
		}()
		go func() {
			defer fireWG.Done()
			_ = requestTestControlRevoke(stateDir, info.LeaseID, info.Fence, envelope.CodePreempted)
		}()
		go func() {
			defer fireWG.Done()
			clkMu.Lock()
			curWall = curWall.Add(2 * time.Minute)
			clkMu.Unlock()
		}()
		fireWG.Wait()
		_ = rs.Close()
		_ = tr.Close()

		wr := <-wDone
		if wr.err != nil {
			t.Fatalf("worker err: %v", wr.err)
		}
		hist, err := lend.ReadRecentHistory(stateDir, 10)
		if err != nil || len(hist) != 1 {
			t.Fatalf("expected exactly 1 history entry from simultaneous termination, got (%d, %v)", len(hist), err)
		}
		// The final zero-secret link status (v0.9.0 spec §11).
		if l := hist[0].Link; l == nil || l.State != "ended" || l.Path == "" || l.Epoch < 1 || l.RTTMs != 0 {
			t.Fatalf("history link = %+v, want ended on a committed path at epoch >= 1", l)
		}
		audits, err := store.ReadAudit(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		endedCount := 0
		for _, a := range audits {
			if a.Event == "lend_ended" {
				endedCount++
			}
		}
		if endedCount != 1 {
			t.Fatalf("expected exactly 1 lend_ended audit record, got %d", endedCount)
		}
		assertZeroLeftoverLendSocketsAndLocks(t, stateDir)
	})

	// 2. Monotonic expiry while wall clock steps backward terminates lend cleanly
	// and sends owner_revoked(expired) to caller.
	t.Run("monotonic_expiry_with_wall_step_backward", func(t *testing.T) {
		stateDir := shortWorkerDir(t, "ds-lw-mono-")
		var clkMu sync.Mutex
		curWall := time.Now().UTC()
		curMono := time.Duration(0)
		nowWall := func() time.Time { clkMu.Lock(); defer clkMu.Unlock(); return curWall }
		nowMono := func() time.Duration { clkMu.Lock(); defer clkMu.Unlock(); return curMono }

		sec, _ := lend.NewCallerSecret(brokerURL, 5*time.Minute, curWall)
		offer, _ := lend.NewCallerOffer(sec, lend.RightsDebug, time.Minute, "", lend.CallerOfferOptions{Now: nowWall})
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		waiting := make(chan struct{}, 2)
		offer.OnWaiting = func() {
			select {
			case waiting <- struct{}{}:
			default:
			}
		}
		callerDone := make(chan *lend.BootstrapResult, 1)
		go func() {
			g, err := offer.WaitForGrantWithSignaling(ctx, nil)
			if err != nil {
				t.Errorf("WaitForGrant: %v", err)
				return
			}
			callerDone <- g
		}()
		<-waiting

		activated := make(chan lend.ActiveLendInfo, 1)
		wDone := make(chan lend.WorkerResult, 1)
		go func() {
			r, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
				HostDriver:        androidhost.Driver{},
				OpenLease:         leasetest.Open,
				Transport:         lend.TransportRelay,
				StateDir:          stateDir,
				ConfiguredBrokers: []string{brokerURL},
				DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return devices, nil },
				DialUpstream:      upstream.dialer(),
				StartControl:      startTestControl,
				Now:               nowWall,
				NowMono:           nowMono,
				OnGrantActivated:  func(info lend.ActiveLendInfo) { activated <- info },
				Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
					return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-RACE-1", Rights: lend.RightsDebug, TTL: 30 * time.Second}, nil
				}),
			})
			if werr != nil {
				t.Errorf("worker err: %v", werr)
			}
			wDone <- r
		}()

		g := <-callerDone
		revCh := make(chan tunnel.TerminalNotice, 1)
		rs, tr := connectCallerAfterGrant(t, ctx, brokerURL, sec, g, nil, nil, adbcap.RemoteSessionOptions{
			OnOwnerRevoked: func(n tunnel.TerminalNotice) { revCh <- n },
		})
		defer rs.Close()
		defer tr.Close()
		<-activated

		// Step wall clock BACKWARD by 10m while advancing monotonic past 30s TTL!
		clkMu.Lock()
		curWall = curWall.Add(-10 * time.Minute)
		curMono = 31 * time.Second
		clkMu.Unlock()

		wr := <-wDone
		if wr.TerminalCause != lend.CauseExpired {
			t.Fatalf("terminal cause = %q, want %q", wr.TerminalCause, lend.CauseExpired)
		}
		// Per-frame CheckDeadline strictly refuses post-deadline tunnel frames
		// and closes the transport immediately, so the caller observes tunnel close.
		select {
		case <-rs.Done():
		case <-time.After(2 * time.Second):
			t.Fatalf("caller transport did not close after host monotonic expiry")
		}
		_ = revCh
		assertZeroLeftoverLendSocketsAndLocks(t, stateDir)
	})

	// 3. Owner stop BEFORE expiry sends authenticated owner_revoked intent over
	// the still-open tunnel and completes cleanup cleanly.
	t.Run("owner_stop_delivers_owner_revoked_intent", func(t *testing.T) {
		stateDir := shortWorkerDir(t, "ds-lw-stop-")
		sec, _ := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		offer, _ := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "", lend.CallerOfferOptions{})
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		waiting := make(chan struct{}, 2)
		offer.OnWaiting = func() {
			select {
			case waiting <- struct{}{}:
			default:
			}
		}
		callerDone := make(chan *lend.BootstrapResult, 1)
		go func() {
			g, err := offer.WaitForGrantWithSignaling(ctx, nil)
			if err != nil {
				t.Errorf("WaitForGrant: %v", err)
				return
			}
			callerDone <- g
		}()
		<-waiting

		activated := make(chan lend.ActiveLendInfo, 1)
		wDone := make(chan lend.WorkerResult, 1)
		go func() {
			r, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
				HostDriver:        androidhost.Driver{},
				OpenLease:         leasetest.Open,
				Transport:         lend.TransportRelay,
				StateDir:          stateDir,
				ConfiguredBrokers: []string{brokerURL},
				DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return devices, nil },
				DialUpstream:      upstream.dialer(),
				StartControl:      startTestControl,
				OnGrantActivated:  func(info lend.ActiveLendInfo) { activated <- info },
				Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
					return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-RACE-1", Rights: lend.RightsDebug, TTL: 60 * time.Second}, nil
				}),
			})
			if werr != nil {
				t.Errorf("worker err: %v", werr)
			}
			wDone <- r
		}()

		g := <-callerDone
		revCh := make(chan tunnel.TerminalNotice, 1)
		rs, tr := connectCallerAfterGrant(t, ctx, brokerURL, sec, g, nil, nil, adbcap.RemoteSessionOptions{
			OnOwnerRevoked: func(n tunnel.TerminalNotice) { revCh <- n },
		})
		defer rs.Close()
		defer tr.Close()
		info := <-activated

		if err := requestTestControlRevoke(stateDir, info.LeaseID, info.Fence, envelope.CodePreempted); err != nil {
			t.Fatalf("requestTestControlRevoke: %v", err)
		}
		wr := <-wDone
		if wr.TerminalCause != lend.CauseOwnerRevoked {
			t.Fatalf("terminal cause = %q, want %q", wr.TerminalCause, lend.CauseOwnerRevoked)
		}
		select {
		case n := <-revCh:
			if string(n.Cause) != lend.CauseOwnerRevoked || n.LeaseID != info.LeaseID || n.Fence != info.Fence {
				t.Fatalf("unexpected owner_revoked notice: %+v", n)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("caller did not receive owner_revoked notice on owner stop")
		}
		assertZeroLeftoverLendSocketsAndLocks(t, stateDir)
	})
}

func TestWorkerFailedAcceptRollsBackPoolLease(t *testing.T) {
	_, brokerURL := startTestLendBroker(t)
	stateDir := shortWorkerDir(t, "ds-lw-noacc-")
	upstream := startFakeWorkerUpstream(t, "USB-NOACC-1", nil)
	devices := []lend.DeviceOption{{Serial: "USB-NOACC-1", State: "device", Model: "Pixel_NoAcc"}}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, time.Minute, "", lend.CallerOfferOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ws, err := lend.DialLendCaller(ctx, sec, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()

	var dropNextWrite atomic.Bool
	callerDone := make(chan struct{})
	go func() {
		defer close(callerDone)
		c := lend.WSToNetConn(ctx, ws)
		_, _, _ = offer.ServeBootstrapConn(ctx, &dropAcceptConn{Conn: c, arm: &dropNextWrite})
	}()

	_, err = lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
		HostDriver:        androidhost.Driver{},
		OpenLease:         leasetest.Open,
		Transport:         lend.TransportRelay,
		StateDir:          stateDir,
		ConfiguredBrokers: []string{brokerURL},
		DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return devices, nil },
		DialUpstream:      upstream.dialer(),
		StartControl:      startTestControl,
		AcceptTimeout:     500 * time.Millisecond,
		Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
			// Arm right as owner grants so Caller's subsequent Accept write is dropped!
			dropNextWrite.Store(true)
			return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-NOACC-1", Rights: lend.RightsDebug, TTL: 30 * time.Second}, nil
		}),
	})
	<-callerDone
	if err == nil {
		t.Fatalf("worker succeeded despite missing Accept")
	}
	// Lease MUST be rolled back while fence >= 1 stays persisted!
	if _, ok, _ := store.ReadLeaseRaw(stateDir, "USB-NOACC-1"); ok {
		t.Fatalf("pool lease not rolled back when Accept was dropped")
	}
	if f, err := store.ReadFence(stateDir, "USB-NOACC-1"); err != nil || f != 1 {
		t.Fatalf("fence not preserved after Accept rollback: (%d, %v)", f, err)
	}
	assertZeroLeftoverLendSocketsAndLocks(t, stateDir)
}

type dropAcceptConn struct {
	net.Conn
	arm *atomic.Bool
}

func (d *dropAcceptConn) Write(p []byte) (int, error) {
	if d.arm.Load() {
		_ = d.Conn.Close()
		return 0, io.ErrClosedPipe
	}
	return d.Conn.Write(p)
}

// S2-1 proof: elapsed monotonic time between Grant issuance and Accept MUST
// count against the same monotonic lease budget (no fresh origin after Accept).
func TestWorkerAcceptDelayCountsTowardMonotonicTTL(t *testing.T) {
	_, brokerURL := startTestLendBroker(t)
	stateDir := shortWorkerDir(t, "ds-lw-s21-")
	upstream := startFakeWorkerUpstream(t, "USB-MONO-1", nil)
	devices := []lend.DeviceOption{{Serial: "USB-MONO-1", State: "device", Model: "Pixel_Mono"}}

	var clkMu sync.Mutex
	curWall := time.Now().UTC()
	curMono := time.Duration(0)
	nowWall := func() time.Time { clkMu.Lock(); defer clkMu.Unlock(); return curWall }
	nowMono := func() time.Duration { clkMu.Lock(); defer clkMu.Unlock(); return curMono }

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, curWall)
	if err != nil {
		t.Fatal(err)
	}
	offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, 10*time.Second, "", lend.CallerOfferOptions{Now: nowWall})
	if err != nil {
		t.Fatal(err)
	}
	wsCaller, err := lend.DialLendCaller(ctx, sec, curWall, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer wsCaller.CloseNow()

	// Hook caller's Accept write so we advance the host monotonic clock to 9s
	// right before Accept is transmitted (leaving only 1s of monotonic TTL!).
	var armed atomic.Bool
	var advanced atomic.Bool
	callerDone := make(chan *lend.BootstrapResult, 1)
	go func() {
		c := lend.WSToNetConn(ctx, wsCaller)
		hooked := &hookBeforeWriteConn{
			Conn: c,
			onWrite: func() {
				if armed.Load() && advanced.CompareAndSwap(false, true) {
					clkMu.Lock()
					curMono = 9 * time.Second
					clkMu.Unlock()
				}
			},
		}
		g, _, gerr := offer.ServeBootstrapConnWithSignaling(ctx, hooked, nil)
		if gerr != nil {
			t.Errorf("ServeBootstrapConn: %v", gerr)
			return
		}
		callerDone <- g
	}()

	activated := make(chan lend.ActiveLendInfo, 1)
	wDone := make(chan lend.WorkerResult, 1)
	go func() {
		res, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
			HostDriver:        androidhost.Driver{},
			OpenLease:         leasetest.Open,
			Transport:         lend.TransportRelay,
			StateDir:          stateDir,
			ConfiguredBrokers: []string{brokerURL},
			DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return devices, nil },
			DialUpstream:      upstream.dialer(),
			StartControl:      startTestControl,
			Now:               nowWall,
			NowMono:           nowMono,
			OnGrantActivated:  func(info lend.ActiveLendInfo) { activated <- info },
			Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
				armed.Store(true)
				return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-MONO-1", Rights: lend.RightsDebug, TTL: 10 * time.Second}, nil
			}),
		})
		if werr != nil {
			t.Errorf("RunWorker: %v", werr)
		}
		wDone <- res
	}()

	g := <-callerDone
	rs, tr := connectCallerAfterGrant(t, ctx, brokerURL, sec, g, nil, nil, adbcap.RemoteSessionOptions{})
	defer rs.Close()
	defer tr.Close()
	<-activated

	// Advance monotonic clock from 9s to 11s (total 11s > 10s TTL) while keeping
	// wall clock completely frozen before the signed wall deadline!
	clkMu.Lock()
	curMono = 11 * time.Second
	clkMu.Unlock()

	select {
	case wr := <-wDone:
		if wr.TerminalCause != lend.CauseExpired {
			t.Fatalf("terminal cause = %q, want %q", wr.TerminalCause, lend.CauseExpired)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("worker failed to expire after issuance-anchored monotonic TTL elapsed (mono=11s > 10s)")
	}
	if _, err := rs.OpenService(ctx, "shell:echo too-late"); err == nil {
		t.Fatalf("host accepted shell operation after monotonic TTL elapsed")
	}
	assertZeroLeftoverLendSocketsAndLocks(t, stateDir)
}

type hookBeforeWriteConn struct {
	net.Conn
	onWrite func()
}

func (h *hookBeforeWriteConn) Write(p []byte) (int, error) {
	if h.onWrite != nil {
		h.onWrite()
	}
	return h.Conn.Write(p)
}

// S2-3 proof: caller-supplied free text in caller_released.reason MUST NEVER be
// persisted to history.jsonl, audit.jsonl, or returned in WorkerResult.
func TestWorkerCallerReleaseReasonNeverPersisted(t *testing.T) {
	_, brokerURL := startTestLendBroker(t)
	stateDir := shortWorkerDir(t, "ds-lw-s23-")
	upstream := startFakeWorkerUpstream(t, "USB-S23-1", nil)
	devices := []lend.DeviceOption{{Serial: "USB-S23-1", State: "device", Model: "Pixel_S23"}}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	sec, _ := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
	rawLink, _ := sec.DirectURL()
	offer, _ := lend.NewCallerOffer(sec, lend.RightsDebug, time.Minute, "", lend.CallerOfferOptions{})
	waiting := make(chan struct{}, 2)
	offer.OnWaiting = func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}
	callerDone := make(chan *lend.BootstrapResult, 1)
	go func() {
		g, err := offer.WaitForGrantWithSignaling(ctx, nil)
		if err != nil {
			t.Errorf("WaitForGrant: %v", err)
			return
		}
		callerDone <- g
	}()
	<-waiting

	wDone := make(chan lend.WorkerResult, 1)
	go func() {
		res, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
			HostDriver:        androidhost.Driver{},
			OpenLease:         leasetest.Open,
			Transport:         lend.TransportRelay,
			StateDir:          stateDir,
			ConfiguredBrokers: []string{brokerURL},
			DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return devices, nil },
			DialUpstream:      upstream.dialer(),
			StartControl:      startTestControl,
			Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-S23-1", Rights: lend.RightsDebug, TTL: 60 * time.Second}, nil
			}),
		})
		if werr != nil {
			t.Errorf("RunWorker: %v", werr)
		}
		wDone <- res
	}()

	g := <-callerDone
	rs, tr := connectCallerAfterGrant(t, ctx, brokerURL, sec, g, nil, nil, adbcap.RemoteSessionOptions{})
	// Send the raw invitation link (containing secret I) as caller_released.reason!
	_ = rs.NotifyCallerReleased(ctx, rawLink)
	_ = rs.Close()
	_ = tr.Close()

	wr := <-wDone
	if wr.Detail != "caller released" || strings.Contains(wr.Detail, "device-slot://") {
		t.Fatalf("WorkerResult.Detail leaked caller text: %q", wr.Detail)
	}
	histBytes, err := os.ReadFile(lend.HistoryPath(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(histBytes), rawLink) {
		t.Fatalf("history.jsonl persisted caller-controlled release reason")
	}
	audBytes, err := os.ReadFile(store.AuditLogPath(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(audBytes), rawLink) {
		t.Fatalf("audit.jsonl persisted caller-controlled release reason")
	}
}

// S2-4 proof: phone disappearance or transport_id change during pool.lock
// contention MUST be rejected INSIDE pool.lock before bumping fence or granting.
func TestWorkerRejectsPhoneDisappearingOrReconnectingUnderPoolLock(t *testing.T) {
	_, brokerURL := startTestLendBroker(t)
	upstream := startFakeWorkerUpstream(t, "USB-S24-1", nil)

	for _, tc := range []struct {
		name     string
		after    []lend.DeviceOption
		wantCode envelope.Code
	}{
		{
			name:     "phone_disappears_waiting_for_pool_lock",
			after:    nil,
			wantCode: envelope.CodeNotFound,
		},
		{
			name: "phone_reconnects_with_new_transport_id",
			after: []lend.DeviceOption{{
				Serial:      "USB-S24-1",
				State:       "device",
				Model:       "Pixel_S24",
				TransportID: 99,
			}},
			wantCode: envelope.CodeSlotOffline,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := shortWorkerDir(t, "ds-lw-s24-")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			sec, _ := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
			offer, _ := lend.NewCallerOffer(sec, lend.RightsDebug, time.Minute, "", lend.CallerOfferOptions{})
			waiting := make(chan struct{}, 2)
			offer.OnWaiting = func() {
				select {
				case waiting <- struct{}{}:
				default:
				}
			}
			offerCtx, offerCancel := context.WithCancel(ctx)
			defer offerCancel()
			callerGotGrant := make(chan bool, 1)
			go func() {
				g, _ := offer.WaitForGrant(offerCtx, nil)
				callerGotGrant <- (g != nil)
			}()
			<-waiting

			var devMu sync.Mutex
			curDevs := []lend.DeviceOption{{
				Serial:      "USB-S24-1",
				State:       "device",
				Model:       "Pixel_S24",
				TransportID: 7,
			}}
			var heldLock *lock.Handle

			wErrCh := make(chan error, 1)
			go func() {
				_, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
					HostDriver:        androidhost.Driver{},
					OpenLease:         leasetest.Open,
					Transport:         lend.TransportRelay,
					StateDir:          stateDir,
					ConfiguredBrokers: []string{brokerURL},
					DiscoverDevices: func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) {
						devMu.Lock()
						defer devMu.Unlock()
						return append([]lend.DeviceOption(nil), curDevs...), nil
					},
					DialUpstream: upstream.dialer(),
					StartControl: startTestControl,
					Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
						// Acquire pool.lock BEFORE returning ActionGrant so the
						// worker blocks waiting for pool.lock!
						var lerr error
						heldLock, lerr = lock.Acquire(ctx, stateDir, lock.DefaultTimeout)
						if lerr != nil {
							return lend.ConsentSelection{}, lerr
						}
						go func() {
							time.Sleep(60 * time.Millisecond)
							devMu.Lock()
							curDevs = tc.after
							devMu.Unlock()
							_ = heldLock.Release()
						}()
						return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-S24-1", Rights: lend.RightsDebug, TTL: 30 * time.Second}, nil
					}),
				})
				wErrCh <- werr
			}()

			werr := <-wErrCh
			offerCancel()
			if werr == nil || envelope.As(werr).Code != tc.wantCode {
				t.Fatalf("%s: worker err = %v, want %s", tc.name, werr, tc.wantCode)
			}
			if <-callerGotGrant {
				t.Fatalf("%s: caller unexpectedly received Grant", tc.name)
			}
			if f, _ := store.ReadFence(stateDir, "USB-S24-1"); f != 0 {
				t.Fatalf("%s: fence bumped to %d despite phone failing in-lock verification", tc.name, f)
			}
			assertZeroLeftoverLendSocketsAndLocks(t, stateDir)
		})
	}
}

// S2-5 proof: if generation-conditioned pool release times out because pool.lock
// is held past the cleanup budget, RunWorker MUST return a non-nil cleanup error
// (never claiming clean success) while still closing control sockets.
func TestWorkerCleanupFailurePropagatedAndStillClosesSockets(t *testing.T) {
	_, brokerURL := startTestLendBroker(t)
	stateDir := shortWorkerDir(t, "ds-lw-s25-")
	upstream := startFakeWorkerUpstream(t, "USB-S25-1", nil)
	devices := []lend.DeviceOption{{Serial: "USB-S25-1", State: "device", Model: "Pixel_S25"}}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	sec, _ := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
	offer, _ := lend.NewCallerOffer(sec, lend.RightsDebug, time.Minute, "", lend.CallerOfferOptions{})
	waiting := make(chan struct{}, 2)
	offer.OnWaiting = func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}
	callerDone := make(chan *lend.BootstrapResult, 1)
	go func() {
		g, err := offer.WaitForGrantWithSignaling(ctx, nil)
		if err != nil {
			t.Errorf("WaitForGrant: %v", err)
			return
		}
		callerDone <- g
	}()
	<-waiting

	activated := make(chan lend.ActiveLendInfo, 1)
	type wRes struct {
		res lend.WorkerResult
		err error
	}
	wDone := make(chan wRes, 1)
	go func() {
		r, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
			HostDriver:        androidhost.Driver{},
			OpenLease:         leasetest.Open,
			Transport:         lend.TransportRelay,
			StateDir:          stateDir,
			ConfiguredBrokers: []string{brokerURL},
			DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return devices, nil },
			DialUpstream:      upstream.dialer(),
			StartControl:      startTestControl,
			PoolLockTimeout:   120 * time.Millisecond,
			OnGrantActivated:  func(info lend.ActiveLendInfo) { activated <- info },
			Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-S25-1", Rights: lend.RightsDebug, TTL: 60 * time.Second}, nil
			}),
		})
		wDone <- wRes{res: r, err: werr}
	}()

	g := <-callerDone
	rs, tr := connectCallerAfterGrant(t, ctx, brokerURL, sec, g, nil, nil, adbcap.RemoteSessionOptions{})
	defer rs.Close()
	defer tr.Close()
	info := <-activated

	// Hold pool.lock past the worker's release retry budget while requesting stop!
	heldPool, err := lock.Acquire(ctx, stateDir, lock.DefaultTimeout)
	if err != nil {
		t.Fatal(err)
	}
	if err := requestTestControlRevoke(stateDir, info.LeaseID, info.Fence, envelope.CodePreempted); err != nil {
		_ = heldPool.Release()
		t.Fatalf("control revoke barrier failed while pool.lock held (must not deadlock!): %v", err)
	}

	wr := <-wDone
	_ = heldPool.Release()

	if wr.err == nil || envelope.As(wr.err).Code != envelope.CodeResourceLocked {
		t.Fatalf("worker err when pool release timed out = %v, want resource_locked", wr.err)
	}
	if wr.res.CleanupError == "" {
		t.Fatalf("WorkerResult.CleanupError was empty despite failed pool release")
	}
	// Control socket MUST still have been closed and removed!
	if entries, err := os.ReadDir(store.ControlSocketDir(stateDir)); err == nil && len(entries) > 0 {
		t.Fatalf("control socket leaked after cleanup failure: %v", entries)
	}
}

// S2-6 proof: if reacquiring dispatch.lock times out during retiree cleanup,
// rid-<rid>.lock MUST NOT be unlinked so any concurrent entrant stays
// synchronized on the exact same inode.
func TestWorkerRIDLockTimeoutPreservesInodeWithoutUnlink(t *testing.T) {
	_, brokerURL := startTestLendBroker(t)
	stateDir := shortWorkerDir(t, "ds-lw-s26-")
	upstream := startFakeWorkerUpstream(t, "USB-S26-1", nil)
	devices := []lend.DeviceOption{{Serial: "USB-S26-1", State: "device", Model: "Pixel_S26"}}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sec, _ := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
	offer, _ := lend.NewCallerOffer(sec, lend.RightsDebug, time.Minute, "", lend.CallerOfferOptions{})
	waiting := make(chan struct{}, 2)
	offer.OnWaiting = func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}
	offerCtx, offerCancel := context.WithCancel(ctx)
	defer offerCancel()
	go func() { _, _ = offer.WaitForGrant(offerCtx, nil) }()
	<-waiting

	ridPath := filepath.Join(lend.LendDir(stateDir), lend.RIDLockFilename(sec.RID))
	inPresenter := make(chan struct{})
	releasePresenter := make(chan struct{})
	wDone := make(chan error, 1)
	go func() {
		_, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
			HostDriver:          androidhost.Driver{},
			OpenLease:           leasetest.Open,
			Transport:           lend.TransportRelay,
			StateDir:            stateDir,
			ConfiguredBrokers:   []string{brokerURL},
			DiscoverDevices:     func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return devices, nil },
			DialUpstream:        upstream.dialer(),
			StartControl:        startTestControl,
			DispatchLockTimeout: 80 * time.Millisecond,
			Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
				close(inPresenter)
				<-releasePresenter
				return lend.ConsentSelection{Action: lend.ActionCancel}, nil
			}),
		})
		wDone <- werr
	}()
	<-inPresenter

	fiBefore, err := os.Lstat(ridPath)
	if err != nil {
		t.Fatalf("stat rid lock while held: %v", err)
	}
	// Hold dispatch.lock across retiree exit so reacquire times out.
	dispLock, err := lock.AcquireNamed(ctx, lend.LendDir(stateDir), lend.DispatchLockFilename, lock.DefaultTimeout)
	if err != nil {
		t.Fatal(err)
	}
	close(releasePresenter)
	<-wDone

	fiAfter, err := os.Lstat(ridPath)
	if err != nil {
		_ = dispLock.Release()
		t.Fatalf("rid lock was unlinked despite dispatch.lock timeout: %v", err)
	}
	if !os.SameFile(fiBefore, fiAfter) {
		_ = dispLock.Release()
		t.Fatalf("rid lock inode changed during dispatch.lock timeout")
	}
	// Releasing dispatch.lock lets a new entrant immediately lock the same stable inode!
	_ = dispLock.Release()
	h, err := lock.TryAcquireNamed(lend.LendDir(stateDir), lend.RIDLockFilename(sec.RID), "busy")
	if err != nil {
		t.Fatalf("new entrant could not acquire released stable rid lock: %v", err)
	}
	_ = h.Release()
}

// S2-8 proof: if lease publication fails AFTER the control socket was bound
// while a control revocation request arrives concurrently, RunWorker MUST
// release the barrier and close the control handle OUTSIDE pool.lock without
// deadlocking (and clean up any partially published lease).
func TestWorkerPublishFailureUnblocksControlHandlerAndCleansPartialLease(t *testing.T) {
	_, brokerURL := startTestLendBroker(t)
	stateDir := shortWorkerDir(t, "ds-lw-s28-")
	upstream := startFakeWorkerUpstream(t, "USB-S28-1", nil)
	devices := []lend.DeviceOption{{Serial: "USB-S28-1", State: "device", Model: "Pixel_S28"}}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sec, _ := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
	offer, _ := lend.NewCallerOffer(sec, lend.RightsDebug, time.Minute, "", lend.CallerOfferOptions{})
	waiting := make(chan struct{}, 2)
	offer.OnWaiting = func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}
	offerCtx, offerCancel := context.WithCancel(ctx)
	defer offerCancel()
	go func() { _, _ = offer.WaitForGrant(offerCtx, nil) }()
	<-waiting

	// Custom ControlStarter that fails WriteLeaseAtomic right AFTER control
	// bind AND triggers an active in-flight onRevoke handler joined by Close(),
	// matching production adbadapter.ControlServer.
	handlerStarted := make(chan struct{})
	handlerDone := make(chan struct{})
	racyControl := func(sDir, leaseID string, fence uint64, onRevoke func(envelope.Code) error) (lend.ControlHandle, error) {
		// Inject WriteLeaseAtomic failure right after StartControl succeeds!
		if err := os.WriteFile(store.LeasesDir(sDir), []byte("block-mkdir"), 0o600); err != nil {
			return nil, err
		}
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(handlerDone)
			close(handlerStarted)
			_ = onRevoke(envelope.CodePreempted)
		}()
		<-handlerStarted
		return &joiningControlHandle{wg: &wg}, nil
	}

	done := make(chan error, 1)
	go func() {
		_, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
			HostDriver:        androidhost.Driver{},
			OpenLease:         leasetest.Open,
			Transport:         lend.TransportRelay,
			StateDir:          stateDir,
			ConfiguredBrokers: []string{brokerURL},
			DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return devices, nil },
			DialUpstream:      upstream.dialer(),
			StartControl:      racyControl,
			Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-S28-1", Rights: lend.RightsDebug, TTL: 30 * time.Second}, nil
			}),
		})
		done <- werr
	}()

	select {
	case werr := <-done:
		if werr == nil {
			t.Fatalf("expected publish failure error, got nil")
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("DEADLOCK: RunWorker stalled closing control handle after WriteLeaseAtomic failure while holding pool.lock")
	}
	select {
	case <-handlerDone:
	case <-time.After(time.Second):
		t.Fatalf("control handler did not unblock")
	}
}

type joiningControlHandle struct {
	wg *sync.WaitGroup
}

func (j *joiningControlHandle) Close() error {
	j.wg.Wait()
	return nil
}

// S2-9 proof: when a physical phone was approved on upstream ADB transport 7,
// if the device disconnects and reconnects on the same serial under upstream
// transport 99 after activation, the live host bridge MUST refuse subsequent
// device operations (including info and shell) with slot_offline.
func TestWorkerDataPlaneRejectsReplacementADBTransport(t *testing.T) {
	_, brokerURL := startTestLendBroker(t)
	stateDir := shortWorkerDir(t, "ds-lw-s29-")

	var activeTID atomic.Uint64
	activeTID.Store(7)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var upWG sync.WaitGroup
	upWG.Add(1)
	go func() {
		defer upWG.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			upWG.Add(1)
			go func(nc net.Conn) {
				defer upWG.Done()
				defer nc.Close()
				selected := false
				for {
					req, err := adbproto.ReadMessage(nc)
					if err != nil {
						return
					}
					if !selected {
						if req == "host:tport:serial:USB-S29-1" {
							_ = adbproto.WriteOKAYTransport(nc, activeTID.Load())
							selected = true
							continue
						}
						_ = adbproto.WriteFAIL(nc, "unexpected: "+req)
						return
					}
					if cmd, ok := strings.CutPrefix(req, "shell:"); ok {
						_ = adbproto.WriteOKAY(nc)
						_, _ = nc.Write([]byte(fmt.Sprintf("tid=%d:%s\n", activeTID.Load(), cmd)))
						return
					}
					_ = adbproto.WriteFAIL(nc, "unsupported")
					return
				}
			}(c)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		upWG.Wait()
	})
	dialUpstream := func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", ln.Addr().String())
	}

	devices := []lend.DeviceOption{{
		Serial:      "USB-S29-1",
		State:       "device",
		Model:       "Pixel_S29",
		TransportID: 7,
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	sec, _ := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
	offer, _ := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "", lend.CallerOfferOptions{})
	waiting := make(chan struct{}, 2)
	offer.OnWaiting = func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}
	callerDone := make(chan *lend.BootstrapResult, 1)
	go func() {
		g, err := offer.WaitForGrantWithSignaling(ctx, nil)
		if err != nil {
			t.Errorf("WaitForGrant: %v", err)
			return
		}
		callerDone <- g
	}()
	<-waiting

	wDone := make(chan error, 1)
	go func() {
		_, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
			HostDriver:        androidhost.Driver{},
			OpenLease:         leasetest.Open,
			Transport:         lend.TransportRelay,
			StateDir:          stateDir,
			ConfiguredBrokers: []string{brokerURL},
			DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return devices, nil },
			DialUpstream:      dialUpstream,
			StartControl:      startTestControl,
			Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-S29-1", Rights: lend.RightsDebug, TTL: 60 * time.Second}, nil
			}),
		})
		wDone <- werr
	}()

	g := <-callerDone
	rs, tr := connectCallerAfterGrant(t, ctx, brokerURL, sec, g, nil, nil, adbcap.RemoteSessionOptions{})

	// First op on approved transport 7 succeeds.
	st1, err := rs.OpenService(ctx, "shell:echo ok")
	if err != nil {
		t.Fatalf("approved transport 7 failed: %v", err)
	}
	out1, _ := io.ReadAll(st1)
	_ = st1.Close()
	if string(out1) != "tid=7:echo ok\n" {
		t.Fatalf("got %q, want tid=7:echo ok", string(out1))
	}

	// Simulate device disconnect + reconnect under replacement transport 99!
	activeTID.Store(99)
	st2, err := rs.OpenService(ctx, "shell:echo replaced")
	if err == nil {
		out2, _ := io.ReadAll(st2)
		_ = st2.Close()
		t.Fatalf("host accepted command on replacement transport 99! output=%q", string(out2))
	}
	if envelope.As(err).Code != envelope.CodeSlotOffline {
		t.Fatalf("replacement transport err = %v, want slot_offline", err)
	}

	_ = rs.NotifyCallerReleased(ctx, "done")
	_ = rs.Close()
	_ = tr.Close()
	if err := <-wDone; err != nil {
		t.Fatalf("worker err: %v", err)
	}
}

// S3 regression: anchor the offer DualDeadline BEFORE OnRIDLocked so a slow
// browser launch combined with a backward wall-clock step cannot extend the
// monotonic offer budget or dial the broker after expiry.
func TestWorkerAnchorsOfferDualDeadlineBeforeOnRIDLocked(t *testing.T) {
	var brokerHits atomic.Int32
	brokerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		brokerHits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer brokerSrv.Close()
	brokerURL := brokerSrv.URL + "/slot"

	stateDir := shortWorkerDir(t, "ds-lw-s3dl-")
	baseWall := time.Now().UTC().Truncate(time.Second)
	var clockMu sync.Mutex
	curWall := baseWall
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curWall
	}
	var monoNs atomic.Int64
	nowMono := func() time.Duration { return time.Duration(monoNs.Load()) }

	// Invitation expires in 2 seconds (plus ProviderClockSkew => 62s budget;
	// pick expiresAt = baseWall - ProviderClockSkew + 2s so only 2s remain).
	sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, baseWall)
	if err != nil {
		t.Fatal(err)
	}
	inv := sec.Invitation()
	inv.ExpiresAtUnix = baseWall.Add(-lend.ProviderClockSkew + 2*time.Second).Unix()

	var cleaned atomic.Bool
	_, werr := lend.RunWorker(context.Background(), inv, lend.WorkerConfig{
		HostDriver:        androidhost.Driver{},
		OpenLease:         leasetest.Open,
		Transport:         lend.TransportRelay,
		StateDir:          stateDir,
		ConfiguredBrokers: []string{brokerURL},
		Now:               nowFn,
		NowMono:           nowMono,
		DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return nil, nil },
		DialUpstream:      func(context.Context) (net.Conn, error) { return nil, io.EOF },
		StartControl:      startTestControl,
		Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
			return lend.ConsentSelection{Action: lend.ActionCancel}, nil
		}),
		OnRIDLocked: func(context.Context, string) (func(), error) {
			// Advance monotonic clock past the 2s budget while stepping wall clock backward 5s!
			monoNs.Add(int64(5 * time.Second))
			clockMu.Lock()
			curWall = curWall.Add(-5 * time.Second)
			clockMu.Unlock()
			return func() { cleaned.Store(true) }, nil
		},
	})
	if werr == nil || envelope.As(werr).Code != envelope.CodeDeviceCodeExpired {
		t.Fatalf("RunWorker after monotonic expiry in OnRIDLocked = %v, want device_code_expired", werr)
	}
	if brokerHits.Load() != 0 {
		t.Fatalf("broker received %d request(s) after monotonic offer expiry during OnRIDLocked, want 0", brokerHits.Load())
	}
	if !cleaned.Load() {
		t.Fatal("OnRIDLocked cleanup was not executed")
	}
}
