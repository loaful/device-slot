// Package adb is the sole local Android ADB discovery runner. It locates the
// adb binary using a deterministic fallback chain, lists attached devices with
// `adb -P <port> devices -l`, queries emulator AVD names, and derives sorted
// Android slot descriptors.
package adb

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
)

const (
	// DefaultPort is the default ADB server TCP port.
	DefaultPort = "5037"

	devicesTimeout = 5 * time.Second
	avdTimeout     = 1500 * time.Millisecond
)

// DeviceInfo is one parsed line from `adb devices -l`.
type DeviceInfo struct {
	Serial string
	State  string
	Props  map[string]string
}

// SlotSpec describes a configured or autodiscovered local Android slot.
type SlotSpec struct {
	Serial      string
	Role        string
	Kind        string
	AVD         string
	Label       string
	OfflineHint string
	Backend     string
}

// Client queries local Android devices through adb.
type Client interface {
	FindBinary(getenv func(string) string, home string) (string, error)
	Devices(ctx context.Context, adbPath, port string) (map[string]DeviceInfo, error)
	QueryEmulatorAVD(ctx context.Context, adbPath, port, serial string) string
}

// Runner executes real local adb binaries. Environ, when non-empty, pins the
// subprocess environment so tests stay hermetic. SystemSearchDirs optionally
// lists extra directories (such as Homebrew bin dirs for GUI-launched
// processes with a stripped PATH) searched after PATH and standard SDK paths;
// it is empty in the zero value so tests stay hermetic (v0.3.0 spec §8).
type Runner struct {
	Environ          []string
	SystemSearchDirs []string
}

// DefaultSystemSearchDirs returns the standard system package-manager bin
// directories searched when a GUI-launched process inherits a stripped PATH.
func DefaultSystemSearchDirs() []string {
	if runtime.GOOS == "darwin" {
		return []string{"/opt/homebrew/bin", "/usr/local/bin"}
	}
	return []string{"/usr/local/bin"}
}

// Port resolves and validates DEVICE_SLOT_ADB_PORT.
func Port(getenv func(string) string) (string, error) {
	const k = "DEVICE_SLOT_ADB_PORT"
	if getenv != nil {
		if raw := strings.TrimSpace(getenv(k)); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n <= 0 || n > 65535 {
				return "", envelope.New(envelope.CodeInvalidInput, "%s must be 1..65535, got %q", k, raw).
					WithDetails(map[string]any{"field": k, "reason": "must be a TCP port 1..65535"})
			}
			return strconv.Itoa(n), nil
		}
	}
	return DefaultPort, nil
}

// FindBinary locates adb in deterministic order:
//  1. $ADB_PATH (must be executable if set)
//  2. adb on $PATH
//  3. $ANDROID_HOME/platform-tools/adb
//  4. $ANDROID_SDK_ROOT/platform-tools/adb
//  5. ~/Library/Android/sdk/platform-tools/adb
//  6. ~/Android/Sdk/platform-tools/adb
//  7. <dir>/adb for each dir in r.SystemSearchDirs (empty in the zero value)
func (r Runner) FindBinary(getenv func(string) string, home string) (string, error) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	if envAdb := strings.TrimSpace(getenv("ADB_PATH")); envAdb != "" {
		expanded := expandHome(envAdb, home)
		if isExecutableFile(expanded) {
			return expanded, nil
		}
		return "", envelope.New(envelope.CodeAdbUnavailable, "ADB_PATH is not executable: %s", envAdb).
			WithRetryable(false).
			WithHint("point ADB_PATH at an executable adb binary or unset ADB_PATH")
	}

	if pathEnv := getenv("PATH"); pathEnv != "" {
		for _, dir := range filepath.SplitList(pathEnv) {
			if dir == "" {
				continue
			}
			cand := filepath.Join(dir, "adb")
			if isExecutableFile(cand) {
				return cand, nil
			}
		}
	}

	var candidates []string
	for _, key := range []string{"ANDROID_HOME", "ANDROID_SDK_ROOT"} {
		if root := strings.TrimSpace(getenv(key)); root != "" {
			candidates = append(candidates, filepath.Join(expandHome(root, home), "platform-tools", "adb"))
		}
	}
	if home != "" {
		candidates = append(candidates,
			filepath.Join(home, "Library", "Android", "sdk", "platform-tools", "adb"),
			filepath.Join(home, "Android", "Sdk", "platform-tools", "adb"),
		)
	}
	for _, dir := range r.SystemSearchDirs {
		if strings.TrimSpace(dir) != "" {
			candidates = append(candidates, filepath.Join(dir, "adb"))
		}
	}
	for _, cand := range candidates {
		if isExecutableFile(cand) {
			return cand, nil
		}
	}
	return "", envelope.New(
		envelope.CodeAdbUnavailable,
		"adb binary not found via ADB_PATH, PATH, ANDROID_HOME, ANDROID_SDK_ROOT, or standard SDK paths",
	).WithRetryable(false).
		WithHint("install Android platform-tools or set ADB_PATH / ANDROID_HOME")
}

// Devices runs `<adbPath> -P <port> devices -l` with a bounded timeout and
// parses attached devices.
func (r Runner) Devices(ctx context.Context, adbPath, port string) (map[string]DeviceInfo, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, devicesTimeout)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, adbPath, "-P", port, "devices", "-l")
	if len(r.Environ) > 0 {
		cmd.Env = r.Environ
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if cmdCtx.Err() == context.DeadlineExceeded {
		return nil, envelope.New(envelope.CodeAdbUnavailable, "adb devices timed out after %s", devicesTimeout).
			WithRetryable(true)
	}
	if err != nil {
		msg := strings.TrimSpace(sanitize.Strip(stderr.String()))
		if msg == "" {
			msg = err.Error()
		}
		return nil, envelope.New(envelope.CodeAdbUnavailable, "adb devices failed: %s", msg).
			WithRetryable(true)
	}
	return ParseDevicesLong(stdout.String()), nil
}

// QueryEmulatorAVD performs a best-effort AVD name lookup for an online
// emulator using ro.boot.qemu.avd_name, falling back to `emu avd name`.
func (r Runner) QueryEmulatorAVD(ctx context.Context, adbPath, port, serial string) string {
	if out, ok := r.runAVDProbe(ctx, adbPath, "-P", port, "-s", serial, "shell", "getprop", "ro.boot.qemu.avd_name"); ok {
		for _, raw := range strings.Split(out, "\n") {
			line := strings.TrimSpace(raw)
			if line == "" {
				continue
			}
			if !strings.HasPrefix(line, "List of devices") && sanitize.CheckSingleLine(line, 128) == "" {
				return line
			}
			break
		}
	}
	if out, ok := r.runAVDProbe(ctx, adbPath, "-P", port, "-s", serial, "emu", "avd", "name"); ok {
		for _, raw := range strings.Split(out, "\n") {
			line := strings.TrimSpace(raw)
			if line == "" || line == "OK" || strings.HasPrefix(line, "KO:") || strings.HasPrefix(line, "List of devices") {
				continue
			}
			if sanitize.CheckSingleLine(line, 128) == "" {
				return line
			}
		}
	}
	return ""
}

func (r Runner) runAVDProbe(ctx context.Context, adbPath string, args ...string) (string, bool) {
	cmdCtx, cancel := context.WithTimeout(ctx, avdTimeout)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, adbPath, args...)
	if len(r.Environ) > 0 {
		cmd.Env = r.Environ
	}
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return "", false
	}
	return stdout.String(), true
}

// ParseDevicesLong parses `adb devices -l` stdout into a serial-keyed map.
func ParseDevicesLong(output string) map[string]DeviceInfo {
	devices := map[string]DeviceInfo{}
	for _, raw := range strings.Split(output, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "List of devices") || strings.HasPrefix(line, "*") {
			continue
		}
		parts := strings.Fields(line)
		if len(parts) < 2 {
			continue
		}
		serial, state := parts[0], parts[1]
		if sanitize.Check(sanitize.ID, serial) != "" {
			continue
		}
		props := map[string]string{}
		for _, tok := range parts[2:] {
			if k, v, ok := strings.Cut(tok, ":"); ok && k != "" {
				props[k] = v
			}
		}
		devices[serial] = DeviceInfo{Serial: serial, State: state, Props: props}
	}
	return devices
}

// BackendFor derives spec §3's backend string ("emu:<port>" or "usb:<serial>").
func BackendFor(kind, serial string) string {
	if kind == "emulator" {
		if port, ok := strings.CutPrefix(serial, "emulator-"); ok && port != "" {
			return "emu:" + port
		}
		return "emu:" + serial
	}
	return "usb:" + serial
}

// PhysicalTransportRank orders physical Android transports by stability:
// 0 = wired USB, 1 = persistent wireless TCP (:5555), 2 = ephemeral wireless
// TCP ports (e.g. high-port wireless debugging) or mDNS _adb-tls-* transports.
func PhysicalTransportRank(serial string, props map[string]string) int {
	if strings.TrimSpace(props["usb"]) != "" {
		return 0
	}
	if strings.Contains(serial, "._adb-tls-") {
		return 2
	}
	if idx := strings.LastIndex(serial, ":"); idx >= 0 {
		if serial[idx+1:] == "5555" {
			return 1
		}
		return 2
	}
	return 0
}

// DiscoverSlots converts parsed adb devices into sorted SlotSpecs with
// deterministic role inference, label rules, and ordering.
func DiscoverSlots(devices map[string]DeviceInfo, avdLookup func(serial string) string) []SlotSpec {
	out := make([]SlotSpec, 0, len(devices))
	transportRanks := make(map[string]int, len(devices))
	for _, dev := range devices {
		kind := "physical"
		if strings.HasPrefix(dev.Serial, "emulator-") {
			kind = "emulator"
		}
		if kind == "physical" {
			transportRanks[dev.Serial] = PhysicalTransportRank(dev.Serial, dev.Props)
		}
		var avd string
		if kind == "emulator" && dev.State == "device" && avdLookup != nil {
			avd = avdLookup(dev.Serial)
		}
		model := dev.Props["model"]
		deviceName := dev.Props["device"]
		product := dev.Props["product"]
		hintBlob := strings.ToLower(model + " " + deviceName + " " + product + " " + avd)
		var role string
		switch {
		case strings.Contains(hintBlob, "fold") || strings.Contains(hintBlob, "resizable"):
			role = "fold"
		case kind == "emulator":
			role = "phone"
		default:
			role = "physical"
		}

		var label string
		switch {
		case avd != "" && model != "":
			label = avd + " (" + model + ")"
		case avd != "":
			label = avd
		case model != "" && deviceName != "" && model != deviceName:
			label = model + " (" + deviceName + ")"
		case model != "":
			label = model
		case deviceName != "":
			label = deviceName
		default:
			label = dev.Serial
		}

		out = append(out, SlotSpec{
			Serial:  dev.Serial,
			Role:    role,
			Kind:    kind,
			AVD:     avd,
			Label:   label,
			Backend: BackendFor(kind, dev.Serial),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return slotLess(out[i], out[j], transportRanks)
	})
	return out
}

func slotLess(a, b SlotSpec, transportRanks map[string]int) bool {
	ka, kb := kindRank(a.Kind), kindRank(b.Kind)
	if ka != kb {
		return ka < kb
	}
	ra, rb := roleRank(a.Role), roleRank(b.Role)
	if ra != rb {
		return ra < rb
	}
	if a.Kind == "physical" {
		ta, tb := transportRanks[a.Serial], transportRanks[b.Serial]
		if ta != tb {
			return ta < tb
		}
	}
	na, okA := emulatorPort(a.Serial)
	nb, okB := emulatorPort(b.Serial)
	if okA != okB {
		return okA
	}
	if okA && na != nb {
		return na < nb
	}
	return a.Serial < b.Serial
}

func kindRank(kind string) int {
	if kind == "emulator" {
		return 0
	}
	return 1
}

func roleRank(role string) int {
	switch role {
	case "phone", "physical":
		return 0
	case "fold":
		return 1
	default:
		return 2
	}
}

func emulatorPort(serial string) (int, bool) {
	suffix, ok := strings.CutPrefix(serial, "emulator-")
	if !ok || suffix == "" {
		return 0, false
	}
	n, err := strconv.Atoi(suffix)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func expandHome(p, home string) string {
	if p == "~" && home != "" {
		return home
	}
	if strings.HasPrefix(p, "~/") && home != "" {
		return filepath.Join(home, p[2:])
	}
	return p
}

func isExecutableFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0
}
