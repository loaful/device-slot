package androidhost

import (
	"context"
	"sort"
	"strconv"
	"strings"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/tunnel"
)

// Discoverer implements hostcap.Discoverer for Android physical phones and
// emulators using an adb.Client (v1.0.0 spec §1.1, §2.1, §2.2).
type Discoverer struct {
	Client         adb.Client
	ResolveADBPath func() (string, error)
	ADBPort        string
}

var _ hostcap.Discoverer = Discoverer{}

// Discover lists all Android physical phones and emulators currently reported
// by adb, ordering physical devices before emulators, online ("device") before
// non-online, and wired/USB physical transports before wireless TCP/mDNS ones,
// with serial lexicographic tie-breaking. Platform filtering and busy/mutex
// annotation happen in Layer 2 (internal/lend).
func (d Discoverer) Discover(ctx context.Context) ([]hostcap.DiscoveredDevice, error) {
	if d.Client == nil || d.ResolveADBPath == nil {
		return nil, envelope.New(envelope.CodeInternal, "android host discoverer requires adb client and path resolver")
	}
	adbPath, err := d.ResolveADBPath()
	if err != nil {
		return nil, err
	}
	devs, err := d.Client.Devices(ctx, adbPath, d.ADBPort)
	if err != nil {
		return nil, err
	}
	out := make([]hostcap.DiscoveredDevice, 0, len(devs))
	for s, info := range devs {
		if s == "" {
			continue
		}
		props := make(map[string]string, len(info.Props))
		for k, v := range info.Props {
			props[k] = v
		}
		kind := tunnel.DeviceKindPhysical
		if strings.HasPrefix(s, "emulator-") {
			kind = tunnel.DeviceKindEmulator
		}
		var tid uint64
		if raw := strings.TrimSpace(props["transport_id"]); raw != "" {
			if n, perr := strconv.ParseUint(raw, 10, 64); perr == nil {
				tid = n
			}
		}
		out = append(out, hostcap.DiscoveredDevice{
			Platform:    tunnel.PlatformAndroid,
			DeviceKind:  kind,
			Serial:      s,
			State:       info.State,
			Model:       props["model"],
			Product:     props["product"],
			Device:      props["device"],
			TransportID: tid,
			Props:       props,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		ri, rj := androidDiscoverRank(out[i]), androidDiscoverRank(out[j])
		if ri != rj {
			return ri < rj
		}
		return out[i].Serial < out[j].Serial
	})
	return out, nil
}

func androidDiscoverRank(d hostcap.DiscoveredDevice) int {
	kindRank := 0
	if d.DeviceKind == tunnel.DeviceKindEmulator {
		kindRank = 1
	}
	offlineRank := 0
	if d.State != "device" {
		offlineRank = 1
	}
	wirelessRank := 0
	if d.DeviceKind == tunnel.DeviceKindPhysical && isWirelessAndroidDevice(d.Serial, d.Props) {
		wirelessRank = 1
	}
	return kindRank*4 + offlineRank*2 + wirelessRank
}

func isWirelessAndroidDevice(serial string, props map[string]string) bool {
	if strings.TrimSpace(props["usb"]) != "" {
		return false
	}
	return strings.Contains(serial, ":") || strings.Contains(serial, "._adb-tls-")
}
