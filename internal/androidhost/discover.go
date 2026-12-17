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
// by adb, sorted by serial. Platform filtering and busy/mutex annotation happen
// in Layer 2 (internal/lend).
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
	serials := make([]string, 0, len(devs))
	for s := range devs {
		if s == "" {
			continue
		}
		serials = append(serials, s)
	}
	sort.Strings(serials)
	out := make([]hostcap.DiscoveredDevice, 0, len(serials))
	for _, s := range serials {
		info := devs[s]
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
	return out, nil
}
