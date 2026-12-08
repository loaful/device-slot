package adbadapter

import (
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
)

func TestStartFailsClosedOnEmptyUnknownOrMismatchedProfile(t *testing.T) {
	fake := startFakeDeviceServer(t, "INFO01", "OTHER99")
	stateDir := shortTempDir(t, "dsa-*")
	revRoot := shortTempDir(t, "dsr-*")
	bridge, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID:     "sl-info-mismatch",
			Slot:        fake.leasedSerial,
			Serial:      fake.leasedSerial,
			Fence:       1,
			Profile:     adbproto.ProfileInfo,
			ExpiresAt:   time.Now().Add(time.Minute),
			TransportID: 7,
		},
		Policy:        adbproto.InfoPolicy(),
		DialUpstream:  fake.dialer(),
		RevSocketRoot: revRoot,
	})
	if err != nil {
		t.Fatalf("adbbridge.New: %v", err)
	}
	defer func() { _ = bridge.Close() }()

	cases := []struct {
		name   string
		policy adbproto.Policy
	}{
		{name: "empty_profile", policy: adbproto.Policy{}},
		{name: "unknown_profile", policy: adbproto.Policy{Profile: adbproto.Profile("admin")}},
		{name: "mismatched_profile", policy: adbproto.FullPolicy()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, err := Start(Config{
				StateDir: stateDir,
				Session:  bridge,
				Policy:   tc.policy,
			})
			if err == nil {
				_ = srv.Close()
				t.Fatalf("Start unexpectedly succeeded for %s", tc.name)
			}
			if envelope.As(err).Code != envelope.CodeInvalidInput {
				t.Fatalf("code = %s, want %s (err=%v)", envelope.As(err).Code, envelope.CodeInvalidInput, err)
			}
		})
	}
}

func TestProfileInfoRealADBEnforcesReadOnlyInfo(t *testing.T) {
	adbBin := requireRealADB(t)
	fake := startFakeDeviceServer(t, "INFO02", "OTHER99")
	stateDir := shortTempDir(t, "dsa-*")
	revRoot := shortTempDir(t, "dsr-*")

	pol := adbproto.InfoPolicy()
	bridge, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID:     "sl-info-real",
			Slot:        fake.leasedSerial,
			Serial:      fake.leasedSerial,
			Fence:       1,
			Profile:     adbproto.ProfileInfo,
			ExpiresAt:   time.Now().Add(time.Minute),
			TransportID: 7,
		},
		Policy:        pol,
		DialUpstream:  fake.dialer(),
		RevSocketRoot: revRoot,
	})
	if err != nil {
		t.Fatalf("adbbridge.New: %v", err)
	}
	defer func() { _ = bridge.Close() }()

	srv, err := Start(Config{
		StateDir: stateDir,
		Session:  bridge,
		Policy:   pol,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Close() }()

	// 1. adb devices shows only the leased serial.
	code, out, stderr, _ := runADB(t, adbBin, srv.ADBServerSocketEnv(), fake.leasedSerial, 5*time.Second, "devices")
	if code != 0 || !strings.Contains(out, fake.leasedSerial+"\tdevice") || strings.Contains(out, fake.otherSerial) {
		t.Fatalf("adb devices code=%d out=%q err=%q", code, out, stderr)
	}

	// 2. adb get-state succeeds via host-built DeviceInfo.
	code, out, stderr, _ = runADB(t, adbBin, srv.ADBServerSocketEnv(), fake.leasedSerial, 5*time.Second, "get-state")
	if code != 0 || strings.TrimSpace(out) != "device" {
		t.Fatalf("adb get-state code=%d out=%q err=%q", code, out, stderr)
	}

	// 3. adb shell getprop ro.product.model succeeds using static host-built key.
	code, out, stderr, _ = runADB(t, adbBin, srv.ADBServerSocketEnv(), fake.leasedSerial, 5*time.Second, "shell", "getprop", "ro.product.model")
	if code != 0 || !strings.Contains(out, "getprop ro.product.model") {
		t.Fatalf("adb shell getprop ro.product.model code=%d out=%q err=%q", code, out, stderr)
	}

	// 4. Arbitrary shell command is refused.
	code, out, stderr, _ = runADB(t, adbBin, srv.ADBServerSocketEnv(), fake.leasedSerial, 5*time.Second, "shell", "id")
	if code == 0 {
		t.Fatalf("adb shell id unexpectedly succeeded: out=%q err=%q", out, stderr)
	}

	// 5. adb forward is refused.
	code, out, stderr, _ = runADB(t, adbBin, srv.ADBServerSocketEnv(), fake.leasedSerial, 5*time.Second, "forward", "tcp:0", "tcp:8080")
	if code == 0 {
		t.Fatalf("adb forward unexpectedly succeeded under ProfileInfo: out=%q err=%q", out, stderr)
	}

	// 6. adb reverse is refused.
	code, out, stderr, _ = runADB(t, adbBin, srv.ADBServerSocketEnv(), fake.leasedSerial, 5*time.Second, "reverse", "tcp:8080", "tcp:8080")
	if code == 0 {
		t.Fatalf("adb reverse unexpectedly succeeded under ProfileInfo: out=%q err=%q", out, stderr)
	}
}
