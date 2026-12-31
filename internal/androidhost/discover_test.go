package androidhost_test

import (
	"context"
	"testing"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/androidhost"
	"github.com/loaful/device-slot/internal/tunnel"
)

type fakeADB struct {
	devices map[string]adb.DeviceInfo
}

func (f fakeADB) FindBinary(func(string) string, string) (string, error) { return "/fake/adb", nil }
func (f fakeADB) Devices(context.Context, string, string) (map[string]adb.DeviceInfo, error) {
	return f.devices, nil
}
func (f fakeADB) QueryEmulatorAVD(context.Context, string, string, string) string { return "" }

func TestAndroidHostDiscovererListsPhysicalAndEmulators(t *testing.T) {
	d := androidhost.Discoverer{
		Client: fakeADB{devices: map[string]adb.DeviceInfo{
			"emulator-5554": {Serial: "emulator-5554", State: "device", Props: map[string]string{"model": "sdk_gphone64", "transport_id": "3"}},
			"USB-PHYS-1":    {Serial: "USB-PHYS-1", State: "device", Props: map[string]string{"model": "Pixel_9", "transport_id": "7"}},
		}},
		ResolveADBPath: func() (string, error) { return "/fake/adb", nil },
		ADBPort:        "5037",
	}
	got, err := d.Discover(context.Background())
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d devices, want 2: %+v", len(got), got)
	}
	if got[0].Serial != "USB-PHYS-1" || got[0].Platform != tunnel.PlatformAndroid || got[0].DeviceKind != tunnel.DeviceKindPhysical || got[0].TransportID != 7 {
		t.Fatalf("unexpected physical device: %+v", got[0])
	}
	if got[1].Serial != "emulator-5554" || got[1].Platform != tunnel.PlatformAndroid || got[1].DeviceKind != tunnel.DeviceKindEmulator || got[1].TransportID != 3 {
		t.Fatalf("unexpected emulator device: %+v", got[1])
	}
}

func TestAndroidHostDiscovererSortsOnlineUSBBeforeWirelessAndOffline(t *testing.T) {
	d := androidhost.Discoverer{
		Client: fakeADB{devices: map[string]adb.DeviceInfo{
			"10.0.103.82:35067": {
				Serial: "10.0.103.82:35067",
				State:  "device",
				Props:  map[string]string{"model": "Pixel_9", "transport_id": "9"},
			},
			"192.0.2.10:5555": {
				Serial: "192.0.2.10:5555",
				State:  "device",
				Props:  map[string]string{"model": "Pixel_9", "transport_id": "10"},
			},
			"198.51.100.20:5555": {
				Serial: "198.51.100.20:5555",
				State:  "offline",
				Props:  map[string]string{"transport_id": "11"},
			},
			"adb-TESTDEV-abc._adb-tls-connect._tcp": {
				Serial: "adb-TESTDEV-abc._adb-tls-connect._tcp",
				State:  "device",
				Props:  map[string]string{"model": "Pixel_9", "transport_id": "12"},
			},
			"USB-PHYS-9": {
				Serial: "USB-PHYS-9",
				State:  "device",
				Props:  map[string]string{"usb": "0-1.2", "model": "Pixel_9", "transport_id": "13"},
			},
			"USB-OFFLINE-1": {
				Serial: "USB-OFFLINE-1",
				State:  "offline",
				Props:  map[string]string{"usb": "0-1.3", "transport_id": "14"},
			},
			"emulator-5556": {
				Serial: "emulator-5556",
				State:  "offline",
				Props:  map[string]string{"transport_id": "15"},
			},
			"emulator-5554": {
				Serial: "emulator-5554",
				State:  "device",
				Props:  map[string]string{"model": "sdk_gphone64", "transport_id": "16"},
			},
		}},
		ResolveADBPath: func() (string, error) { return "/fake/adb", nil },
		ADBPort:        "5037",
	}

	got, err := d.Discover(context.Background())
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	want := []string{
		"USB-PHYS-9",
		"192.0.2.10:5555",
		"10.0.103.82:35067",
		"adb-TESTDEV-abc._adb-tls-connect._tcp",
		"USB-OFFLINE-1",
		"198.51.100.20:5555",
		"emulator-5554",
		"emulator-5556",
	}
	if len(got) != len(want) {
		t.Fatalf("got %d devices, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i].Serial != w {
			serials := make([]string, len(got))
			for j, g := range got {
				serials[j] = g.Serial + "(" + g.State + ")"
			}
			t.Fatalf("order[%d] = %q, want %q; full order = %v", i, got[i].Serial, w, serials)
		}
	}
}
