package adbcap_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbcap"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/leaseconn"
	"github.com/loaful/device-slot/internal/leaseconn/leasetest"
	"github.com/loaful/device-slot/internal/route"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
)

type lendTestUpstream struct {
	ln     net.Listener
	serial string
	props  map[string]string
}

func startLendTestUpstream(t *testing.T, serial string, props map[string]string) *lendTestUpstream {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	u := &lendTestUpstream{ln: ln, serial: serial, props: props}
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
			go func(conn net.Conn) {
				defer wg.Done()
				defer conn.Close()
				selected := false
				for {
					req, err := adbproto.ReadMessage(conn)
					if err != nil {
						return
					}
					if !selected {
						switch req {
						case "host-serial:" + u.serial + ":get-state":
							_ = adbproto.WriteOKAYData(conn, "device")
							return
						case "host-serial:" + u.serial + ":features":
							_ = adbproto.WriteOKAYData(conn, "shell_v2,cmd")
							return
						case "host:tport:serial:" + u.serial:
							_ = adbproto.WriteOKAYTransport(conn, 1)
							selected = true
							continue
						default:
							_ = adbproto.WriteFAIL(conn, "unexpected host req: "+req)
							return
						}
					}
					if key, ok := strings.CutPrefix(req, "shell:getprop "); ok {
						_ = adbproto.WriteOKAY(conn)
						if v, exists := u.props[key]; exists {
							_, _ = conn.Write([]byte(v + "\n"))
						}
						return
					}
					if text, ok := strings.CutPrefix(req, "shell:echo "); ok {
						_ = adbproto.WriteOKAY(conn)
						_, _ = conn.Write([]byte(text + "\n"))
						return
					}
					_ = adbproto.WriteFAIL(conn, "unexpected svc: "+req)
					return
				}
			}(c)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return u
}

func (u *lendTestUpstream) dialer() adbbridge.UpstreamDialer {
	addr := u.ln.Addr().String()
	return func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}
}

// lendPair is a lease with both ADB sessions on it.
type lendPair struct {
	bridge       *adbbridge.HostBridge
	hs           *adbcap.HostSession
	rs           *adbcap.RemoteSession
	tk           *tunnel.Ticket
	caller, host *leaseconn.Conn
	wire         *leasetest.Wire
}

type pairOpts struct {
	rights string // default debug
	host   adbcap.HostSessionOptions
	caller adbcap.RemoteSessionOptions
	edit   func(*leaseconn.Config)
	now    func() time.Time
	mono   func() time.Duration
	ttl    time.Duration
}

func newLendPair(t *testing.T, upstream adbbridge.UpstreamDialer, o pairOpts) lendPair {
	t.Helper()
	if o.rights == "" {
		o.rights = tunnel.LendRightsDebug
	}
	if o.ttl == 0 {
		o.ttl = 2 * time.Minute
	}
	now := time.Now
	if o.now != nil {
		now = o.now
	}
	prof := adbproto.ProfileFull
	lease := leasetest.NewLease(t, func(tk *tunnel.Ticket) {
		c := &tk.Capabilities
		switch o.rights {
		case tunnel.LendRightsInfo:
			prof, c.AllowScreen, c.AllowScreenInput = adbproto.ProfileInfo, false, false
		case tunnel.LendRightsView:
			prof, c.AllowScreenInput = adbproto.ProfileScreen, false
		case tunnel.LendRightsInteract:
			prof = adbproto.ProfileScreen
		}
		tk.Rights, c.Profile = o.rights, tunnel.Profile(prof)
		tk.IssuedAtUnix, tk.ExpiresAtUnix = now().Unix(), now().Add(o.ttl).Unix()
	})
	tk := lease.Ticket
	bridge, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID: tk.LeaseID, Slot: tk.Slot, Serial: tk.Serial, Fence: tk.Fence, Profile: prof,
			ExpiresAt: time.Unix(tk.ExpiresAtUnix, 0).UTC(), TransportID: 1,
		},
		Policy: adbcap.PolicyFor(tk.Capabilities), DialUpstream: upstream,
		RevSocketRoot: t.TempDir(), DisableExpiryTimer: true, Now: o.now, NowMono: o.mono,
	})
	if err != nil {
		t.Fatalf("adbbridge.New: %v", err)
	}
	p := lendPair{bridge: bridge, tk: tk, wire: leasetest.NewWire(tunnel.PathDirectLAN)}
	p.caller, p.host = lease.Connect(t, leasetest.Options{Wire: p.wire, Edit: func(c *leaseconn.Config) {
		c.Now = o.now
		if !c.Caller {
			c.CheckFence = func(string, uint64) error { return bridge.CheckActive() }
		}
		if o.edit != nil {
			o.edit(c)
		}
	}})
	p.hs = adbcap.ServeHostSession(bridge, p.host, o.host)
	p.rs = adbcap.NewRemoteSession(tk, p.caller, o.caller)
	t.Cleanup(func() {
		_ = p.rs.Close()
		_ = p.hs.Revoke(envelope.CodeLeaseExpired)
		_ = bridge.Close()
	})
	return p
}

func TestCapabilitiesToPolicyDoesNotDefaultEmptyToFull(t *testing.T) {
	pol := adbcap.PolicyFor(tunnel.Capabilities{})
	if pol.Profile != "" {
		t.Fatalf("empty adbcap.PolicyFor(Capabilities{}).Profile = %q, want empty", pol.Profile)
	}
	if err := pol.AuthorizeDeviceService(context.Background(), "shell:id"); err == nil {
		t.Fatalf("empty adbcap.PolicyFor(Capabilities{}) allowed shell:id")
	}
}

func TestHostEnforcesInfoAndDebugRightsAgainstCustomCaller(t *testing.T) {
	upstream := startLendTestUpstream(t, "USB-LEND-1", map[string]string{
		"ro.product.model":         "Pixel_Info",
		"ro.build.version.sdk":     "35",
		"ro.build.version.release": "15",
		"ro.serialno":              "DO_NOT_EXPOSE",
	})

	t.Run("info_rights", func(t *testing.T) {
		p := newLendPair(t, upstream.dialer(), pairOpts{rights: tunnel.LendRightsInfo})
		rs := p.rs
		ctx := context.Background()
		info, err := rs.DeviceInfo(ctx)
		if err != nil {
			t.Fatalf("RemoteSession.DeviceInfo: %v", err)
		}
		if info.State != "device" || info.Props["ro.product.model"] != "Pixel_Info" || info.Props["ro.build.version.sdk"] != "35" {
			t.Fatalf("unexpected DeviceInfo: %+v", info)
		}
		if _, leaked := info.Props["ro.serialno"]; leaked {
			t.Fatalf("leaked non-allowlisted property: %+v", info.Props)
		}

		// Allowed fixed prop works read-only over tunnel.
		st, err := rs.OpenService(ctx, "shell:getprop ro.product.model")
		if err != nil {
			t.Fatalf("OpenService(allowed info prop): %v", err)
		}
		out, _ := io.ReadAll(st)
		_ = st.Close()
		if string(out) != "Pixel_Info\n" {
			t.Fatalf("got %q, want %q", string(out), "Pixel_Info\n")
		}

		// Custom caller escalating directly over tunnel MUST be refused at host.
		for _, svc := range []string{
			"shell:echo pwned",
			"shell:getprop ro.serialno",
			"shell:getprop ro.product.model; id",
			"sync:",
			"localabstract:chrome_devtools_remote",
		} {
			if _, err := rs.OpenService(ctx, svc); err == nil {
				t.Errorf("host allowed escalated service %q under info rights", svc)
			} else if _, ok := adbproto.IsServiceNotAllowed(err); !ok {
				t.Errorf("service %q err = %v, want ServiceNotAllowedError", svc, err)
			}
		}
		if err := rs.OpenReverse(ctx, 8080, func(io.ReadWriteCloser) {}); err == nil || envelope.As(err).Code != envelope.CodeReverseUnsupported {
			t.Fatalf("info OpenReverse = %v, want reverse_unsupported", err)
		}
		if targets, err := rs.ListDevToolsTargets(ctx); err != nil || len(targets) != 0 {
			t.Fatalf("info ListDevToolsTargets = (%+v, %v), want empty", targets, err)
		}
	})

	t.Run("debug_rights_ceiling", func(t *testing.T) {
		p := newLendPair(t, upstream.dialer(), pairOpts{rights: tunnel.LendRightsDebug})
		rs := p.rs
		ctx := context.Background()
		st, err := rs.OpenService(ctx, "shell:echo ok-debug")
		if err != nil {
			t.Fatalf("debug OpenService(shell): %v", err)
		}
		out, _ := io.ReadAll(st)
		_ = st.Close()
		if string(out) != "ok-debug\n" {
			t.Fatalf("debug shell got %q, want %q", string(out), "ok-debug\n")
		}
		// Shared_uid ceiling: reverse and DevTools MUST be refused at host.
		if err := rs.OpenReverse(ctx, 8081, func(io.ReadWriteCloser) {}); err == nil || envelope.As(err).Code != envelope.CodeReverseUnsupported {
			t.Fatalf("debug OpenReverse = %v, want reverse_unsupported", err)
		}
		if _, err := rs.OpenService(ctx, "localabstract:chrome_devtools_remote"); err == nil {
			t.Fatalf("debug allowed chrome_devtools_remote")
		}
		if _, err := rs.OpenService(ctx, "localabstract:webview_devtools_remote_4242"); err == nil {
			t.Fatalf("debug allowed webview_devtools_remote")
		}
		if targets, err := rs.ListDevToolsTargets(ctx); err != nil || len(targets) != 0 {
			t.Fatalf("debug ListDevToolsTargets = (%+v, %v), want empty", targets, err)
		}
	})
}

// wantRightsOpCodes is the Caller-visible outcome of every remote op under
// every lend rights value, recorded on the S2 tip (v0.8.2 wire, before the
// typed-header dispatcher): the dispatcher's default-deny refusals must keep
// each code.
var wantRightsOpCodes = map[string]string{
	"debug/auth_webview_pid":    "ok",
	"debug/close_reverse":       "ok",
	"debug/device_features":     "ok",
	"debug/device_info":         "ok",
	"debug/getprop_model":       "ok",
	"debug/list_devtools":       "ok",
	"debug/list_reverse":        "ok",
	"debug/open_reverse":        "reverse_unsupported",
	"debug/open_screen":         "service_not_allowed",
	"debug/shell_id":            "internal",
	"info/auth_webview_pid":     "ok",
	"info/close_reverse":        "ok",
	"info/device_features":      "ok",
	"info/device_info":          "ok",
	"info/getprop_model":        "ok",
	"info/list_devtools":        "ok",
	"info/list_reverse":         "ok",
	"info/open_reverse":         "reverse_unsupported",
	"info/open_screen":          "service_not_allowed",
	"info/shell_id":             "service_not_allowed",
	"interact/auth_webview_pid": "ok",
	"interact/close_reverse":    "ok",
	"interact/device_features":  "service_not_allowed",
	"interact/device_info":      "service_not_allowed",
	"interact/getprop_model":    "service_not_allowed",
	"interact/list_devtools":    "ok",
	"interact/list_reverse":     "ok",
	"interact/open_reverse":     "reverse_unsupported",
	"interact/open_screen":      "service_not_allowed",
	"interact/shell_id":         "service_not_allowed",
	"view/auth_webview_pid":     "ok",
	"view/close_reverse":        "ok",
	"view/device_features":      "service_not_allowed",
	"view/device_info":          "service_not_allowed",
	"view/getprop_model":        "service_not_allowed",
	"view/list_devtools":        "ok",
	"view/list_reverse":         "ok",
	"view/open_reverse":         "reverse_unsupported",
	"view/open_screen":          "service_not_allowed",
	"view/shell_id":             "service_not_allowed",
}

func rightsOpOutcome(err error) string {
	if err == nil {
		return "ok"
	}
	if _, ok := adbproto.IsServiceNotAllowed(err); ok {
		return "service_not_allowed"
	}
	return string(envelope.As(err).Code)
}

func TestRemoteOpCodesPerRights(t *testing.T) {
	upstream := startLendTestUpstream(t, "USB-LEND-1", map[string]string{
		"ro.product.model":     "Pixel_Info",
		"ro.build.version.sdk": "35",
	})
	ops := []struct {
		name string
		run  func(ctx context.Context, rs *adbcap.RemoteSession) error
	}{
		{"device_features", func(ctx context.Context, rs *adbcap.RemoteSession) error {
			_, err := rs.DeviceFeatures(ctx)
			return err
		}},
		{"device_info", func(ctx context.Context, rs *adbcap.RemoteSession) error { _, err := rs.DeviceInfo(ctx); return err }},
		{"getprop_model", func(ctx context.Context, rs *adbcap.RemoteSession) error {
			st, err := rs.OpenService(ctx, "shell:getprop ro.product.model")
			if err == nil {
				_, _ = io.ReadAll(st)
				_ = st.Close()
			}
			return err
		}},
		{"shell_id", func(ctx context.Context, rs *adbcap.RemoteSession) error {
			st, err := rs.OpenService(ctx, "shell:id")
			if err == nil {
				_ = st.Close()
			}
			return err
		}},
		{"open_reverse", func(ctx context.Context, rs *adbcap.RemoteSession) error {
			return rs.OpenReverse(ctx, 8080, func(c io.ReadWriteCloser) { _ = c.Close() })
		}},
		{"list_reverse", func(ctx context.Context, rs *adbcap.RemoteSession) error { _, err := rs.ListReverse(ctx); return err }},
		{"close_reverse", func(ctx context.Context, rs *adbcap.RemoteSession) error { return rs.CloseReverse(ctx, 8081) }},
		{"list_devtools", func(ctx context.Context, rs *adbcap.RemoteSession) error {
			_, err := rs.ListDevToolsTargets(ctx)
			return err
		}},
		{"auth_webview_pid", func(ctx context.Context, rs *adbcap.RemoteSession) error {
			_, err := rs.AuthorizeWebViewPID(ctx, 4242)
			return err
		}},
		{"open_screen", func(ctx context.Context, rs *adbcap.RemoteSession) error {
			lane, err := rs.OpenScreen(ctx, tunnel.ScreenOpenRequest{})
			if err == nil {
				_ = lane.Close()
			}
			return err
		}},
	}
	got := map[string]string{}
	for _, rights := range []string{tunnel.LendRightsInfo, tunnel.LendRightsView, tunnel.LendRightsInteract, tunnel.LendRightsDebug} {
		for _, op := range ops {
			p := newLendPair(t, upstream.dialer(), pairOpts{rights: rights})
			rs := p.rs
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			got[rights+"/"+op.name] = rightsOpOutcome(op.run(ctx, rs))
			cancel()
			_ = rs.Close()
		}
	}
	if os.Getenv("DEVICE_SLOT_RECORD_RIGHTS_CODES") != "" {
		keys := make([]string, 0, len(got))
		for k := range got {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			t.Logf("RECORD\t%q: %q,", k, got[k])
		}
		return
	}
	for k, want := range wantRightsOpCodes {
		if got[k] != want {
			t.Errorf("%s = %s, want %s", k, got[k], want)
		}
	}
	if len(got) != len(wantRightsOpCodes) {
		t.Errorf("ran %d cases, table has %d", len(got), len(wantRightsOpCodes))
	}
}
func TestBidirectionalTerminalRPCsAndLostFrame(t *testing.T) {
	upstream := startLendTestUpstream(t, "USB-LEND-1", nil)

	// 1. Caller sends caller_released on still-open tunnel; host invokes Revoke
	// from OnCallerReleased without self-join deadlock.
	t.Run("caller_released_no_deadlock", func(t *testing.T) {
		relCh := make(chan tunnel.TerminalNotice, 1)
		revokedCh := make(chan struct{})
		var hs *adbcap.HostSession
		p := newLendPair(t, upstream.dialer(), pairOpts{rights: tunnel.LendRightsDebug, host: adbcap.HostSessionOptions{
			OnCallerReleased: func(n tunnel.TerminalNotice) {
				relCh <- n
				_ = hs.Revoke(envelope.CodeLeaseExpired)
				close(revokedCh)
			},
		}})
		hs, rs, tk := p.hs, p.rs, p.tk

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		// Host runs Revoke() immediately upon callback before/concurrently with
		// writing ACK, so NotifyCallerReleased may return nil (ACK arrived first)
		// or EOF (teardown closed first); assert host callback & deadlock-free
		// Revoke independently (S6+S11).
		_ = rs.NotifyCallerReleased(ctx, "command_complete")
		select {
		case got := <-relCh:
			if got.Op != "caller_released" || got.LeaseID != tk.LeaseID || got.Fence != tk.Fence || got.Cause != "caller_released" {
				t.Fatalf("unexpected caller_released notice: %+v", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("host did not receive caller_released")
		}
		select {
		case <-revokedCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("HostSession.Revoke deadlocked from OnCallerReleased")
		}
	})

	// 1b. When the host remains open long enough to send its ACK before closing,
	// NotifyCallerReleased returns nil (confirmed receipt).
	t.Run("caller_released_confirmed_ack", func(t *testing.T) {
		relCh := make(chan tunnel.TerminalNotice, 1)
		p := newLendPair(t, upstream.dialer(), pairOpts{rights: tunnel.LendRightsDebug, host: adbcap.HostSessionOptions{
			OnCallerReleased: func(n tunnel.TerminalNotice) {
				relCh <- n
			},
		}})
		hs, rs, tk := p.hs, p.rs, p.tk
		defer hs.Revoke(envelope.CodeLeaseExpired)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := rs.NotifyCallerReleased(ctx, "confirmed"); err != nil {
			t.Fatalf("NotifyCallerReleased confirmed ACK: %v", err)
		}
		select {
		case got := <-relCh:
			if got.LeaseID != tk.LeaseID || got.Fence != tk.Fence || got.Cause != tunnel.CauseCallerReleased {
				t.Fatalf("unexpected notice: %+v", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("missing host callback")
		}
	})

	// 2. Host ends admission, sends owner_revoked on still-open tunnel, then Revokes.
	t.Run("owner_revoked_order", func(t *testing.T) {
		revCh := make(chan tunnel.TerminalNotice, 1)
		p := newLendPair(t, upstream.dialer(), pairOpts{rights: tunnel.LendRightsDebug, caller: adbcap.RemoteSessionOptions{
			OnOwnerRevoked: func(n tunnel.TerminalNotice) {
				revCh <- n
			},
		}})
		hs, rs, tk := p.hs, p.rs, p.tk
		hs.EndAdmission()
		if _, err := rs.OpenService(context.Background(), "shell:echo late"); err == nil || envelope.As(err).Code != envelope.CodePreempted {
			t.Fatalf("OpenService after EndAdmission = %v, want preempted", err)
		}
		nctx, ncancel := context.WithTimeout(context.Background(), time.Second)
		err := p.host.SendTerminal(nctx, tunnel.CtlTypeOwnerRevoked, tunnel.CauseOwnerRevoked)
		ncancel()
		if err != nil {
			t.Fatalf("NotifyOwnerRevoked: %v", err)
		}
		if err := hs.Revoke(envelope.CodePreempted); err != nil {
			t.Fatalf("Revoke: %v", err)
		}
		select {
		case got := <-revCh:
			if got.Op != "owner_revoked" || got.LeaseID != tk.LeaseID || got.Fence != tk.Fence || got.Cause != "owner_revoked" {
				t.Fatalf("unexpected owner_revoked notice: %+v", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("caller did not receive owner_revoked")
		}
		stored, ok := rs.TerminalNotice()
		if !ok || stored.Cause != "owner_revoked" || stored.Fence != tk.Fence {
			t.Fatalf("RemoteSession.TerminalNotice = (%+v, %v)", stored, ok)
		}
	})

	// 3. Lost terminal frame (peer closed before NotifyOwnerRevoked): bounded, never hangs.
	t.Run("lost_terminal_frame_never_holds_slot", func(t *testing.T) {
		p := newLendPair(t, upstream.dialer(), pairOpts{rights: tunnel.LendRightsDebug})
		hs, rs := p.hs, p.rs
		_ = rs.Close()
		hs.EndAdmission()
		start := time.Now()
		nctx, ncancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		_ = p.host.SendTerminal(nctx, tunnel.CtlTypeOwnerRevoked, tunnel.CauseOwnerRevoked)
		ncancel()
		if err := hs.Revoke(envelope.CodePreempted); err != nil {
			t.Fatalf("Revoke after lost peer: %v", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("lost terminal frame delayed cleanup by %v", elapsed)
		}
		if _, ok := rs.TerminalNotice(); ok {
			t.Fatalf("closed caller should not have recorded a terminal notice")
		}
	})

	// 4 (spec §5.3): a peer that nothing reaches any more. The Host ends access
	// first, then waits for the acknowledgement no longer than its context.
	t.Run("silent_connected_peer_bounded_unconfirmed_after_barrier", func(t *testing.T) {
		p := newLendPair(t, upstream.dialer(), pairOpts{})
		p.wire.Cut.Store(true)
		p.hs.EndAdmission()
		if err := p.hs.RevokeDataBarrier(envelope.CodePreempted); err != nil {
			t.Fatalf("RevokeDataBarrier: %v", err)
		}
		if !p.bridge.IsRevoked() {
			t.Fatalf("bridge must already be revoked before NotifyOwnerRevoked runs")
		}
		start := time.Now()
		nctx, ncancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		err := p.host.SendTerminal(nctx, tunnel.CtlTypeOwnerRevoked, tunnel.CauseOwnerRevoked)
		ncancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("NotifyOwnerRevoked = %v on a silent peer, want its deadline", err)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("NotifyOwnerRevoked exceeded ctx bound: %v", elapsed)
		}
		_ = p.hs.Close()
	})

	// 5 (S6): Repeated generation-matching caller_released RPCs deliver at most
	// one callback per generation.
	t.Run("duplicate_caller_released_emits_once", func(t *testing.T) {
		var count atomic.Int32
		firstCh := make(chan struct{}, 2)
		p := newLendPair(t, upstream.dialer(), pairOpts{rights: tunnel.LendRightsDebug, host: adbcap.HostSessionOptions{
			OnCallerReleased: func(tunnel.TerminalNotice) {
				count.Add(1)
				firstCh <- struct{}{}
			},
		}})
		hs, rs := p.hs, p.rs
		defer hs.Revoke(envelope.CodeLeaseExpired)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := rs.NotifyCallerReleased(ctx, "first"); err != nil {
			t.Fatalf("first NotifyCallerReleased: %v", err)
		}
		if err := rs.NotifyCallerReleased(ctx, "second"); err != nil {
			t.Fatalf("second NotifyCallerReleased: %v", err)
		}
		select {
		case <-firstCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("missing first OnCallerReleased callback")
		}
		time.Sleep(50 * time.Millisecond)
		if got := count.Load(); got != 1 {
			t.Fatalf("OnCallerReleased invoked %d times for duplicate caller_released, want 1", got)
		}
	})

	// 6: Wrong-generation caller_released and owner_revoked frames (mismatched
	// lease_id or fence) are rejected with fence_mismatch and never trigger
	// terminal callbacks or TerminalNotice.
	t.Run("wrong_generation_terminal_rpcs_rejected", func(t *testing.T) {
		writeRawRPC := func(w io.Writer, payload map[string]any) error {
			raw, err := json.Marshal(payload)
			if err != nil {
				return err
			}
			var hdr [4]byte
			binary.BigEndian.PutUint32(hdr[:], uint32(len(raw)))
			if _, err := w.Write(hdr[:]); err != nil {
				return err
			}
			_, err = w.Write(raw)
			return err
		}
		readRawRPC := func(r io.Reader) map[string]any {
			var hdr [4]byte
			if _, err := io.ReadFull(r, hdr[:]); err != nil {
				t.Fatalf("read rpc hdr: %v", err)
			}
			buf := make([]byte, binary.BigEndian.Uint32(hdr[:]))
			if _, err := io.ReadFull(r, buf); err != nil {
				t.Fatalf("read rpc body: %v", err)
			}
			var resp map[string]any
			if err := json.Unmarshal(buf, &resp); err != nil {
				t.Fatalf("unmarshal rpc resp: %v", err)
			}
			return resp
		}

		var hostCB, callerCB atomic.Int32
		p := newLendPair(t, upstream.dialer(), pairOpts{
			host:   adbcap.HostSessionOptions{OnCallerReleased: func(tunnel.TerminalNotice) { hostCB.Add(1) }},
			caller: adbcap.RemoteSessionOptions{OnOwnerRevoked: func(tunnel.TerminalNotice) { callerCB.Add(1) }},
		})
		rs, tk := p.rs, p.tk
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		// An ordinary stream never takes a terminal op (spec §5.3).
		for _, bad := range []map[string]any{
			{"op": "caller_released", "lease_id": "sl-other", "fence": tk.Fence},
			{"op": "caller_released", "lease_id": tk.LeaseID, "fence": tk.Fence + 1},
		} {
			st, err := session.OpenStream(ctx, p.caller, route.Interactive, tunnel.DirCallerToHost, tunnel.CapADB)
			if err != nil {
				t.Fatalf("caller OpenStream: %v", err)
			}
			if err := writeRawRPC(st, bad); err != nil {
				t.Fatalf("write bad caller_released: %v", err)
			}
			resp := readRawRPC(st)
			_ = st.Close()
			if ok, _ := resp["ok"].(bool); ok {
				t.Fatalf("data-lane caller_released %v unexpectedly succeeded: %v", bad, resp)
			}
		}

		for _, bad := range []map[string]any{
			{"op": "owner_revoked", "lease_id": "sl-other", "fence": tk.Fence},
			{"op": "owner_revoked", "lease_id": tk.LeaseID, "fence": tk.Fence + 1},
		} {
			st, err := session.OpenStream(ctx, p.host, route.Interactive, tunnel.DirHostToCaller, tunnel.CapADB)
			if err != nil {
				t.Fatalf("host OpenStream: %v", err)
			}
			if err := writeRawRPC(st, bad); err != nil {
				t.Fatalf("write bad owner_revoked: %v", err)
			}
			resp := readRawRPC(st)
			_ = st.Close()
			if ok, _ := resp["ok"].(bool); ok {
				t.Fatalf("data-lane owner_revoked %v unexpectedly succeeded: %v", bad, resp)
			}
		}

		time.Sleep(40 * time.Millisecond)
		if hostCB.Load() != 0 || callerCB.Load() != 0 {
			t.Fatalf("wrong-generation RPCs triggered callbacks: host=%d caller=%d", hostCB.Load(), callerCB.Load())
		}
		if _, ok := rs.TerminalNotice(); ok {
			t.Fatalf("wrong-generation owner_revoked stored TerminalNotice")
		}
	})
}

// A lease that expires on either clock carries nothing more, whatever the other
// clock says.
func TestExpiryOnEitherClockStopsTheSession(t *testing.T) {
	upstream := startLendTestUpstream(t, "USB-LEND-1", nil)
	for _, mode := range []string{"wall_jump_mono_frozen", "mono_advance_wall_backward"} {
		t.Run(mode, func(t *testing.T) {
			start := time.Now()
			var wallOff, monoOff atomic.Int64
			nowWall := func() time.Time { return start.Add(time.Duration(wallOff.Load())) }
			nowMono := func() time.Duration { return time.Duration(monoOff.Load()) }
			const ttl = 30 * time.Second
			p := newLendPair(t, upstream.dialer(), pairOpts{now: nowWall, mono: nowMono, ttl: ttl, edit: func(c *leaseconn.Config) {
				c.CheckDeadline = tunnel.NewDualDeadline(c.Ticket.LeaseID, start.Add(ttl), ttl, nowWall, nowMono).Check
			}})
			st, err := p.rs.OpenService(context.Background(), "shell:echo before")
			if err != nil {
				t.Fatalf("before expiry: %v", err)
			}
			out, _ := io.ReadAll(st)
			_ = st.Close()
			if string(out) != "before\n" {
				t.Fatalf("got %q, want before", out)
			}
			if mode == "wall_jump_mono_frozen" {
				wallOff.Store(int64(31 * time.Second))
			} else {
				wallOff.Store(int64(-10 * time.Minute))
				monoOff.Store(int64(31 * time.Second))
			}
			if _, err := p.rs.OpenService(context.Background(), "shell:echo after"); err == nil {
				t.Fatal("a service opened after the lease expired")
			}
		})
	}
}

// The Caller's word is lost with the network: nobody may count the release as
// confirmed.
func TestNotifyCallerReleasedLostIsUnconfirmed(t *testing.T) {
	var hostCB atomic.Int32
	upstream := startLendTestUpstream(t, "USB-LEND-1", nil)
	p := newLendPair(t, upstream.dialer(), pairOpts{host: adbcap.HostSessionOptions{OnCallerReleased: func(tunnel.TerminalNotice) { hostCB.Add(1) }}})
	p.wire.Cut.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := p.rs.NotifyCallerReleased(ctx, "done"); err == nil {
		t.Fatal("a release nobody received counts as confirmed")
	}
	if hostCB.Load() != 0 {
		t.Fatal("the Host heard through a cut wire")
	}
}

// Spec §5.3: the access ends first; the Caller still learns why, every time.
func TestOwnerRevokedVisibleDeterministicallyAfterDataBarrier(t *testing.T) {
	upstream := startLendTestUpstream(t, "USB-LEND-1", nil)
	t.Run("after_data_barrier", func(t *testing.T) {
		for i := range 20 {
			p := newLendPair(t, upstream.dialer(), pairOpts{})
			p.hs.EndAdmission()
			if err := p.hs.RevokeDataBarrier(envelope.CodePreempted); err != nil {
				t.Fatalf("iter %d: RevokeDataBarrier: %v", i, err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			err := p.host.SendTerminal(ctx, tunnel.CtlTypeOwnerRevoked, tunnel.CauseOwnerRevoked)
			cancel()
			if err != nil {
				t.Fatalf("iter %d: NotifyOwnerRevoked after RevokeDataBarrier: %v", i, err)
			}
			_ = p.hs.Close()
			select {
			case <-p.rs.Done():
			case <-time.After(2 * time.Second):
				t.Fatalf("iter %d: rs.Done() did not close after Revoke", i)
			}
			if notice, ok := p.rs.TerminalNotice(); !ok || notice.Cause != "owner_revoked" {
				t.Fatalf("iter %d: TerminalNotice() = (%+v, %v), want cause=owner_revoked", i, notice, ok)
			}
			if rep := p.rs.CloseReport(); rep.Cause != tunnel.CauseOwnerRevoked {
				t.Fatalf("iter %d: CloseReport.Cause = %q, want owner_revoked", i, rep.Cause)
			}
		}
	})
	t.Run("raw_disconnect_without_notice_stays_typed_transport_error", func(t *testing.T) {
		p := newLendPair(t, upstream.dialer(), pairOpts{})
		start := time.Now()
		_ = p.hs.Revoke(envelope.CodePreempted)
		select {
		case <-p.rs.Done():
		case <-time.After(2 * time.Second):
			t.Fatalf("rs.Done() did not close after raw Revoke")
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("raw disconnect took %v, expected immediate close", elapsed)
		}
		if notice, ok := p.rs.TerminalNotice(); ok {
			t.Fatalf("unexpected TerminalNotice %+v on raw disconnect", notice)
		}
		if rep := p.rs.CloseReport(); rep.Cause != tunnel.CauseTransportError {
			t.Fatalf("CloseReport.Cause = %q, want transport_error", rep.Cause)
		}
	})
}
