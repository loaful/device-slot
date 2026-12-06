package tsnetdirect_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/cli"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/isolation"
	"github.com/loaful/device-slot/internal/provider"
	"github.com/loaful/device-slot/internal/slot"
	"github.com/loaful/device-slot/internal/tsnetdirect"
)

var (
	installSessionIDRe = regexp.MustCompile(`\[(\d+)\]`)
	batteryTempRe      = regexp.MustCompile(`temperature:\s*(-?\d+)`)
	batteryLevelRe     = regexp.MustCompile(`level:\s*(\d+)`)
	thermalStatusRe    = regexp.MustCompile(`Thermal Status:\s*(\d+)`)
	lastUpdateTimeRe   = regexp.MustCompile(`lastUpdateTime=(.+)`)
)

type deviceThermalSnapshot struct {
	BatteryTempTenthsC int
	BatteryLevelPct    int
	ThermalStatus      int
}

func (s deviceThermalSnapshot) TempC() float64 {
	return float64(s.BatteryTempTenthsC) / 10.0
}

type hwRunResult struct {
	RunIndex          int     `json:"run_index"`
	Round             int     `json:"round"`
	Path              string  `json:"path"` // "local" or "direct"
	Mode              string  `json:"mode"` // "staged_abb" or "stock_adb_install"
	APKBytes          int64   `json:"apk_bytes"`
	CreateSec         float64 `json:"create_sec"`
	UploadSec         float64 `json:"upload_sec"`
	CommitSec         float64 `json:"commit_sec"`
	TotalSec          float64 `json:"total_sec"`     // measured inside child: create+upload+commit (staged) or adb install -r (stock)
	ExecWallSec       float64 `json:"exec_wall_sec"` // symmetric outer cli.Execute("device-slot exec ...") wall time incl. acquire + release
	UploadMBps        float64 `json:"upload_mbps"`   // decimal MB/s (bytes / 1e6 / upload_sec)
	UploadMiBps       float64 `json:"upload_mibps"`  // binary MiB/s (bytes / 2^20 / upload_sec)
	EffectiveMBps     float64 `json:"effective_mbps"`
	Selected          string  `json:"selected"`          // "local" or "p2p"
	CurAddr           string  `json:"cur_addr"`          // underlay UDP endpoint
	PeerRelay         string  `json:"peer_relay"`        // must be ""
	SampleCount       int     `json:"sample_count"`      // underlay sample count
	ObservedSwitches  int     `json:"observed_switches"` // path switches during transfer
	UnknownIntervals  int     `json:"unknown_intervals"`
	MixedIntervals    int     `json:"mixed_intervals"`
	DirectDiscoveryMs int64   `json:"direct_discovery_ms"`
	DERPOtherDelta    int64   `json:"derp_other_delta"` // must be 0
	PreLastUpdate     string  `json:"pre_last_update"`
	PostLastUpdate    string  `json:"post_last_update"`
	DeviceAPKSHA256   string  `json:"device_apk_sha256,omitempty"`
	PreTempC          float64 `json:"pre_temp_c"`
	PostTempC         float64 `json:"post_temp_c"`
	PreBatteryPct     int     `json:"pre_battery_pct"`
	PostBatteryPct    int     `json:"post_battery_pct"`
	PreThermalStatus  int     `json:"pre_thermal_status"`
	PostThermalStatus int     `json:"post_thermal_status"`
	HostLoadAvg       string  `json:"host_load_avg"`
	Error             string  `json:"error,omitempty"`
}

func parseInstallSessionID(out string) (string, error) {
	m := installSessionIDRe.FindStringSubmatch(out)
	if len(m) != 2 {
		return "", fmt.Errorf("no install session id in %q", strings.TrimSpace(out))
	}
	return m[1], nil
}

func parseThermalSnapshot(batteryOut, thermalOut string) deviceThermalSnapshot {
	var snap deviceThermalSnapshot
	if m := batteryTempRe.FindStringSubmatch(batteryOut); len(m) == 2 {
		snap.BatteryTempTenthsC, _ = strconv.Atoi(m[1])
	}
	if m := batteryLevelRe.FindStringSubmatch(batteryOut); len(m) == 2 {
		snap.BatteryLevelPct, _ = strconv.Atoi(m[1])
	}
	if m := thermalStatusRe.FindStringSubmatch(thermalOut); len(m) == 2 {
		snap.ThermalStatus, _ = strconv.Atoi(m[1])
	}
	return snap
}

func parseLastUpdateTime(dumpsysPkgOut string) string {
	if m := lastUpdateTimeRe.FindStringSubmatch(dumpsysPkgOut); len(m) == 2 {
		return strings.TrimSpace(m[1])
	}
	return ""
}

func computeStats(vals []float64) (minV, medV, meanV, maxV, sdV float64) {
	if len(vals) == 0 {
		return 0, 0, 0, 0, 0
	}
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	minV = cp[0]
	maxV = cp[len(cp)-1]
	n := len(cp)
	if n%2 == 1 {
		medV = cp[n/2]
	} else {
		medV = (cp[n/2-1] + cp[n/2]) / 2.0
	}
	sum := 0.0
	for _, v := range cp {
		sum += v
	}
	meanV = sum / float64(n)
	if n > 1 {
		sq := 0.0
		for _, v := range cp {
			d := v - meanV
			sq += d * d
		}
		sdV = math.Sqrt(sq / float64(n-1))
	}
	return minV, medV, meanV, maxV, sdV
}

// outerLeaseRecord matches both legacy Python adb-slot and Go device-slot lease
// JSON schemas (read-only verification of an outer authoritative reservation).
type outerLeaseRecord struct {
	Serial     string `json:"serial"`
	Slot       string `json:"slot"`
	Owner      string `json:"owner"`
	LeaseID    string `json:"lease_id"`
	ExpiresAt  any    `json:"expires_at"` // RFC3339 string (Go) or float64/int64 unix seconds (legacy Python)
	AcquiredAt any    `json:"acquired_at"`
}

func parseFlexibleTimestamp(v any) (time.Time, error) {
	switch tv := v.(type) {
	case string:
		if ts, err := time.Parse(time.RFC3339Nano, tv); err == nil {
			return ts, nil
		}
		if ts, err := time.Parse(time.RFC3339, tv); err == nil {
			return ts, nil
		}
		return time.Time{}, fmt.Errorf("unrecognized timestamp string %q", tv)
	case float64:
		sec, frac := math.Modf(tv)
		return time.Unix(int64(sec), int64(frac*1e9)).UTC(), nil
	case json.Number:
		f, err := tv.Float64()
		if err != nil {
			return time.Time{}, err
		}
		sec, frac := math.Modf(f)
		return time.Unix(int64(sec), int64(frac*1e9)).UTC(), nil
	default:
		return time.Time{}, fmt.Errorf("missing or unsupported timestamp type %T", v)
	}
}

type hwEnrollmentTuple struct {
	Serial    string `json:"serial"`
	Package   string `json:"package"`
	APKSHA256 string `json:"apk_sha256"`
}

func loadApprovedHWEnrollment(enrollmentFile string) (hwEnrollmentTuple, error) {
	if strings.TrimSpace(enrollmentFile) == "" {
		return hwEnrollmentTuple{}, fmt.Errorf("DEVICE_SLOT_HW_ENROLLMENT_FILE is required")
	}
	raw, err := os.ReadFile(enrollmentFile)
	if err != nil {
		return hwEnrollmentTuple{}, fmt.Errorf("read DEVICE_SLOT_HW_ENROLLMENT_FILE: %w", err)
	}
	var tuple hwEnrollmentTuple
	if err := json.Unmarshal(raw, &tuple); err != nil {
		return hwEnrollmentTuple{}, fmt.Errorf("decode DEVICE_SLOT_HW_ENROLLMENT_FILE: %w", err)
	}
	if strings.TrimSpace(tuple.Serial) == "" || strings.TrimSpace(tuple.Package) == "" || strings.TrimSpace(tuple.APKSHA256) == "" {
		return hwEnrollmentTuple{}, fmt.Errorf("DEVICE_SLOT_HW_ENROLLMENT_FILE must specify non-empty serial, package, and apk_sha256")
	}
	return tuple, nil
}

func normalizeLeaseRootPath(raw, home string) string {
	p := strings.TrimSpace(raw)
	if p == "" {
		return ""
	}
	if p == "~" && home != "" {
		p = home
	} else if strings.HasPrefix(p, "~/") && home != "" {
		p = filepath.Join(home, p[2:])
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	p = filepath.Clean(p)
	if realP, err := filepath.EvalSymlinks(p); err == nil {
		return realP
	}
	parent := filepath.Dir(p)
	if realParent, err := filepath.EvalSymlinks(parent); err == nil {
		return filepath.Join(realParent, filepath.Base(p))
	}
	return p
}

// resolveActiveLeaseDomains mirrors internal/cli/run.go state-root precedence
// so the benchmark resolves both active host lease domains (legacy adb-slot and
// native device-slot, including env overrides) plus both default home roots.
func resolveActiveLeaseDomains(home string, getenv func(string) string) (activeDomains []string, candidateRoots []string) {
	adbOverride := normalizeLeaseRootPath(getenv("ADB_SLOT_STATE_DIR"), home)
	devOverride := normalizeLeaseRootPath(getenv("DEVICE_SLOT_STATE_DIR"), home)
	defaultLegacy := ""
	defaultNative := ""
	if home != "" {
		defaultLegacy = normalizeLeaseRootPath(filepath.Join(home, ".adb-slot"), home)
		defaultNative = normalizeLeaseRootPath(filepath.Join(home, ".device-slot"), home)
	}

	legacyActive := adbOverride
	if legacyActive == "" {
		legacyActive = devOverride
	}
	if legacyActive == "" {
		legacyActive = defaultLegacy
	}

	nativeActive := devOverride
	if nativeActive == "" {
		nativeActive = adbOverride
	}
	if nativeActive == "" {
		nativeActive = defaultNative
	}

	addUnique := func(dst []string, v string) []string {
		if v == "" {
			return dst
		}
		for _, existing := range dst {
			if existing == v {
				return dst
			}
		}
		return append(dst, v)
	}
	activeDomains = addUnique(activeDomains, legacyActive)
	activeDomains = addUnique(activeDomains, nativeActive)

	candidateRoots = addUnique(candidateRoots, legacyActive)
	candidateRoots = addUnique(candidateRoots, nativeActive)
	candidateRoots = addUnique(candidateRoots, defaultLegacy)
	candidateRoots = addUnique(candidateRoots, defaultNative)
	return activeDomains, candidateRoots
}

// verifyOuterLeaseReservation performs a read-only check that:
//  1. outerRoot belongs to the host's active resolved lease domains (preventing
//     a caller from supplying an arbitrary third root while another configured
//     domain holds a competing lease);
//  2. outerRoot holds an active, unexpired lease for `serial` owned by
//     `wantOwner` (and matching `wantLeaseID` when revalidating generation);
//  3. no other candidate lease domain holds a competing lease for `serial`.
func verifyOuterLeaseReservation(outerRoot, home, serial, wantOwner, wantLeaseID string, now time.Time, minRemaining time.Duration, activeDomains, candidateRoots []string) (*outerLeaseRecord, time.Time, error) {
	if strings.TrimSpace(outerRoot) == "" || strings.TrimSpace(serial) == "" || strings.TrimSpace(wantOwner) == "" {
		return nil, time.Time{}, fmt.Errorf("outer lease root, serial, and owner are all required")
	}
	normOuter := normalizeLeaseRootPath(outerRoot, home)
	if len(activeDomains) > 0 {
		matchedActive := false
		for _, dom := range activeDomains {
			if dom == normOuter {
				matchedActive = true
				break
			}
		}
		if !matchedActive {
			return nil, time.Time{}, fmt.Errorf("outer lease root %s is not in active host lease domains %v", normOuter, activeDomains)
		}
	}

	leaseFile := filepath.Join(normOuter, "leases", serial+".json")
	raw, err := os.ReadFile(leaseFile)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("read outer reservation %s: %w", leaseFile, err)
	}
	var rec outerLeaseRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, time.Time{}, fmt.Errorf("decode outer reservation %s: %w", leaseFile, err)
	}
	recSerial := rec.Serial
	if recSerial == "" {
		recSerial = rec.Slot
	}
	if recSerial != serial {
		return nil, time.Time{}, fmt.Errorf("outer reservation serial mismatch: got %q want %q", recSerial, serial)
	}
	if rec.Owner != wantOwner {
		return nil, time.Time{}, fmt.Errorf("outer reservation owner mismatch: got %q want %q", rec.Owner, wantOwner)
	}
	if rec.LeaseID == "" {
		return nil, time.Time{}, fmt.Errorf("outer reservation %s missing lease_id", leaseFile)
	}
	if wantLeaseID != "" && rec.LeaseID != wantLeaseID {
		return nil, time.Time{}, fmt.Errorf("outer reservation generation changed: got lease_id=%q want %q", rec.LeaseID, wantLeaseID)
	}
	exp, err := parseFlexibleTimestamp(rec.ExpiresAt)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("parse outer reservation expires_at: %w", err)
	}
	if exp.Before(now.Add(minRemaining)) {
		return nil, exp, fmt.Errorf("outer reservation expires at %s (< %s remaining from %s)", exp.UTC().Format(time.RFC3339), minRemaining, now.UTC().Format(time.RFC3339))
	}

	for _, other := range candidateRoots {
		if other == "" || other == normOuter {
			continue
		}
		competingFile := filepath.Join(other, "leases", serial+".json")
		if _, err := os.Stat(competingFile); err == nil {
			return nil, exp, fmt.Errorf("competing lease exists in another lease domain: %s", competingFile)
		}
	}
	return &rec, exp, nil
}

// extractAPKPackageName reads AndroidManifest.xml directly from an APK zip and
// parses its compiled binary AXML header (RES_STRING_POOL_TYPE +
// RES_XML_START_ELEMENT_TYPE for <manifest package="...">) without external
// tools, proving the measured file actually updates the approved package.
func extractAPKPackageName(apkPath string) (string, error) {
	zr, err := zip.OpenReader(apkPath)
	if err != nil {
		return "", fmt.Errorf("open apk zip: %w", err)
	}
	defer zr.Close()

	var manifestBytes []byte
	for _, f := range zr.File {
		if f.Name == "AndroidManifest.xml" {
			rc, err := f.Open()
			if err != nil {
				return "", fmt.Errorf("open AndroidManifest.xml: %w", err)
			}
			manifestBytes, err = io.ReadAll(io.LimitReader(rc, 4<<20))
			_ = rc.Close()
			if err != nil {
				return "", fmt.Errorf("read AndroidManifest.xml: %w", err)
			}
			break
		}
	}
	if len(manifestBytes) == 0 {
		return "", fmt.Errorf("AndroidManifest.xml not found in %s", apkPath)
	}
	return parseBinaryManifestPackage(manifestBytes)
}

func parseBinaryManifestPackage(data []byte) (string, error) {
	if len(data) < 8 {
		return "", fmt.Errorf("AndroidManifest.xml too short (%d bytes)", len(data))
	}
	if binary.LittleEndian.Uint16(data[0:2]) != 0x0003 {
		return "", fmt.Errorf("AndroidManifest.xml is not binary AXML (type=0x%04x)", binary.LittleEndian.Uint16(data[0:2]))
	}
	off := int(binary.LittleEndian.Uint16(data[2:4]))
	var pool []string

	for off+8 <= len(data) {
		chunkType := binary.LittleEndian.Uint16(data[off : off+2])
		hdrSize := int(binary.LittleEndian.Uint16(data[off+2 : off+4]))
		chunkSize := int(binary.LittleEndian.Uint32(data[off+4 : off+8]))
		if chunkSize < 8 || hdrSize < 8 || off+chunkSize > len(data) {
			break
		}
		switch chunkType {
		case 0x0001: // RES_STRING_POOL_TYPE
			if off+28 > len(data) {
				return "", fmt.Errorf("truncated AXML string pool header")
			}
			strCount := int(binary.LittleEndian.Uint32(data[off+8 : off+12]))
			flags := binary.LittleEndian.Uint32(data[off+16 : off+20])
			stringsStart := int(binary.LittleEndian.Uint32(data[off+20 : off+24]))
			isUTF8 := (flags & (1 << 8)) != 0
			pool = make([]string, 0, strCount)
			poolBase := off + stringsStart
			for i := 0; i < strCount; i++ {
				offPos := off + hdrSize + 4*i
				if offPos+4 > off+chunkSize {
					return "", fmt.Errorf("truncated AXML string offset table")
				}
				rel := int(binary.LittleEndian.Uint32(data[offPos : offPos+4]))
				p := poolBase + rel
				if p >= off+chunkSize {
					pool = append(pool, "")
					continue
				}
				if isUTF8 {
					if p >= len(data) {
						return "", fmt.Errorf("truncated UTF-8 string len")
					}
					if data[p]&0x80 != 0 {
						p += 2
					} else {
						p++
					}
					if p >= len(data) {
						return "", fmt.Errorf("truncated UTF-8 byte len")
					}
					blen := int(data[p])
					p++
					if blen&0x80 != 0 {
						if p >= len(data) {
							return "", fmt.Errorf("truncated UTF-8 2-byte len")
						}
						blen = ((blen & 0x7f) << 8) | int(data[p])
						p++
					}
					if p+blen > len(data) {
						return "", fmt.Errorf("truncated UTF-8 string data")
					}
					pool = append(pool, string(data[p:p+blen]))
				} else {
					if p+2 > len(data) {
						return "", fmt.Errorf("truncated UTF-16 string len")
					}
					clen := int(binary.LittleEndian.Uint16(data[p : p+2]))
					p += 2
					if clen&0x8000 != 0 {
						if p+2 > len(data) {
							return "", fmt.Errorf("truncated UTF-16 2-word len")
						}
						clen = ((clen & 0x7fff) << 16) | int(binary.LittleEndian.Uint16(data[p:p+2]))
						p += 2
					}
					if p+2*clen > len(data) {
						return "", fmt.Errorf("truncated UTF-16 string data")
					}
					u16 := make([]uint16, clen)
					for j := 0; j < clen; j++ {
						u16[j] = binary.LittleEndian.Uint16(data[p+2*j : p+2*j+2])
					}
					pool = append(pool, string(utf16.Decode(u16)))
				}
			}
		case 0x0102: // RES_XML_START_ELEMENT_TYPE
			ext := off + hdrSize
			if ext+14 > off+chunkSize {
				break
			}
			nameIdx := int(int32(binary.LittleEndian.Uint32(data[ext+4 : ext+8])))
			attrStart := int(binary.LittleEndian.Uint16(data[ext+8 : ext+10]))
			attrSize := int(binary.LittleEndian.Uint16(data[ext+10 : ext+12]))
			attrCount := int(binary.LittleEndian.Uint16(data[ext+12 : ext+14]))
			if nameIdx >= 0 && nameIdx < len(pool) && pool[nameIdx] == "manifest" && attrSize >= 20 {
				aoff := ext + attrStart
				for i := 0; i < attrCount; i++ {
					entry := aoff + i*attrSize
					if entry+20 > off+chunkSize {
						break
					}
					nsIdx := int(int32(binary.LittleEndian.Uint32(data[entry : entry+4])))
					anameIdx := int(int32(binary.LittleEndian.Uint32(data[entry+4 : entry+8])))
					rawValIdx := int(int32(binary.LittleEndian.Uint32(data[entry+8 : entry+12])))
					dataType := data[entry+15]
					typedData := int(int32(binary.LittleEndian.Uint32(data[entry+16 : entry+20])))
					if nsIdx == -1 && anameIdx >= 0 && anameIdx < len(pool) && pool[anameIdx] == "package" {
						if rawValIdx >= 0 && rawValIdx < len(pool) {
							return pool[rawValIdx], nil
						}
						if dataType == 0x03 && typedData >= 0 && typedData < len(pool) {
							return pool[typedData], nil
						}
					}
				}
			}
		}
		off += chunkSize
	}
	return "", fmt.Errorf("manifest package attribute not found in AndroidManifest.xml")
}

func validateWorkloadEnrollment(tuple hwEnrollmentTuple, serial, pkgName, apkPath string) (string, int64, error) {
	if serial != tuple.Serial {
		return "", 0, fmt.Errorf("serial %q does not match approved enrollment serial %q", serial, tuple.Serial)
	}
	if pkgName != tuple.Package {
		return "", 0, fmt.Errorf("package %q does not match approved enrollment package %q", pkgName, tuple.Package)
	}
	apkSHA, apkSize, err := fileSHA256AndSize(apkPath)
	if err != nil {
		return "", 0, fmt.Errorf("stat/hash APK %s: %w", apkPath, err)
	}
	if !strings.EqualFold(apkSHA, tuple.APKSHA256) {
		return "", 0, fmt.Errorf("APK SHA-256 %s does not match approved enrollment digest %s", apkSHA, tuple.APKSHA256)
	}
	manifestPkg, err := extractAPKPackageName(apkPath)
	if err != nil {
		return "", 0, fmt.Errorf("inspect APK AndroidManifest.xml: %w", err)
	}
	if manifestPkg != tuple.Package {
		return "", 0, fmt.Errorf("APK AndroidManifest.xml package %q does not match approved package %q", manifestPkg, tuple.Package)
	}
	return apkSHA, apkSize, nil
}

// validatePhysicalEnrolledDevice enforces the contract boundary that the target
// is a real physical Android device (never an emulator) with the target package
// already installed for in-place (-r) update.
func validatePhysicalEnrolledDevice(serial string, info adb.DeviceInfo, qemuProp, pmPathOut, preLastUpdate string) error {
	if strings.TrimSpace(serial) == "" {
		return fmt.Errorf("DEVICE_SLOT_HW_SERIAL is required")
	}
	if strings.HasPrefix(serial, "emulator-") {
		return fmt.Errorf("refusing emulator serial %q; Tier B requires an enrolled physical phone", serial)
	}
	if info.State != "device" {
		return fmt.Errorf("device %s is not online (state=%q)", serial, info.State)
	}
	if _, hasUSB := info.Props["usb"]; !hasUSB {
		return fmt.Errorf("device %s lacks usb transport property (props=%v); refusing non-USB/non-physical target", serial, info.Props)
	}
	if strings.TrimSpace(qemuProp) == "1" {
		return fmt.Errorf("device %s reports ro.kernel.qemu=1; refusing emulated device", serial)
	}
	if !strings.Contains(pmPathOut, "package:") {
		return fmt.Errorf("target package is not already installed on %s (pm path=%q); refusing non-update install", serial, strings.TrimSpace(pmPathOut))
	}
	if strings.TrimSpace(preLastUpdate) == "" {
		return fmt.Errorf("target package lacks pre-install lastUpdateTime on %s; refusing non-update install", serial)
	}
	return nil
}

type childHelperGateInput struct {
	OptIn          string
	Mode           string
	RequireScoped  string
	SockSpec       string
	Serial         string
	InjectedLease  string
	APKPath        string
	Tuple          hwEnrollmentTuple
	OuterLeaseRoot string
	OuterOwner     string
	OuterLeaseID   string
	InnerLeaseRoot string
	Home           string
	ActiveDomains  []string
	CandidateRoots []string
	Now            time.Time
	MinRemaining   time.Duration // default 15s when <= 0
	SafetyMargin   time.Duration // subtracted from lease expiry (default 1s when <= 0)
}

// validateChildHelperGate enforces that TestHardwareAPKStagedChildHelper cannot
// run without explicit hardware opt-in, approved (serial, package, sha256)
// tuple + binary APK manifest match, active outer authoritative reservation,
// active inner device-slot lease matching the injected ADB_SLOT_LEASE, and
// real Unix-socket confinement on scoped direct runs. It returns the hard I/O
// deadline capped to min(now+5m, outerExp-margin, innerExp-margin) so no ADB
// operation can outlive the outer reservation.
func validateChildHelperGate(in childHelperGateInput) (time.Time, error) {
	if in.OptIn != "1" {
		return time.Time{}, fmt.Errorf("DEVICE_SLOT_RUN_HW_BENCH=1 is required for hardware child helper")
	}
	if in.Mode == "" {
		return time.Time{}, fmt.Errorf("DEVICE_SLOT_HW_HELPER_MODE is required")
	}
	if in.Serial == "" || in.Serial != in.Tuple.Serial {
		return time.Time{}, fmt.Errorf("child helper serial mismatch: ANDROID_SERIAL=%q approved=%q", in.Serial, in.Tuple.Serial)
	}
	if strings.TrimSpace(in.InjectedLease) == "" {
		return time.Time{}, fmt.Errorf("child helper requires injected ADB_SLOT_LEASE from device-slot exec")
	}
	if _, _, err := validateWorkloadEnrollment(in.Tuple, in.Serial, in.Tuple.Package, in.APKPath); err != nil {
		return time.Time{}, fmt.Errorf("child helper workload check: %w", err)
	}
	minRem := in.MinRemaining
	if minRem <= 0 {
		minRem = 15 * time.Second
	}
	margin := in.SafetyMargin
	if margin <= 0 {
		margin = 1 * time.Second
	}
	// Verify authoritative outer reservation is still live with the exact generation.
	_, outerExp, err := verifyOuterLeaseReservation(
		in.OuterLeaseRoot, in.Home, in.Serial, in.OuterOwner, in.OuterLeaseID,
		in.Now, minRem, in.ActiveDomains, in.CandidateRoots,
	)
	if err != nil {
		return time.Time{}, fmt.Errorf("child helper outer reservation check: %w", err)
	}
	// Verify the active inner device-slot lease matches the injected ADB_SLOT_LEASE.
	if strings.TrimSpace(in.InnerLeaseRoot) == "" {
		return time.Time{}, fmt.Errorf("child helper requires DEVICE_SLOT_HW_INNER_LEASE_ROOT")
	}
	innerLeaseFile := filepath.Join(in.InnerLeaseRoot, "leases", in.Serial+".json")
	rawInner, err := os.ReadFile(innerLeaseFile)
	if err != nil {
		return time.Time{}, fmt.Errorf("child helper read inner lease %s: %w", innerLeaseFile, err)
	}
	var innerRec outerLeaseRecord
	if err := json.Unmarshal(rawInner, &innerRec); err != nil {
		return time.Time{}, fmt.Errorf("child helper decode inner lease: %w", err)
	}
	if innerRec.LeaseID != in.InjectedLease {
		return time.Time{}, fmt.Errorf("child helper inner lease_id mismatch: file=%q env=%q", innerRec.LeaseID, in.InjectedLease)
	}
	innerExp, err := parseFlexibleTimestamp(innerRec.ExpiresAt)
	if err != nil || innerExp.Before(in.Now.Add(margin)) {
		return time.Time{}, fmt.Errorf("child helper inner lease expired or invalid (exp=%v err=%v)", innerExp, err)
	}

	if in.RequireScoped == "1" {
		sockPath, ok := strings.CutPrefix(in.SockSpec, "localfilesystem:")
		if !ok || sockPath == "" {
			return time.Time{}, fmt.Errorf("scoped helper requires localfilesystem: ADB_SERVER_SOCKET, got %q", in.SockSpec)
		}
		fi, err := os.Stat(sockPath)
		if err != nil {
			return time.Time{}, fmt.Errorf("scoped helper socket stat %s: %w", sockPath, err)
		}
		if fi.Mode()&os.ModeSocket == 0 {
			return time.Time{}, fmt.Errorf("scoped helper ADB_SERVER_SOCKET %s is not a Unix domain socket (mode=%v)", sockPath, fi.Mode())
		}
		dirInfo, err := os.Stat(filepath.Dir(sockPath))
		if err != nil || dirInfo.Mode().Perm() != 0o500 {
			return time.Time{}, fmt.Errorf("scoped helper socket dir must be 0500 (err=%v mode=%v)", err, dirInfo)
		}
	} else {
		if in.SockSpec != "" && in.SockSpec != "tcp:127.0.0.1:5037" {
			return time.Time{}, fmt.Errorf("local helper refuses non-local ADB_SERVER_SOCKET %q", in.SockSpec)
		}
	}

	// Cap child I/O strictly below both outer reservation and inner lease expiry.
	effectiveDeadline := in.Now.Add(5 * time.Minute)
	if capOuter := outerExp.Add(-margin); capOuter.Before(effectiveDeadline) {
		effectiveDeadline = capOuter
	}
	if capInner := innerExp.Add(-margin); capInner.Before(effectiveDeadline) {
		effectiveDeadline = capInner
	}
	if !effectiveDeadline.After(in.Now) {
		return time.Time{}, fmt.Errorf("effective lease deadline %s already elapsed", effectiveDeadline.UTC().Format(time.RFC3339))
	}
	return effectiveDeadline, nil
}

// verifyInstalledForInPlaceUpdateOverSocket verifies over the exact active ADB
// smart-socket that `pkg` is currently installed (non-empty `pm path` and
// `lastUpdateTime`) before any staged install command is issued.
func verifyInstalledForInPlaceUpdateOverSocket(ctx context.Context, sockSpec, serial, pkg string) error {
	pmOut, err := runADBDeviceServiceText(ctx, sockSpec, serial, "shell:pm path "+pkg)
	if err != nil {
		return fmt.Errorf("pre-install pm path check: %w", err)
	}
	if !strings.Contains(pmOut, "package:") {
		return fmt.Errorf("package %s is not installed on %s (pm path=%q); refusing non-update install", pkg, serial, strings.TrimSpace(pmOut))
	}
	dumpOut, err := runADBDeviceServiceText(ctx, sockSpec, serial, "shell:dumpsys package "+pkg)
	if err != nil {
		return fmt.Errorf("pre-install dumpsys package check: %w", err)
	}
	if parseLastUpdateTime(dumpOut) == "" {
		return fmt.Errorf("package %s lacks lastUpdateTime on %s; refusing non-update install", pkg, serial)
	}
	return nil
}

// verifyInstalledForInPlaceUpdateOverADBCLI runs the same positive installed-
// package check through the exact `adbBin` + `env` (preserving ADB_SERVER_SOCKET)
// before running `adb install -r`.
func verifyInstalledForInPlaceUpdateOverADBCLI(ctx context.Context, adbBin, serial, pkg string, env []string) error {
	pmCmd := exec.CommandContext(ctx, adbBin, "-s", serial, "shell", "pm", "path", pkg)
	pmCmd.Env = env
	pmCmd.WaitDelay = 250 * time.Millisecond
	pmOut, err := pmCmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("pre-install adb pm path check: %w (%s)", err, strings.TrimSpace(string(pmOut)))
	}
	if !strings.Contains(string(pmOut), "package:") {
		return fmt.Errorf("package %s is not installed on %s (pm path=%q); refusing non-update install", pkg, serial, strings.TrimSpace(string(pmOut)))
	}
	dumpCmd := exec.CommandContext(ctx, adbBin, "-s", serial, "shell", "dumpsys", "package", pkg)
	dumpCmd.Env = env
	dumpCmd.WaitDelay = 250 * time.Millisecond
	dumpOut, err := dumpCmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("pre-install adb dumpsys package check: %w (%s)", err, strings.TrimSpace(string(dumpOut)))
	}
	if parseLastUpdateTime(string(dumpOut)) == "" {
		return fmt.Errorf("package %s lacks lastUpdateTime on %s; refusing non-update install", pkg, serial)
	}
	return nil
}

// executeChildInstall runs the positive pre-install package check and then the
// requested install mode under a context strictly capped to `hardDeadline`.
func executeChildInstall(hardDeadline time.Time, mode, sockSpec, adbBin, serial, pkg, apkPath, outPath string, env []string) error {
	ctx, cancel := context.WithDeadline(context.Background(), hardDeadline)
	defer cancel()

	switch mode {
	case "staged_abb":
		dialSpec := sockSpec
		if dialSpec == "" {
			dialSpec = "tcp:127.0.0.1:5037"
		}
		if err := verifyInstalledForInPlaceUpdateOverSocket(ctx, dialSpec, serial, pkg); err != nil {
			return err
		}
		fi, err := os.Stat(apkPath)
		if err != nil {
			return err
		}
		cDur, uDur, mDur, err := runStagedABBInstall(ctx, dialSpec, serial, apkPath, fi.Size())
		if err != nil {
			return err
		}
		raw, _ := json.Marshal(map[string]float64{
			"create_sec": cDur.Seconds(),
			"upload_sec": uDur.Seconds(),
			"commit_sec": mDur.Seconds(),
		})
		return os.WriteFile(outPath, raw, 0o600)
	case "stock_adb":
		if err := verifyInstalledForInPlaceUpdateOverADBCLI(ctx, adbBin, serial, pkg, env); err != nil {
			return err
		}
		t0 := time.Now()
		cmd := exec.CommandContext(ctx, adbBin, "-s", serial, "install", "-r", apkPath)
		cmd.Env = env
		cmd.WaitDelay = 250 * time.Millisecond
		out, err := cmd.CombinedOutput()
		dur := time.Since(t0)
		if err != nil || !strings.Contains(string(out), "Success") {
			return fmt.Errorf("stock adb install failed: err=%v out=%s", err, string(out))
		}
		raw, _ := json.Marshal(map[string]float64{"total_sec": dur.Seconds()})
		return os.WriteFile(outPath, raw, 0o600)
	default:
		return fmt.Errorf("unknown helper mode %q", mode)
	}
}

// findCompetingSlotWriters checks ps output for any running adb-slot or
// device-slot provider/exec/devtools processes other than our own PID/PPID.
func findCompetingSlotWriters(selfPID, parentPID int) ([]string, error) {
	out, err := exec.Command("ps", "-eo", "pid=,args=").CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("ps: %w", err)
	}
	var found []string
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil || pid == selfPID || pid == parentPID {
			continue
		}
		cmd0 := filepath.Base(fields[1])
		arg1 := ""
		if len(fields) >= 3 {
			arg1 = fields[2]
		}
		isPythonAdbSlot := strings.HasPrefix(cmd0, "python") && filepath.Base(arg1) == "adb-slot"
		isDirectAdbSlot := cmd0 == "adb-slot"
		isDeviceSlotWriter := cmd0 == "device-slot" && (arg1 == "provider" || arg1 == "exec" || arg1 == "devtools")
		if isPythonAdbSlot || isDirectAdbSlot || isDeviceSlotWriter {
			found = append(found, strings.TrimSpace(line))
		}
	}
	return found, nil
}

// buildTestAPKWithBinaryManifest writes a minimal valid APK zip containing a
// compiled binary AndroidManifest.xml (AXML) declaring `<manifest package=pkg>`.
func buildTestAPKWithBinaryManifest(t *testing.T, dir, name, pkg string) (string, string) {
	t.Helper()
	strs := []string{"manifest", "package", pkg}
	// Encode UTF-8 string pool entries.
	var poolData bytes.Buffer
	offsets := make([]uint32, len(strs))
	for i, s := range strs {
		offsets[i] = uint32(poolData.Len())
		poolData.WriteByte(byte(len(s))) // utf16 len (<128)
		poolData.WriteByte(byte(len(s))) // utf8 len (<128)
		poolData.WriteString(s)
		poolData.WriteByte(0)
	}
	for poolData.Len()%4 != 0 {
		poolData.WriteByte(0)
	}
	spHdrSize := uint16(28)
	stringsStart := uint32(int(spHdrSize) + 4*len(strs))
	spSize := stringsStart + uint32(poolData.Len())
	var sp bytes.Buffer
	_ = binary.Write(&sp, binary.LittleEndian, uint16(0x0001)) // RES_STRING_POOL_TYPE
	_ = binary.Write(&sp, binary.LittleEndian, spHdrSize)
	_ = binary.Write(&sp, binary.LittleEndian, spSize)
	_ = binary.Write(&sp, binary.LittleEndian, uint32(len(strs)))
	_ = binary.Write(&sp, binary.LittleEndian, uint32(0))    // styleCount
	_ = binary.Write(&sp, binary.LittleEndian, uint32(1<<8)) // UTF8_FLAG
	_ = binary.Write(&sp, binary.LittleEndian, stringsStart)
	_ = binary.Write(&sp, binary.LittleEndian, uint32(0)) // stylesStart
	for _, o := range offsets {
		_ = binary.Write(&sp, binary.LittleEndian, o)
	}
	sp.Write(poolData.Bytes())

	// Encode RES_XML_START_ELEMENT_TYPE for <manifest package=pkg>.
	var elem bytes.Buffer
	elemHdrSize := uint16(16)
	attrExtSize := uint32(20 + 20)                               // 20B attrExt + 1*20B attr
	_ = binary.Write(&elem, binary.LittleEndian, uint16(0x0102)) // RES_XML_START_ELEMENT_TYPE
	_ = binary.Write(&elem, binary.LittleEndian, elemHdrSize)
	_ = binary.Write(&elem, binary.LittleEndian, uint32(elemHdrSize)+attrExtSize)
	_ = binary.Write(&elem, binary.LittleEndian, uint32(1)) // lineNumber
	_ = binary.Write(&elem, binary.LittleEndian, int32(-1)) // comment
	// attrExt: ns(-1), name(0="manifest"), attrStart(20), attrSize(20), attrCount(1), id/class/style(0,0,0)
	_ = binary.Write(&elem, binary.LittleEndian, int32(-1))
	_ = binary.Write(&elem, binary.LittleEndian, int32(0))
	_ = binary.Write(&elem, binary.LittleEndian, uint16(20))
	_ = binary.Write(&elem, binary.LittleEndian, uint16(20))
	_ = binary.Write(&elem, binary.LittleEndian, uint16(1))
	_ = binary.Write(&elem, binary.LittleEndian, uint16(0))
	_ = binary.Write(&elem, binary.LittleEndian, uint16(0))
	_ = binary.Write(&elem, binary.LittleEndian, uint16(0))
	// attr[0]: ns(-1), name(1="package"), rawValue(2=pkg), typedValue(size=8,res0=0,type=3,data=2)
	_ = binary.Write(&elem, binary.LittleEndian, int32(-1))
	_ = binary.Write(&elem, binary.LittleEndian, int32(1))
	_ = binary.Write(&elem, binary.LittleEndian, int32(2))
	_ = binary.Write(&elem, binary.LittleEndian, uint16(8))
	_ = binary.Write(&elem, binary.LittleEndian, uint8(0))
	_ = binary.Write(&elem, binary.LittleEndian, uint8(0x03))
	_ = binary.Write(&elem, binary.LittleEndian, uint32(2))

	var axml bytes.Buffer
	total := uint32(8 + sp.Len() + elem.Len())
	_ = binary.Write(&axml, binary.LittleEndian, uint16(0x0003)) // RES_XML_TYPE
	_ = binary.Write(&axml, binary.LittleEndian, uint16(8))
	_ = binary.Write(&axml, binary.LittleEndian, total)
	axml.Write(sp.Bytes())
	axml.Write(elem.Bytes())

	apkPath := filepath.Join(dir, name)
	f, err := os.Create(apkPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create("AndroidManifest.xml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(axml.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	sha, _, err := fileSHA256AndSize(apkPath)
	if err != nil {
		t.Fatal(err)
	}
	return apkPath, sha
}

func TestHardwareAPKRequiresExplicitEnrollment(t *testing.T) {
	if _, err := loadApprovedHWEnrollment(""); err == nil {
		t.Fatal("hardware benchmark accepted a missing enrollment file")
	}

	path := filepath.Join(t.TempDir(), "enrollment.json")
	const enrollment = `{"serial":"USB0001","package":"com.example.app","apk_sha256":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}`
	if err := os.WriteFile(path, []byte(enrollment), 0o600); err != nil {
		t.Fatal(err)
	}
	want := hwEnrollmentTuple{
		Serial:    "USB0001",
		Package:   "com.example.app",
		APKSHA256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}
	if got, err := loadApprovedHWEnrollment(path); err != nil || got != want {
		t.Fatalf("load approved hardware enrollment: got %+v, err %v, want %+v", got, err, want)
	}
}

func TestHardwareAPKBenchmarkHelperParsing(t *testing.T) {
	id, err := parseInstallSessionID("Success: created install session [149872341]\n")
	if err != nil || id != "149872341" {
		t.Fatalf("parseInstallSessionID: id=%q err=%v", id, err)
	}
	if _, err := parseInstallSessionID("Failure [INSTALL_FAILED]"); err == nil {
		t.Fatal("expected error for missing session id")
	}
	snap := parseThermalSnapshot("  level: 98\n  temperature: 315\n", "Thermal Status: 1\n")
	if snap.BatteryLevelPct != 98 || snap.BatteryTempTenthsC != 315 || snap.ThermalStatus != 1 {
		t.Fatalf("unexpected thermal snapshot: %+v", snap)
	}
	if got := parseLastUpdateTime("  versionCode=2\n  lastUpdateTime=2026-12-06 08:01:02\n"); got != "2026-12-06 08:01:02" {
		t.Fatalf("unexpected lastUpdateTime: %q", got)
	}
	minV, medV, meanV, maxV, _ := computeStats([]float64{30, 10, 20})
	if minV != 10 || medV != 20 || meanV != 20 || maxV != 30 {
		t.Fatalf("unexpected stats: min=%v med=%v mean=%v max=%v", minV, medV, meanV, maxV)
	}

	// Verify S1 outer reservation verification across active env-override domains,
	// lifetime window coverage, and per-run lease_id generation revalidation.
	now := time.Date(2026, 12, 6, 16, 0, 0, 0, time.UTC)
	fakeHome := t.TempDir()
	root1 := filepath.Join(fakeHome, "root1-override")
	root2 := filepath.Join(fakeHome, "root2-unregistered")
	defaultLegacy := filepath.Join(fakeHome, ".adb-slot")
	for _, d := range []string{root1, root2, defaultLegacy} {
		if err := os.MkdirAll(filepath.Join(d, "leases"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// Exact S1 repro: DEVICE_SLOT_STATE_DIR points to root1 while caller tries
	// to supply an unrelated root2 as DEVICE_SLOT_HW_OUTER_LEASE_ROOT.
	envWithOverride := func(k string) string {
		if k == "DEVICE_SLOT_STATE_DIR" {
			return root1
		}
		return ""
	}
	activeDoms, candRoots := resolveActiveLeaseDomains(fakeHome, envWithOverride)
	validJSON := fmt.Sprintf(`{"serial":"USB0001","owner":"bench-owner","lease_id":"L-1","expires_at":%q}`, now.Add(15*time.Minute).Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(root1, "leases", "USB0001.json"), []byte(validJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root2, "leases", "USB0001.json"), []byte(validJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	// Unregistered root2 MUST be rejected because it is not in active host domains!
	if _, _, err := verifyOuterLeaseReservation(root2, fakeHome, "USB0001", "bench-owner", "", now, 5*time.Minute, activeDoms, candRoots); err == nil {
		t.Fatal("expected error for unregistered outer lease root outside active host domains")
	}
	// Active root1 passes when defaultLegacy has no competing lease.
	if rec, _, err := verifyOuterLeaseReservation(root1, fakeHome, "USB0001", "bench-owner", "", now, 5*time.Minute, activeDoms, candRoots); err != nil || rec.LeaseID != "L-1" {
		t.Fatalf("valid active override root1 failed: rec=%+v err=%v", rec, err)
	}
	// Generation revalidation fails if lease_id changed mid-run!
	if _, _, err := verifyOuterLeaseReservation(root1, fakeHome, "USB0001", "bench-owner", "L-other", now, 5*time.Minute, activeDoms, candRoots); err == nil {
		t.Fatal("expected error when outer reservation lease_id generation changed")
	}
	// Competing lease in defaultLegacy (~/.adb-slot) MUST fail even when override root1 is active!
	if err := os.WriteFile(filepath.Join(defaultLegacy, "leases", "USB0001.json"), []byte(validJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := verifyOuterLeaseReservation(root1, fakeHome, "USB0001", "bench-owner", "L-1", now, 5*time.Minute, activeDoms, candRoots); err == nil {
		t.Fatal("expected error for competing lease in default ~/.adb-slot domain")
	}
	_ = os.Remove(filepath.Join(defaultLegacy, "leases", "USB0001.json"))
	// Insufficient remaining lifetime (< 5m execution window) MUST fail!
	shortJSON := fmt.Sprintf(`{"serial":"USB0001","owner":"bench-owner","lease_id":"L-short","expires_at":%q}`, now.Add(2*time.Minute).Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(root1, "leases", "USB0001.json"), []byte(shortJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := verifyOuterLeaseReservation(root1, fakeHome, "USB0001", "bench-owner", "", now, 5*time.Minute, activeDoms, candRoots); err == nil {
		t.Fatal("expected error when outer reservation remaining lifetime < 5m window")
	}
	// Restore valid outer lease for child helper checks below.
	if err := os.WriteFile(filepath.Join(root1, "leases", "USB0001.json"), []byte(validJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// Verify S2 physical device, pinned (serial, package, sha256) workload tuple,
	// binary AndroidManifest.xml package inspection, and child helper lease gate.
	validInfo := adb.DeviceInfo{Serial: "USB0001", State: "device", Props: map[string]string{"usb": "1179648X"}}
	if err := validatePhysicalEnrolledDevice("USB0001", validInfo, "0", "package:/data/app/base.apk\n", "2026-12-06 00:00:00"); err != nil {
		t.Fatalf("valid physical device rejected: %v", err)
	}
	if err := validatePhysicalEnrolledDevice("emulator-5554", validInfo, "0", "package:/data/app/base.apk\n", "2026-12-06 00:00:00"); err == nil {
		t.Fatal("emulator serial must be rejected")
	}
	if err := validatePhysicalEnrolledDevice("USB0001", adb.DeviceInfo{Serial: "USB0001", State: "device", Props: map[string]string{}}, "0", "package:/data/app/base.apk\n", "2026-12-06 00:00:00"); err == nil {
		t.Fatal("device without usb transport prop must be rejected")
	}
	if err := validatePhysicalEnrolledDevice("USB0001", validInfo, "0", "", "2026-12-06 00:00:00"); err == nil {
		t.Fatal("not-installed package must be rejected")
	}
	if err := validatePhysicalEnrolledDevice("USB0001", validInfo, "0", "package:/data/app/base.apk\n", ""); err == nil {
		t.Fatal("empty pre-install lastUpdateTime must be rejected")
	}

	apkDir := t.TempDir()
	goodAPK, goodSHA := buildTestAPKWithBinaryManifest(t, apkDir, "good.apk", "com.example.app")
	otherAPK, otherSHA := buildTestAPKWithBinaryManifest(t, apkDir, "other.apk", "com.evil.other")

	approvedTuple := hwEnrollmentTuple{Serial: "USB0001", Package: "com.example.app", APKSHA256: goodSHA}
	if _, _, err := validateWorkloadEnrollment(approvedTuple, "USB0001", "com.example.app", goodAPK); err != nil {
		t.Fatalf("valid workload tuple rejected: %v", err)
	}
	// Exact S2 repro: arbitrary serial rejected against approved tuple.
	if _, _, err := validateWorkloadEnrollment(approvedTuple, "bench-fake-123", "com.example.app", goodAPK); err == nil {
		t.Fatal("unapproved serial must be rejected")
	}
	// Exact S2 repro: other.apk whose AndroidManifest.xml declares com.evil.other
	// MUST be rejected even when its SHA matches an enrollment claiming com.example.app!
	spoofedTuple := hwEnrollmentTuple{Serial: "USB0001", Package: "com.example.app", APKSHA256: otherSHA}
	if _, _, err := validateWorkloadEnrollment(spoofedTuple, "USB0001", "com.example.app", otherAPK); err == nil {
		t.Fatal("other.apk with mismatched AndroidManifest.xml package must be rejected")
	}

	// Build real inner lease + real 0500 AF_UNIX socket for child helper gate tests.
	innerRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(innerRoot, "leases"), 0o700); err != nil {
		t.Fatal(err)
	}
	innerLeaseJSON := fmt.Sprintf(`{"slot":"USB0001","owner":"hw-bench","lease_id":"INNER-42","expires_at":%q}`, now.Add(30*time.Minute).Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(innerRoot, "leases", "USB0001.json"), []byte(innerLeaseJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	sockDir, err := os.MkdirTemp("/tmp", "ds-hw-sock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(sockDir, 0o700)
		_ = os.RemoveAll(sockDir)
	})
	sockPath := filepath.Join(sockDir, "adb.sock")
	unixLn, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unixLn.Close() })
	if err := os.Chmod(sockDir, 0o500); err != nil {
		t.Fatal(err)
	}

	baseGate := childHelperGateInput{
		OptIn:          "1",
		Mode:           "staged_abb",
		RequireScoped:  "1",
		SockSpec:       "localfilesystem:" + sockPath,
		Serial:         "USB0001",
		InjectedLease:  "INNER-42",
		APKPath:        goodAPK,
		Tuple:          approvedTuple,
		OuterLeaseRoot: root1,
		OuterOwner:     "bench-owner",
		OuterLeaseID:   "L-1",
		InnerLeaseRoot: innerRoot,
		Home:           fakeHome,
		ActiveDomains:  activeDoms,
		CandidateRoots: candRoots,
		Now:            now,
	}
	if dl, err := validateChildHelperGate(baseGate); err != nil || !dl.After(now) {
		t.Fatalf("valid child helper gate rejected: dl=%v err=%v", dl, err)
	}
	bad := baseGate
	bad.OptIn = ""
	if _, err := validateChildHelperGate(bad); err == nil {
		t.Fatal("child helper must fail without DEVICE_SLOT_RUN_HW_BENCH=1")
	}
	bad = baseGate
	bad.InjectedLease = ""
	if _, err := validateChildHelperGate(bad); err == nil {
		t.Fatal("child helper must fail without injected ADB_SLOT_LEASE")
	}
	bad = baseGate
	bad.InjectedLease = "FORGED-99"
	if _, err := validateChildHelperGate(bad); err == nil {
		t.Fatal("child helper must fail on forged inner lease_id")
	}
	bad = baseGate
	bad.SockSpec = "localfilesystem:" + filepath.Join(apkDir, "not-a-socket")
	if _, err := validateChildHelperGate(bad); err == nil {
		t.Fatal("scoped child helper must reject non-socket localfilesystem path")
	}
	bad = baseGate
	bad.SockSpec = "tcp:127.0.0.1:5037"
	if _, err := validateChildHelperGate(bad); err == nil {
		t.Fatal("scoped child helper must reject tcp socket")
	}
	bad = baseGate
	bad.APKPath = otherAPK
	if _, err := validateChildHelperGate(bad); err == nil {
		t.Fatal("child helper must reject unapproved APK")
	}
}

// TestChildHelperCapsInstallBeforeOuterLeaseExpiry verifies S1: when the outer
// reservation expires before a slow install finishes, validateChildHelperGate
// caps the hard deadline strictly before outer expiry and executeChildInstall
// terminates the install before the post-expiry write can occur.
func TestChildHelperCapsInstallBeforeOuterLeaseExpiry(t *testing.T) {
	now := time.Now().UTC()
	fakeHome := t.TempDir()
	outerRoot := filepath.Join(fakeHome, ".adb-slot")
	innerRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(outerRoot, "leases"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(innerRoot, "leases"), 0o700); err != nil {
		t.Fatal(err)
	}
	outerExp := now.Add(2200 * time.Millisecond)
	outerJSON := fmt.Sprintf(`{"serial":"USB0001","owner":"bench","lease_id":"OUT-1","expires_at":%q}`, outerExp.Format(time.RFC3339Nano))
	innerJSON := fmt.Sprintf(`{"slot":"USB0001","owner":"bench","lease_id":"IN-1","expires_at":%q}`, now.Add(30*time.Minute).Format(time.RFC3339Nano))
	if err := os.WriteFile(filepath.Join(outerRoot, "leases", "USB0001.json"), []byte(outerJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(innerRoot, "leases", "USB0001.json"), []byte(innerJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	apkDir := t.TempDir()
	goodAPK, goodSHA := buildTestAPKWithBinaryManifest(t, apkDir, "good.apk", "com.example.app")
	activeDoms, candRoots := resolveActiveLeaseDomains(fakeHome, func(string) string { return "" })

	hardDeadline, err := validateChildHelperGate(childHelperGateInput{
		OptIn:          "1",
		Mode:           "stock_adb",
		RequireScoped:  "0",
		SockSpec:       "",
		Serial:         "USB0001",
		InjectedLease:  "IN-1",
		APKPath:        goodAPK,
		Tuple:          hwEnrollmentTuple{Serial: "USB0001", Package: "com.example.app", APKSHA256: goodSHA},
		OuterLeaseRoot: outerRoot,
		OuterOwner:     "bench",
		OuterLeaseID:   "OUT-1",
		InnerLeaseRoot: innerRoot,
		Home:           fakeHome,
		ActiveDomains:  activeDoms,
		CandidateRoots: candRoots,
		Now:            now,
		MinRemaining:   500 * time.Millisecond,
		SafetyMargin:   1 * time.Second,
	})
	if err != nil {
		t.Fatalf("validateChildHelperGate failed: %v", err)
	}
	if !hardDeadline.Before(outerExp) {
		t.Fatalf("expected hardDeadline (%s) strictly before outerExp (%s)", hardDeadline, outerExp)
	}

	sentinel := filepath.Join(t.TempDir(), "finished-write")
	fakeADB := filepath.Join(t.TempDir(), "adb")
	script := fmt.Sprintf(`#!/usr/bin/env bash
if [[ "$*" == *"shell pm path"* ]]; then
  echo "package:/data/app/base.apk"
  exit 0
fi
if [[ "$*" == *"shell dumpsys package"* ]]; then
  echo "  lastUpdateTime=2026-12-06 00:00:00"
  exit 0
fi
if [[ "$*" == *"install -r"* ]]; then
  sleep 4
  echo "finished-write" > %q
  echo "Success"
  exit 0
fi
exit 1
`, sentinel)
	if err := os.WriteFile(fakeADB, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(t.TempDir(), "timing.json")
	err = executeChildInstall(hardDeadline, "stock_adb", "", fakeADB, "USB0001", "com.example.app", goodAPK, outFile, os.Environ())
	if err == nil {
		t.Fatal("expected install to be canceled before outer reservation expiry")
	}
	if time.Now().UTC().After(outerExp.Add(500 * time.Millisecond)) {
		t.Fatalf("child install ran past outer reservation expiry (%s)", outerExp)
	}
	if _, statErr := os.Stat(sentinel); statErr == nil {
		t.Fatal("fake adb wrote finished-write after outer lease deadline")
	}
}

// TestChildHelperRefusesMissingPackageBetweenRounds verifies S2: if the target
// package disappears between rounds, both staged_abb and stock_adb fail closed
// before sending any install-create or `adb install -r` write command.
func TestChildHelperRefusesMissingPackageBetweenRounds(t *testing.T) {
	apkDir := t.TempDir()
	goodAPK, _ := buildTestAPKWithBinaryManifest(t, apkDir, "good.apk", "com.example.app")
	fi, err := os.Stat(goodAPK)
	if err != nil {
		t.Fatal(err)
	}
	apkSize := fi.Size()

	// 1. staged_abb smart-socket test: Round 1 installed -> succeeds; Round 2 disappears -> refused with 0 new installs.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var pkgInstalled atomic.Bool
	pkgInstalled.Store(true)
	var stagedInstallCreates atomic.Int64
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				req, err := adbproto.ReadMessage(conn)
				if err != nil || !strings.HasPrefix(req, "host:transport:") {
					return
				}
				_ = adbproto.WriteOKAY(conn)
				svc, err := adbproto.ReadMessage(conn)
				if err != nil {
					return
				}
				_ = adbproto.WriteOKAY(conn)
				switch {
				case strings.HasPrefix(svc, "shell:pm path "):
					if pkgInstalled.Load() {
						_, _ = conn.Write([]byte("package:/data/app/base.apk\n"))
					}
				case strings.HasPrefix(svc, "shell:dumpsys package "):
					if pkgInstalled.Load() {
						_, _ = conn.Write([]byte("  lastUpdateTime=2026-12-06 00:00:00\n"))
					}
				case strings.Contains(svc, "install-create"):
					stagedInstallCreates.Add(1)
					_, _ = conn.Write([]byte("Success: created install session [99]\n"))
				case strings.Contains(svc, "install-write"):
					_, _ = io.CopyN(io.Discard, conn, apkSize)
					_, _ = fmt.Fprintf(conn, "Success: streamed %d bytes\n", apkSize)
				case strings.Contains(svc, "install-commit"):
					_, _ = conn.Write([]byte("Success\n"))
				}
			}(c)
		}
	}()

	out1 := filepath.Join(t.TempDir(), "s1.json")
	if err := executeChildInstall(time.Now().Add(10*time.Second), "staged_abb", "tcp:"+ln.Addr().String(), "", "USB0001", "com.example.app", goodAPK, out1, nil); err != nil {
		t.Fatalf("staged_abb round 1 (installed) failed: %v", err)
	}
	if got := stagedInstallCreates.Load(); got != 1 {
		t.Fatalf("expected 1 staged install-create after round 1, got %d", got)
	}
	// Package disappears between rounds!
	pkgInstalled.Store(false)
	out2 := filepath.Join(t.TempDir(), "s2.json")
	if err := executeChildInstall(time.Now().Add(10*time.Second), "staged_abb", "tcp:"+ln.Addr().String(), "", "USB0001", "com.example.app", goodAPK, out2, nil); err == nil {
		t.Fatal("staged_abb round 2 must refuse install after package disappears")
	}
	if got := stagedInstallCreates.Load(); got != 1 {
		t.Fatalf("staged_abb round 2 sent install-create after package disappeared (count=%d)", got)
	}

	// 2. stock_adb CLI test: Round 1 installed -> succeeds; Round 2 disappears -> refused with 0 new `install -r` calls.
	toggleFile := filepath.Join(t.TempDir(), "installed")
	installLog := filepath.Join(t.TempDir(), "installs.log")
	if err := os.WriteFile(toggleFile, []byte("yes"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeADB := filepath.Join(t.TempDir(), "adb")
	script := fmt.Sprintf(`#!/usr/bin/env bash
if [[ "$*" == *"shell pm path"* ]]; then
  if [[ -f %q ]]; then echo "package:/data/app/base.apk"; fi
  exit 0
fi
if [[ "$*" == *"shell dumpsys package"* ]]; then
  if [[ -f %q ]]; then echo "  lastUpdateTime=2026-12-06 00:00:00"; fi
  exit 0
fi
if [[ "$*" == *"install -r"* ]]; then
  echo "$*" >> %q
  echo "Success"
  exit 0
fi
exit 1
`, toggleFile, toggleFile, installLog)
	if err := os.WriteFile(fakeADB, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	stockOut1 := filepath.Join(t.TempDir(), "k1.json")
	if err := executeChildInstall(time.Now().Add(10*time.Second), "stock_adb", "", fakeADB, "USB0001", "com.example.app", goodAPK, stockOut1, os.Environ()); err != nil {
		t.Fatalf("stock_adb round 1 (installed) failed: %v", err)
	}
	// Package disappears between rounds!
	_ = os.Remove(toggleFile)
	stockOut2 := filepath.Join(t.TempDir(), "k2.json")
	if err := executeChildInstall(time.Now().Add(10*time.Second), "stock_adb", "", fakeADB, "USB0001", "com.example.app", goodAPK, stockOut2, os.Environ()); err == nil {
		t.Fatal("stock_adb round 2 must refuse install after package disappears")
	}
	rawLog, err := os.ReadFile(installLog)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected exactly 1 stock install -r call (round 1 only), got %d: %s", len(lines), string(rawLog))
	}
}

// TestOpenADBDeviceServiceHonorsContextDeadline verifies S5: an established ADB
// TCP socket whose peer withholds responses unblocks promptly when ctx expires
// rather than hanging until the outer go test timeout.
func TestOpenADBDeviceServiceHonorsContextDeadline(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	conn, err := openADBDeviceService(ctx, "tcp:"+ln.Addr().String(), "SER1", "shell:echo hi")
	elapsed := time.Since(start)
	if conn != nil {
		_ = conn.Close()
	}
	select {
	case c := <-accepted:
		_ = c.Close()
	default:
	}
	if err == nil {
		t.Fatal("expected deadline error from silent ADB peer")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("openADBDeviceService hung past 100ms context deadline: elapsed=%s err=%v", elapsed, err)
	}
}

// TestStagedInstallUnblocksOnShortCopy verifies S5: if the APK file is shorter
// than expected (short copy) and the server holds the socket open waiting for
// more bytes, runStagedABBInstall closes the socket immediately before waiting
// on replyCh and returns an error cleanly without hanging.
func TestStagedInstallUnblocksOnShortCopy(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				req, err := adbproto.ReadMessage(conn)
				if err != nil || !strings.HasPrefix(req, "host:transport:") {
					return
				}
				_ = adbproto.WriteOKAY(conn)
				svc, err := adbproto.ReadMessage(conn)
				if err != nil {
					return
				}
				_ = adbproto.WriteOKAY(conn)
				switch {
				case strings.Contains(svc, "install-create"):
					_, _ = conn.Write([]byte("Success: created install session [77]\n"))
				case strings.Contains(svc, "install-write"):
					// Simulate a server that expects 1 MiB and never responds until client closes.
					_, _ = io.Copy(io.Discard, conn)
				case strings.Contains(svc, "install-abandon"):
					_, _ = conn.Write([]byte("Success\n"))
				}
			}(c)
		}
	}()

	shortFile := filepath.Join(t.TempDir(), "short.apk")
	if err := os.WriteFile(shortFile, []byte("only-16-bytes!!!"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	_, _, _, err = runStagedABBInstall(ctx, "tcp:"+ln.Addr().String(), "SER1", shortFile, 1024*1024)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "short install-write") {
		t.Fatalf("expected short install-write error, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("runStagedABBInstall hung on short copy: elapsed=%s", elapsed)
	}
}

// dialADBSmartSocket connects to either a TCP ("tcp:host:port" or "host:port")
// or AF_UNIX ("localfilesystem:/path") ADB smart-socket endpoint.
func dialADBSmartSocket(ctx context.Context, spec string) (net.Conn, error) {
	var d net.Dialer
	if path, ok := strings.CutPrefix(spec, "localfilesystem:"); ok {
		return d.DialContext(ctx, "unix", path)
	}
	addr := strings.TrimPrefix(spec, "tcp:")
	return d.DialContext(ctx, "tcp", addr)
}

// bindConnToContext applies ctx's deadline to conn and closes conn immediately
// if ctx is canceled so established socket SendRequest/Copy/ReadAll calls never
// block past ctx expiration.
func bindConnToContext(ctx context.Context, conn net.Conn) func() {
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})
	return func() {
		stop()
		_ = conn.SetDeadline(time.Time{})
	}
}

func openADBDeviceService(ctx context.Context, sockSpec, serial, service string) (net.Conn, error) {
	conn, err := dialADBSmartSocket(ctx, sockSpec)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", sockSpec, err)
	}
	unbind := bindConnToContext(ctx, conn)
	defer unbind()

	if err := adbproto.SendRequest(conn, "host:transport:"+serial); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("transport %s failed: %w", serial, err)
	}
	if err := adbproto.SendRequest(conn, service); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("service %q failed: %w", service, err)
	}
	return conn, nil
}

func runADBDeviceServiceText(ctx context.Context, sockSpec, serial, service string) (string, error) {
	conn, err := openADBDeviceService(ctx, sockSpec, serial, service)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	unbind := bindConnToContext(ctx, conn)
	defer unbind()

	data, err := io.ReadAll(conn)
	if err != nil {
		return "", fmt.Errorf("read %q: %w", service, err)
	}
	return string(data), nil
}

// runStagedABBInstall performs an in-place update (-r) of the APK via the exact
// same abb_exec:package protocol that stock `adb install -r` uses, separated
// into create, streamed upload (install-write), and PackageManager commit
// (install-commit) so upload throughput and commit latency are measured cleanly.
func runStagedABBInstall(ctx context.Context, sockSpec, serial, apkPath string, apkSize int64) (createDur, uploadDur, commitDur time.Duration, err error) {
	sizeStr := strconv.FormatInt(apkSize, 10)

	// 1. Create staged in-place update session (-r, never clears data or uninstalls).
	t0 := time.Now()
	createOut, err := runADBDeviceServiceText(ctx, sockSpec, serial, "abb_exec:package\x00install-create\x00-r\x00-S\x00"+sizeStr)
	createDur = time.Since(t0)
	if err != nil {
		return createDur, 0, 0, fmt.Errorf("install-create: %w", err)
	}
	sessionID, err := parseInstallSessionID(createOut)
	if err != nil {
		return createDur, 0, 0, fmt.Errorf("install-create parse: %w", err)
	}

	// Best-effort abandon capped to min(now+10s, ctx.Deadline()) so cleanup
	// NEVER writes to ADB after the reservation deadline expires.
	committed := false
	defer func() {
		if !committed {
			abDeadline := time.Now().Add(10 * time.Second)
			if dl, ok := ctx.Deadline(); ok && dl.Before(abDeadline) {
				abDeadline = dl
			}
			if time.Until(abDeadline) < 250*time.Millisecond {
				return
			}
			abCtx, abCancel := context.WithDeadline(context.Background(), abDeadline)
			defer abCancel()
			_, _ = runADBDeviceServiceText(abCtx, sockSpec, serial, "abb_exec:package\x00install-abandon\x00"+sessionID)
		}
	}()

	// 2. Pure upload: stream the full APK over abb_exec install-write and wait
	//    until PackageInstallerService confirms all bytes were written to device flash.
	f, err := os.Open(apkPath)
	if err != nil {
		return createDur, 0, 0, fmt.Errorf("open apk: %w", err)
	}
	defer f.Close()

	t1 := time.Now()
	writeSvc := fmt.Sprintf("abb_exec:package\x00install-write\x00-S\x00%s\x00%s\x00base.apk\x00-", sizeStr, sessionID)
	wConn, err := openADBDeviceService(ctx, sockSpec, serial, writeSvc)
	if err != nil {
		return createDur, time.Since(t1), 0, fmt.Errorf("open install-write: %w", err)
	}
	unbindWrite := bindConnToContext(ctx, wConn)
	// Read response concurrently (do NOT call CloseWrite on success: adb's local
	// daemon treats client TCP FIN on abb_exec as stream abort before returning
	// the reply, whereas -S <size> tells PackageInstallerService the exact EOF
	// boundary, matching stock adb). On copy failure or short copy, close wConn
	// immediately BEFORE awaiting replyCh so the reader goroutine never stalls.
	type readResult struct {
		data []byte
		err  error
	}
	replyCh := make(chan readResult, 1)
	go func() {
		b, rerr := io.ReadAll(wConn)
		replyCh <- readResult{data: b, err: rerr}
	}()
	buf := make([]byte, 64*1024)
	copied, copyErr := io.CopyBuffer(wConn, f, buf)
	if copyErr != nil || copied != apkSize {
		_ = wConn.Close()
	}
	rr := <-replyCh
	unbindWrite()
	_ = wConn.Close()
	replyBytes, readErr := rr.data, rr.err
	uploadDur = time.Since(t1)

	if copyErr != nil {
		return createDur, uploadDur, 0, fmt.Errorf("stream install-write (copied=%d): %w", copied, copyErr)
	}
	if copied != apkSize {
		return createDur, uploadDur, 0, fmt.Errorf("short install-write: copied=%d want=%d", copied, apkSize)
	}
	if readErr != nil {
		return createDur, uploadDur, 0, fmt.Errorf("read install-write reply: %w", readErr)
	}
	replyStr := strings.TrimSpace(string(replyBytes))
	if !strings.Contains(replyStr, "Success") || !strings.Contains(replyStr, sizeStr) {
		return createDur, uploadDur, 0, fmt.Errorf("install-write unexpected reply: %q", replyStr)
	}

	// 3. Pure PackageManager commit (APK signature verification, dex/lib extract, swap).
	t2 := time.Now()
	commitOut, err := runADBDeviceServiceText(ctx, sockSpec, serial, "abb_exec:package\x00install-commit\x00"+sessionID)
	commitDur = time.Since(t2)
	if err != nil {
		return createDur, uploadDur, commitDur, fmt.Errorf("install-commit: %w", err)
	}
	if !strings.Contains(commitOut, "Success") {
		return createDur, uploadDur, commitDur, fmt.Errorf("install-commit unexpected reply: %q", strings.TrimSpace(commitOut))
	}
	committed = true
	return createDur, uploadDur, commitDur, nil
}

func readDeviceThermal(ctx context.Context, adbBin, serial string) deviceThermalSnapshot {
	batOut, _ := exec.CommandContext(ctx, adbBin, "-s", serial, "shell", "dumpsys", "battery").CombinedOutput()
	thmOut, _ := exec.CommandContext(ctx, adbBin, "-s", serial, "shell", "dumpsys", "thermalservice").CombinedOutput()
	return parseThermalSnapshot(string(batOut), string(thmOut))
}

func readDeviceLastUpdateTime(ctx context.Context, adbBin, serial, pkg string) string {
	out, _ := exec.CommandContext(ctx, adbBin, "-s", serial, "shell", "dumpsys", "package", pkg).CombinedOutput()
	return parseLastUpdateTime(string(out))
}

func readDeviceInstalledAPKSHA256(ctx context.Context, adbBin, serial, pkg string) (string, error) {
	pathOut, err := exec.CommandContext(ctx, adbBin, "-s", serial, "shell", "pm", "path", pkg).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("pm path: %w (%s)", err, string(pathOut))
	}
	apkDevPath := ""
	for _, line := range strings.Split(string(pathOut), "\n") {
		line = strings.TrimSpace(line)
		if p, ok := strings.CutPrefix(line, "package:"); ok && strings.HasSuffix(p, "base.apk") {
			apkDevPath = p
			break
		}
	}
	if apkDevPath == "" {
		return "", fmt.Errorf("base.apk not found in pm path output: %q", string(pathOut))
	}
	sumOut, err := exec.CommandContext(ctx, adbBin, "-s", serial, "shell", "sha256sum", apkDevPath).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("device sha256sum: %w (%s)", err, string(sumOut))
	}
	fields := strings.Fields(string(sumOut))
	if len(fields) == 0 {
		return "", fmt.Errorf("empty sha256sum output")
	}
	return strings.ToLower(fields[0]), nil
}

func readHostLoadAvg() string {
	out, err := exec.Command("sysctl", "-n", "vm.loadavg").CombinedOutput()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func fileSHA256AndSize(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// TestHardwareAPKBenchmarkTierB runs the spec §7 Tier B hardware APK benchmark
// against an enrolled real physical Android phone under:
//  1. A verified outer authoritative reservation (DEVICE_SLOT_HW_OUTER_LEASE_ROOT
//     + DEVICE_SLOT_HW_OUTER_OWNER) and verified absence of competing slot writers
//     so no external adb-slot/device-slot caller can contend for the phone;
//  2. Explicit target-serial, physical-USB, expected-APK-SHA256, and pre-installed
//     package checks guaranteeing strictly in-place (-r) update of the package under test;
//  3. Symmetric inner `device-slot exec` wrapping (default 30m TTL) for BOTH
//     Local USB Baseline and Hermetic Direct (`--transport p2p`) across staged
//     `abb_exec` rounds and stock `adb install -r` cross-check rounds.
//
// Strictly opt-in via DEVICE_SLOT_RUN_HW_BENCH=1 so normal `go test -race ./...`
// remains 100% hermetic and never touches any USB device or port 5037.
func TestHardwareAPKBenchmarkTierB(t *testing.T) {
	if os.Getenv("DEVICE_SLOT_RUN_HW_BENCH") != "1" {
		t.Skip("set DEVICE_SLOT_RUN_HW_BENCH=1 to run Tier B hardware APK benchmark")
	}

	enrollmentFile := strings.TrimSpace(os.Getenv("DEVICE_SLOT_HW_ENROLLMENT_FILE"))
	approvedTuple, err := loadApprovedHWEnrollment(enrollmentFile)
	if err != nil {
		t.Fatalf("load approved workload enrollment: %v", err)
	}
	serial := strings.TrimSpace(os.Getenv("DEVICE_SLOT_HW_SERIAL"))
	if serial == "" {
		t.Fatal("DEVICE_SLOT_HW_SERIAL must name the enrolled physical phone serial")
	}
	apkPath := strings.TrimSpace(os.Getenv("DEVICE_SLOT_HW_APK"))
	if apkPath == "" {
		t.Fatal("DEVICE_SLOT_HW_APK must point to the measured APK file")
	}
	expectedSHA := strings.TrimSpace(os.Getenv("DEVICE_SLOT_HW_EXPECTED_SHA256"))
	if expectedSHA == "" {
		t.Fatal("DEVICE_SLOT_HW_EXPECTED_SHA256 must pin the measured APK SHA-256")
	}
	if !strings.EqualFold(expectedSHA, approvedTuple.APKSHA256) {
		t.Fatalf("DEVICE_SLOT_HW_EXPECTED_SHA256 (%s) does not match approved enrollment digest (%s)", expectedSHA, approvedTuple.APKSHA256)
	}
	outerLeaseRoot := strings.TrimSpace(os.Getenv("DEVICE_SLOT_HW_OUTER_LEASE_ROOT"))
	outerOwner := strings.TrimSpace(os.Getenv("DEVICE_SLOT_HW_OUTER_OWNER"))
	if outerLeaseRoot == "" || outerOwner == "" {
		t.Fatal("DEVICE_SLOT_HW_OUTER_LEASE_ROOT and DEVICE_SLOT_HW_OUTER_OWNER are required to verify exclusive outer reservation")
	}
	pkgName := strings.TrimSpace(os.Getenv("DEVICE_SLOT_HW_PACKAGE"))
	if pkgName == "" {
		pkgName = strings.TrimSpace(os.Getenv("DEVICE_SLOT_HW_PKG"))
	}
	if pkgName == "" {
		pkgName = approvedTuple.Package
	}
	rounds := 7
	if raw := strings.TrimSpace(os.Getenv("DEVICE_SLOT_HW_ROUNDS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			t.Fatalf("invalid DEVICE_SLOT_HW_ROUNDS=%q", raw)
		}
		rounds = n
	}
	stockRounds := 3
	if raw := strings.TrimSpace(os.Getenv("DEVICE_SLOT_HW_STOCK_ROUNDS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			t.Fatalf("invalid DEVICE_SLOT_HW_STOCK_ROUNDS=%q", raw)
		}
		stockRounds = n
	}
	outJSONPath := strings.TrimSpace(os.Getenv("DEVICE_SLOT_HW_OUT_JSON"))

	// S1: Resolve active legacy/native lease domains (including env overrides),
	// require the outer reservation to live in an active domain with remaining
	// lifetime covering the full execution window, and forbid competing leases
	// in any other candidate domain or competing slot writer processes.
	realHome, _ := os.UserHomeDir()
	activeDomains, candidateRoots := resolveActiveLeaseDomains(realHome, os.Getenv)
	minWindow := time.Duration(rounds*2+stockRounds*2) * 15 * time.Second
	if minWindow < 5*time.Minute {
		minWindow = 5 * time.Minute
	}
	outerRec, outerExp, err := verifyOuterLeaseReservation(
		outerLeaseRoot, realHome, serial, outerOwner, "",
		time.Now(), minWindow, activeDomains, candidateRoots,
	)
	if err != nil {
		t.Fatalf("outer authoritative reservation check failed (pre-run): %v", err)
	}
	writersBefore, err := findCompetingSlotWriters(os.Getpid(), os.Getppid())
	if err != nil {
		t.Fatalf("check competing slot writers: %v", err)
	}
	if len(writersBefore) > 0 {
		t.Fatalf("competing slot writer processes detected before run: %v", writersBefore)
	}
	t.Logf("Outer reservation verified: root=%s owner=%s lease=%s expires=%s min_window=%s competing_writers=0",
		outerLeaseRoot, outerRec.Owner, outerRec.LeaseID, outerExp.UTC().Format(time.RFC3339), minWindow)

	adbBin, err := exec.LookPath("adb")
	if err != nil {
		t.Fatalf("adb binary not found on PATH: %v", err)
	}

	// S2: Verify approved (serial, package, sha256) workload tuple AND verify
	// the APK file's binary AndroidManifest.xml declares the approved package.
	apkSHA, apkSize, err := validateWorkloadEnrollment(approvedTuple, serial, pkgName, apkPath)
	if err != nil {
		t.Fatalf("approved workload enrollment / APK manifest check failed: %v", err)
	}
	t.Logf("APK verified: pkg=%s size=%d bytes (%.3f MB / %.2f MiB) sha256=%s", pkgName, apkSize, float64(apkSize)/1e6, float64(apkSize)/(1024*1024), apkSHA)

	// S2: Verify enrolled physical USB device and pre-installed package (strictly in-place update).
	baseCtx := context.Background()
	realADB := adb.Runner{}
	devs, err := realADB.Devices(baseCtx, adbBin, "5037")
	if err != nil {
		t.Fatalf("adb devices: %v", err)
	}
	devInfo := devs[serial]
	qemuOut, _ := exec.CommandContext(baseCtx, adbBin, "-s", serial, "shell", "getprop", "ro.kernel.qemu").CombinedOutput()
	pmPathOut, _ := exec.CommandContext(baseCtx, adbBin, "-s", serial, "shell", "pm", "path", pkgName).CombinedOutput()
	initialLastUpdate := readDeviceLastUpdateTime(baseCtx, adbBin, serial, pkgName)
	if err := validatePhysicalEnrolledDevice(serial, devInfo, string(qemuOut), string(pmPathOut), initialLastUpdate); err != nil {
		t.Fatalf("enrolled physical device / in-place boundary check failed: %v", err)
	}
	t.Logf("Enrolled physical device %s verified: props=%v pkg=%s initial_lastUpdateTime=%q", serial, devInfo.Props, pkgName, initialLastUpdate)

	// Verify hardened build (same check as provider serve --direct).
	if !tsnetdirect.HardenedBuild() {
		t.Fatalf("Tier B hardware benchmark must run with hardened tsnet build tags (-tags TSNET_BUILD_TAGS)")
	}

	// Start controlled local tailnet (testcontrol + local DERP) + routing-only broker + Direct HostNode + Provider Daemon
	// pointing at the REAL host adb server 127.0.0.1:5037 for enrolled phone `serial`.
	controlURL, _, derpSrv, _ := startLocalTailnet(t)

	brokerState := shortTempDir(t, "ds-hw-brk-")
	bs, err := broker.NewServer(broker.Config{
		BrokerID:          "hw-brk-1",
		PathPrefix:        "/slot",
		StateDir:          brokerState,
		RequireCallerAuth: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := httptest.NewServer(bs.Handler())
	t.Cleanup(func() {
		_ = bs.Close(context.Background())
		httpSrv.Close()
	})
	brokerURL := strings.Replace(httpSrv.URL, "http://", "ws://", 1) + "/slot"

	listOwnTCP := func() []string {
		out, err := exec.Command("lsof", "-nP", "-a", "-p", strconv.Itoa(os.Getpid()), "-iTCP", "-sTCP:LISTEN").CombinedOutput()
		if err != nil && len(out) == 0 {
			return nil
		}
		var addrs []string
		for _, line := range strings.Split(string(out), "\n")[1:] {
			fields := strings.Fields(line)
			if len(fields) >= 9 {
				addrs = append(addrs, fields[len(fields)-2])
			}
		}
		sort.Strings(addrs)
		return addrs
	}
	tcpBefore := listOwnTCP()
	tcpBeforeSet := make(map[string]bool, len(tcpBefore))
	for _, a := range tcpBefore {
		tcpBeforeSet[a] = true
	}

	startCtx, startCancel := context.WithTimeout(baseCtx, 30*time.Second)
	defer startCancel()
	hostNode, err := tsnetdirect.StartHostNode(startCtx, tsnetdirect.NodeConfig{
		Hostname:   "ds-hw-host",
		ControlURL: controlURL,
		Ephemeral:  true,
		Diskless:   true,
	})
	if err != nil {
		t.Fatalf("StartHostNode: %v", err)
	}
	t.Cleanup(func() { _ = hostNode.Close() })

	var addedTCP []string
	for _, a := range listOwnTCP() {
		if !tcpBeforeSet[a] {
			addedTCP = append(addedTCP, a)
		}
	}
	if len(addedTCP) != 0 {
		t.Fatalf("Direct HostNode opened unexpected host TCP listeners: %v", addedTCP)
	}
	hostUDPSockets := hostNode.UDPSockets()
	t.Logf("Host DirectNode verified: added_tcp_listeners=0 udp_underlay_sockets=%v", hostUDPSockets)

	// Isolated temporary inner state roots for Local vs Direct comparison
	// (protected externally by the verified outer reservation in outerLeaseRoot).
	hostState := shortTempDir(t, "ds-hw-hst-")
	hostHome := shortTempDir(t, "ds-hw-hhm-")
	callerState := shortTempDir(t, "ds-hw-cst-")
	callerHome := shortTempDir(t, "ds-hw-chm-")

	daemon, err := provider.NewDaemon(provider.DaemonConfig{
		StateDir:   hostState,
		HostID:     "mac-hw-bench",
		BrokerURL:  brokerURL,
		DirectHost: hostNode,
		DialUpstream: func(ctx context.Context) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", "127.0.0.1:5037")
		},
		Slots: []provider.HostSlot{
			{Serial: serial, Platform: "android", Kind: "physical", Online: true, TransportID: 1},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = daemon.Close() })

	var loginOut, loginErr bytes.Buffer
	code := cli.Execute(cli.Build(), cli.Process{
		Argv0: "device-slot",
		Args:  []string{"auth", "login", "--principal", "hw-bench-caller", "--json"},
		Home:  callerHome,
		Cwd:   callerHome,
		Getenv: func(k string) string {
			if k == "DEVICE_SLOT_STATE_DIR" {
				return callerState
			}
			return ""
		},
		Streams: envelope.Streams{Out: &loginOut, Err: &loginErr},
	})
	if code != 0 {
		t.Fatalf("auth login failed: code=%d out=%s err=%s", code, loginOut.String(), loginErr.String())
	}
	var loginEnv struct {
		Data struct {
			PubKey string `json:"pub_key"`
		} `json:"data"`
	}
	if err := json.Unmarshal(loginOut.Bytes(), &loginEnv); err != nil {
		t.Fatal(err)
	}
	callerPubBytes, err := base64.StdEncoding.DecodeString(loginEnv.Data.PubKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := daemon.Store().EnrollPrincipal("hw-bench-caller", ed25519.PublicKey(callerPubBytes), "owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := daemon.Store().EnrollExecutor(provider.ExecutorProfile{
		Name:  "hw-bench-exec",
		Trust: isolation.TrustIsolatedNetwork,
		Slots: []string{serial},
		IsolationReport: &isolation.ProbeReport{
			Executor:                "hw-bench-exec",
			TestedAt:                time.Now().UTC().Format(time.RFC3339),
			TestedBy:                "owner",
			InboundSocketIsolated:   true,
			InboundLoopbackIsolated: true,
			OutboundReverseIsolated: true,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := daemon.Start(baseCtx); err != nil {
		t.Fatal(err)
	}
	wCtx, wCancel := context.WithTimeout(baseCtx, 10*time.Second)
	defer wCancel()
	if err := daemon.WaitBrokerConnected(wCtx); err != nil {
		t.Fatalf("WaitBrokerConnected: %v", err)
	}

	// Verify `doctor` reports UDP underlay sockets cleanly on the live provider host.
	var docOut, docErr bytes.Buffer
	docCode := cli.Execute(cli.Build(), cli.Process{
		Argv0: "device-slot",
		Args:  []string{"doctor", "--json"},
		Home:  hostHome,
		Cwd:   hostHome,
		Getenv: func(k string) string {
			switch k {
			case "DEVICE_SLOT_STATE_DIR":
				return hostState
			case "PATH":
				return os.Getenv("PATH")
			}
			return ""
		},
		Streams: envelope.Streams{Out: &docOut, Err: &docErr},
	})
	if docCode != 0 {
		t.Fatalf("host doctor failed: code=%d out=%s err=%s", docCode, docOut.String(), docErr.String())
	}
	var docEnv struct {
		OK   bool              `json:"ok"`
		Data slot.DoctorResult `json:"data"`
	}
	if err := json.Unmarshal(docOut.Bytes(), &docEnv); err != nil || !docEnv.OK {
		t.Fatalf("decode doctor: err=%v out=%s", err, docOut.String())
	}
	var doctorUDPCheck string
	for _, ch := range docEnv.Data.Checks {
		if strings.Contains(ch.Name, "udp") || strings.Contains(ch.Name, "direct") || strings.Contains(ch.Detail, "udp") {
			doctorUDPCheck = fmt.Sprintf("%s [%s]: %s", ch.Name, ch.Status, ch.Detail)
		}
	}
	t.Logf("Host doctor checks (%d): healthy=%v udp_check=%q", len(docEnv.Data.Checks), docEnv.Data.Healthy, doctorUDPCheck)

	hostPubB64 := base64.StdEncoding.EncodeToString(daemon.HostPubKey())
	selfBin, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	// Symmetric runner for BOTH local and direct paths across BOTH staged_abb
	// and stock_adb_install modes:
	//   - Both paths invoke real `cli.Execute("device-slot exec ...")` using the
	//     default 30m lease TTL (no --ttl override on either side).
	//   - Both paths run the exact same child helper binary across an OS process
	//     boundary to record inner install timings (create/upload/commit or
	//     stock `adb install -r` wall time).
	//   - Both paths measure `ExecWallSec` identically across the entire
	//     `cli.Execute("device-slot exec ...")` call (acquire + child + release).
	runSymmetric := func(runIdx, round int, path, mode string, verifySHA bool) hwRunResult {
		res := hwRunResult{
			RunIndex: runIdx,
			Round:    round,
			Path:     path,
			Mode:     mode,
			APKBytes: apkSize,
		}
		// S1: Revalidate outer authoritative reservation generation and remaining
		// lifetime before every run (outside install timers), and cap pre-run
		// device probes strictly to the verified outer expiry.
		_, curOuterExp, err := verifyOuterLeaseReservation(
			outerLeaseRoot, realHome, serial, outerOwner, outerRec.LeaseID,
			time.Now(), 30*time.Second, activeDomains, candidateRoots,
		)
		if err != nil {
			res.Error = fmt.Sprintf("pre-run outer reservation invalid: %v", err)
			return res
		}
		probeCtx, probeCancel := context.WithDeadline(baseCtx, curOuterExp.Add(-1*time.Second))
		defer probeCancel()
		res.HostLoadAvg = readHostLoadAvg()
		preThm := readDeviceThermal(probeCtx, adbBin, serial)
		res.PreTempC = preThm.TempC()
		res.PreBatteryPct = preThm.BatteryLevelPct
		res.PreThermalStatus = preThm.ThermalStatus
		res.PreLastUpdate = readDeviceLastUpdateTime(probeCtx, adbBin, serial, pkgName)
		if res.PreLastUpdate == "" {
			res.Error = fmt.Sprintf("pre-run package %s not installed on %s; refusing non-update install", pkgName, serial)
			return res
		}

		timingFile := filepath.Join(callerHome, fmt.Sprintf("timing-%s-%s-r%d.json", path, mode, round))
		reportFile := filepath.Join(callerHome, fmt.Sprintf("report-%s-%s-r%d.json", path, mode, round))
		_ = os.Remove(timingFile)
		_ = os.Remove(reportFile)

		helperMode := "staged_abb"
		if mode == "stock_adb_install" {
			helperMode = "stock_adb"
		}
		requireScoped := "0"
		execHome := hostHome
		execState := hostState
		if path == "direct" {
			requireScoped = "1"
			execHome = callerHome
			execState = callerState
		}

		childEnv := []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + execHome,
			"DEVICE_SLOT_RUN_HW_BENCH=1",
			"DEVICE_SLOT_HW_HELPER_MODE=" + helperMode,
			"DEVICE_SLOT_HW_HELPER_REQUIRE_SCOPED=" + requireScoped,
			"DEVICE_SLOT_HW_HELPER_ADB=" + adbBin,
			"DEVICE_SLOT_HW_HELPER_APK=" + apkPath,
			"DEVICE_SLOT_HW_HELPER_OUT=" + timingFile,
			"DEVICE_SLOT_HW_ENROLLMENT_FILE=" + enrollmentFile,
			"DEVICE_SLOT_HW_REAL_HOME=" + realHome,
			"DEVICE_SLOT_HW_ORIG_ADB_STATE_DIR=" + os.Getenv("ADB_SLOT_STATE_DIR"),
			"DEVICE_SLOT_HW_ORIG_DEV_STATE_DIR=" + os.Getenv("DEVICE_SLOT_STATE_DIR"),
			"DEVICE_SLOT_HW_OUTER_LEASE_ROOT=" + outerLeaseRoot,
			"DEVICE_SLOT_HW_OUTER_OWNER=" + outerOwner,
			"DEVICE_SLOT_HW_OUTER_LEASE_ID=" + outerRec.LeaseID,
			"DEVICE_SLOT_HW_INNER_LEASE_ROOT=" + hostState,
		}

		var cliArgs []string
		if path == "local" {
			res.Selected = "local"
			cliArgs = []string{
				"exec",
				"--platform", "android",
				"--slot", serial,
				"--owner", fmt.Sprintf("hw-bench-local-%s-r%d", mode, round),
				"--",
				selfBin, "-test.run=^TestHardwareAPKStagedChildHelper$",
			}
		} else {
			cliArgs = []string{
				"exec",
				"--transport", "p2p",
				"--broker", brokerURL,
				"--host", "mac-hw-bench",
				"--host-pub", hostPubB64,
				"--slot", serial,
				"--executor", "hw-bench-exec",
				"--tsnet-control-url", controlURL,
				"--tsnet-ephemeral",
				"--direct-discovery-timeout", "15s",
				"--transport-report", reportFile,
				"--",
				selfBin, "-test.run=^TestHardwareAPKStagedChildHelper$",
			}
		}

		derpBefore := readDERPTrafficStats(t, derpSrv)
		var execOut, execErr bytes.Buffer
		tExec0 := time.Now()
		exitCode := cli.Execute(cli.Build(), cli.Process{
			Argv0:   "device-slot",
			Args:    cliArgs,
			Home:    execHome,
			Cwd:     execHome,
			Environ: func() []string { return append([]string(nil), childEnv...) },
			Getenv: func(k string) string {
				switch k {
				case "PATH":
					return os.Getenv("PATH")
				case "HOME":
					return execHome
				case "DEVICE_SLOT_STATE_DIR":
					return execState
				}
				return ""
			},
			Streams: envelope.Streams{Out: &execOut, Err: &execErr},
		})
		res.ExecWallSec = time.Since(tExec0).Seconds()
		derpAfter := readDERPTrafficStats(t, derpSrv)
		res.DERPOtherDelta = derpAfter.RecvByKind.Other - derpBefore.RecvByKind.Other

		if path == "direct" {
			if rawRep, rErr := os.ReadFile(reportFile); rErr == nil {
				var meta envelope.TransportMeta
				if json.Unmarshal(rawRep, &meta) == nil {
					res.Selected = meta.Selected
					res.SampleCount = meta.SampleCount
					res.ObservedSwitches = len(meta.ObservedSwitches)
					res.UnknownIntervals = meta.UnknownIntervals
					res.MixedIntervals = meta.MixedIntervals
					res.DirectDiscoveryMs = meta.DirectDiscoveryMs
					if meta.Underlay != nil {
						res.CurAddr = meta.Underlay.CurAddr
						res.PeerRelay = meta.Underlay.PeerRelay
					}
				}
			}
		}

		if exitCode != 0 {
			res.Error = fmt.Sprintf("%s %s exec failed exit=%d stdout=%q stderr=%q", path, mode, exitCode, execOut.String(), execErr.String())
			return res
		}

		rawTiming, err := os.ReadFile(timingFile)
		if err != nil {
			res.Error = fmt.Sprintf("read child timing: %v", err)
			return res
		}
		var tm struct {
			CreateSec float64 `json:"create_sec"`
			UploadSec float64 `json:"upload_sec"`
			CommitSec float64 `json:"commit_sec"`
			TotalSec  float64 `json:"total_sec"`
		}
		if err := json.Unmarshal(rawTiming, &tm); err != nil {
			res.Error = fmt.Sprintf("decode child timing: %v", err)
			return res
		}
		res.CreateSec = tm.CreateSec
		res.UploadSec = tm.UploadSec
		res.CommitSec = tm.CommitSec
		if mode == "staged_abb" {
			res.TotalSec = tm.CreateSec + tm.UploadSec + tm.CommitSec
			if res.UploadSec > 0 {
				res.UploadMBps = (float64(apkSize) / 1e6) / res.UploadSec
				res.UploadMiBps = (float64(apkSize) / (1024 * 1024)) / res.UploadSec
			}
		} else {
			res.TotalSec = tm.TotalSec
		}
		if res.TotalSec > 0 {
			res.EffectiveMBps = (float64(apkSize) / 1e6) / res.TotalSec
		}

		if path == "direct" {
			if res.Selected != "p2p" || res.CurAddr == "" || res.PeerRelay != "" || res.DERPOtherDelta != 0 {
				res.Error = fmt.Sprintf("direct underlay invariant failed: selected=%q cur_addr=%q peer_relay=%q derp_other=%d",
					res.Selected, res.CurAddr, res.PeerRelay, res.DERPOtherDelta)
			}
		}

		res.PostLastUpdate = readDeviceLastUpdateTime(probeCtx, adbBin, serial, pkgName)
		if res.PostLastUpdate == "" || res.PostLastUpdate == res.PreLastUpdate {
			res.Error = fmt.Sprintf("lastUpdateTime did not advance (pre=%q post=%q)", res.PreLastUpdate, res.PostLastUpdate)
		}
		if verifySHA {
			devSHA, sErr := readDeviceInstalledAPKSHA256(probeCtx, adbBin, serial, pkgName)
			if sErr != nil {
				res.Error = fmt.Sprintf("device sha256 check failed: %v", sErr)
			} else if devSHA != apkSHA {
				res.Error = fmt.Sprintf("device sha256 mismatch: got=%s want=%s", devSHA, apkSHA)
			}
			res.DeviceAPKSHA256 = devSHA
		}
		postThm := readDeviceThermal(probeCtx, adbBin, serial)
		res.PostTempC = postThm.TempC()
		res.PostBatteryPct = postThm.BatteryLevelPct
		res.PostThermalStatus = postThm.ThermalStatus
		return res
	}

	var results []hwRunResult
	runIdx := 0

	// Primary 7 interleaved rounds (odd rounds Local -> Direct, even rounds Direct -> Local).
	for round := 1; round <= rounds; round++ {
		order := []string{"local", "direct"}
		if round%2 == 0 {
			order = []string{"direct", "local"}
		}
		verifySHA := (round == 1 || round == rounds)
		for _, path := range order {
			runIdx++
			r := runSymmetric(runIdx, round, path, "staged_abb", verifySHA)
			results = append(results, r)
			t.Logf("Run %02d [R%d %-6s staged]: create=%.3fs upload=%.3fs (%.2f MB/s | %.2f MiB/s) commit=%.3fs total=%.3fs execWall=%.3fs eff=%.2f MB/s addr=%q samples=%d sw=%d unk=%d mix=%d disc=%dms derpOther=%d temp=%.1f->%.1fC thm=%d->%d err=%q",
				r.RunIndex, r.Round, r.Path, r.CreateSec, r.UploadSec, r.UploadMBps, r.UploadMiBps, r.CommitSec, r.TotalSec, r.ExecWallSec, r.EffectiveMBps,
				r.CurAddr, r.SampleCount, r.ObservedSwitches, r.UnknownIntervals, r.MixedIntervals, r.DirectDiscoveryMs, r.DERPOtherDelta, r.PreTempC, r.PostTempC, r.PreThermalStatus, r.PostThermalStatus, r.Error)
			time.Sleep(1200 * time.Millisecond)
		}
	}

	// Interleaved stock `adb install -r` cross-check rounds (symmetric child timing + outer execWall).
	for round := 1; round <= stockRounds; round++ {
		order := []string{"local", "direct"}
		if round%2 == 0 {
			order = []string{"direct", "local"}
		}
		for _, path := range order {
			runIdx++
			r := runSymmetric(runIdx, round, path, "stock_adb_install", false)
			results = append(results, r)
			t.Logf("Run %02d [S%d %-6s stock ]: total=%.3fs execWall=%.3fs eff=%.2f MB/s addr=%q samples=%d sw=%d unk=%d mix=%d disc=%dms derpOther=%d temp=%.1f->%.1fC thm=%d->%d err=%q",
				r.RunIndex, r.Round, r.Path, r.TotalSec, r.ExecWallSec, r.EffectiveMBps,
				r.CurAddr, r.SampleCount, r.ObservedSwitches, r.UnknownIntervals, r.MixedIntervals, r.DirectDiscoveryMs, r.DERPOtherDelta, r.PreTempC, r.PostTempC, r.PreThermalStatus, r.PostThermalStatus, r.Error)
			time.Sleep(1200 * time.Millisecond)
		}
	}

	// S1: Re-verify outer reservation generation and zero competing writers AFTER the entire dataset completed.
	if _, _, err := verifyOuterLeaseReservation(
		outerLeaseRoot, realHome, serial, outerOwner, outerRec.LeaseID,
		time.Now(), 0, activeDomains, candidateRoots,
	); err != nil {
		t.Fatalf("outer authoritative reservation check failed (post-run): %v", err)
	}
	writersAfter, err := findCompetingSlotWriters(os.Getpid(), os.Getppid())
	if err != nil {
		t.Fatalf("check competing slot writers (post-run): %v", err)
	}
	if len(writersAfter) > 0 {
		t.Fatalf("competing slot writer processes detected after run: %v", writersAfter)
	}

	// Summarize primary staged AND stock cross-check results, counting ALL failures (S4).
	var localUploadMBps, localUploadSec, localCommitSec, localTotalSec, localExecSec []float64
	var directUploadMBps, directUploadSec, directCommitSec, directTotalSec, directExecSec []float64
	localErrs, directErrs, localStockErrs, directStockErrs := 0, 0, 0, 0
	for _, r := range results {
		switch r.Mode {
		case "staged_abb":
			if r.Path == "local" {
				if r.Error != "" {
					localErrs++
				} else {
					localUploadMBps = append(localUploadMBps, r.UploadMBps)
					localUploadSec = append(localUploadSec, r.UploadSec)
					localCommitSec = append(localCommitSec, r.CommitSec)
					localTotalSec = append(localTotalSec, r.TotalSec)
					localExecSec = append(localExecSec, r.ExecWallSec)
				}
			} else {
				if r.Error != "" {
					directErrs++
				} else {
					directUploadMBps = append(directUploadMBps, r.UploadMBps)
					directUploadSec = append(directUploadSec, r.UploadSec)
					directCommitSec = append(directCommitSec, r.CommitSec)
					directTotalSec = append(directTotalSec, r.TotalSec)
					directExecSec = append(directExecSec, r.ExecWallSec)
				}
			}
		case "stock_adb_install":
			if r.Error != "" {
				if r.Path == "local" {
					localStockErrs++
				} else {
					directStockErrs++
				}
			}
		}
	}

	lMin, lMed, lMean, lMax, lSD := computeStats(localUploadMBps)
	dMin, dMed, dMean, dMax, dSD := computeStats(directUploadMBps)
	_, lUpMed, _, _, _ := computeStats(localUploadSec)
	_, lComMed, _, _, _ := computeStats(localCommitSec)
	_, lTotMed, _, _, _ := computeStats(localTotalSec)
	_, lExecMed, _, _, _ := computeStats(localExecSec)
	_, dUpMed, _, _, _ := computeStats(directUploadSec)
	_, dComMed, _, _, _ := computeStats(directCommitSec)
	_, dTotMed, _, _, _ := computeStats(directTotalSec)
	_, dExecMed, _, _, _ := computeStats(directExecSec)

	ratioPct := 0.0
	if lMed > 0 {
		ratioPct = (dMed / lMed) * 100.0
	}
	t.Logf("=== SUMMARY (%d interleaved staged rounds, %d stock rounds) ===", rounds, stockRounds)
	t.Logf("Local USB baseline:  upload median=%.2f MB/s (mean=%.2f sd=%.2f range=%.2f..%.2f) | upMed=%.3fs comMed=%.3fs totMed=%.3fs execMed=%.3fs | errors=%d (stock=%d)",
		lMed, lMean, lSD, lMin, lMax, lUpMed, lComMed, lTotMed, lExecMed, localErrs, localStockErrs)
	t.Logf("Hermetic Direct p2p: upload median=%.2f MB/s (mean=%.2f sd=%.2f range=%.2f..%.2f) | upMed=%.3fs comMed=%.3fs totMed=%.3fs execMed=%.3fs | ratio=%.1f%% of baseline | errors=%d (stock=%d)",
		dMed, dMean, dSD, dMin, dMax, dUpMed, dComMed, dTotMed, dExecMed, ratioPct, directErrs, directStockErrs)

	if outJSONPath != "" {
		payload := map[string]any{
			"apk_bytes":          apkSize,
			"apk_sha256":         apkSHA,
			"serial":             serial,
			"package":            pkgName,
			"outer_lease_owner":  outerRec.Owner,
			"outer_lease_id":     outerRec.LeaseID,
			"outer_lease_exp":    outerExp.UTC().Format(time.RFC3339),
			"rounds":             rounds,
			"stock_rounds":       stockRounds,
			"host_added_tcp":     addedTCP,
			"host_udp_sockets":   hostUDPSockets,
			"doctor_udp_check":   doctorUDPCheck,
			"local_upload_med":   lMed,
			"direct_upload_med":  dMed,
			"ratio_of_local_pct": ratioPct,
			"runs":               results,
		}
		raw, _ := json.MarshalIndent(payload, "", "  ")
		if err := os.WriteFile(outJSONPath, raw, 0o600); err != nil {
			t.Fatalf("write out json %s: %v", outJSONPath, err)
		}
		t.Logf("Wrote full raw benchmark JSON to %s", outJSONPath)
	}

	if localErrs > 0 || directErrs > 0 || localStockErrs > 0 || directStockErrs > 0 {
		t.Fatalf("benchmark encountered errors: staged(local=%d direct=%d) stock(local=%d direct=%d)",
			localErrs, directErrs, localStockErrs, directStockErrs)
	}
}

// TestHardwareAPKStagedChildHelper is invoked as the child process of
// `device-slot exec` during TestHardwareAPKBenchmarkTierB so both local and
// direct paths run symmetrically across a real OS process boundary.
func TestHardwareAPKStagedChildHelper(t *testing.T) {
	if os.Getenv("DEVICE_SLOT_RUN_HW_BENCH") != "1" {
		t.Skip("helper requires DEVICE_SLOT_RUN_HW_BENCH=1")
	}
	mode := os.Getenv("DEVICE_SLOT_HW_HELPER_MODE")
	if mode == "" {
		t.Skip("helper invoked only by TestHardwareAPKBenchmarkTierB")
	}
	requireScoped := os.Getenv("DEVICE_SLOT_HW_HELPER_REQUIRE_SCOPED")
	sockSpec := os.Getenv("ADB_SERVER_SOCKET")
	serial := os.Getenv("ANDROID_SERIAL")
	injectedLease := os.Getenv("ADB_SLOT_LEASE")
	if injectedLease == "" {
		injectedLease = os.Getenv("DEVICE_SLOT_LEASE")
	}
	apkPath := os.Getenv("DEVICE_SLOT_HW_HELPER_APK")
	outPath := os.Getenv("DEVICE_SLOT_HW_HELPER_OUT")
	if outPath == "" {
		t.Fatal("DEVICE_SLOT_HW_HELPER_OUT is required")
	}
	tuple, err := loadApprovedHWEnrollment(os.Getenv("DEVICE_SLOT_HW_ENROLLMENT_FILE"))
	if err != nil {
		t.Fatalf("child helper enrollment load failed: %v", err)
	}
	realHome := os.Getenv("DEVICE_SLOT_HW_REAL_HOME")
	origEnv := func(k string) string {
		switch k {
		case "ADB_SLOT_STATE_DIR":
			return os.Getenv("DEVICE_SLOT_HW_ORIG_ADB_STATE_DIR")
		case "DEVICE_SLOT_STATE_DIR":
			return os.Getenv("DEVICE_SLOT_HW_ORIG_DEV_STATE_DIR")
		}
		return ""
	}
	activeDomains, candidateRoots := resolveActiveLeaseDomains(realHome, origEnv)
	hardDeadline, err := validateChildHelperGate(childHelperGateInput{
		OptIn:          os.Getenv("DEVICE_SLOT_RUN_HW_BENCH"),
		Mode:           mode,
		RequireScoped:  requireScoped,
		SockSpec:       sockSpec,
		Serial:         serial,
		InjectedLease:  injectedLease,
		APKPath:        apkPath,
		Tuple:          tuple,
		OuterLeaseRoot: os.Getenv("DEVICE_SLOT_HW_OUTER_LEASE_ROOT"),
		OuterOwner:     os.Getenv("DEVICE_SLOT_HW_OUTER_OWNER"),
		OuterLeaseID:   os.Getenv("DEVICE_SLOT_HW_OUTER_LEASE_ID"),
		InnerLeaseRoot: os.Getenv("DEVICE_SLOT_HW_INNER_LEASE_ROOT"),
		Home:           realHome,
		ActiveDomains:  activeDomains,
		CandidateRoots: candidateRoots,
		Now:            time.Now(),
	})
	if err != nil {
		t.Fatalf("child helper boundary gate failed: %v", err)
	}
	if err := executeChildInstall(
		hardDeadline,
		mode,
		sockSpec,
		os.Getenv("DEVICE_SLOT_HW_HELPER_ADB"),
		serial,
		tuple.Package,
		apkPath,
		outPath,
		os.Environ(),
	); err != nil {
		t.Fatalf("child helper install failed: %v", err)
	}
}
