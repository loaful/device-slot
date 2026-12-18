// Package ioshost is the hostcap.Driver and hostcap.Discoverer for iOS
// simulators and physical iOS devices (v1.0.0 spec §§2.1, 2.2, 4). It is
// imported exclusively by internal/cli (the composition root) and tests
// (AST-enforced by internal/archtest).
package ioshost

import (
	"context"
	"errors"
	"sort"
	"strings"

	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/tunnel"
)

// Discoverer enumerates host iOS simulators (`xcrun simctl --set <dir> list -j`)
// and physical iOS devices (`xcrun devicectl list devices --json-output -`)
// for the lend picker and pool.lock identity re-verification (spec §2.2).
type Discoverer struct {
	Client         ios.Client
	DeviceSet      string
	Getenv         func(string) string
	WDAEligibility func(hostcap.DiscoveredDevice) hostcap.WDAEligibility
}

var _ hostcap.Discoverer = Discoverer{}

// Discover lists all available iOS simulators (booted sorted first, shutdown
// marked RequiresBoot=true) and paired physical iOS devices. When xcrun is not
// installed on the host (e.g. Linux), it returns nil, nil so Android discovery
// continues cleanly.
func (d Discoverer) Discover(ctx context.Context) ([]hostcap.DiscoveredDevice, error) {
	client := d.Client
	if client == nil {
		client = ios.Runner{}
	}
	xcrunPath, err := client.FindXcrun(d.Getenv)
	if err != nil {
		if errors.Is(err, ios.ErrXcrunNotFound) {
			return nil, nil
		}
		return nil, err
	}

	sims, simErr := client.ListSimulators(ctx, xcrunPath, d.DeviceSet)
	phys, physErr := client.ListPhysicalDevices(ctx, xcrunPath)
	if simErr != nil && physErr != nil {
		return nil, simErr
	}

	var (
		bootedSims   []hostcap.DiscoveredDevice
		shutdownSims []hostcap.DiscoveredDevice
		physList     []hostcap.DiscoveredDevice
	)

	if simErr == nil {
		for _, sim := range sims {
			if !sim.Available {
				continue
			}
			st := strings.ToLower(strings.TrimSpace(sim.State))
			var (
				normState    string
				requiresBoot bool
			)
			switch st {
			case "booted":
				normState = "booted"
				requiresBoot = false
			case "shutdown":
				normState = "shutdown"
				requiresBoot = true
			default:
				// Skip transient/creating/unavailable states in picker.
				continue
			}
			devSet := sim.DeviceSet
			if devSet == "" {
				devSet = d.DeviceSet
			}
			dev := hostcap.DiscoveredDevice{
				Platform:     tunnel.PlatformIOS,
				DeviceKind:   tunnel.DeviceKindSimulator,
				Serial:       sim.UDID,
				State:        normState,
				Model:        sim.Name,
				OSVersion:    ios.FormatRuntimeVersion(sim.Runtime),
				DeviceSet:    devSet,
				RequiresBoot: requiresBoot,
				Props: map[string]string{
					"model":      sim.Name,
					"os_version": ios.FormatRuntimeVersion(sim.Runtime),
				},
			}
			dev.WDAEligibility = d.eligibilityFor(dev)
			if normState == "booted" {
				bootedSims = append(bootedSims, dev)
			} else {
				shutdownSims = append(shutdownSims, dev)
			}
		}
	}

	if physErr == nil {
		for _, p := range phys {
			online, nativeState, _ := ios.PhysicalOnlineState(p)
			state := "offline"
			if online {
				state = "device"
			} else if nativeState == "unauthorized" {
				state = "unauthorized"
			}
			serial := p.UDID
			if serial == "" {
				serial = p.Identifier
			}
			model := ios.PhysicalLabel(p)
			dev := hostcap.DiscoveredDevice{
				Platform:     tunnel.PlatformIOS,
				DeviceKind:   tunnel.DeviceKindPhysical,
				Serial:       serial,
				State:        state,
				Model:        model,
				OSVersion:    p.OSVersion,
				CoreDeviceID: p.Identifier,
				Props: map[string]string{
					"model": model,
				},
			}
			if p.OSVersion != "" {
				dev.Props["os_version"] = p.OSVersion
			}
			switch {
			case state == "unauthorized" || strings.EqualFold(strings.TrimSpace(p.DeveloperMode), "disabled"):
				dev.WDAEligibility = hostcap.WDADeveloperModeOff
			case ios.IsPhysicalDeviceLocked(p):
				dev.WDAEligibility = hostcap.WDADeviceLocked
			default:
				dev.WDAEligibility = d.eligibilityFor(dev)
			}
			physList = append(physList, dev)
		}
	}

	sortDiscovered := func(list []hostcap.DiscoveredDevice) {
		sort.Slice(list, func(i, j int) bool {
			if list[i].Model != list[j].Model {
				return list[i].Model < list[j].Model
			}
			return list[i].Serial < list[j].Serial
		})
	}
	sortDiscovered(bootedSims)
	sortDiscovered(shutdownSims)
	sortDiscovered(physList)

	out := make([]hostcap.DiscoveredDevice, 0, len(bootedSims)+len(shutdownSims)+len(physList))
	out = append(out, bootedSims...)
	out = append(out, shutdownSims...)
	out = append(out, physList...)
	return out, nil
}

func (d Discoverer) eligibilityFor(dev hostcap.DiscoveredDevice) hostcap.WDAEligibility {
	if d.WDAEligibility != nil {
		if e := d.WDAEligibility(dev); hostcap.ValidWDAEligibility(e) {
			return e
		}
	}
	return hostcap.WDANotBuilt
}

// LiveWDAEligibility returns a pre-Grant eligibility evaluator that inspects
// only the configured Apple Team ID, bundle ID, and committed generation ID
// against locally verified WDA artifacts under <stateDir>/ios/wda/<version>/
// without ever contacting WDA or persisting any readiness boolean
// (v1.0.0 spec §7, S3-4, S3-5, S3-9).
func LiveWDAEligibility(cfg WDAConfig) func(hostcap.DiscoveredDevice) hostcap.WDAEligibility {
	stateDir := cfg.StateDir
	version := strings.TrimSpace(cfg.Version)
	if version == "" {
		version = "v16.15.3"
	}
	team := strings.TrimSpace(cfg.AppleTeamID)
	bundle := strings.TrimSpace(cfg.BundleID)
	gen := strings.TrimSpace(cfg.Generation)
	return func(dev hostcap.DiscoveredDevice) hostcap.WDAEligibility {
		arts := ios.FindWDABuildArtifactsForConfig(stateDir, version, ios.WDALookupConfig{
			AppleTeamID: team,
			WDABundleID: bundle,
			Generation:  gen,
		})
		switch dev.DeviceKind {
		case tunnel.DeviceKindSimulator:
			if arts.SimBuilt {
				return hostcap.WDAEligible
			}
			return hostcap.WDANotBuilt
		case tunnel.DeviceKindPhysical:
			if team == "" {
				return hostcap.WDAUnsigned
			}
			if !arts.PhysicalBuilt {
				return hostcap.WDANotBuilt
			}
			return hostcap.WDAEligible
		default:
			return hostcap.WDANotBuilt
		}
	}
}
