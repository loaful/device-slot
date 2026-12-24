package lend_test

import (
	"context"
	"errors"
	"github.com/loaful/device-slot/internal/androidhost"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/leaseconn/leasetest"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/lock"
)

func TestOutgoingOfferLockLifecycleAndSecrets(t *testing.T) {
	stateDir := t.TempDir()
	otherStateDir := filepath.Join(t.TempDir(), "never-created")
	rid := "0123456789abcdef0123456789abcdef"
	otherRID := "fedcba9876543210fedcba9876543210"

	// Before acquire: returns false without creating directories.
	if active, err := lend.IsOutgoingOfferActive(otherStateDir, rid); err != nil || active {
		t.Fatalf("missing stateDir active=(%v, %v), want (false, nil)", active, err)
	}
	if _, err := os.Stat(otherStateDir); !os.IsNotExist(err) {
		t.Fatalf("IsOutgoingOfferActive created missing stateDir: %v", err)
	}

	release, err := lend.AcquireOutgoingOfferLock(context.Background(), stateDir, rid)
	if err != nil {
		t.Fatalf("AcquireOutgoingOfferLock: %v", err)
	}

	// Verify lock file is keyed by digest (raw rid absent), mode 0600, 0 bytes (zero secrets).
	lockName := lend.OutgoingOfferLockFilename(rid)
	if strings.Contains(lockName, rid) {
		t.Fatalf("lock filename %q leaked raw rid %q", lockName, rid)
	}
	lockPath := filepath.Join(lend.OutgoingOfferDir(stateDir), lockName)
	fi, err := os.Lstat(lockPath)
	if err != nil {
		t.Fatalf("stat outgoing lock %s: %v", lockPath, err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("outgoing lock mode = %04o, want 0600", fi.Mode().Perm())
	}
	if fi.Size() != 0 {
		t.Fatalf("outgoing lock size = %d bytes, want 0 (zero secrets)", fi.Size())
	}

	// Same stateDir + same rid => active + CodeLendOwnInvitation.
	if active, err := lend.IsOutgoingOfferActive(stateDir, rid); err != nil || !active {
		t.Fatalf("held lock active=(%v, %v), want (true, nil)", active, err)
	}
	ownErr := lend.CheckNotOwnInvitation(stateDir, rid)
	if ownErr == nil {
		t.Fatal("CheckNotOwnInvitation = nil, want CodeLendOwnInvitation")
	}
	ae := envelope.As(ownErr)
	if ae.Code != envelope.CodeLendOwnInvitation || ae.ExitStatus() != 6 {
		t.Fatalf("CheckNotOwnInvitation = (%s, exit %d), want (%s, exit 6)", ae.Code, ae.ExitStatus(), envelope.CodeLendOwnInvitation)
	}
	if !strings.Contains(ae.Hint, "这是你创建的邀请，请发给手机持有人") {
		t.Fatalf("CheckNotOwnInvitation hint = %q, want clear Chinese copy", ae.Hint)
	}

	// Different rid or different stateDir => not active.
	if active, err := lend.IsOutgoingOfferActive(stateDir, otherRID); err != nil || active {
		t.Fatalf("other rid active=(%v, %v), want (false, nil)", active, err)
	}
	if active, err := lend.IsOutgoingOfferActive(otherStateDir, rid); err != nil || active {
		t.Fatalf("other stateDir active=(%v, %v), want (false, nil)", active, err)
	}

	// After release: file unlinked and guard clears cleanly.
	release()
	release() // idempotent
	if _, err := os.Lstat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("outgoing lock file remained after release: %v", err)
	}
	if active, err := lend.IsOutgoingOfferActive(stateDir, rid); err != nil || active {
		t.Fatalf("after release active=(%v, %v), want (false, nil)", active, err)
	}
	if err := lend.CheckNotOwnInvitation(stateDir, rid); err != nil {
		t.Fatalf("CheckNotOwnInvitation after release = %v, want nil", err)
	}
}

func TestOutgoingOfferLockChecksLiveFlockNotFilePresence(t *testing.T) {
	stateDir := t.TempDir()
	rid := "11112222333344445555666677778888"

	// Simulate a stale lock file left behind after a hard SIGKILL crash (no live flock).
	dir := lend.OutgoingOfferDir(stateDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stalePath := filepath.Join(dir, lend.OutgoingOfferLockFilename(rid))
	if err := os.WriteFile(stalePath, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if active, err := lend.IsOutgoingOfferActive(stateDir, rid); err != nil || active {
		t.Fatalf("stale unlocked file active=(%v, %v), want (false, nil)", active, err)
	}
	if err := lend.CheckNotOwnInvitation(stateDir, rid); err != nil {
		t.Fatalf("stale unlocked file returned error %v, want nil", err)
	}
}

func TestOutgoingOfferLockDistinctFromOwnerRIDDedupLock(t *testing.T) {
	stateDir := t.TempDir()
	rid := "aaaabbbbccccddddeeeeffff00001111"

	// Holding the owner-side rid dedup lock must NEVER trigger the outgoing-offer guard.
	ownerHandle, err := lock.TryAcquireNamed(lend.LendDir(stateDir), lend.RIDLockFilename(rid), "owner rid lock")
	if err != nil {
		t.Fatalf("acquire owner rid lock: %v", err)
	}
	defer ownerHandle.Release()

	if active, err := lend.IsOutgoingOfferActive(stateDir, rid); err != nil || active {
		t.Fatalf("owner rid lock triggered outgoing guard: (%v, %v)", active, err)
	}
	if err := lend.CheckNotOwnInvitation(stateDir, rid); err != nil {
		t.Fatalf("owner rid lock triggered CheckNotOwnInvitation: %v", err)
	}
}

func TestOutgoingOfferLockConcurrentCleanupProbeReacquire(t *testing.T) {
	stateDir := t.TempDir()
	rid := "1234567890abcdef1234567890abcdef"

	var stop atomic.Bool
	var probeErr atomic.Value
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				if _, err := lend.IsOutgoingOfferActive(stateDir, rid); err != nil {
					probeErr.CompareAndSwap(nil, err)
					return
				}
				time.Sleep(time.Millisecond)
			}
		}()
	}

	for i := 0; i < 30; i++ {
		rel, err := lend.AcquireOutgoingOfferLock(context.Background(), stateDir, rid)
		if err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("iter %d AcquireOutgoingOfferLock: %v", i, err)
		}
		active, err := lend.IsOutgoingOfferActive(stateDir, rid)
		if err != nil || !active {
			rel()
			stop.Store(true)
			wg.Wait()
			t.Fatalf("iter %d while held: active=(%v, %v), want (true, nil)", i, active, err)
		}
		rel()
	}
	stop.Store(true)
	wg.Wait()
	if err, _ := probeErr.Load().(error); err != nil {
		t.Fatalf("concurrent IsOutgoingOfferActive failed: %v", err)
	}
	if active, err := lend.IsOutgoingOfferActive(stateDir, rid); err != nil || active {
		t.Fatalf("after concurrent churn: active=(%v, %v), want (false, nil)", active, err)
	}
}

type noopControlHandle struct{}

func (noopControlHandle) Close() error { return nil }

func TestRunWorkerRefusesOwnInvitationBeforeBrokerDial(t *testing.T) {
	var hostDials atomic.Int32
	_, brokerURL := startLoopbackBroker(t, nil, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/v1/lend") && r.URL.Query().Get("role") == "host" {
				hostDials.Add(1)
			}
			next.ServeHTTP(w, r)
		})
	})

	stateDir := t.TempDir()
	otherStateDir := t.TempDir()
	now := time.Now()
	sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	releaseOutgoing, err := lend.AcquireOutgoingOfferLock(context.Background(), stateDir, sec.RID)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseOutgoing()

	waiting := make(chan struct{}, 1)
	offer, err := lend.NewCallerOffer(sec, lend.RightsInfo, 5*time.Minute, "", lend.CallerOfferOptions{
		OnWaiting: func() {
			select {
			case waiting <- struct{}{}:
			default:
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	offerCtx, cancelOffer := context.WithCancel(context.Background())
	defer cancelOffer()
	go func() {
		_, _ = offer.WaitForGrant(offerCtx, nil)
	}()
	select {
	case <-waiting:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for caller offer")
	}

	dummyCfg := func(dir string) lend.WorkerConfig {
		return lend.WorkerConfig{
			HostDriver:        androidhost.Driver{},
			OpenLease:         leasetest.Open,
			StateDir:          dir,
			ConfiguredBrokers: []string{brokerURL},
			DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return nil, nil },
			DialUpstream: func(context.Context) (net.Conn, error) {
				return nil, envelope.New(envelope.CodeAdbUnavailable, "unused")
			},
			StartControl: func(string, string, uint64, func(envelope.Code) error) (lend.ControlHandle, error) {
				return noopControlHandle{}, nil
			},
			Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{Action: lend.ActionCancel}, nil
			}),
		}
	}

	// RunWorker in the SAME stateDir must refuse before any broker dial.
	_, err = lend.RunWorker(context.Background(), sec.Invitation(), dummyCfg(stateDir))
	if err == nil || envelope.As(err).Code != envelope.CodeLendOwnInvitation {
		t.Fatalf("RunWorker same stateDir err = %v, want %s", err, envelope.CodeLendOwnInvitation)
	}
	if got := hostDials.Load(); got != 0 {
		t.Fatalf("broker saw %d role=host dials on own invitation, want 0", got)
	}

	// Another stateDir can still dial the waiting rid (proving rid stayed waiting).
	ws, err := lend.DialLendHost(context.Background(), sec.Invitation(), []string{brokerURL}, time.Now(), nil)
	if err != nil {
		t.Fatalf("other stateDir DialLendHost failed (rid did not stay waiting): %v", err)
	}
	_ = ws.CloseNow()
	if got := hostDials.Load(); got != 1 {
		t.Fatalf("expected 1 role=host dial from other stateDir, got %d", got)
	}
	_ = otherStateDir
}

func TestLendDialErrorMapping409_429_404_LocalDuplicateAndRateLimitBackoff(t *testing.T) {
	t.Run("distinct_enums_for_409_429_404_and_local_duplicate", func(t *testing.T) {
		var status atomic.Int32
		_, brokerURL := startLoopbackBroker(t, nil, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/v1/lend") && r.URL.Query().Get("role") == "host" {
					code := int(status.Load())
					if code == http.StatusTooManyRequests {
						w.Header().Set("Retry-After", "3600")
					}
					http.Error(w, "injected status", code)
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}

		// 409 -> lend_route_occupied (no "繁忙"/"busy")
		status.Store(http.StatusConflict)
		_, err409 := lend.DialLendHost(context.Background(), sec.Invitation(), []string{brokerURL}, time.Now(), nil)
		ae409 := envelope.As(err409)
		if ae409.Code != envelope.CodeLendRouteOccupied {
			t.Fatalf("409 code = %s, want %s", ae409.Code, envelope.CodeLendRouteOccupied)
		}
		if strings.Contains(ae409.Message, "繁忙") || strings.Contains(strings.ToLower(ae409.Message), "busy") {
			t.Fatalf("409 message must not mention busy/繁忙: %q", ae409.Message)
		}

		// 429 -> broker_rate_limited with bounded retry_after_ms (no "occupied"/"占用")
		status.Store(http.StatusTooManyRequests)
		_, err429 := lend.DialLendHost(context.Background(), sec.Invitation(), []string{brokerURL}, time.Now(), nil)
		ae429 := envelope.As(err429)
		if ae429.Code != envelope.CodeBrokerRateLimited {
			t.Fatalf("429 code = %s, want %s", ae429.Code, envelope.CodeBrokerRateLimited)
		}
		if strings.Contains(ae429.Message, "占用") || strings.Contains(strings.ToLower(ae429.Message), "occupied") {
			t.Fatalf("429 message must not mention occupied/占用: %q", ae429.Message)
		}
		det, ok := ae429.Details.(map[string]any)
		if !ok {
			t.Fatalf("429 details = %T, want map[string]any with bounded retry_after_ms", ae429.Details)
		}
		ms, _ := det["retry_after_ms"].(int64)
		if ms <= 0 || ms > 2000 {
			t.Fatalf("429 retry_after_ms = %d, want bounded in (0, 2000]", ms)
		}

		// 404 -> not_found
		status.Store(http.StatusNotFound)
		_, err404 := lend.DialLendHost(context.Background(), sec.Invitation(), []string{brokerURL}, time.Now(), nil)
		ae404 := envelope.As(err404)
		if ae404.Code != envelope.CodeNotFound {
			t.Fatalf("404 code = %s, want %s", ae404.Code, envelope.CodeNotFound)
		}

		// Local duplicate -> resource_locked with IsRIDLocked(err) == true
		stateDir := t.TempDir()
		ownerLock, err := lock.TryAcquireNamed(lend.LendDir(stateDir), lend.RIDLockFilename(sec.RID), "already open")
		if err != nil {
			t.Fatal(err)
		}
		defer ownerLock.Release()
		_, errDup := lend.RunWorker(context.Background(), sec.Invitation(), lend.WorkerConfig{
			HostDriver:        androidhost.Driver{},
			OpenLease:         leasetest.Open,
			StateDir:          stateDir,
			ConfiguredBrokers: []string{brokerURL},
			DiscoverDevices:   func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return nil, nil },
			DialUpstream: func(context.Context) (net.Conn, error) {
				return nil, envelope.New(envelope.CodeAdbUnavailable, "unused")
			},
			StartControl: func(string, string, uint64, func(envelope.Code) error) (lend.ControlHandle, error) {
				return noopControlHandle{}, nil
			},
			Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{Action: lend.ActionCancel}, nil
			}),
		})
		aeDup := envelope.As(errDup)
		if aeDup.Code != envelope.CodeResourceLocked || !lend.IsRIDLocked(errDup) {
			t.Fatalf("local duplicate = (%s, IsRIDLocked=%v), want (resource_locked, true)", aeDup.Code, lend.IsRIDLocked(errDup))
		}

		// Confirm all 4 enums are pairwise distinct.
		seen := map[envelope.Code]bool{ae409.Code: true, ae429.Code: true, ae404.Code: true, aeDup.Code: true}
		if len(seen) != 4 {
			t.Fatalf("expected 4 distinct error codes, got %v", seen)
		}
	})

	t.Run("host_worker_bounded_backoff_on_429_and_no_retry_on_409", func(t *testing.T) {
		var dials atomic.Int32
		var mode atomic.Int32 // 1 = persistent 429, 2 = 2x 429 then 404, 3 = 409
		_, brokerURL := startLoopbackBroker(t, nil, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/v1/lend") && r.URL.Query().Get("role") == "host" {
					n := dials.Add(1)
					switch mode.Load() {
					case 1:
						w.Header().Set("Retry-After", "60")
						http.Error(w, "rate limited", http.StatusTooManyRequests)
						return
					case 2:
						if n <= 2 {
							http.Error(w, "rate limited", http.StatusTooManyRequests)
							return
						}
						http.Error(w, "gone", http.StatusNotFound)
						return
					case 3:
						http.Error(w, "occupied", http.StatusConflict)
						return
					}
				}
				next.ServeHTTP(w, r)
			})
		})
		sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		mkCfg := func() lend.WorkerConfig {
			return lend.WorkerConfig{
				HostDriver:              androidhost.Driver{},
				OpenLease:               leasetest.Open,
				StateDir:                t.TempDir(),
				ConfiguredBrokers:       []string{brokerURL},
				RateLimitMaxRetries:     2,
				RateLimitInitialBackoff: 10 * time.Millisecond,
				RateLimitMaxBackoff:     25 * time.Millisecond,
				DiscoverDevices:         func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return nil, nil },
				DialUpstream: func(context.Context) (net.Conn, error) {
					return nil, envelope.New(envelope.CodeAdbUnavailable, "unused")
				},
				StartControl: func(string, string, uint64, func(envelope.Code) error) (lend.ControlHandle, error) {
					return noopControlHandle{}, nil
				},
				Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
					return lend.ConsentSelection{Action: lend.ActionCancel}, nil
				}),
			}
		}

		// Persistent 429 stops after bounded retries (1 initial + 2 retries = 3 dials).
		mode.Store(1)
		dials.Store(0)
		start := time.Now()
		_, err = lend.RunWorker(context.Background(), sec.Invitation(), mkCfg())
		if envelope.As(err).Code != envelope.CodeBrokerRateLimited {
			t.Fatalf("persistent 429 err = %v, want %s", err, envelope.CodeBrokerRateLimited)
		}
		if got := dials.Load(); got != 3 {
			t.Fatalf("persistent 429 dials = %d, want 3 (bounded retries)", got)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("persistent 429 backoff exceeded bound: %v", elapsed)
		}

		// Transient 429 (2x) then 404 reaches attempt 3 after backoff.
		mode.Store(2)
		dials.Store(0)
		_, err = lend.RunWorker(context.Background(), sec.Invitation(), mkCfg())
		if envelope.As(err).Code != envelope.CodeNotFound {
			t.Fatalf("transient 429 -> 404 err = %v, want not_found", err)
		}
		if got := dials.Load(); got != 3 {
			t.Fatalf("transient 429 dials = %d, want 3", got)
		}

		// 409 must NOT retry on host side (single dial).
		mode.Store(3)
		dials.Store(0)
		_, err = lend.RunWorker(context.Background(), sec.Invitation(), mkCfg())
		if envelope.As(err).Code != envelope.CodeLendRouteOccupied {
			t.Fatalf("409 err = %v, want %s", err, envelope.CodeLendRouteOccupied)
		}
		if got := dials.Load(); got != 1 {
			t.Fatalf("409 host dials = %d, want 1 (no retry)", got)
		}
	})

	t.Run("caller_reentry_retries_429_with_bounded_backoff", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		dropFirst := make(chan struct{})
		var callerDials atomic.Int32
		_, brokerURL := startLoopbackBroker(t, nil, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/v1/lend") && r.URL.Query().Get("role") == "caller" {
					n := callerDials.Add(1)
					switch n {
					case 1:
						ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
							CompressionMode:    websocket.CompressionDisabled,
							InsecureSkipVerify: true,
						})
						if err != nil {
							return
						}
						defer ws.CloseNow()
						select {
						case <-dropFirst:
							_ = ws.Close(websocket.StatusGoingAway, "recycle")
						case <-ctx.Done():
						}
						return
					case 2:
						w.Header().Set("Retry-After", "60")
						http.Error(w, "rate limited", http.StatusTooManyRequests)
						return
					case 3:
						http.Error(w, "route occupied", http.StatusConflict)
						return
					default:
						next.ServeHTTP(w, r)
						return
					}
				}
				next.ServeHTTP(w, r)
			})
		})

		sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		waitingCh := make(chan struct{}, 8)
		offer, err := lend.NewCallerOffer(sec, lend.RightsInfo, 5*time.Minute, "", lend.CallerOfferOptions{
			OnWaiting:               func() { waitingCh <- struct{}{} },
			ReconnectInitialBackoff: 10 * time.Millisecond,
			ReconnectMaxBackoff:     30 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			_, _ = offer.WaitForGrant(ctx, nil)
		}()

		select {
		case <-waitingCh:
		case <-ctx.Done():
			t.Fatal("timed out waiting for attempt 0")
		}
		close(dropFirst)

		// Must recover after 429 (with Retry-After clamped to 30ms) + 409 re-entry!
		select {
		case <-waitingCh:
		case <-ctx.Done():
			t.Fatalf("caller re-entry did not recover after 429 + 409 (dials=%d)", callerDials.Load())
		}
		if got := callerDials.Load(); got < 4 {
			t.Fatalf("expected >=4 caller dials across 429 + 409 re-entry, got %d", got)
		}
	})

	t.Run("retry_after_overflow_and_huge_digits_clamp_to_max", func(t *testing.T) {
		var hdr atomic.Value
		_, brokerURL := startLoopbackBroker(t, nil, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/v1/lend") && r.URL.Query().Get("role") == "host" {
					w.Header().Set("Retry-After", hdr.Load().(string))
					http.Error(w, "rate limited", http.StatusTooManyRequests)
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		for _, val := range []string{"9223372037", "99999999999999999999999999"} {
			hdr.Store(val)
			_, derr := lend.DialLendHost(context.Background(), sec.Invitation(), []string{brokerURL}, time.Now(), nil)
			ae := envelope.As(derr)
			if ae.Code != envelope.CodeBrokerRateLimited {
				t.Fatalf("Retry-After=%s code=%s, want %s", val, ae.Code, envelope.CodeBrokerRateLimited)
			}
			det, _ := ae.Details.(map[string]any)
			ms, _ := det["retry_after_ms"].(int64)
			if ms != 2000 {
				t.Fatalf("Retry-After=%s retry_after_ms=%d, want 2000 (clamped max)", val, ms)
			}
		}
	})

	t.Run("caller_reentry_429_without_retry_after_uses_default_floor", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		dropFirst := make(chan struct{})
		var callerDials atomic.Int32
		var t429, tAfter429 atomic.Int64
		_, brokerURL := startLoopbackBroker(t, nil, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/v1/lend") && r.URL.Query().Get("role") == "caller" {
					n := callerDials.Add(1)
					switch n {
					case 1:
						ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
							CompressionMode:    websocket.CompressionDisabled,
							InsecureSkipVerify: true,
						})
						if err != nil {
							return
						}
						defer ws.CloseNow()
						select {
						case <-dropFirst:
							_ = ws.Close(websocket.StatusGoingAway, "recycle")
						case <-ctx.Done():
						}
						return
					case 2:
						// No Retry-After header: must apply defaultRateLimitRetryAfter (250ms) floor, not 5ms initial backoff.
						t429.Store(time.Now().UnixNano())
						http.Error(w, "rate limited", http.StatusTooManyRequests)
						return
					case 3:
						tAfter429.Store(time.Now().UnixNano())
						next.ServeHTTP(w, r)
						return
					default:
						next.ServeHTTP(w, r)
						return
					}
				}
				next.ServeHTTP(w, r)
			})
		})

		sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		waitingCh := make(chan struct{}, 8)
		offer, err := lend.NewCallerOffer(sec, lend.RightsInfo, 5*time.Minute, "", lend.CallerOfferOptions{
			OnWaiting:               func() { waitingCh <- struct{}{} },
			ReconnectInitialBackoff: 5 * time.Millisecond,
			ReconnectMaxBackoff:     350 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			_, _ = offer.WaitForGrant(ctx, nil)
		}()

		<-waitingCh
		close(dropFirst)
		select {
		case <-waitingCh:
		case <-ctx.Done():
			t.Fatal("caller did not recover after 429 without Retry-After")
		}
		waited := time.Duration(tAfter429.Load() - t429.Load())
		if waited < 200*time.Millisecond || waited > 600*time.Millisecond {
			t.Fatalf("caller 429 wait without Retry-After = %v, want in [200ms, 600ms] (default 250ms floor)", waited)
		}
	})

	t.Run("host_worker_cancel_during_429_backoff_returns_context_canceled", func(t *testing.T) {
		var dials atomic.Int32
		firstDialed := make(chan struct{}, 1)
		_, brokerURL := startLoopbackBroker(t, nil, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/v1/lend") && r.URL.Query().Get("role") == "host" {
					dials.Add(1)
					select {
					case firstDialed <- struct{}{}:
					default:
					}
					w.Header().Set("Retry-After", "2")
					http.Error(w, "rate limited", http.StatusTooManyRequests)
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
				HostDriver:              androidhost.Driver{},
				OpenLease:               leasetest.Open,
				StateDir:                t.TempDir(),
				ConfiguredBrokers:       []string{brokerURL},
				RateLimitMaxRetries:     2,
				RateLimitInitialBackoff: 500 * time.Millisecond,
				RateLimitMaxBackoff:     1 * time.Second,
				DiscoverDevices:         func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) { return nil, nil },
				DialUpstream: func(context.Context) (net.Conn, error) {
					return nil, envelope.New(envelope.CodeAdbUnavailable, "unused")
				},
				StartControl: func(string, string, uint64, func(envelope.Code) error) (lend.ControlHandle, error) {
					return noopControlHandle{}, nil
				},
				Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
					return lend.ConsentSelection{Action: lend.ActionCancel}, nil
				}),
			})
			errCh <- werr
		}()

		select {
		case <-firstDialed:
		case <-time.After(2 * time.Second):
			cancel()
			t.Fatal("timed out waiting for first 429 host dial")
		}
		time.Sleep(40 * time.Millisecond)
		cancel()

		select {
		case werr := <-errCh:
			if !errors.Is(werr, context.Canceled) {
				t.Fatalf("RunWorker cancelled during 429 backoff returned %v, want context.Canceled", werr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("RunWorker did not return promptly on cancel during 429 backoff")
		}
		if got := dials.Load(); got != 1 {
			t.Fatalf("cancelled 429 backoff dials = %d, want 1", got)
		}
	})
}
