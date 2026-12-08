package provider_test

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/isolation"
	"github.com/loaful/device-slot/internal/lock"
	"github.com/loaful/device-slot/internal/provider"
	"github.com/loaful/device-slot/internal/tunnel"
)

func TestSecondPoolServeRefusedViaServeLockAndLocklessHostSock(t *testing.T) {
	fakeADB := startFakeADBUpstream(t)

	// 1. Live daemon holding serve.lock refuses a second daemon on the same stateDir
	// without unlinking serve.lock or host.sock.
	t.Run("serve_lock_refuses_second_daemon", func(t *testing.T) {
		stateDir := shortTempDir(t, "ds-hyg1-")
		d1, err := provider.NewDaemon(provider.DaemonConfig{
			StateDir:     stateDir,
			HostID:       "mac-hyg-1",
			DialUpstream: fakeADB.Dialer(),
		})
		if err != nil {
			t.Fatalf("d1 NewDaemon: %v", err)
		}
		if err := d1.Start(context.Background()); err != nil {
			_ = d1.Close()
			t.Fatalf("d1 Start: %v", err)
		}
		defer d1.Close()

		d2, err := provider.NewDaemon(provider.DaemonConfig{
			StateDir:     stateDir,
			HostID:       "mac-hyg-1",
			DialUpstream: fakeADB.Dialer(),
		})
		if err == nil {
			_ = d2.Close()
			t.Fatalf("second NewDaemon succeeded while first held serve.lock")
		}
		if envelope.As(err).Code != envelope.CodeResourceLocked {
			t.Fatalf("second NewDaemon err = %v, want resource_locked", err)
		}
		// Confirm d1's host.sock is still live and answers status.
		if _, err := provider.CallHostControl(context.Background(), d1.ControlSocketPath(), provider.HostControlReq{Op: "status"}); err != nil {
			t.Fatalf("d1 host.sock broken after refused second daemon: %v", err)
		}
	})

	// 2. When serve.lock is already held on a fresh stateDir, NewDaemon fails BEFORE
	// creating host_key.json or touching host.sock.
	t.Run("serve_lock_taken_before_identity", func(t *testing.T) {
		stateDir := shortTempDir(t, "ds-hyg2-")
		held, err := lock.TryAcquireServe(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer held.Release()

		if d, err := provider.NewDaemon(provider.DaemonConfig{
			StateDir:     stateDir,
			HostID:       "should-not-write",
			DialUpstream: fakeADB.Dialer(),
		}); err == nil {
			_ = d.Close()
			t.Fatalf("NewDaemon succeeded despite held serve.lock")
		} else if envelope.As(err).Code != envelope.CodeResourceLocked {
			t.Fatalf("got %v, want resource_locked", err)
		}
		if _, err := os.Stat(filepath.Join(stateDir, "provider", "host_key.json")); !os.IsNotExist(err) {
			t.Fatalf("refused NewDaemon created host_key.json: %v", err)
		}
	})

	// 3. A connectable lockless host.sock (e.g., older binary without serve.lock)
	// MUST be refused and NEVER unlinked or reclaimed.
	t.Run("connectable_lockless_host_sock_refused_never_unlinked", func(t *testing.T) {
		stateDir := shortTempDir(t, "ds-hyg3-")
		sockPath := provider.HostControlSocket(stateDir)
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		accepted := make(chan struct{}, 4)
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				_ = c.Close()
				select {
				case accepted <- struct{}{}:
				default:
				}
			}
		}()

		if d, err := provider.NewDaemon(provider.DaemonConfig{
			StateDir:     stateDir,
			HostID:       "should-not-overwrite",
			DialUpstream: fakeADB.Dialer(),
		}); err == nil {
			_ = d.Close()
			t.Fatalf("NewDaemon reclaimed a live lockless host.sock")
		} else if envelope.As(err).Code != envelope.CodeResourceLocked {
			t.Fatalf("got %v, want resource_locked", err)
		}
		if _, err := os.Stat(filepath.Join(stateDir, "provider", "host_key.json")); !os.IsNotExist(err) {
			t.Fatalf("refused daemon wrote host_key.json despite live lockless host.sock")
		}
		// Original socket must still exist and accept new connections!
		conn, err := net.DialTimeout("unix", sockPath, time.Second)
		if err != nil {
			t.Fatalf("original lockless host.sock was unlinked or broken: %v", err)
		}
		_ = conn.Close()
	})

	// 4. A dead/stale unconnectable host.sock IS safely replaced.
	t.Run("stale_unconnectable_host_sock_cleaned", func(t *testing.T) {
		stateDir := shortTempDir(t, "ds-hyg4-")
		sockPath := provider.HostControlSocket(stateDir)
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatal(err)
		}
		// Close without removing socket path (on Go UnixListener SetUnlinkOnClose(false)).
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		_ = ln.Close()

		d, err := provider.NewDaemon(provider.DaemonConfig{
			StateDir:     stateDir,
			HostID:       "mac-stale-ok",
			DialUpstream: fakeADB.Dialer(),
		})
		if err != nil {
			t.Fatalf("NewDaemon over stale host.sock: %v", err)
		}
		if err := d.Start(context.Background()); err != nil {
			_ = d.Close()
			t.Fatalf("Start over stale host.sock: %v", err)
		}
		defer d.Close()
	})

	// 5. Non-socket host.sock (regular file and symlink) MUST be refused and
	// left untouched on disk.
	t.Run("non_socket_host_sock_refused_and_untouched", func(t *testing.T) {
		stateDir := shortTempDir(t, "ds-hyg5-")
		sockPath := provider.HostControlSocket(stateDir)
		if err := os.WriteFile(sockPath, []byte("precious"), 0o600); err != nil {
			t.Fatal(err)
		}
		if d, err := provider.NewDaemon(provider.DaemonConfig{
			StateDir:     stateDir,
			HostID:       "should-not-overwrite-file",
			DialUpstream: fakeADB.Dialer(),
		}); err == nil {
			_ = d.Close()
			t.Fatalf("NewDaemon accepted regular file at host.sock")
		} else if envelope.As(err).Code != envelope.CodeResourceLocked {
			t.Fatalf("regular file host.sock = %v, want resource_locked", err)
		}
		got, err := os.ReadFile(sockPath)
		if err != nil || string(got) != "precious" {
			t.Fatalf("regular file host.sock modified: (%q, %v)", string(got), err)
		}

		// Symlink pointing elsewhere must also be refused without following.
		symDir := shortTempDir(t, "ds-hyg5s-")
		target := filepath.Join(symDir, "target.txt")
		if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		symSock := provider.HostControlSocket(symDir)
		if err := os.Symlink(target, symSock); err != nil {
			t.Fatal(err)
		}
		if err := provider.CheckHostControlSocketFree(symSock); err == nil || envelope.As(err).Code != envelope.CodeResourceLocked {
			t.Fatalf("symlink host.sock = %v, want resource_locked", err)
		}
		if _, err := os.Lstat(symSock); err != nil {
			t.Fatalf("symlink host.sock was removed: %v", err)
		}
	})

	// 6. Close() on a Daemon whose Start() refused a newly appeared live
	// lockless host.sock MUST release serve.lock without unlinking the
	// incumbent's live socket (S3).
	t.Run("close_after_start_refusal_never_unlinks_incumbent_socket", func(t *testing.T) {
		stateDir := shortTempDir(t, "ds-hyg6-")
		d, err := provider.NewDaemon(provider.DaemonConfig{
			StateDir:     stateDir,
			HostID:       "mac-late-incumbent",
			DialUpstream: fakeADB.Dialer(),
		})
		if err != nil {
			t.Fatalf("NewDaemon: %v", err)
		}
		sockPath := provider.HostControlSocket(stateDir)
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			_ = d.Close()
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				_ = c.Close()
			}
		}()

		if err := d.Start(context.Background()); err == nil || envelope.As(err).Code != envelope.CodeResourceLocked {
			_ = d.Close()
			t.Fatalf("Start with newly appeared live host.sock = %v, want resource_locked", err)
		}
		if err := d.Close(); err != nil {
			t.Fatalf("Close after refused Start: %v", err)
		}
		conn, err := net.DialTimeout("unix", sockPath, time.Second)
		if err != nil {
			t.Fatalf("Close() unlinked incumbent live host.sock: %v", err)
		}
		_ = conn.Close()
	})
}

func TestApprovalExpiryChecksBothWallAndMonotonicClocks(t *testing.T) {
	_, hostPriv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	callerEph, err := tunnel.GenerateX25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	baseGrant := provider.GrantTuple{
		HostID:        "mac-clock-1",
		Slot:          "SER1",
		Executor:      "iso-ci",
		TrustMode:     string(isolation.TrustIsolatedNetwork),
		CallerLabel:   tunnel.UnverifiedDisklessLabel,
		Profile:       adbproto.ProfileFull,
		Capabilities:  tunnel.Capabilities{Profile: adbproto.ProfileFull, NonRenewable: true},
		TTLSec:        120,
		ExpiresAtUnix: time.Date(2026, 12, 7, 12, 2, 0, 0, time.UTC).Unix(),
		NonRenewable:  true,
	}

	for _, tc := range []struct {
		name  string
		shift func(wall *time.Time, mono *time.Duration)
	}{
		{
			name: "wall_clock_jumps_past_ttl_while_monotonic_frozen",
			shift: func(wall *time.Time, _ *time.Duration) {
				*wall = wall.Add(61 * time.Second)
			},
		},
		{
			name: "monotonic_advances_past_ttl_while_wall_steps_backward",
			shift: func(wall *time.Time, mono *time.Duration) {
				*wall = wall.Add(-10 * time.Minute)
				*mono = 61 * time.Second
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			wall := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
			mono := time.Duration(0)
			am := provider.NewApprovalManagerWithClocks(
				func() time.Time {
					mu.Lock()
					defer mu.Unlock()
					return wall
				},
				func() time.Duration {
					mu.Lock()
					defer mu.Unlock()
					return mono
				},
				3,
				60*time.Second,
			)
			_, pa, err := am.Create(hostPriv, callerEph.PublicKey().Bytes(), baseGrant, "", tunnel.MuxYamux)
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			if len(am.List()) != 1 {
				t.Fatalf("expected 1 pending approval before shift, got %d", len(am.List()))
			}

			mu.Lock()
			tc.shift(&wall, &mono)
			mu.Unlock()

			if got := am.List(); len(got) != 0 {
				t.Fatalf("%s: List returned %d pending approvals after expiry", tc.name, len(got))
			}
			if _, _, err := am.IssuePrompt(pa.RequestID); err == nil || envelope.As(err).Code != envelope.CodeDeviceCodeExpired {
				t.Fatalf("%s: IssuePrompt = %v, want device_code_expired", tc.name, err)
			}
		})
	}
}
