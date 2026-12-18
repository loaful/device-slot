package lendui_test

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/lendui"
	"github.com/loaful/device-slot/internal/tunnel"
)

func harnessDevices(mode string) []lend.DeviceOption {
	switch mode {
	case "filtered-empty":
		return nil
	case "break-ui":
		// 24 devices across all 4 kinds, including a 96-character unbroken device name
		// and all badge states (ready, shutdown-boot, CLI-only, in-use, mutex-locked).
		longName := strings.Repeat("SuperLongUnbrokenHardwareModelName", 3)[:96]
		devs := make([]lend.DeviceOption, 0, 24)
		for i := 0; i < 6; i++ {
			d := lend.DeviceOption{
				Platform:    tunnel.PlatformAndroid,
				DeviceKind:  tunnel.DeviceKindPhysical,
				Serial:      fmt.Sprintf("USB-ANDROID-%02d", i+1),
				State:       "device",
				Model:       fmt.Sprintf("Pixel_9_Pro_%02d", i+1),
				OSVersion:   "Android 16",
				TransportID: uint64(i + 1),
			}
			if i == 0 {
				d.Model = longName
			} else if i == 4 {
				d.Busy = true
				d.BusyReason = "leased by peer"
			} else if i == 5 {
				d.State = "unauthorized"
			}
			devs = append(devs, d)
		}
		for i := 0; i < 6; i++ {
			d := lend.DeviceOption{
				Platform:    tunnel.PlatformAndroid,
				DeviceKind:  tunnel.DeviceKindEmulator,
				Serial:      fmt.Sprintf("emulator-%d", 5554+i*2),
				State:       "device",
				Model:       fmt.Sprintf("Pixel_API_36_%02d", i+1),
				OSVersion:   "Android 16",
				TransportID: uint64(20 + i),
			}
			if i == 5 {
				d.Busy = true
				d.BusyReason = "virtual_device_exclusive"
			}
			devs = append(devs, d)
		}
		for i := 0; i < 6; i++ {
			elig := hostcap.WDAEligible
			if i >= 4 {
				elig = hostcap.WDAUnsigned
			}
			devs = append(devs, lend.DeviceOption{
				Platform:       tunnel.PlatformIOS,
				DeviceKind:     tunnel.DeviceKindPhysical,
				Serial:         fmt.Sprintf("00008140-0011223344%02d", i+1),
				State:          "device",
				Model:          fmt.Sprintf("iPhone 17 Pro %02d", i+1),
				OSVersion:      "iOS 27.0",
				CoreDeviceID:   fmt.Sprintf("CORE-%02d", i+1),
				WDAEligibility: elig,
			})
		}
		for i := 0; i < 6; i++ {
			state := "booted"
			reqBoot := false
			elig := hostcap.WDAEligible
			if i >= 2 {
				state = "shutdown"
				reqBoot = true
			}
			if i == 5 {
				elig = hostcap.WDANotBuilt
			}
			devs = append(devs, lend.DeviceOption{
				Platform:       tunnel.PlatformIOS,
				DeviceKind:     tunnel.DeviceKindSimulator,
				Serial:         fmt.Sprintf("589C0CBE-9DBE-4537-8961-C899FAAA%04d", i+1),
				State:          state,
				Model:          fmt.Sprintf("iPhone 17 Sim %02d", i+1),
				OSVersion:      "iOS 27.0",
				DeviceSet:      "/tmp/sim-set",
				RequiresBoot:   reqBoot,
				WDAEligibility: elig,
			})
		}
		return devs
	default:
		// Representative 4-kind device bench covering every badge.
		return []lend.DeviceOption{
			{
				Platform:    tunnel.PlatformAndroid,
				DeviceKind:  tunnel.DeviceKindPhysical,
				Serial:      "R3CT100001",
				State:       "device",
				Model:       "Pixel 9 Pro",
				OSVersion:   "Android 16",
				TransportID: 1,
			},
			{
				Platform:    tunnel.PlatformAndroid,
				DeviceKind:  tunnel.DeviceKindEmulator,
				Serial:      "emulator-5554",
				State:       "device",
				Model:       "Pixel 9 API 36",
				OSVersion:   "Android 16",
				TransportID: 2,
			},
			{
				Platform:       tunnel.PlatformIOS,
				DeviceKind:     tunnel.DeviceKindPhysical,
				Serial:         "00008140-001122334455",
				State:          "device",
				Model:          "Lab iPhone 17 Pro",
				OSVersion:      "iOS 27.0",
				CoreDeviceID:   "CORE-1",
				WDAEligibility: hostcap.WDAUnsigned,
			},
			{
				Platform:       tunnel.PlatformIOS,
				DeviceKind:     tunnel.DeviceKindSimulator,
				Serial:         "589C0CBE-9DBE-4537-8961-C899FAAAF66C",
				State:          "shutdown",
				Model:          "iPhone 17 Pro Sim",
				OSVersion:      "iOS 27.0",
				DeviceSet:      "/tmp/sim-set",
				RequiresBoot:   true,
				WDAEligibility: hostcap.WDAEligible,
			},
			{
				Platform:    tunnel.PlatformAndroid,
				DeviceKind:  tunnel.DeviceKindEmulator,
				Serial:      "emulator-5556",
				State:       "device",
				Model:       "Tablet Emulator",
				OSVersion:   "Android 16",
				TransportID: 3,
				Busy:        true,
				BusyReason:  "virtual_device_exclusive",
			},
		}
	}
}

// TestLendUIPageHarness serves a real lendui.Server for Playwright browser
// viewport/a11y/CLS/break-ui tests when DEVICE_SLOT_LENDUI_HARNESS=1 is set.
func TestLendUIPageHarness(t *testing.T) {
	if os.Getenv("DEVICE_SLOT_LENDUI_HARNESS") != "1" {
		t.Skip("set DEVICE_SLOT_LENDUI_HARNESS=1 to run the lendui Playwright harness")
	}
	mode := os.Getenv("DEVICE_SLOT_LENDUI_HARNESS_MODE")
	now := time.Now().UTC()
	devs := harnessDevices(mode)
	platFilter := lend.PlatformFilterAll
	kindFilter := lend.KindFilterAny
	if mode == "filtered-empty" {
		platFilter = lend.PlatformFilterIOS
		kindFilter = lend.KindFilterPhysical
	}
	prompt := lend.ConsentPrompt{
		RID:               "0123456789abcdef0123456789abcdef",
		Broker:            "https://relay.example.test/slot",
		CallerFingerprint: "8f3c91a4b20e7d55",
		CallerLabel:       "[UNVERIFIED REMOTE CALLER]",
		RequestedRights:   lend.RightsDebug,
		PlatformFilter:    platFilter,
		KindFilter:        kindFilter,
		RequestedTTL:      15 * time.Minute,
		MaxGrantTTL:       30 * time.Minute,
		OfferExpiresAt:    now.Add(10 * time.Minute),
		AdvisoryCommand:   "device-slot ios info",
		Devices:           devs,
	}

	var (
		srv     *lendui.Server
		evMu    sync.Mutex
		printEv = func(line string) {
			evMu.Lock()
			fmt.Println(line)
			evMu.Unlock()
		}
	)

	var err error
	srv, err = lendui.Start(lendui.Config{
		Prompt:           prompt,
		KeepAwakeDefault: true,
		UnattendedPicker: &lendui.UnattendedPickerPolicy{Enabled: false},
		RefreshDevices: func(context.Context) ([]lend.DeviceOption, error) {
			return devs, nil
		},
		OnStop: func(context.Context) error {
			printEv("DS_LEND_EVENT=stop")
			srv.SetEnded(lend.CauseOwnerRevoked, "owner stopped", time.Now().UTC())
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	if mode == "active" {
		srv.SetActive(lend.ActiveLendInfo{
			LeaseID:    "sl-harness-live",
			Platform:   tunnel.PlatformIOS,
			DeviceKind: tunnel.DeviceKindSimulator,
			Serial:     "589C0CBE-9DBE-4537-8961-C899FAAAF66C",
			Model:      "iPhone 17 Pro Sim",
			Fence:      4,
			Rights:     lend.RightsDebug,
			Path:       string(tunnel.PathDirectLAN),
			StartedAt:  now,
			ExpiresAt:  now.Add(15 * time.Minute),
			Link: func() lend.LinkStatus {
				return lend.LinkStatus{State: "live", Path: string(tunnel.PathDirectLAN), Epoch: 2, RTTMs: 6, Reconnects: 0, Switches: 0}
			},
		}, lendui.KeepAwakeActive)
		srv.SetWDAStatus(hostcap.WDAStatusReady)
	}

	u, err := srv.MintLaunchURL()
	if err != nil {
		t.Fatal(err)
	}
	printEv("DS_LEND_READY=" + u)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		dec, derr := srv.WaitDecision(ctx)
		if derr != nil {
			return
		}
		printEv("DS_LEND_EVENT=" + string(dec.Selection.Action))
		if dec.Selection.Action == lend.ActionGrant {
			if mode == "scripted" {
				// Let Playwright observe the granting phase briefly before active.
				time.Sleep(150 * time.Millisecond)
			}
			nowGrant := time.Now().UTC()
			ka := lendui.KeepAwakeOff
			if dec.KeepAwake {
				ka = lendui.KeepAwakeActive
			}
			linkMu := &sync.Mutex{}
			curLink := lend.LinkStatus{State: "live", Path: string(tunnel.PathDirectLAN), Epoch: 1, RTTMs: 5}
			srv.SetActive(lend.ActiveLendInfo{
				LeaseID:    "sl-harness-1",
				Platform:   dec.Selection.Platform,
				DeviceKind: dec.Selection.DeviceKind,
				Serial:     dec.Selection.Serial,
				Model:      dec.Selection.Serial,
				Fence:      2,
				Rights:     dec.Selection.Rights,
				Path:       string(tunnel.PathDirectLAN),
				StartedAt:  nowGrant,
				ExpiresAt:  nowGrant.Add(15 * time.Minute),
				Link: func() lend.LinkStatus {
					linkMu.Lock()
					defer linkMu.Unlock()
					return curLink
				},
			}, ka)
			if dec.Selection.Platform == tunnel.PlatformIOS {
				srv.SetWDAStatus(hostcap.WDAStatusReady)
			}
			if mode == "scripted" {
				// Exercise degraded state update (reconnecting link) without shifting primary controls.
				go func() {
					time.Sleep(250 * time.Millisecond)
					linkMu.Lock()
					curLink = lend.LinkStatus{State: "reconnecting", Path: string(tunnel.PathRelay), Epoch: 2, RTTMs: 92, Reconnects: 1, Switches: 1}
					linkMu.Unlock()
					srv.RefreshLink()
					srv.SetWDAStatus(hostcap.WDAStatusRunnerFailed)
				}()
			}
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	select {
	case <-sigCh:
	case <-time.After(60 * time.Second):
	}
}
