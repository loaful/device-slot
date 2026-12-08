package adbbridge

import (
	"context"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
)

type infoFakeUpstream struct {
	ln     net.Listener
	serial string
	state  string
	props  map[string]string

	mu   sync.Mutex
	reqs []string
}

func startInfoFakeUpstream(t *testing.T, serial, state string, props map[string]string) *infoFakeUpstream {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	u := &infoFakeUpstream{ln: ln, serial: serial, state: state, props: props}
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
				u.handle(conn)
			}(c)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return u
}

func (u *infoFakeUpstream) dialer() UpstreamDialer {
	addr := u.ln.Addr().String()
	return func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}
}

func (u *infoFakeUpstream) seenReqs() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.reqs...)
}

func (u *infoFakeUpstream) handle(conn net.Conn) {
	selected := false
	for {
		req, err := adbproto.ReadMessage(conn)
		if err != nil {
			return
		}
		u.mu.Lock()
		u.reqs = append(u.reqs, req)
		u.mu.Unlock()
		if !selected {
			switch req {
			case "host-serial:" + u.serial + ":get-state":
				_ = adbproto.WriteOKAYData(conn, u.state)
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
		_ = adbproto.WriteFAIL(conn, "unexpected device req: "+req)
		return
	}
}

func TestNewBridgeRefusesEmptyUnknownOrMismatchedProfile(t *testing.T) {
	u := startInfoFakeUpstream(t, "PHYS01", "device", nil)
	baseMeta := LeaseMeta{
		LeaseID:   "sl-empty-1",
		Slot:      "PHYS01",
		Serial:    "PHYS01",
		Fence:     1,
		ExpiresAt: time.Now().Add(time.Minute),
	}
	for _, tc := range []struct {
		name    string
		metaP   adbproto.Profile
		policyP adbproto.Profile
	}{
		{name: "both_empty", metaP: "", policyP: ""},
		{name: "meta_empty_policy_full", metaP: "", policyP: adbproto.ProfileFull},
		{name: "meta_full_policy_empty", metaP: adbproto.ProfileFull, policyP: ""},
		{name: "unknown_policy", metaP: "", policyP: "debug"},
		{name: "unknown_meta", metaP: "bogus", policyP: ""},
		{name: "mismatch_meta_vs_policy", metaP: adbproto.ProfileInfo, policyP: adbproto.ProfileFull},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meta := baseMeta
			meta.Profile = tc.metaP
			_, err := New(Config{
				Meta:         meta,
				Policy:       adbproto.Policy{Profile: tc.policyP},
				DialUpstream: u.dialer(),
			})
			if err == nil {
				t.Fatalf("New(%s) succeeded, want invalid_input refusal", tc.name)
			}
			if envelope.As(err).Code != envelope.CodeInvalidInput {
				t.Fatalf("New(%s) code = %s, want invalid_input (%v)", tc.name, envelope.As(err).Code, err)
			}
		})
	}
}

func TestHostBridgeInfoRightsHostBuiltAndRefusesEscalation(t *testing.T) {
	u := startInfoFakeUpstream(t, "PHYS01", "device", map[string]string{
		"ro.product.model":         "Pixel_9",
		"ro.build.version.release": "15",
		"ro.build.version.sdk":     "35",
		"ro.serialno":              "SECRET-HW-SERIAL",
	})
	// Intentionally pass permissive booleans alongside ProfileInfo to prove
	// HostBridge forces AllowReverse=false and DenyDevTools=true.
	b, err := New(Config{
		Meta: LeaseMeta{
			LeaseID:   "sl-info-1",
			Slot:      "PHYS01",
			Serial:    "PHYS01",
			Fence:     3,
			Profile:   adbproto.ProfileInfo,
			ExpiresAt: time.Now().Add(time.Minute),
		},
		Policy: adbproto.Policy{
			Profile:             adbproto.ProfileInfo,
			AllowForward:        true,
			AllowReverse:        true,
			AllowChromeDevTools: true,
			DenyDevTools:        false,
		},
		DialUpstream:       u.dialer(),
		RevSocketRoot:      t.TempDir(),
		DisableExpiryTimer: true,
	})
	if err != nil {
		t.Fatalf("New(ProfileInfo): %v", err)
	}
	defer b.Close()

	ctx := context.Background()
	feats, err := b.DeviceFeatures(ctx)
	if err != nil || len(feats) != 0 {
		t.Fatalf("ProfileInfo DeviceFeatures = (%v, %v), want empty", feats, err)
	}

	info, err := b.DeviceInfo(ctx)
	if err != nil {
		t.Fatalf("DeviceInfo: %v", err)
	}
	if info.Serial != "PHYS01" || info.State != "device" ||
		info.Props["ro.product.model"] != "Pixel_9" ||
		info.Props["ro.build.version.sdk"] != "35" ||
		info.Props["ro.build.version.release"] != "15" {
		t.Fatalf("unexpected DeviceInfo: %+v", info)
	}
	if _, leaked := info.Props["ro.serialno"]; leaked {
		t.Fatalf("DeviceInfo leaked non-allowlisted property ro.serialno: %+v", info.Props)
	}

	// Fixed-key getprop stream succeeds read-only and refuses caller writes.
	st, err := b.OpenService(ctx, "shell:getprop ro.product.model")
	if err != nil {
		t.Fatalf("OpenService(allowed info prop): %v", err)
	}
	if _, werr := st.Write([]byte("injected\n")); werr == nil {
		t.Fatalf("info stream accepted caller Write")
	}
	body, err := io.ReadAll(st)
	_ = st.Close()
	if err != nil || string(body) != "Pixel_9\n" {
		t.Fatalf("info prop body = (%q, %v), want %q", string(body), err, "Pixel_9\n")
	}

	// Escalation attempts must fail closed BEFORE contacting upstream.
	beforeCount := len(u.seenReqs())
	for _, badSvc := range []string{
		"shell:id",
		"shell:getprop ro.serialno",
		"shell:getprop ro.product.model; id",
		"shell,v2,TERM=dumb:getprop ro.product.model",
		"exec:id",
		"sync:",
		"abb:package\x00list",
		"tcp:8080",
		"jdwp",
		"localabstract:chrome_devtools_remote",
		"localabstract:webview_devtools_remote_4242",
	} {
		if _, err := b.OpenService(ctx, badSvc); err == nil {
			t.Errorf("ProfileInfo allowed escalated service %q", badSvc)
		} else if _, ok := adbproto.IsServiceNotAllowed(err); !ok {
			t.Errorf("ProfileInfo(%q) = %v, want ServiceNotAllowedError", badSvc, err)
		}
	}
	if afterCount := len(u.seenReqs()); afterCount != beforeCount {
		t.Fatalf("refused services contacted upstream (%d -> %d): %v", beforeCount, afterCount, u.seenReqs()[beforeCount:])
	}

	if err := b.OpenReverse(ctx, 8080, func(io.ReadWriteCloser) {}); err == nil || envelope.As(err).Code != envelope.CodeReverseUnsupported {
		t.Fatalf("ProfileInfo OpenReverse = %v, want reverse_unsupported", err)
	}
	if targets, err := b.ListDevToolsTargets(ctx); err != nil || len(targets) != 0 {
		t.Fatalf("ProfileInfo ListDevToolsTargets = (%+v, %v), want empty", targets, err)
	}
	if ok, err := b.AuthorizeWebViewPID(ctx, 4242); err != nil || ok {
		t.Fatalf("ProfileInfo AuthorizeWebViewPID = (%v, %v), want false", ok, err)
	}

	// Already-open info property stream MUST be fenced by Revoke() so reads
	// after revocation cannot drain buffered bytes (generation barrier S5).
	fencedSt, err := b.OpenService(ctx, "shell:getprop ro.product.model")
	if err != nil {
		t.Fatalf("OpenService before revoke: %v", err)
	}
	if err := b.Revoke(envelope.CodePreempted); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	buf := make([]byte, 32)
	if n, rerr := fencedSt.Read(buf); n != 0 || rerr == nil || envelope.As(rerr).Code != envelope.CodePreempted {
		t.Fatalf("Read on already-open info stream after Revoke = (%d %q, %v), want (0, preempted)", n, string(buf[:n]), rerr)
	}
	_ = fencedSt.Close()
}

func TestHostBridgeSplitWallAndMonotonicDeadlines(t *testing.T) {
	u := startInfoFakeUpstream(t, "PHYS01", "device", map[string]string{
		"ro.product.model": "Pixel_Clock",
	})

	// Case 1: Wall clock jumps past deadline (OS sleep/wake) while monotonic
	// clock stays frozen at 0 -> must expire immediately.
	t.Run("wall_jump_with_frozen_mono", func(t *testing.T) {
		var mu sync.Mutex
		wall := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
		mono := time.Duration(0)
		b, err := New(Config{
			Meta: LeaseMeta{
				LeaseID:   "sl-wall-1",
				Slot:      "PHYS01",
				Serial:    "PHYS01",
				Fence:     1,
				Profile:   adbproto.ProfileInfo,
				ExpiresAt: wall.Add(30 * time.Second),
			},
			Policy:             adbproto.InfoPolicy(),
			DialUpstream:       u.dialer(),
			DisableExpiryTimer: true,
			Now: func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return wall
			},
			NowMono: func() time.Duration {
				mu.Lock()
				defer mu.Unlock()
				return mono
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()

		if err := b.CheckActive(); err != nil {
			t.Fatalf("expected active before wall jump: %v", err)
		}
		mu.Lock()
		wall = wall.Add(31 * time.Second)
		// mono stays 0 (sleep froze monotonic clock).
		mu.Unlock()

		if err := b.CheckActive(); err == nil || envelope.As(err).Code != envelope.CodeLeaseExpired {
			t.Fatalf("after wall jump CheckActive = %v, want lease_expired", err)
		}
		if _, err := b.OpenService(context.Background(), "shell:getprop ro.product.model"); err == nil || envelope.As(err).Code != envelope.CodeLeaseExpired {
			t.Fatalf("after wall jump OpenService = %v, want lease_expired", err)
		}
	})

	// Case 2: Monotonic clock advances past TTL while wall clock steps backward
	// (NTP adjustment) -> must expire immediately.
	t.Run("mono_advance_with_backward_wall", func(t *testing.T) {
		var mu sync.Mutex
		wall := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
		mono := time.Duration(0)
		b, err := New(Config{
			Meta: LeaseMeta{
				LeaseID:   "sl-mono-1",
				Slot:      "PHYS01",
				Serial:    "PHYS01",
				Fence:     2,
				Profile:   adbproto.ProfileInfo,
				ExpiresAt: wall.Add(30 * time.Second),
			},
			Policy:             adbproto.InfoPolicy(),
			DialUpstream:       u.dialer(),
			DisableExpiryTimer: true,
			Now: func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return wall
			},
			NowMono: func() time.Duration {
				mu.Lock()
				defer mu.Unlock()
				return mono
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()

		mu.Lock()
		wall = wall.Add(-5 * time.Minute) // NTP stepped wall clock backward!
		mono = 30 * time.Second           // Monotonic elapsed reached TTL.
		mu.Unlock()

		if err := b.CheckActive(); err == nil || envelope.As(err).Code != envelope.CodeLeaseExpired {
			t.Fatalf("after mono advance CheckActive = %v, want lease_expired", err)
		}
		if _, err := b.OpenService(context.Background(), "shell:getprop ro.product.model"); err == nil || envelope.As(err).Code != envelope.CodeLeaseExpired {
			t.Fatalf("after mono advance OpenService = %v, want lease_expired", err)
		}
	})
}
