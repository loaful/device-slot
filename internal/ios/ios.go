// Package ios is the sole local Apple xcrun runner (execOwner).
//
// For local slot discovery (`slot.Manager`), it runs strictly the two read-only
// list commands (`xcrun simctl --set <dir> list -j` and `xcrun devicectl list
// devices --json-output - --timeout 5`). For remote `cap/ios` sessions
// (`internal/ioshost`), it exposes the widened v1.0.0 spec §4.2 operation
// allowlist (bootstatus, shutdown, info, listapps, install, uninstall, launch,
// terminate, logs, screenshot, pull/push) running every child in its own
// process group tracked by a ProcessTracker sink. Every simulator call passes
// `--set <dir>`, never uses `booted`, never passes `-` as a screenshot path,
// never passes a leading-`/` path to `simctl spawn`, and never runs a shell or
// Caller-supplied executable.
package ios

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
)

const (
	simctlTimeout    = 5 * time.Second
	devicectlTimeout = 7 * time.Second
)

// ErrXcrunNotFound indicates xcrun was not found on PATH (e.g. non-macOS host).
var ErrXcrunNotFound = errors.New("xcrun binary not found on PATH")

// SimulatorInfo describes one iOS simulator parsed from `xcrun simctl list -j`.
type SimulatorInfo struct {
	UDID       string
	Name       string
	State      string
	Available  bool
	DeviceType string
	Runtime    string
	DeviceSet  string
	DataPath   string
}

// PhysicalDeviceInfo describes one physical iOS device parsed from
// `xcrun devicectl list devices --json-output - --timeout 5`.
type PhysicalDeviceInfo struct {
	Identifier    string
	UDID          string
	Name          string
	MarketingName string
	DeviceType    string
	ProductType   string
	Platform      string
	OSVersion     string
	PairingState  string
	TunnelState   string
	TransportType string
	DeveloperMode string
	LockState     string
	BootState     string
}

// IsPhysicalDeviceLocked reports whether devicectl metadata indicates the
// physical iOS device is currently locked (v1.0.0 spec §7 pre-Grant live
// eligibility without contacting WDA).
func IsPhysicalDeviceLocked(info PhysicalDeviceInfo) bool {
	return strings.EqualFold(strings.TrimSpace(info.LockState), "locked") ||
		strings.EqualFold(strings.TrimSpace(info.BootState), "locked") ||
		strings.EqualFold(strings.TrimSpace(info.TunnelState), "locked")
}

// Client queries local Apple simulators and physical iOS devices via xcrun.
type Client interface {
	FindXcrun(getenv func(string) string) (string, error)
	ListSimulators(ctx context.Context, xcrunPath, deviceSet string) (map[string]SimulatorInfo, error)
	ListPhysicalDevices(ctx context.Context, xcrunPath string) (map[string]PhysicalDeviceInfo, error)
}

// Runner executes real local xcrun binaries. Environ, when non-empty, pins the
// subprocess environment so tests stay hermetic.
type Runner struct {
	Environ []string
}

// FindXcrun locates an executable `xcrun` binary on PATH.
func (Runner) FindXcrun(getenv func(string) string) (string, error) {
	if getenv == nil {
		return "", ErrXcrunNotFound
	}
	pathEnv := getenv("PATH")
	if pathEnv == "" {
		return "", ErrXcrunNotFound
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, "xcrun")
		if isExecutableFile(cand) {
			return cand, nil
		}
	}
	return "", ErrXcrunNotFound
}

// DefaultDeviceSet returns macOS's default CoreSimulator device set path under
// home, or "" when home is empty.
func DefaultDeviceSet(home string) string {
	if home == "" {
		return ""
	}
	return filepath.Join(home, "Library", "Developer", "CoreSimulator", "Devices")
}

// ResolveDeviceSet resolves the explicit CoreSimulator device set directory in
// precedence order: explicit flag > DEVICE_SLOT_SIMULATOR_SET env > default
// ~/Library/Developer/CoreSimulator/Devices.
func ResolveDeviceSet(explicit string, getenv func(string) string, home, cwd string) (string, error) {
	raw := explicit
	source := "--device-set"
	if raw == "" && getenv != nil {
		if envVal := getenv("DEVICE_SLOT_SIMULATOR_SET"); envVal != "" {
			if why := sanitize.Check(sanitize.Path, envVal); why != "" {
				return "", envelope.New(envelope.CodeInvalidInput, "DEVICE_SLOT_SIMULATOR_SET %s", why).
					WithDetails(map[string]any{"field": "DEVICE_SLOT_SIMULATOR_SET", "kind": string(sanitize.Path), "reason": why})
			}
			raw = envVal
			source = "DEVICE_SLOT_SIMULATOR_SET"
		}
	}
	if raw == "" {
		return DefaultDeviceSet(home), nil
	}
	return NormalizePath(raw, home, cwd, source)
}

// NormalizePath expands ~ and resolves relative paths against cwd while
// preserving exact boundary whitespace in filesystem paths. Whitespace-only
// non-empty paths are rejected with invalid_input.
func NormalizePath(raw, home, cwd, source string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if strings.TrimSpace(raw) == "" {
		return "", envelope.New(envelope.CodeInvalidInput, "%s path cannot be whitespace-only", source).
			WithDetails(map[string]any{"field": source, "kind": string(sanitize.Path), "reason": "is whitespace-only"})
	}
	p := raw
	if p == "~" && home != "" {
		return filepath.Clean(home), nil
	}
	if strings.HasPrefix(p, "~/") && home != "" {
		return filepath.Clean(filepath.Join(home, p[2:])), nil
	}
	if !filepath.IsAbs(p) {
		if cwd == "" {
			return "", envelope.New(envelope.CodeUsageError, "working directory is unknown, so relative %s path %q cannot be resolved", source, p)
		}
		p = filepath.Join(cwd, p)
	}
	return filepath.Clean(p), nil
}

// ListSimulators executes `xcrun simctl [--set <deviceSet>] list -j` with a
// bounded timeout and parses iOS simulators from stdout.
func (r Runner) ListSimulators(ctx context.Context, xcrunPath, deviceSet string) (map[string]SimulatorInfo, error) {
	args := []string{"simctl"}
	if deviceSet != "" {
		args = append(args, "--set", deviceSet)
	}
	args = append(args, "list", "-j")

	cmdCtx, cancel := context.WithTimeout(ctx, simctlTimeout)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, xcrunPath, args...)
	if len(r.Environ) > 0 {
		cmd.Env = r.Environ
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if cmdCtx.Err() == context.DeadlineExceeded {
		return nil, envelope.New(envelope.CodeInternal, "xcrun simctl list timed out after %s", simctlTimeout).
			WithRetryable(true)
	}
	if err != nil {
		msg := strings.TrimSpace(sanitize.Strip(stderr.String()))
		if msg == "" {
			msg = err.Error()
		}
		return nil, envelope.New(envelope.CodeInternal, "xcrun simctl list failed: %s", msg).
			WithRetryable(true)
	}
	return ParseSimctlList(stdout.Bytes(), deviceSet)
}

// ListPhysicalDevices executes `xcrun devicectl list devices --json-output - --timeout 5`
// with a bounded timeout and parses physical iOS devices strictly from stdout
// (devicectl writes its human-readable table to stderr).
func (r Runner) ListPhysicalDevices(ctx context.Context, xcrunPath string) (map[string]PhysicalDeviceInfo, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, devicectlTimeout)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, xcrunPath, "devicectl", "list", "devices", "--json-output", "-", "--timeout", "5")
	if len(r.Environ) > 0 {
		cmd.Env = r.Environ
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if cmdCtx.Err() == context.DeadlineExceeded {
		return nil, envelope.New(envelope.CodeInternal, "xcrun devicectl list devices timed out after %s", devicectlTimeout).
			WithRetryable(true)
	}
	if err != nil {
		msg := strings.TrimSpace(sanitize.Strip(stderr.String()))
		if msg == "" {
			msg = err.Error()
		}
		return nil, envelope.New(envelope.CodeInternal, "xcrun devicectl list devices failed: %s", msg).
			WithRetryable(true)
	}
	return ParseDevicectlDevices(stdout.Bytes())
}

type simctlListDoc struct {
	Runtimes []struct {
		Identifier string `json:"identifier"`
		Platform   string `json:"platform"`
		Name       string `json:"name"`
	} `json:"runtimes"`
	Devices map[string][]struct {
		UDID                 string `json:"udid"`
		Name                 string `json:"name"`
		State                string `json:"state"`
		IsAvailable          bool   `json:"isAvailable"`
		DeviceTypeIdentifier string `json:"deviceTypeIdentifier"`
		DataPath             string `json:"dataPath"`
	} `json:"devices"`
}

// ParseSimctlList parses `xcrun simctl list -j` JSON into a UDID-keyed map of
// iOS simulators. Non-iOS runtimes (watchOS, tvOS, visionOS) and invalid or
// "booted" UDIDs are excluded.
func ParseSimctlList(raw []byte, deviceSet string) (map[string]SimulatorInfo, error) {
	trimmed := bytes.TrimSpace(raw)
	if !bytes.HasPrefix(trimmed, []byte("{")) {
		return nil, envelope.New(envelope.CodeInternal, "parse xcrun simctl JSON: expected JSON object").
			WithRetryable(false)
	}
	var doc simctlListDoc
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "parse xcrun simctl JSON: %v", err).
			WithRetryable(false)
	}
	runtimePlatforms := make(map[string]string, len(doc.Runtimes))
	for _, rt := range doc.Runtimes {
		if rt.Identifier != "" && rt.Platform != "" {
			runtimePlatforms[rt.Identifier] = rt.Platform
		}
	}

	runtimeKeys := make([]string, 0, len(doc.Devices))
	for k := range doc.Devices {
		runtimeKeys = append(runtimeKeys, k)
	}
	sort.Strings(runtimeKeys)

	out := map[string]SimulatorInfo{}
	for _, rtKey := range runtimeKeys {
		if !isIOSRuntime(rtKey, runtimePlatforms[rtKey]) {
			continue
		}
		for _, d := range doc.Devices[rtKey] {
			udid := strings.TrimSpace(d.UDID)
			if udid == "" || strings.EqualFold(udid, "booted") || sanitize.Check(sanitize.ID, udid) != "" {
				continue
			}
			effSet := deviceSet
			if effSet == "" && d.DataPath != "" {
				effSet = inferDeviceSetFromDataPath(d.DataPath, udid)
			}
			info := SimulatorInfo{
				UDID:       udid,
				Name:       cleanLabel(d.Name, udid),
				State:      strings.TrimSpace(d.State),
				Available:  d.IsAvailable,
				DeviceType: strings.TrimSpace(d.DeviceTypeIdentifier),
				Runtime:    rtKey,
				DeviceSet:  effSet,
				DataPath:   d.DataPath,
			}
			if prev, exists := out[udid]; exists && !preferSimulator(info, prev) {
				continue
			}
			out[udid] = info
		}
	}
	return out, nil
}

type devicectlListDoc struct {
	Info struct {
		Outcome string `json:"outcome"`
	} `json:"info"`
	Result struct {
		Devices []struct {
			Identifier           string `json:"identifier"`
			VisibilityClass      string `json:"visibilityClass"`
			ConnectionProperties struct {
				PairingState  string `json:"pairingState"`
				TunnelState   string `json:"tunnelState"`
				TransportType string `json:"transportType"`
			} `json:"connectionProperties"`
			DeviceProperties struct {
				Name                string `json:"name"`
				DeveloperModeStatus string `json:"developerModeStatus"`
				OSVersionNumber     string `json:"osVersionNumber"`
				LockState           string `json:"lockState"`
				BootState           string `json:"bootState"`
			} `json:"deviceProperties"`
			HardwareProperties struct {
				DeviceType    string `json:"deviceType"`
				MarketingName string `json:"marketingName"`
				Platform      string `json:"platform"`
				ProductType   string `json:"productType"`
				Reality       string `json:"reality"`
				UDID          string `json:"udid"`
			} `json:"hardwareProperties"`
		} `json:"devices"`
	} `json:"result"`
}

// ParseDevicectlDevices parses `xcrun devicectl list devices --json-output -`
// JSON into an identifier-keyed map of physical iOS/iPadOS devices. Simulated
// entries (owned by simctl) and non-iOS hardware (watchOS, tvOS, macOS,
// visionOS) are excluded.
func ParseDevicectlDevices(raw []byte) (map[string]PhysicalDeviceInfo, error) {
	trimmed := bytes.TrimSpace(raw)
	if !bytes.HasPrefix(trimmed, []byte("{")) {
		return nil, envelope.New(envelope.CodeInternal, "parse xcrun devicectl JSON: expected JSON object").
			WithRetryable(false)
	}
	var doc devicectlListDoc
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "parse xcrun devicectl JSON: %v", err).
			WithRetryable(false)
	}
	if doc.Info.Outcome != "" && !strings.EqualFold(doc.Info.Outcome, "success") {
		return nil, envelope.New(envelope.CodeInternal, "xcrun devicectl reported outcome %q", doc.Info.Outcome).
			WithRetryable(true)
	}
	out := map[string]PhysicalDeviceInfo{}
	for _, d := range doc.Result.Devices {
		if !strings.EqualFold(strings.TrimSpace(d.HardwareProperties.Reality), "physical") {
			continue
		}
		if !isIOSPhysical(d.HardwareProperties.Platform, d.HardwareProperties.DeviceType) {
			continue
		}
		id := strings.TrimSpace(d.Identifier)
		hwUDID := strings.TrimSpace(d.HardwareProperties.UDID)
		if id == "" {
			id = hwUDID
		}
		if id == "" || strings.EqualFold(id, "booted") || sanitize.Check(sanitize.ID, id) != "" {
			continue
		}
		if hwUDID != "" && (strings.EqualFold(hwUDID, "booted") || sanitize.Check(sanitize.ID, hwUDID) != "") {
			hwUDID = ""
		}
		info := PhysicalDeviceInfo{
			Identifier:    id,
			UDID:          hwUDID,
			Name:          cleanLabel(d.DeviceProperties.Name, ""),
			MarketingName: cleanLabel(d.HardwareProperties.MarketingName, ""),
			DeviceType:    strings.TrimSpace(d.HardwareProperties.DeviceType),
			ProductType:   strings.TrimSpace(d.HardwareProperties.ProductType),
			Platform:      strings.TrimSpace(d.HardwareProperties.Platform),
			OSVersion:     strings.TrimSpace(d.DeviceProperties.OSVersionNumber),
			PairingState:  strings.TrimSpace(d.ConnectionProperties.PairingState),
			TunnelState:   strings.TrimSpace(d.ConnectionProperties.TunnelState),
			TransportType: strings.TrimSpace(d.ConnectionProperties.TransportType),
			DeveloperMode: strings.TrimSpace(d.DeviceProperties.DeveloperModeStatus),
			LockState:     strings.TrimSpace(d.DeviceProperties.LockState),
			BootState:     strings.TrimSpace(d.DeviceProperties.BootState),
		}
		out[id] = info
	}
	return out, nil
}

// SimulatorOnlineState classifies a simulator's availability and CoreSimulator
// state into (leasable online, normalized device_state, spec §3 absent reason).
func SimulatorOnlineState(info SimulatorInfo) (online bool, nativeState string, absent string) {
	if !info.Available {
		return false, "unavailable", "offline"
	}
	st := strings.ToLower(strings.TrimSpace(info.State))
	switch st {
	case "booted":
		return true, "booted", ""
	case "booting", "creating":
		return false, st, "booting"
	case "shutdown", "shutting down":
		return false, "shutdown", "shutdown"
	case "":
		return false, "unavailable", "offline"
	default:
		return false, st, "offline"
	}
}

// PhysicalOnlineState classifies a physical iOS device's pairing, tunnel,
// transport, and developer-mode properties into (leasable online, normalized
// device_state, spec §3 absent reason).
func PhysicalOnlineState(info PhysicalDeviceInfo) (online bool, nativeState string, absent string) {
	pairing := strings.ToLower(strings.TrimSpace(info.PairingState))
	if pairing != "" && pairing != "paired" {
		return false, "unpaired", "unpaired"
	}
	tunnel := strings.ToLower(strings.TrimSpace(info.TunnelState))
	transport := strings.TrimSpace(info.TransportType)
	devMode := strings.ToLower(strings.TrimSpace(info.DeveloperMode))

	switch {
	case tunnel == "connected":
		if devMode == "disabled" {
			return false, "unauthorized", "unauthorized"
		}
		return true, "connected", ""
	case tunnel == "disconnected" && transport != "":
		if devMode == "disabled" {
			return false, "unauthorized", "unauthorized"
		}
		return true, "available", ""
	default:
		return false, "unavailable", "offline"
	}
}

// SimulatorRole derives spec §3's role ("phone", "tablet", "tv") from the
// simulator's device type identifier and name.
func SimulatorRole(info SimulatorInfo) string {
	blob := strings.ToLower(info.DeviceType + " " + info.Name)
	switch {
	case strings.Contains(blob, "ipad"):
		return "tablet"
	case strings.Contains(blob, "apple-tv") || strings.Contains(blob, "apple tv"):
		return "tv"
	default:
		return "phone"
	}
}

// PhysicalLabel returns a concise, sanitized single-line label for a physical
// iOS device.
func PhysicalLabel(info PhysicalDeviceInfo) string {
	switch {
	case info.Name != "" && info.MarketingName != "" && !strings.EqualFold(info.Name, info.MarketingName):
		return fmt.Sprintf("%s (%s)", info.Name, info.MarketingName)
	case info.Name != "":
		return info.Name
	case info.MarketingName != "":
		return info.MarketingName
	default:
		return info.Identifier
	}
}

// BackendFor derives spec §3's backend string ("sim:<udid>" or "devicectl:<id>").
func BackendFor(kind, id string) string {
	if kind == "simulator" {
		return "sim:" + id
	}
	return "devicectl:" + id
}

func isIOSRuntime(runtimeID, platform string) bool {
	if p := strings.TrimSpace(platform); p != "" {
		return strings.EqualFold(p, "iOS") || strings.EqualFold(p, "iPadOS")
	}
	low := strings.ToLower(runtimeID)
	if strings.Contains(low, "watchos") || strings.Contains(low, "tvos") || strings.Contains(low, "xros") || strings.Contains(low, "visionos") {
		return false
	}
	return strings.Contains(low, ".ios-") || strings.HasPrefix(low, "ios") || strings.Contains(low, "ipados")
}

func isIOSPhysical(platform, deviceType string) bool {
	if p := strings.TrimSpace(platform); p != "" {
		return strings.EqualFold(p, "iOS") || strings.EqualFold(p, "iPadOS")
	}
	low := strings.ToLower(strings.TrimSpace(deviceType))
	return low == "iphone" || low == "ipad" || low == "ipod"
}

func preferSimulator(cand, prev SimulatorInfo) bool {
	if cand.Available != prev.Available {
		return cand.Available
	}
	candBooted := strings.EqualFold(cand.State, "Booted")
	prevBooted := strings.EqualFold(prev.State, "Booted")
	if candBooted != prevBooted {
		return candBooted
	}
	return false
}

func inferDeviceSetFromDataPath(dataPath, udid string) string {
	clean := filepath.Clean(dataPath)
	if filepath.Base(clean) != "data" {
		return ""
	}
	devDir := filepath.Dir(clean)
	if filepath.Base(devDir) != udid {
		return ""
	}
	parent := filepath.Dir(devDir)
	if parent == "." || parent == string(filepath.Separator) {
		return ""
	}
	return parent
}

func cleanLabel(raw, fallback string) string {
	s := sanitize.Strip(raw)
	s = strings.NewReplacer("\n", " ", "\r", " ", "\t", " ", "\u00a0", " ").Replace(s)
	s = strings.TrimSpace(s)
	if len(s) > 256 {
		s = s[:256]
	}
	if s == "" {
		return fallback
	}
	return s
}

func isExecutableFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0
}
