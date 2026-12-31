package adb

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/loaful/device-slot/internal/envelope"
)

func makeExecFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestFindBinaryFallbackOrder(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	r := Runner{}

	// 1. ADB_PATH explicit executable wins.
	adbExplicit := filepath.Join(tmp, "explicit", "adb")
	makeExecFile(t, adbExplicit)
	got, err := r.FindBinary(func(k string) string {
		if k == "ADB_PATH" {
			return adbExplicit
		}
		return ""
	}, home)
	if err != nil || got != adbExplicit {
		t.Fatalf("ADB_PATH: got (%q, %v), want %q", got, err, adbExplicit)
	}

	// Non-executable ADB_PATH fails immediately with adb_unavailable.
	if _, err := r.FindBinary(func(k string) string {
		if k == "ADB_PATH" {
			return filepath.Join(tmp, "missing-adb")
		}
		return ""
	}, home); err == nil || envelope.As(err).Code != envelope.CodeAdbUnavailable {
		t.Fatalf("bad ADB_PATH got %v, want adb_unavailable", err)
	}

	// 2. ANDROID_HOME -> ANDROID_SDK_ROOT -> ~/Library/Android/sdk -> ~/Android/Sdk -> missing.
	androidHome := filepath.Join(tmp, "sdk-home")
	wantHome := filepath.Join(androidHome, "platform-tools", "adb")
	makeExecFile(t, wantHome)
	got, err = r.FindBinary(func(k string) string {
		if k == "ANDROID_HOME" {
			return androidHome
		}
		return ""
	}, home)
	if err != nil || got != wantHome {
		t.Fatalf("ANDROID_HOME: got (%q, %v), want %q", got, err, wantHome)
	}

	sdkRoot := filepath.Join(tmp, "sdk-root")
	wantRoot := filepath.Join(sdkRoot, "platform-tools", "adb")
	makeExecFile(t, wantRoot)
	got, err = r.FindBinary(func(k string) string {
		if k == "ANDROID_SDK_ROOT" {
			return sdkRoot
		}
		return ""
	}, home)
	if err != nil || got != wantRoot {
		t.Fatalf("ANDROID_SDK_ROOT: got (%q, %v), want %q", got, err, wantRoot)
	}

	macSDK := filepath.Join(home, "Library", "Android", "sdk", "platform-tools", "adb")
	makeExecFile(t, macSDK)
	got, err = r.FindBinary(func(string) string { return "" }, home)
	if err != nil || got != macSDK {
		t.Fatalf("mac SDK: got (%q, %v), want %q", got, err, macSDK)
	}
	_ = os.Remove(macSDK)

	linuxSDK := filepath.Join(home, "Android", "Sdk", "platform-tools", "adb")
	makeExecFile(t, linuxSDK)
	got, err = r.FindBinary(func(string) string { return "" }, home)
	if err != nil || got != linuxSDK {
		t.Fatalf("linux SDK: got (%q, %v), want %q", got, err, linuxSDK)
	}
	_ = os.Remove(linuxSDK)

	if _, err := r.FindBinary(func(string) string { return "" }, home); err == nil || envelope.As(err).Code != envelope.CodeAdbUnavailable {
		t.Fatalf("missing adb got %v, want adb_unavailable", err)
	}
}

func TestFindBinarySystemSearchDirs(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	brewBin := filepath.Join(tmp, "homebrew", "bin")
	brewADB := filepath.Join(brewBin, "adb")
	makeExecFile(t, brewADB)

	// Zero-value Runner keeps SystemSearchDirs empty so tests stay hermetic.
	var zero Runner
	if len(zero.SystemSearchDirs) != 0 {
		t.Fatalf("zero Runner.SystemSearchDirs = %v, want empty", zero.SystemSearchDirs)
	}
	if _, err := zero.FindBinary(func(string) string { return "" }, home); err == nil || envelope.As(err).Code != envelope.CodeAdbUnavailable {
		t.Fatalf("zero Runner without PATH got %v, want adb_unavailable", err)
	}

	// Runner with SystemSearchDirs locates adb under a stripped GUI PATH.
	guiRunner := Runner{SystemSearchDirs: []string{brewBin}}
	got, err := guiRunner.FindBinary(func(k string) string {
		if k == "PATH" {
			return "/usr/bin:/bin"
		}
		return ""
	}, home)
	if err != nil || got != brewADB {
		t.Fatalf("guiRunner FindBinary = (%q, %v), want %q", got, err, brewADB)
	}

	// Explicit PATH still takes precedence over SystemSearchDirs.
	pathBin := filepath.Join(tmp, "custom-path")
	pathADB := filepath.Join(pathBin, "adb")
	makeExecFile(t, pathADB)
	got, err = guiRunner.FindBinary(func(k string) string {
		if k == "PATH" {
			return pathBin
		}
		return ""
	}, home)
	if err != nil || got != pathADB {
		t.Fatalf("PATH precedence over SystemSearchDirs = (%q, %v), want %q", got, err, pathADB)
	}
}

func TestParseAndDiscoverSlotsOrdering(t *testing.T) {
	out := "* daemon not running; starting now at tcp:5039\n" +
		"* daemon started successfully\n" +
		"List of devices attached\n" +
		"USB9999                device usb:1-2 product:husky model:Pixel_8_Pro device:husky transport_id:1\n" +
		"USB_FOLD               device usb:1-3 product:felix model:Pixel_Fold device:felix transport_id:2\n" +
		"emulator-5556          device product:sdk_gphone64_arm64 model:Resizable_API_35 device:emu64a transport_id:3\n" +
		"emulator-5554          device product:sdk_gphone64_arm64 model:sdk_gphone64_arm64 device:emu64a transport_id:4\n"

	devs := ParseDevicesLong(out)
	slots := DiscoverSlots(devs, nil)
	want := []struct {
		serial, kind, role, backend string
	}{
		{"emulator-5554", "emulator", "phone", "emu:5554"},
		{"emulator-5556", "emulator", "fold", "emu:5556"},
		{"USB9999", "physical", "physical", "usb:USB9999"},
		{"USB_FOLD", "physical", "fold", "usb:USB_FOLD"},
	}
	if len(slots) != len(want) {
		t.Fatalf("got %d slots, want %d: %+v", len(slots), len(want), slots)
	}
	for i, w := range want {
		if slots[i].Serial != w.serial || slots[i].Kind != w.kind || slots[i].Role != w.role || slots[i].Backend != w.backend {
			t.Errorf("slot[%d] = %+v, want %+v", i, slots[i], w)
		}
	}
}

func TestDiscoverSlotsRanksWiredBeforeTCP5555BeforeEphemeralWireless(t *testing.T) {
	out := "List of devices attached\n" +
		"10.0.103.82:35067                                 device product:tokay model:Pixel_9 device:tokay transport_id:10\n" +
		"adb-49271FDAQ00061-c1hN8O._adb-tls-connect._tcp   device product:tokay model:Pixel_9 device:tokay transport_id:20\n" +
		"10.0.103.82:5555                                  device product:tokay model:Pixel_9 device:tokay transport_id:11\n" +
		"49271FDAQ00061                                    device usb:1-2 product:tokay model:Pixel_9 device:tokay transport_id:1\n"

	slots := DiscoverSlots(ParseDevicesLong(out), nil)
	want := []string{
		"49271FDAQ00061",
		"10.0.103.82:5555",
		"10.0.103.82:35067",
		"adb-49271FDAQ00061-c1hN8O._adb-tls-connect._tcp",
	}
	if len(slots) != len(want) {
		t.Fatalf("got %d slots, want %d: %+v", len(slots), len(want), slots)
	}
	for i, w := range want {
		if slots[i].Serial != w {
			t.Errorf("slot[%d].Serial = %q, want %q", i, slots[i].Serial, w)
		}
	}
}

func TestPortValidation(t *testing.T) {
	got, err := Port(func(k string) string {
		if k == "DEVICE_SLOT_ADB_PORT" {
			return "5040"
		}
		return ""
	})
	if err != nil || got != "5040" {
		t.Fatalf("port = (%q, %v), want 5040", got, err)
	}
	got, err = Port(func(k string) string {
		if k == "ADB_SLOT_ADB_PORT" {
			return "5039"
		}
		return ""
	})
	if err != nil || got != DefaultPort {
		t.Fatalf("ADB_SLOT_ADB_PORT must be ignored; got (%q, %v), want %s", got, err, DefaultPort)
	}
	if _, err := Port(func(k string) string {
		if k == "DEVICE_SLOT_ADB_PORT" {
			return "99999"
		}
		return ""
	}); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("out-of-range port got %v, want invalid_input", err)
	}
}
