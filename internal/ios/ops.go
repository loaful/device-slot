package ios

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
)

const (
	defaultBootTimeout       = 120 * time.Second
	defaultShutdownTimeout   = 20 * time.Second
	defaultOpTimeout         = 60 * time.Second
	defaultInstallTimeout    = 5 * time.Minute
	defaultScreenshotMaxSize = 32 << 20  // 32 MiB
	defaultLogsMaxBytes      = 4 << 20   // 4 MiB
	maxPullFileBytes         = 256 << 20 // 256 MiB
	defaultLogsMaxDuration   = 60 * time.Second
	maxBundleIDLen           = 255
	maxChildEnvVars          = 64
	maxChildEnvValueBytes    = 4096
)

var (
	bundleIDRe    = regexp.MustCompile(`^[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+$`)
	childEnvKeyRe = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,63}$`)
	// simctlLaunchPIDRe extracts the trailing PID from `simctl launch` output:
	// "<bundle-id>: <pid>".
	simctlLaunchPIDRe = regexp.MustCompile(`:\s*([0-9]+)\s*$`)
)

// Target identifies one pinned iOS simulator or physical device for cap/ios
// operations (v1.0.0 spec §4.2). Every simulator operation requires DeviceSet
// and passes --set <DeviceSet>; every physical operation requires CoreDeviceID.
type Target struct {
	IsSimulator  bool
	UDID         string
	DeviceSet    string
	CoreDeviceID string
}

// AppInfo is one installed application entry returned by ListApps.
type AppInfo struct {
	BundleID   string `json:"bundle_id"`
	Name       string `json:"name,omitempty"`
	Version    string `json:"version,omitempty"`
	AppType    string `json:"app_type,omitempty"`
	BundlePath string `json:"-"` // host path never returned to remote callers
}

// DeviceDetails is the zero-secret info payload for `ios info`.
type DeviceDetails struct {
	Name      string `json:"name,omitempty"`
	Model     string `json:"model,omitempty"`
	OSVersion string `json:"os_version,omitempty"`
	State     string `json:"state,omitempty"`
}

// LaunchOptions configures LaunchApp.
type LaunchOptions struct {
	BundleID          string
	Args              []string
	Env               map[string]string
	TerminateExisting bool
	Console           bool
}

// LaunchResult is returned by LaunchApp.
type LaunchResult struct {
	PID int `json:"pid,omitempty"`
}

// LogsOptions configures StreamLogs.
type LogsOptions struct {
	BundleID string
	Duration time.Duration
	MaxBytes int64
}

// Ops is the widened internal/ios operation surface for remote cap/ios
// (v1.0.0 spec §4.2). All xcrun simctl / devicectl invocations live in this
// package and run tracked in their own process groups.
type Ops interface {
	Client
	BootSimulator(ctx context.Context, tracker *ProcessTracker, xcrunPath, deviceSet, udid string, onPhase func(string)) error
	ShutdownSimulator(ctx context.Context, xcrunPath, deviceSet, udid string) error
	DeviceInfo(ctx context.Context, tracker *ProcessTracker, xcrunPath string, target Target) (DeviceDetails, error)
	ListApps(ctx context.Context, tracker *ProcessTracker, xcrunPath string, target Target) ([]AppInfo, error)
	InstallApp(ctx context.Context, tracker *ProcessTracker, xcrunPath string, target Target, stagedAppPath string) error
	UninstallApp(ctx context.Context, tracker *ProcessTracker, xcrunPath string, target Target, bundleID string) error
	LaunchApp(ctx context.Context, tracker *ProcessTracker, xcrunPath string, target Target, opts LaunchOptions, consoleOut io.Writer) (LaunchResult, error)
	TerminateApp(ctx context.Context, tracker *ProcessTracker, xcrunPath string, target Target, bundleID string) error
	StreamLogs(ctx context.Context, tracker *ProcessTracker, xcrunPath string, target Target, opts LogsOptions, out io.Writer) error
	Screenshot(ctx context.Context, tracker *ProcessTracker, xcrunPath string, target Target, tmpDir string) ([]byte, error)
	PullFile(ctx context.Context, tracker *ProcessTracker, xcrunPath string, target Target, bundleID, relPath, tmpDir string, out io.Writer) (int64, error)
	PushFile(ctx context.Context, tracker *ProcessTracker, xcrunPath string, target Target, bundleID, relPath, tmpDir string, src io.Reader, maxBytes int64) (int64, error)
}

var _ Ops = Runner{}

// ValidateUDID ensures udid is non-empty, not "booted", and a valid identifier.
func ValidateUDID(udid string) error {
	u := strings.TrimSpace(udid)
	if u == "" || u != udid || strings.EqualFold(u, "booted") || sanitize.Check(sanitize.ID, u) != "" {
		return envelope.New(envelope.CodeInvalidInput, "invalid iOS device identifier")
	}
	return nil
}

// ValidateDeviceSet ensures a simulator device set is an explicit clean
// absolute path so every simctl call passes --set <dir>.
func ValidateDeviceSet(deviceSet string) error {
	if deviceSet == "" || !filepath.IsAbs(deviceSet) || sanitize.Check(sanitize.Path, deviceSet) != "" {
		return envelope.New(envelope.CodeInvalidInput, "simulator operations require an explicit absolute --set device_set path")
	}
	return nil
}

// ValidateTarget checks target's pinned identifiers before any xcrun call.
func ValidateTarget(target Target) error {
	if target.IsSimulator {
		if err := ValidateUDID(target.UDID); err != nil {
			return err
		}
		return ValidateDeviceSet(target.DeviceSet)
	}
	if err := ValidateUDID(target.CoreDeviceID); err != nil {
		return err
	}
	return nil
}

// ValidateBundleID checks that bundleID is a valid reverse-DNS bundle
// identifier and refuses Apple system bundles (com.apple.*) and WDA runner
// bundles (v1.0.0 spec §4.2).
func ValidateBundleID(bundleID string) error {
	if bundleID == "" || len(bundleID) > maxBundleIDLen || !bundleIDRe.MatchString(bundleID) {
		return envelope.New(envelope.CodeInvalidInput, "invalid reverse-DNS bundle identifier")
	}
	low := strings.ToLower(bundleID)
	if strings.HasPrefix(low, "com.apple.") {
		return envelope.New(envelope.CodeGuardRefused, "system bundle %q is denied", bundleID)
	}
	if IsWDABundleID(bundleID) {
		return envelope.New(envelope.CodeGuardRefused, "WDA runner bundle %q is denied", bundleID)
	}
	return nil
}

// IsWDABundleID reports whether id matches a WebDriverAgent runner bundle.
func IsWDABundleID(id string) bool {
	low := strings.ToLower(strings.TrimSpace(id))
	return strings.Contains(low, "webdriveragentrunner") ||
		strings.HasPrefix(low, "com.loaful.device-slot.wda.") ||
		strings.HasSuffix(low, ".xctrunner")
}

// ValidateChildEnv validates Caller-supplied child environment variables per
// spec §4.2: K matches ^[A-Z_][A-Z0-9_]{0,63}$, DYLD_* is denied, and values
// contain no NUL bytes or excessive size.
func ValidateChildEnv(env map[string]string) (simctlEnv []string, clean map[string]string, err error) {
	if len(env) == 0 {
		return nil, nil, nil
	}
	if len(env) > maxChildEnvVars {
		return nil, nil, envelope.New(envelope.CodeInvalidInput, "too many environment variables (max %d)", maxChildEnvVars)
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	clean = make(map[string]string, len(env))
	simctlEnv = make([]string, 0, len(env))
	for _, k := range keys {
		if !childEnvKeyRe.MatchString(k) {
			return nil, nil, envelope.New(envelope.CodeInvalidInput, "invalid child env key %q", sanitize.Strip(k))
		}
		if strings.HasPrefix(k, "DYLD_") {
			return nil, nil, envelope.New(envelope.CodeGuardRefused, "DYLD_* environment variables are denied")
		}
		v := env[k]
		if len(v) > maxChildEnvValueBytes || strings.ContainsRune(v, 0) {
			return nil, nil, envelope.New(envelope.CodeInvalidInput, "invalid value for child env %q", k)
		}
		clean[k] = v
		simctlEnv = append(simctlEnv, "SIMCTL_CHILD_"+k+"="+v)
	}
	return simctlEnv, clean, nil
}

// ValidateContainerRelPath normalizes and validates a relative path inside an
// app's data container, rejecting absolute paths, NULs, backslashes, and `..`.
func ValidateContainerRelPath(raw string) (string, error) {
	if raw == "" || strings.ContainsRune(raw, 0) || strings.ContainsRune(raw, '\\') {
		return "", envelope.New(envelope.CodeInvalidInput, "invalid container path")
	}
	if strings.HasPrefix(raw, "/") {
		return "", envelope.New(envelope.CodeInvalidInput, "container path must be relative")
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", envelope.New(envelope.CodeInvalidInput, "container path cannot contain '..'")
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "." || cleaned == "" || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", envelope.New(envelope.CodeInvalidInput, "invalid container path")
	}
	return cleaned, nil
}

func (r Runner) baseEnv() []string {
	if len(r.Environ) > 0 {
		return append([]string(nil), r.Environ...)
	}
	return nil
}

// BootSimulator runs `xcrun simctl --set <deviceSet> bootstatus <udid> -b`
// tracked in its own process group and streams closed boot phase transitions.
func (r Runner) BootSimulator(ctx context.Context, tracker *ProcessTracker, xcrunPath, deviceSet, udid string, onPhase func(string)) error {
	if err := ValidateDeviceSet(deviceSet); err != nil {
		return err
	}
	if err := ValidateUDID(udid); err != nil {
		return err
	}
	cmdCtx, cancel := context.WithTimeout(ctx, defaultBootTimeout)
	defer cancel()

	lastPhase := ""
	emitPhase := func(p string) {
		if onPhase != nil && p != "" && p != lastPhase {
			lastPhase = p
			onPhase(p)
		}
	}
	emitPhase("starting")

	stderrStr, err := runTrackedLines(cmdCtx, tracker, xcrunPath, []string{
		"simctl", "--set", deviceSet, "bootstatus", udid, "-b",
	}, r.baseEnv(), func(line string) {
		emitPhase(classifyBootPhase(line))
	})
	if err != nil {
		if tracker != nil && tracker.Stopped() {
			return err
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(cmdCtx.Err(), context.DeadlineExceeded) {
			return envelope.New(envelope.CodeInternal, "simulator boot timed out after %s", defaultBootTimeout).WithRetryable(true)
		}
		_ = stderrStr
		return envelope.New(envelope.CodeInternal, "simctl bootstatus failed")
	}
	emitPhase("ready")
	return nil
}

func classifyBootPhase(line string) string {
	low := strings.ToLower(strings.TrimSpace(line))
	switch {
	case low == "":
		return ""
	case strings.Contains(low, "finished"):
		return "ready"
	case strings.Contains(low, "migration") || strings.Contains(low, "migrating"):
		return "migration"
	case strings.Contains(low, "boot") || strings.Contains(low, "waiting") || strings.Contains(low, "starting"):
		return "booting"
	default:
		return "booting"
	}
}

// ShutdownSimulator runs `xcrun simctl --set <deviceSet> shutdown <udid>` as
// post-barrier inert housekeeping (called ONLY if this lease booted the
// simulator).
func (r Runner) ShutdownSimulator(ctx context.Context, xcrunPath, deviceSet, udid string) error {
	if err := ValidateDeviceSet(deviceSet); err != nil {
		return err
	}
	if err := ValidateUDID(udid); err != nil {
		return err
	}
	cmdCtx, cancel := context.WithTimeout(ctx, defaultShutdownTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	err := runTracked(cmdCtx, nil, xcrunPath, []string{
		"simctl", "--set", deviceSet, "shutdown", udid,
	}, r.baseEnv(), nil, &stdout, &stderr)
	if err != nil {
		// Already shutdown is idempotent housekeeping success.
		if strings.Contains(strings.ToLower(stderr.String()), "current state: shutdown") {
			return nil
		}
		return envelope.New(envelope.CodeInternal, "simctl shutdown failed")
	}
	return nil
}

// DeviceInfo queries read-only zero-secret device info for the pinned target.
func (r Runner) DeviceInfo(ctx context.Context, tracker *ProcessTracker, xcrunPath string, target Target) (DeviceDetails, error) {
	if err := ValidateTarget(target); err != nil {
		return DeviceDetails{}, err
	}
	cmdCtx, cancel := context.WithTimeout(ctx, defaultOpTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	if target.IsSimulator {
		err := runTracked(cmdCtx, tracker, xcrunPath, []string{
			"simctl", "--set", target.DeviceSet, "list", "-j",
		}, r.baseEnv(), nil, &stdout, &stderr)
		if err != nil {
			return DeviceDetails{}, wrapXcrunErr("simctl list", tracker, cmdCtx, stderr.String(), err)
		}
		sims, err := ParseSimctlList(stdout.Bytes(), target.DeviceSet)
		if err != nil {
			return DeviceDetails{}, err
		}
		sim, ok := sims[target.UDID]
		if !ok {
			return DeviceDetails{}, envelope.New(envelope.CodeSlotOffline, "leased simulator is no longer present")
		}
		return DeviceDetails{
			Name:      sim.Name,
			Model:     sim.Name,
			OSVersion: FormatRuntimeVersion(sim.Runtime),
			State:     strings.ToLower(strings.TrimSpace(sim.State)),
		}, nil
	}
	err := runTracked(cmdCtx, tracker, xcrunPath, []string{
		"devicectl", "device", "info", "details", "--device", target.CoreDeviceID, "--json-output", "-",
	}, r.baseEnv(), nil, &stdout, &stderr)
	if err != nil {
		return DeviceDetails{}, wrapXcrunErr("devicectl device info details", tracker, cmdCtx, stderr.String(), err)
	}
	return parseDevicectlDetails(stdout.Bytes())
}

// FormatRuntimeVersion converts CoreSimulator runtime identifiers like
// "com.apple.CoreSimulator.SimRuntime.iOS-27-0" into "iOS 27.0".
func FormatRuntimeVersion(rt string) string {
	const prefix = "com.apple.CoreSimulator.SimRuntime."
	s := strings.TrimPrefix(strings.TrimSpace(rt), prefix)
	if s == "" {
		return ""
	}
	parts := strings.Split(s, "-")
	if len(parts) >= 2 {
		return parts[0] + " " + strings.Join(parts[1:], ".")
	}
	return s
}

func parseDevicectlDetails(raw []byte) (DeviceDetails, error) {
	trimmed := bytes.TrimSpace(raw)
	var doc struct {
		Info struct {
			Outcome string `json:"outcome"`
		} `json:"info"`
		Result struct {
			DeviceProperties struct {
				Name             string `json:"name"`
				OSVersionNumber  string `json:"osVersionNumber"`
				OSBuildUpdate    string `json:"osBuildUpdate"`
				BootState        string `json:"bootState"`
				DeveloperModeSts string `json:"developerModeStatus"`
			} `json:"deviceProperties"`
			HardwareProperties struct {
				MarketingName string `json:"marketingName"`
				ProductType   string `json:"productType"`
				Platform      string `json:"platform"`
			} `json:"hardwareProperties"`
			ConnectionProperties struct {
				TunnelState string `json:"tunnelState"`
			} `json:"connectionProperties"`
		} `json:"result"`
	}
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return DeviceDetails{}, envelope.New(envelope.CodeInternal, "parse devicectl details JSON: %v", err)
	}
	if doc.Info.Outcome != "" && !strings.EqualFold(doc.Info.Outcome, "success") {
		return DeviceDetails{}, envelope.New(envelope.CodeInternal, "devicectl details reported outcome %q", doc.Info.Outcome)
	}
	model := cleanLabel(doc.Result.HardwareProperties.MarketingName, doc.Result.HardwareProperties.ProductType)
	name := cleanLabel(doc.Result.DeviceProperties.Name, model)
	osVer := strings.TrimSpace(doc.Result.DeviceProperties.OSVersionNumber)
	if osVer != "" && doc.Result.HardwareProperties.Platform != "" && !strings.HasPrefix(strings.ToLower(osVer), "ios") {
		osVer = doc.Result.HardwareProperties.Platform + " " + osVer
	}
	state := strings.ToLower(strings.TrimSpace(doc.Result.ConnectionProperties.TunnelState))
	if state == "" {
		state = strings.ToLower(strings.TrimSpace(doc.Result.DeviceProperties.BootState))
	}
	if state == "" {
		state = "device"
	}
	return DeviceDetails{
		Name:      name,
		Model:     model,
		OSVersion: cleanLabel(osVer, ""),
		State:     state,
	}, nil
}

// ListApps enumerates installed applications on the pinned iOS target.
func (r Runner) ListApps(ctx context.Context, tracker *ProcessTracker, xcrunPath string, target Target) ([]AppInfo, error) {
	if err := ValidateTarget(target); err != nil {
		return nil, err
	}
	cmdCtx, cancel := context.WithTimeout(ctx, defaultOpTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	if target.IsSimulator {
		err := runTracked(cmdCtx, tracker, xcrunPath, []string{
			"simctl", "--set", target.DeviceSet, "listapps", target.UDID,
		}, r.baseEnv(), nil, &stdout, &stderr)
		if err != nil {
			return nil, wrapXcrunErr("simctl listapps", tracker, cmdCtx, stderr.String(), err)
		}
		return ParseSimctlListApps(stdout.Bytes()), nil
	}
	err := runTracked(cmdCtx, tracker, xcrunPath, []string{
		"devicectl", "device", "info", "apps", "--device", target.CoreDeviceID, "--json-output", "-",
	}, r.baseEnv(), nil, &stdout, &stderr)
	if err != nil {
		return nil, wrapXcrunErr("devicectl device info apps", tracker, cmdCtx, stderr.String(), err)
	}
	return ParseDevicectlApps(stdout.Bytes())
}

// ParseDevicectlApps parses `devicectl device info apps --json-output -`.
func ParseDevicectlApps(raw []byte) ([]AppInfo, error) {
	trimmed := bytes.TrimSpace(raw)
	var doc struct {
		Info struct {
			Outcome string `json:"outcome"`
		} `json:"info"`
		Result struct {
			Apps []struct {
				BundleIdentifier string `json:"bundleIdentifier"`
				Name             string `json:"name"`
				Version          string `json:"version"`
				AppClip          bool   `json:"appClip"`
				Hidden           bool   `json:"hidden"`
				Internal         bool   `json:"internal"`
				URL              string `json:"url"`
			} `json:"apps"`
		} `json:"result"`
	}
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "parse devicectl apps JSON: %v", err)
	}
	if doc.Info.Outcome != "" && !strings.EqualFold(doc.Info.Outcome, "success") {
		return nil, envelope.New(envelope.CodeInternal, "devicectl apps reported outcome %q", doc.Info.Outcome)
	}
	out := make([]AppInfo, 0, len(doc.Result.Apps))
	for _, a := range doc.Result.Apps {
		bid := strings.TrimSpace(a.BundleIdentifier)
		if bid == "" {
			continue
		}
		appType := "User"
		if a.Internal {
			appType = "System"
		}
		out = append(out, AppInfo{
			BundleID:   bid,
			Name:       cleanLabel(a.Name, ""),
			Version:    cleanLabel(a.Version, ""),
			AppType:    appType,
			BundlePath: a.URL,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].BundleID < out[j].BundleID })
	return out, nil
}

// ParseSimctlListApps parses `simctl listapps` output, supporting both JSON
// (used in fake test fixtures) and Apple's OpenStep ASCII plist format emitted
// by real `xcrun simctl listapps`.
func ParseSimctlListApps(raw []byte) []AppInfo {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	// Try JSON map first (useful for structured fixtures).
	var jsonMap map[string]struct {
		CFBundleIdentifier  string `json:"CFBundleIdentifier"`
		CFBundleDisplayName string `json:"CFBundleDisplayName"`
		CFBundleName        string `json:"CFBundleName"`
		CFBundleVersion     string `json:"CFBundleVersion"`
		ApplicationType     string `json:"ApplicationType"`
	}
	if bytes.HasPrefix(trimmed, []byte("{")) && json.Unmarshal(trimmed, &jsonMap) == nil && len(jsonMap) > 0 {
		out := make([]AppInfo, 0, len(jsonMap))
		for k, v := range jsonMap {
			bid := strings.TrimSpace(v.CFBundleIdentifier)
			if bid == "" {
				bid = strings.TrimSpace(k)
			}
			if bid == "" {
				continue
			}
			name := cleanLabel(v.CFBundleDisplayName, cleanLabel(v.CFBundleName, ""))
			out = append(out, AppInfo{
				BundleID: bid,
				Name:     name,
				Version:  cleanLabel(v.CFBundleVersion, ""),
				AppType:  cleanLabel(v.ApplicationType, ""),
			})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].BundleID < out[j].BundleID })
		return out
	}

	// OpenStep ASCII plist emitted by `xcrun simctl listapps`.
	parsed, err := parseOpenStepPlist(string(trimmed))
	if err != nil {
		return nil
	}
	rootDict, ok := parsed.(map[string]any)
	if !ok {
		return nil
	}
	out := make([]AppInfo, 0, len(rootDict))
	for k, rawEntry := range rootDict {
		entry, ok := rawEntry.(map[string]any)
		if !ok {
			continue
		}
		strField := func(name string) string {
			v, _ := entry[name].(string)
			return strings.TrimSpace(v)
		}
		bid := strField("CFBundleIdentifier")
		if bid == "" {
			bid = strings.TrimSpace(k)
		}
		if bid == "" {
			continue
		}
		name := cleanLabel(strField("CFBundleDisplayName"), cleanLabel(strField("CFBundleName"), ""))
		out = append(out, AppInfo{
			BundleID: bid,
			Name:     name,
			Version:  cleanLabel(strField("CFBundleVersion"), ""),
			AppType:  cleanLabel(strField("ApplicationType"), ""),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].BundleID < out[j].BundleID })
	return out
}

// InstallApp installs an already-validated staged .app bundle onto target.
func (r Runner) InstallApp(ctx context.Context, tracker *ProcessTracker, xcrunPath string, target Target, stagedAppPath string) error {
	if err := ValidateTarget(target); err != nil {
		return err
	}
	if stagedAppPath == "" || !filepath.IsAbs(stagedAppPath) {
		return envelope.New(envelope.CodeInvalidInput, "install requires an absolute staged app path")
	}
	cmdCtx, cancel := context.WithTimeout(ctx, defaultInstallTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	if target.IsSimulator {
		err := runTracked(cmdCtx, tracker, xcrunPath, []string{
			"simctl", "--set", target.DeviceSet, "install", target.UDID, stagedAppPath,
		}, r.baseEnv(), nil, &stdout, &stderr)
		if err != nil {
			return wrapXcrunErr("simctl install", tracker, cmdCtx, stderr.String(), err)
		}
		return nil
	}
	err := runTracked(cmdCtx, tracker, xcrunPath, []string{
		"devicectl", "device", "install", "app", "--device", target.CoreDeviceID, "--json-output", "-", stagedAppPath,
	}, r.baseEnv(), nil, &stdout, &stderr)
	if err != nil {
		return wrapXcrunErr("devicectl device install app", tracker, cmdCtx, stderr.String(), err)
	}
	return checkDevicectlOutcome(stdout.Bytes(), "devicectl device install app")
}

// UninstallApp removes a validated non-system, non-WDA bundle from target.
func (r Runner) UninstallApp(ctx context.Context, tracker *ProcessTracker, xcrunPath string, target Target, bundleID string) error {
	if err := ValidateTarget(target); err != nil {
		return err
	}
	if err := ValidateBundleID(bundleID); err != nil {
		return err
	}
	cmdCtx, cancel := context.WithTimeout(ctx, defaultOpTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	if target.IsSimulator {
		err := runTracked(cmdCtx, tracker, xcrunPath, []string{
			"simctl", "--set", target.DeviceSet, "uninstall", target.UDID, bundleID,
		}, r.baseEnv(), nil, &stdout, &stderr)
		if err != nil {
			return wrapXcrunErr("simctl uninstall", tracker, cmdCtx, stderr.String(), err)
		}
		return nil
	}
	err := runTracked(cmdCtx, tracker, xcrunPath, []string{
		"devicectl", "device", "uninstall", "app", "--device", target.CoreDeviceID, "--json-output", "-", bundleID,
	}, r.baseEnv(), nil, &stdout, &stderr)
	if err != nil {
		return wrapXcrunErr("devicectl device uninstall app", tracker, cmdCtx, stderr.String(), err)
	}
	return checkDevicectlOutcome(stdout.Bytes(), "devicectl device uninstall app")
}

// LaunchApp launches a validated non-system, non-WDA bundle with argv args and
// validated non-DYLD_* env vars. When opts.Console is true, stdout/stderr are
// streamed to consoleOut (and devicectl omits `--json-output -`, which
// devicectl 636.3 rejects alongside `--console`).
func (r Runner) LaunchApp(ctx context.Context, tracker *ProcessTracker, xcrunPath string, target Target, opts LaunchOptions, consoleOut io.Writer) (LaunchResult, error) {
	if err := ValidateTarget(target); err != nil {
		return LaunchResult{}, err
	}
	if err := ValidateBundleID(opts.BundleID); err != nil {
		return LaunchResult{}, err
	}
	simEnv, cleanEnv, err := ValidateChildEnv(opts.Env)
	if err != nil {
		return LaunchResult{}, err
	}
	for _, arg := range opts.Args {
		if strings.ContainsRune(arg, 0) {
			return LaunchResult{}, envelope.New(envelope.CodeInvalidInput, "launch arguments cannot contain NUL bytes")
		}
	}

	if target.IsSimulator {
		args := []string{"simctl", "--set", target.DeviceSet, "launch"}
		if opts.TerminateExisting {
			args = append(args, "--terminate-running-process")
		}
		if opts.Console {
			args = append(args, "--console-pty")
		}
		args = append(args, target.UDID, opts.BundleID)
		args = append(args, opts.Args...)

		if opts.Console {
			out := consoleOut
			if out == nil {
				out = io.Discard
			}
			var stderr bytes.Buffer
			err := runTrackedWithSignal(ctx, tracker, xcrunPath, args, r.baseEnv(), simEnv, out, &stderr, true)
			if err != nil {
				return LaunchResult{}, wrapXcrunErr("simctl launch", tracker, ctx, stderr.String(), err)
			}
			return LaunchResult{}, nil
		}

		cmdCtx, cancel := context.WithTimeout(ctx, defaultOpTimeout)
		defer cancel()
		var stdout, stderr bytes.Buffer
		err := runTracked(cmdCtx, tracker, xcrunPath, args, r.baseEnv(), simEnv, &stdout, &stderr)
		if err != nil {
			return LaunchResult{}, wrapXcrunErr("simctl launch", tracker, cmdCtx, stderr.String(), err)
		}
		pid := 0
		if m := simctlLaunchPIDRe.FindStringSubmatch(strings.TrimSpace(stdout.String())); len(m) == 2 {
			pid, _ = strconv.Atoi(m[1])
		}
		return LaunchResult{PID: pid}, nil
	}

	// Physical device: devicectl device process launch
	args := []string{"devicectl", "device", "process", "launch"}
	if opts.TerminateExisting {
		args = append(args, "--terminate-existing")
	}
	if opts.Console {
		args = append(args, "--console")
	}
	if len(cleanEnv) > 0 {
		envJSON, merr := json.Marshal(cleanEnv)
		if merr != nil {
			return LaunchResult{}, envelope.New(envelope.CodeInternal, "marshal launch env: %v", merr)
		}
		args = append(args, "-e", string(envJSON))
	}
	args = append(args, "--device", target.CoreDeviceID)
	if !opts.Console {
		// devicectl 636.3 rejects `--json-output -` when `--console` is set.
		args = append(args, "--json-output", "-")
	}
	args = append(args, opts.BundleID)
	args = append(args, opts.Args...)

	if opts.Console {
		out := consoleOut
		if out == nil {
			out = io.Discard
		}
		var stderr bytes.Buffer
		err := runTracked(ctx, tracker, xcrunPath, args, r.baseEnv(), nil, out, &stderr)
		if err != nil {
			return LaunchResult{}, wrapXcrunErr("devicectl device process launch", tracker, ctx, stderr.String(), err)
		}
		return LaunchResult{}, nil
	}

	cmdCtx, cancel := context.WithTimeout(ctx, defaultOpTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	err = runTracked(cmdCtx, tracker, xcrunPath, args, r.baseEnv(), nil, &stdout, &stderr)
	if err != nil {
		return LaunchResult{}, wrapXcrunErr("devicectl device process launch", tracker, cmdCtx, stderr.String(), err)
	}
	var doc struct {
		Info struct {
			Outcome string `json:"outcome"`
		} `json:"info"`
		Result struct {
			Process struct {
				ProcessIdentifier int `json:"processIdentifier"`
			} `json:"process"`
		} `json:"result"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &doc); err != nil {
		return LaunchResult{}, envelope.New(envelope.CodeInternal, "parse devicectl launch JSON: %v", err)
	}
	if doc.Info.Outcome != "" && !strings.EqualFold(doc.Info.Outcome, "success") {
		return LaunchResult{}, envelope.New(envelope.CodeInternal, "devicectl launch reported outcome %q", doc.Info.Outcome)
	}
	return LaunchResult{PID: doc.Result.Process.ProcessIdentifier}, nil
}

// TerminateApp stops a validated non-system, non-WDA bundle on target.
// On physical iOS devices, it resolves bundle -> pid via
// `devicectl device info processes`, refusing pid <= 1, system paths, and WDA
// runner processes, then calls `devicectl device process terminate --pid`.
func (r Runner) TerminateApp(ctx context.Context, tracker *ProcessTracker, xcrunPath string, target Target, bundleID string) error {
	if err := ValidateTarget(target); err != nil {
		return err
	}
	if err := ValidateBundleID(bundleID); err != nil {
		return err
	}
	cmdCtx, cancel := context.WithTimeout(ctx, defaultOpTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	if target.IsSimulator {
		err := runTracked(cmdCtx, tracker, xcrunPath, []string{
			"simctl", "--set", target.DeviceSet, "terminate", target.UDID, bundleID,
		}, r.baseEnv(), nil, &stdout, &stderr)
		if err != nil {
			return wrapXcrunErr("simctl terminate", tracker, cmdCtx, stderr.String(), err)
		}
		return nil
	}

	// Physical: resolve bundle -> installed app bundle path (if reported) and
	// running processes via devicectl device info processes.
	appURL := ""
	if apps, aerr := r.ListApps(cmdCtx, tracker, xcrunPath, target); aerr == nil {
		for _, a := range apps {
			if a.BundleID == bundleID {
				appURL = strings.TrimPrefix(a.BundlePath, "file://")
				break
			}
		}
	}

	err := runTracked(cmdCtx, tracker, xcrunPath, []string{
		"devicectl", "device", "info", "processes", "--device", target.CoreDeviceID, "--json-output", "-",
	}, r.baseEnv(), nil, &stdout, &stderr)
	if err != nil {
		return wrapXcrunErr("devicectl device info processes", tracker, cmdCtx, stderr.String(), err)
	}
	pids, err := resolvePhysicalBundlePIDs(stdout.Bytes(), bundleID, appURL)
	if err != nil {
		return err
	}
	if len(pids) == 0 {
		return envelope.New(envelope.CodeNotFound, "no running process found for bundle %q", bundleID)
	}
	for _, pid := range pids {
		var tOut, tErr bytes.Buffer
		err := runTracked(cmdCtx, tracker, xcrunPath, []string{
			"devicectl", "device", "process", "terminate",
			"--device", target.CoreDeviceID,
			"--pid", strconv.Itoa(pid),
			"--json-output", "-",
		}, r.baseEnv(), nil, &tOut, &tErr)
		if err != nil {
			return wrapXcrunErr("devicectl device process terminate", tracker, cmdCtx, tErr.String(), err)
		}
		if err := checkDevicectlOutcome(tOut.Bytes(), "devicectl device process terminate"); err != nil {
			return err
		}
	}
	return nil
}

func resolvePhysicalBundlePIDs(raw []byte, bundleID, appPath string) ([]int, error) {
	var doc struct {
		Info struct {
			Outcome string `json:"outcome"`
		} `json:"info"`
		Result struct {
			RunningProcesses []struct {
				ProcessIdentifier int    `json:"processIdentifier"`
				Executable        string `json:"executable"`
				BundleIdentifier  string `json:"bundleIdentifier"`
			} `json:"runningProcesses"`
		} `json:"result"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(raw), &doc); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "parse devicectl processes JSON: %v", err)
	}
	if doc.Info.Outcome != "" && !strings.EqualFold(doc.Info.Outcome, "success") {
		return nil, envelope.New(envelope.CodeInternal, "devicectl processes reported outcome %q", doc.Info.Outcome)
	}
	cleanAppPath := strings.TrimSuffix(strings.TrimSpace(appPath), "/")
	var pids []int
	for _, p := range doc.Result.RunningProcesses {
		execPath := strings.TrimPrefix(strings.TrimSpace(p.Executable), "file://")
		matched := false
		if p.BundleIdentifier != "" && p.BundleIdentifier == bundleID {
			matched = true
		} else if cleanAppPath != "" && execPath != "" && (execPath == cleanAppPath || strings.HasPrefix(execPath, cleanAppPath+"/")) {
			matched = true
		} else if execPath != "" && strings.Contains(execPath, "/"+bundleID+"/") {
			matched = true
		}
		if !matched {
			continue
		}
		if p.ProcessIdentifier <= 1 {
			return nil, envelope.New(envelope.CodeGuardRefused, "refusing to terminate pid %d", p.ProcessIdentifier)
		}
		if isProtectedIOSProcessPath(execPath) || IsWDABundleID(p.BundleIdentifier) || IsWDABundleID(execPath) {
			return nil, envelope.New(envelope.CodeGuardRefused, "refusing to terminate protected system or WDA process")
		}
		pids = append(pids, p.ProcessIdentifier)
	}
	return pids, nil
}

func isProtectedIOSProcessPath(p string) bool {
	if p == "" {
		return false
	}
	clean := path.Clean(p)
	for _, prefix := range []string{"/System/", "/usr/", "/sbin/", "/bin/", "/Developer/", "/Library/Apple/"} {
		if strings.HasPrefix(clean, prefix) {
			return true
		}
	}
	return false
}

// StreamLogs streams bounded NDJSON simulator logs for a validated bundle ID
// using relative `log` inside the simulator runtime (NEVER a leading `/` path,
// which simctl spawn resolves against the host macOS root). Physical devices
// return capability_unsupported (spec §4.2).
func (r Runner) StreamLogs(ctx context.Context, tracker *ProcessTracker, xcrunPath string, target Target, opts LogsOptions, out io.Writer) error {
	if err := ValidateTarget(target); err != nil {
		return err
	}
	if err := ValidateBundleID(opts.BundleID); err != nil {
		return err
	}
	if !target.IsSimulator {
		return envelope.New(
			envelope.CodeCapabilityUnsupported,
			"system-wide OS log streaming is unsupported on physical iOS devices; use `device-slot ios launch --console` for app stdout/stderr",
		)
	}
	dur := opts.Duration
	if dur <= 0 || dur > defaultLogsMaxDuration {
		dur = defaultLogsMaxDuration
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 || maxBytes > defaultLogsMaxBytes {
		maxBytes = defaultLogsMaxBytes
	}
	if out == nil {
		out = io.Discard
	}

	// Build predicate strictly from validated reverse-DNS bundle ID (which only
	// permits [A-Za-z0-9-.], zero quotes or predicate injection possible).
	predicate := fmt.Sprintf(`subsystem == "%s" OR processImagePath CONTAINS "%s"`, opts.BundleID, opts.BundleID)
	logCtx, cancel := context.WithTimeout(ctx, dur)
	defer cancel()

	bw := &boundedWriter{
		w:        out,
		limit:    maxBytes,
		onExceed: cancel,
	}
	var stderr bytes.Buffer
	// CRITICAL: "log" MUST remain a relative executable name (no leading "/").
	// Use gracefulSIGINT so normal duration/byte-cap stop lets simctl spawn
	// terminate the spawned log stream inside launchd_sim cleanly.
	err := runTrackedWithSignal(logCtx, tracker, xcrunPath, []string{
		"simctl", "--set", target.DeviceSet, "spawn", target.UDID,
		"log", "stream", "--style", "ndjson", "--predicate", predicate,
	}, r.baseEnv(), nil, bw, &stderr, true)
	if tracker != nil && tracker.Stopped() {
		return err
	}
	// Normal bounded stop on requested duration or byte cap is clean completion.
	if bw.exceeded || errors.Is(logCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		return nil
	}
	if err != nil {
		return wrapXcrunErr("simctl spawn log stream", tracker, ctx, stderr.String(), err)
	}
	return nil
}

type boundedWriter struct {
	w        io.Writer
	limit    int64
	written  int64
	exceeded bool
	onExceed func()
}

func (b *boundedWriter) Write(p []byte) (int, error) {
	if b.exceeded {
		return len(p), nil
	}
	rem := b.limit - b.written
	if rem <= 0 {
		b.exceeded = true
		if b.onExceed != nil {
			b.onExceed()
		}
		return len(p), nil
	}
	toWrite := p
	hitLimit := false
	if int64(len(toWrite)) > rem {
		toWrite = toWrite[:rem]
		hitLimit = true
	}
	n, err := b.w.Write(toWrite)
	b.written += int64(n)
	if err != nil {
		return n, err
	}
	if hitLimit || b.written >= b.limit {
		b.exceeded = true
		if b.onExceed != nil {
			b.onExceed()
		}
	}
	return len(p), nil
}

// Screenshot captures a PNG screenshot to a temporary file inside tmpDir
// (NEVER passing `-` as the screenshot path), reads the bytes, and unlinks the
// temporary file unconditionally (v1.0.0 spec §4.2).
func (r Runner) Screenshot(ctx context.Context, tracker *ProcessTracker, xcrunPath string, target Target, tmpDir string) ([]byte, error) {
	if err := ValidateTarget(target); err != nil {
		return nil, err
	}
	if tmpDir == "" || !filepath.IsAbs(tmpDir) {
		return nil, envelope.New(envelope.CodeInvalidInput, "screenshot requires an absolute temporary staging directory")
	}
	tmpPath, err := randomStagingFile(tmpDir, "shot-", ".png")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(tmpPath) }()

	cmdCtx, cancel := context.WithTimeout(ctx, defaultOpTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	if target.IsSimulator {
		err = runTracked(cmdCtx, tracker, xcrunPath, []string{
			"simctl", "--set", target.DeviceSet, "io", target.UDID, "screenshot", tmpPath,
		}, r.baseEnv(), nil, &stdout, &stderr)
		if err != nil {
			return nil, wrapXcrunErr("simctl io screenshot", tracker, cmdCtx, stderr.String(), err)
		}
	} else {
		err = runTracked(cmdCtx, tracker, xcrunPath, []string{
			"devicectl", "device", "capture", "screenshot",
			"--device", target.CoreDeviceID,
			"--destination", tmpPath,
			"--json-output", "-",
		}, r.baseEnv(), nil, &stdout, &stderr)
		if err != nil {
			return nil, wrapXcrunErr("devicectl device capture screenshot", tracker, cmdCtx, stderr.String(), err)
		}
		if err := checkDevicectlOutcome(stdout.Bytes(), "devicectl device capture screenshot"); err != nil {
			return nil, err
		}
	}

	f, err := os.Open(tmpPath)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "read captured screenshot: %v", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, defaultScreenshotMaxSize+1))
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "read captured screenshot: %v", err)
	}
	if len(data) > defaultScreenshotMaxSize {
		return nil, envelope.New(envelope.CodeInternal, "captured screenshot exceeds %d byte cap", defaultScreenshotMaxSize)
	}
	if len(data) == 0 {
		return nil, envelope.New(envelope.CodeInternal, "captured screenshot was empty")
	}
	return data, nil
}

// PullFile copies a single regular file from an app's data container to out.
// Simulators resolve the container via `simctl get_app_container ... data` and
// read strictly through `os.OpenRoot`; physical devices use
// `devicectl device copy from --domain-type appDataContainer`.
func (r Runner) PullFile(ctx context.Context, tracker *ProcessTracker, xcrunPath string, target Target, bundleID, relPath, tmpDir string, out io.Writer) (int64, error) {
	if err := ValidateTarget(target); err != nil {
		return 0, err
	}
	if err := ValidateBundleID(bundleID); err != nil {
		return 0, err
	}
	cleanRel, err := ValidateContainerRelPath(relPath)
	if err != nil {
		return 0, err
	}
	if target.IsSimulator {
		containerDir, err := r.getSimulatorDataContainer(ctx, tracker, xcrunPath, target, bundleID)
		if err != nil {
			return 0, err
		}
		root, err := os.OpenRoot(containerDir)
		if err != nil {
			return 0, envelope.New(envelope.CodeInternal, "open simulator app data container failed")
		}
		defer root.Close()
		info, err := root.Stat(cleanRel)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return 0, envelope.New(envelope.CodeNotFound, "file %q not found in app data container", cleanRel)
			}
			return 0, envelope.New(envelope.CodeInvalidInput, "cannot access %q in app data container", cleanRel)
		}
		if !info.Mode().IsRegular() {
			return 0, envelope.New(envelope.CodeInvalidInput, "container path %q is not a regular file", cleanRel)
		}
		if info.Size() > maxPullFileBytes {
			return 0, envelope.New(envelope.CodeInvalidInput, "container file %q exceeds %d byte pull cap", cleanRel, maxPullFileBytes)
		}
		f, err := root.Open(cleanRel)
		if err != nil {
			return 0, envelope.New(envelope.CodeInternal, "open %q in app data container failed", cleanRel)
		}
		defer f.Close()
		n, cerr := io.Copy(out, io.LimitReader(f, maxPullFileBytes+1))
		if cerr != nil {
			return n, cerr
		}
		if n > maxPullFileBytes {
			return n, envelope.New(envelope.CodeInvalidInput, "container file %q exceeds %d byte pull cap", cleanRel, maxPullFileBytes)
		}
		return n, nil
	}

	if tmpDir == "" || !filepath.IsAbs(tmpDir) {
		return 0, envelope.New(envelope.CodeInvalidInput, "physical pull requires an absolute staging directory")
	}
	tmpPath, err := randomStagingFile(tmpDir, "pull-", ".bin")
	if err != nil {
		return 0, err
	}
	defer func() { _ = os.RemoveAll(tmpPath) }()

	cmdCtx, cancel := context.WithTimeout(ctx, defaultOpTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	err = runTracked(cmdCtx, tracker, xcrunPath, []string{
		"devicectl", "device", "copy", "from",
		"--device", target.CoreDeviceID,
		"--domain-type", "appDataContainer",
		"--domain-identifier", bundleID,
		"--source", cleanRel,
		"--destination", tmpPath,
		"--json-output", "-",
	}, r.baseEnv(), nil, &stdout, &stderr)
	if err != nil {
		return 0, wrapXcrunErr("devicectl device copy from", tracker, cmdCtx, stderr.String(), err)
	}
	if err := checkDevicectlOutcome(stdout.Bytes(), "devicectl device copy from"); err != nil {
		return 0, err
	}
	st, err := os.Lstat(tmpPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, envelope.New(envelope.CodeNotFound, "file %q not found in app data container", cleanRel)
		}
		return 0, envelope.New(envelope.CodeInternal, "stat pulled file: %v", err)
	}
	if !st.Mode().IsRegular() {
		return 0, envelope.New(envelope.CodeInvalidInput, "container path %q is not a regular file", cleanRel)
	}
	if st.Size() > maxPullFileBytes {
		return 0, envelope.New(envelope.CodeInvalidInput, "container file %q exceeds %d byte pull cap", cleanRel, maxPullFileBytes)
	}
	f, err := os.Open(tmpPath)
	if err != nil {
		return 0, envelope.New(envelope.CodeInternal, "read pulled file: %v", err)
	}
	defer f.Close()
	n, cerr := io.Copy(out, io.LimitReader(f, maxPullFileBytes+1))
	if cerr != nil {
		return n, cerr
	}
	if n > maxPullFileBytes {
		return n, envelope.New(envelope.CodeInvalidInput, "container file %q exceeds %d byte pull cap", cleanRel, maxPullFileBytes)
	}
	return n, nil
}

// PushFile writes a single regular file from src into an app's data container.
// Simulators write strictly through `os.OpenRoot(containerDir)`; physical
// devices stage into tmpDir and run `devicectl device copy to`.
func (r Runner) PushFile(ctx context.Context, tracker *ProcessTracker, xcrunPath string, target Target, bundleID, relPath, tmpDir string, src io.Reader, maxBytes int64) (int64, error) {
	if err := ValidateTarget(target); err != nil {
		return 0, err
	}
	if err := ValidateBundleID(bundleID); err != nil {
		return 0, err
	}
	cleanRel, err := ValidateContainerRelPath(relPath)
	if err != nil {
		return 0, err
	}
	if maxBytes <= 0 {
		maxBytes = 256 << 20 // 256 MiB default cap for single file push
	}
	if target.IsSimulator {
		containerDir, err := r.getSimulatorDataContainer(ctx, tracker, xcrunPath, target, bundleID)
		if err != nil {
			return 0, err
		}
		if tracker != nil && tracker.Stopped() {
			return 0, envelope.New(envelope.CodePreempted, "access revoked")
		}
		root, err := os.OpenRoot(containerDir)
		if err != nil {
			return 0, envelope.New(envelope.CodeInternal, "open simulator app data container failed")
		}
		defer root.Close()
		dir := path.Dir(cleanRel)
		if dir != "." && dir != "" {
			if err := root.MkdirAll(dir, 0o755); err != nil {
				return 0, envelope.New(envelope.CodeInvalidInput, "create parent directory in app data container failed")
			}
		}
		var rnd [12]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return 0, envelope.New(envelope.CodeInternal, "generate temporary push filename failed")
		}
		tmpRel := ".ds-push-" + hex.EncodeToString(rnd[:])
		if dir != "." && dir != "" {
			tmpRel = path.Join(dir, tmpRel)
		}
		f, err := root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return 0, envelope.New(envelope.CodeInvalidInput, "create temporary file in app data container failed")
		}
		committed := false
		defer func() {
			if !committed {
				_ = root.Remove(tmpRel)
			}
		}()
		n, cerr := io.Copy(f, io.LimitReader(src, maxBytes+1))
		if cerr != nil {
			_ = f.Close()
			return n, envelope.New(envelope.CodeInternal, "write file into app data container failed")
		}
		if n > maxBytes {
			_ = f.Close()
			return n, envelope.New(envelope.CodeInvalidInput, "pushed file exceeds %d byte cap", maxBytes)
		}
		if tracker != nil && tracker.Stopped() {
			_ = f.Close()
			return n, envelope.New(envelope.CodePreempted, "access revoked")
		}
		// Keep staged payload strictly 0600 during upload; on publication
		// preserve an existing target's permissions inside os.Root and apply
		// kernel umask (0666 &^ umask) for newly created files.
		targetPerm := os.FileMode(0o600)
		if existing, stErr := root.Stat(cleanRel); stErr == nil {
			targetPerm = existing.Mode().Perm()
		} else if errors.Is(stErr, os.ErrNotExist) {
			var probeRnd [8]byte
			if _, rerr := rand.Read(probeRnd[:]); rerr == nil {
				probeRel := ".ds-mode-" + hex.EncodeToString(probeRnd[:])
				if dir != "." && dir != "" {
					probeRel = path.Join(dir, probeRel)
				}
				if pf, perr := root.OpenFile(probeRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o666); perr == nil {
					if pst, pserr := pf.Stat(); pserr == nil {
						targetPerm = pst.Mode().Perm()
					}
					_ = pf.Close()
					_ = root.Remove(probeRel)
				}
			}
		}
		if targetPerm != 0o600 {
			if chErr := f.Chmod(targetPerm); chErr != nil {
				_ = f.Close()
				return n, envelope.New(envelope.CodeInternal, "set pushed file mode failed")
			}
		}
		if closeErr := f.Close(); closeErr != nil {
			return n, envelope.New(envelope.CodeInternal, "close pushed file failed")
		}
		if tracker != nil && tracker.Stopped() {
			return n, envelope.New(envelope.CodePreempted, "access revoked")
		}
		if err := root.Rename(tmpRel, cleanRel); err != nil {
			return n, envelope.New(envelope.CodeInvalidInput, "replace %q in app data container failed", cleanRel)
		}
		committed = true
		return n, nil
	}

	if tmpDir == "" || !filepath.IsAbs(tmpDir) {
		return 0, envelope.New(envelope.CodeInvalidInput, "physical push requires an absolute staging directory")
	}
	tmpPath, err := randomStagingFile(tmpDir, "push-", ".bin")
	if err != nil {
		return 0, err
	}
	defer func() { _ = os.Remove(tmpPath) }()

	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, envelope.New(envelope.CodeInternal, "stage push file: %v", err)
	}
	n, cerr := io.Copy(f, io.LimitReader(src, maxBytes+1))
	closeErr := f.Close()
	if cerr != nil || closeErr != nil {
		return n, envelope.New(envelope.CodeInternal, "stage push file: %v", errors.Join(cerr, closeErr))
	}
	if n > maxBytes {
		return n, envelope.New(envelope.CodeInvalidInput, "pushed file exceeds %d byte cap", maxBytes)
	}

	cmdCtx, cancel := context.WithTimeout(ctx, defaultOpTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	err = runTracked(cmdCtx, tracker, xcrunPath, []string{
		"devicectl", "device", "copy", "to",
		"--device", target.CoreDeviceID,
		"--domain-type", "appDataContainer",
		"--domain-identifier", bundleID,
		"--source", tmpPath,
		"--destination", cleanRel,
		"--json-output", "-",
	}, r.baseEnv(), nil, &stdout, &stderr)
	if err != nil {
		return n, wrapXcrunErr("devicectl device copy to", tracker, cmdCtx, stderr.String(), err)
	}
	if err := checkDevicectlOutcome(stdout.Bytes(), "devicectl device copy to"); err != nil {
		return n, err
	}
	return n, nil
}

func (r Runner) getSimulatorDataContainer(ctx context.Context, tracker *ProcessTracker, xcrunPath string, target Target, bundleID string) (string, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, defaultOpTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	err := runTracked(cmdCtx, tracker, xcrunPath, []string{
		"simctl", "--set", target.DeviceSet, "get_app_container", target.UDID, bundleID, "data",
	}, r.baseEnv(), nil, &stdout, &stderr)
	if err != nil {
		return "", wrapXcrunErr("simctl get_app_container", tracker, cmdCtx, stderr.String(), err)
	}
	containerDir := strings.TrimSpace(stdout.String())
	if containerDir == "" || !filepath.IsAbs(containerDir) {
		return "", envelope.New(envelope.CodeInternal, "simctl get_app_container returned invalid path")
	}
	return filepath.Clean(containerDir), nil
}

func randomStagingFile(dir, prefix, suffix string) (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", envelope.New(envelope.CodeInternal, "generate staging filename: %v", err)
	}
	return filepath.Join(dir, prefix+hex.EncodeToString(b[:])+suffix), nil
}

func checkDevicectlOutcome(raw []byte, op string) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	var doc struct {
		Info struct {
			Outcome string `json:"outcome"`
		} `json:"info"`
	}
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return envelope.New(envelope.CodeInternal, "parse %s JSON failed", op)
	}
	if doc.Info.Outcome != "" && !strings.EqualFold(doc.Info.Outcome, "success") {
		return envelope.New(envelope.CodeInternal, "%s did not succeed", op)
	}
	return nil
}

func wrapXcrunErr(op string, tracker *ProcessTracker, ctx context.Context, _ string, err error) error {
	if tracker != nil && tracker.Stopped() {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return envelope.New(envelope.CodeInternal, "%s timed out", op).WithRetryable(true)
	}
	return envelope.New(envelope.CodeInternal, "%s failed", op)
}
