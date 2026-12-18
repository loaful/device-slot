package ios

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
)

const (
	maxPlistReadBytes           = 2 << 20
	maxXCTestRunReadBytes       = 4 << 20
	maxMobileProvisionReadBytes = 2 << 20
	codesignVerifyTimeout       = 15 * time.Second
)

// MobileProvisionInfo holds the non-secret team, application-identifier, and
// expiration metadata extracted from an embedded.mobileprovision CMS plist.
type MobileProvisionInfo struct {
	TeamIdentifiers       []string
	ApplicationIdentifier string
	ExpirationDate        time.Time
}

// MatchesBundleAndTeam verifies that the provisioning profile binds expectedTeamID
// and expectedRunnerBundleID (exact or wildcard prefix) and has not expired.
func (m MobileProvisionInfo) MatchesBundleAndTeam(expectedTeamID, expectedRunnerBundleID string, now time.Time) error {
	team := strings.TrimSpace(expectedTeamID)
	bundle := strings.TrimSpace(expectedRunnerBundleID)
	if team == "" || bundle == "" {
		return errors.New("apple_team_id and runner bundle id are required")
	}
	if m.ExpirationDate.IsZero() {
		return errors.New("provisioning profile missing ExpirationDate")
	}
	if now.IsZero() {
		now = time.Now()
	}
	if !now.Before(m.ExpirationDate) {
		return fmt.Errorf("provisioning profile expired at %s", m.ExpirationDate.UTC().Format(time.RFC3339))
	}
	teamMatch := false
	for _, t := range m.TeamIdentifiers {
		if t == team {
			teamMatch = true
			break
		}
	}
	if !teamMatch {
		return fmt.Errorf("provisioning profile TeamIdentifier %v does not include %q", m.TeamIdentifiers, team)
	}
	appID := strings.TrimSpace(m.ApplicationIdentifier)
	if appID == "" {
		return errors.New("provisioning profile missing Entitlements.application-identifier")
	}
	wantExact := team + "." + bundle
	if appID == wantExact {
		return nil
	}
	prefix := team + "."
	if strings.HasPrefix(appID, prefix) && strings.HasSuffix(appID, "*") {
		wildPrefix := strings.TrimSuffix(strings.TrimPrefix(appID, prefix), "*")
		if strings.HasPrefix(bundle, wildPrefix) {
			return nil
		}
	}
	return fmt.Errorf("provisioning profile application-identifier %q does not match %q", appID, wantExact)
}

// ReadPlistBundleID extracts CFBundleIdentifier from an XML or binary (bplist00)
// Apple Info.plist file without shelling out or requiring CGO.
func ReadPlistBundleID(infoPlistPath string) (string, error) {
	raw, err := readBoundedRegularFile(infoPlistPath, maxPlistReadBytes)
	if err != nil {
		return "", err
	}
	if len(raw) == 0 {
		return "", errors.New("empty Info.plist")
	}
	if bytes.HasPrefix(raw, []byte("bplist00")) {
		return readBplistRootString(raw, "CFBundleIdentifier")
	}
	root, err := parseXMLPlist(raw)
	if err != nil {
		return "", err
	}
	dict, ok := root.(map[string]any)
	if !ok {
		return "", errors.New("Info.plist root is not a dictionary")
	}
	v, ok := dict["CFBundleIdentifier"].(string)
	if !ok || strings.TrimSpace(v) == "" {
		return "", errors.New("Info.plist missing CFBundleIdentifier")
	}
	return strings.TrimSpace(v), nil
}

// ParseMobileProvision extracts TeamIdentifier, Entitlements.application-identifier,
// and ExpirationDate from the XML plist embedded inside an iOS
// embedded.mobileprovision file.
func ParseMobileProvision(path string) (MobileProvisionInfo, error) {
	raw, err := readBoundedRegularFile(path, maxMobileProvisionReadBytes)
	if err != nil {
		return MobileProvisionInfo{}, err
	}
	start := bytes.Index(raw, []byte("<plist"))
	if start < 0 {
		return MobileProvisionInfo{}, errors.New("embedded.mobileprovision missing <plist> payload")
	}
	endTag := []byte("</plist>")
	end := bytes.Index(raw[start:], endTag)
	if end < 0 {
		return MobileProvisionInfo{}, errors.New("embedded.mobileprovision missing </plist> terminator")
	}
	plistBytes := raw[start : start+end+len(endTag)]
	root, err := parseXMLPlist(plistBytes)
	if err != nil {
		return MobileProvisionInfo{}, fmt.Errorf("parse embedded.mobileprovision plist: %w", err)
	}
	dict, ok := root.(map[string]any)
	if !ok {
		return MobileProvisionInfo{}, errors.New("embedded.mobileprovision root is not a dictionary")
	}
	var out MobileProvisionInfo
	if teams, ok := dict["TeamIdentifier"].([]any); ok {
		for _, item := range teams {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out.TeamIdentifiers = append(out.TeamIdentifiers, strings.TrimSpace(s))
			}
		}
	}
	if ent, ok := dict["Entitlements"].(map[string]any); ok {
		if appID, ok := ent["application-identifier"].(string); ok {
			out.ApplicationIdentifier = strings.TrimSpace(appID)
		}
	}
	if exp, ok := dict["ExpirationDate"].(time.Time); ok {
		out.ExpirationDate = exp
	}
	return out, nil
}

// ValidateXCTestRun verifies that path is a non-empty XML .xctestrun plist
// compatible with WritePerLeaseXCTestRun (the exact launch patcher): valid XML
// plist root dict, references WebDriverAgentRunner-Runner.app and
// WebDriverAgentRunner.xctest, and supports patching the production WDA
// EnvironmentVariables overrides cleanly (S3-5).
func ValidateXCTestRun(path string) error {
	raw, err := readBoundedRegularFile(path, maxXCTestRunReadBytes)
	if err != nil {
		return err
	}
	if len(raw) == 0 {
		return errors.New("empty .xctestrun")
	}
	if bytes.HasPrefix(raw, []byte("bplist00")) {
		return errors.New("binary .xctestrun is unsupported by per-lease EnvironmentVariables patching")
	}
	root, err := parseXMLPlist(raw)
	if err != nil {
		return fmt.Errorf("invalid .xctestrun plist: %w", err)
	}
	if _, ok := root.(map[string]any); !ok {
		return errors.New(".xctestrun root is not a dictionary")
	}
	if !bytes.Contains(raw, []byte("WebDriverAgentRunner-Runner.app")) || !bytes.Contains(raw, []byte("WebDriverAgentRunner.xctest")) {
		return errors.New(".xctestrun missing WebDriverAgentRunner-Runner.app or WebDriverAgentRunner.xctest reference")
	}
	patched, err := patchXCTestRunEnv(string(raw), map[string]string{
		"USE_IP":                        "127.0.0.1",
		"USE_PORT":                      "8100",
		"MJPEG_SERVER_PORT":             "9100",
		"UPGRADE_TIMESTAMP":             "ds-wda-validate",
		"WDA_PRODUCT_BUNDLE_IDENTIFIER": DefaultWDARunnerBundleID,
	})
	if err != nil {
		return fmt.Errorf(".xctestrun incompatible with launch env patching: %w", err)
	}
	if _, err := parseXMLPlist([]byte(patched)); err != nil {
		return fmt.Errorf(".xctestrun invalid XML after env patch: %w", err)
	}
	return nil
}

// FindCodesign locates codesign on PATH or /usr/bin/codesign.
func FindCodesign(getenv func(string) string) (string, error) {
	if getenv != nil {
		if p := getenv("PATH"); p != "" {
			for _, dir := range filepath.SplitList(p) {
				if dir == "" {
					continue
				}
				cand := filepath.Join(dir, "codesign")
				if isExecutableFile(cand) {
					return cand, nil
				}
			}
		}
	}
	if isExecutableFile("/usr/bin/codesign") {
		return "/usr/bin/codesign", nil
	}
	if p, err := exec.LookPath("codesign"); err == nil && isExecutableFile(p) {
		return p, nil
	}
	return "", envelope.New(envelope.CodeCapabilityUnsupported, "codesign not found; cannot verify physical WDA code signature")
}

// VerifyPhysicalWDASignature verifies that a built iphoneos WebDriverAgent
// runner bundle is structurally complete, signed under expectedTeamID and
// RunnerBundleID(expectedWDABundleID, false), carries a matching non-expired
// embedded.mobileprovision, and passes `codesign --verify --deep --strict` +
// `codesign -dv` TeamIdentifier/Identifier inspection (S3-5).
func (r Runner) VerifyPhysicalWDASignature(ctx context.Context, getenv func(string) string, runnerAppDir, expectedTeamID, expectedWDABundleID string, now time.Time) error {
	if err := ValidatePhysicalWDABundle(runnerAppDir, expectedTeamID, expectedWDABundleID, now); err != nil {
		return envelope.New(envelope.CodeInternal, "physical WDA signing verification failed: %v", err)
	}
	csPath, err := FindCodesign(getenv)
	if err != nil {
		return err
	}
	vctx, cancel := context.WithTimeout(ctx, codesignVerifyTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	if err := runTracked(vctx, nil, csPath, []string{"--verify", "--deep", "--strict", runnerAppDir}, r.baseEnv(), nil, &stdout, &stderr); err != nil {
		detail := strings.TrimSpace(sanitize.Strip(stderr.String()))
		if detail == "" {
			detail = strings.TrimSpace(sanitize.Strip(stdout.String()))
		}
		if detail == "" {
			return envelope.New(envelope.CodeInternal, "codesign --verify failed for physical WDA runner: %v", err)
		}
		return envelope.New(envelope.CodeInternal, "codesign --verify failed for physical WDA runner: %s", detail)
	}

	stdout.Reset()
	stderr.Reset()
	if err := runTracked(vctx, nil, csPath, []string{"-dv", runnerAppDir}, r.baseEnv(), nil, &stdout, &stderr); err != nil {
		return envelope.New(envelope.CodeInternal, "codesign -dv failed for physical WDA runner: %v", err)
	}
	var gotTeam, gotIdent string
	for _, line := range strings.Split(stdout.String()+"\n"+stderr.String(), "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "TeamIdentifier="); ok {
			gotTeam = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(line, "Identifier="); ok {
			gotIdent = strings.TrimSpace(v)
		}
	}
	wantRunnerBundle := RunnerBundleID(expectedWDABundleID, false)
	if gotTeam != strings.TrimSpace(expectedTeamID) {
		return envelope.New(envelope.CodeInternal, "physical WDA codesign TeamIdentifier=%q does not match configured apple_team_id %q", gotTeam, expectedTeamID)
	}
	if gotIdent != wantRunnerBundle {
		return envelope.New(envelope.CodeInternal, "physical WDA codesign Identifier=%q does not match expected %q", gotIdent, wantRunnerBundle)
	}
	return nil
}

// ValidatePhysicalWDABundle runs the pure-Go completeness and signing-artifact
// check on a Debug-iphoneos WebDriverAgentRunner-Runner.app bundle (no external
// binaries or WDA contact):
//   - Info.plist CFBundleIdentifier == RunnerBundleID(expectedWDABundleID, false)
//   - non-empty WebDriverAgentRunner-Runner executable
//   - PlugIns/WebDriverAgentRunner.xctest test bundle present and non-empty
//   - _CodeSignature/CodeResources non-empty regular file
//   - embedded.mobileprovision matching expectedTeamID, expected runner bundle,
//     and non-expired relative to now.
func ValidatePhysicalWDABundle(runnerAppDir, expectedTeamID, expectedWDABundleID string, now time.Time) error {
	if strings.TrimSpace(expectedTeamID) == "" || strings.TrimSpace(expectedWDABundleID) == "" {
		return errors.New("apple_team_id and wda_bundle_id are required for physical WDA verification")
	}
	if err := validateRunnerAppStructure(runnerAppDir); err != nil {
		return err
	}
	wantBundle := RunnerBundleID(expectedWDABundleID, false)
	gotBundle, err := ReadPlistBundleID(filepath.Join(runnerAppDir, "Info.plist"))
	if err != nil {
		return fmt.Errorf("read Info.plist: %w", err)
	}
	if gotBundle != wantBundle {
		return fmt.Errorf("runner Info.plist CFBundleIdentifier=%q, want %q", gotBundle, wantBundle)
	}
	if !isNonEmptyRegularFile(filepath.Join(runnerAppDir, "_CodeSignature", "CodeResources")) {
		return errors.New("missing _CodeSignature/CodeResources (runner app is unsigned)")
	}
	mp, err := ParseMobileProvision(filepath.Join(runnerAppDir, "embedded.mobileprovision"))
	if err != nil {
		return fmt.Errorf("embedded.mobileprovision: %w", err)
	}
	if err := mp.MatchesBundleAndTeam(expectedTeamID, wantBundle, now); err != nil {
		return err
	}
	return nil
}

// validateRunnerAppStructure checks the minimum bundle contents required for
// both simulator and physical WebDriverAgentRunner-Runner.app builds so empty
// directories or 0-byte stub files cannot pass as built.
func validateRunnerAppStructure(appDir string) error {
	fi, err := os.Stat(appDir)
	if err != nil || !fi.IsDir() {
		return errors.New("WebDriverAgentRunner-Runner.app directory missing")
	}
	if !isNonEmptyRegularFile(filepath.Join(appDir, "Info.plist")) {
		return errors.New("WebDriverAgentRunner-Runner.app/Info.plist missing or empty")
	}
	if !isNonEmptyRegularFile(filepath.Join(appDir, "WebDriverAgentRunner-Runner")) {
		return errors.New("WebDriverAgentRunner-Runner binary missing or empty")
	}
	xctestDir := filepath.Join(appDir, "PlugIns", "WebDriverAgentRunner.xctest")
	xfi, err := os.Stat(xctestDir)
	if err != nil || !xfi.IsDir() {
		return errors.New("PlugIns/WebDriverAgentRunner.xctest missing")
	}
	if !isNonEmptyRegularFile(filepath.Join(xctestDir, "Info.plist")) && !isNonEmptyRegularFile(filepath.Join(xctestDir, "WebDriverAgentRunner")) {
		return errors.New("PlugIns/WebDriverAgentRunner.xctest is empty")
	}
	return nil
}

func isNonEmptyRegularFile(p string) bool {
	fi, err := os.Lstat(p)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() || fi.Size() <= 0 {
		return false
	}
	return true
}

func readBoundedRegularFile(p string, maxBytes int64) ([]byte, error) {
	fi, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", filepath.Base(p))
	}
	if fi.Size() > maxBytes {
		return nil, fmt.Errorf("%s exceeds %d-byte limit", filepath.Base(p), maxBytes)
	}
	return os.ReadFile(p)
}

// --- Minimal pure-Go XML plist parser ---

func parseXMLPlist(raw []byte) (any, error) {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if se.Name.Local == "plist" {
			return decodeXMLPlistNext(dec)
		}
	}
}

func decodeXMLPlistNext(dec *xml.Decoder) (any, error) {
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			return decodeXMLPlistElem(dec, t)
		case xml.EndElement:
			return nil, io.EOF
		}
	}
}

func decodeXMLPlistElem(dec *xml.Decoder, start xml.StartElement) (any, error) {
	switch start.Name.Local {
	case "dict":
		m := map[string]any{}
		for {
			tok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			switch t := tok.(type) {
			case xml.EndElement:
				return m, nil
			case xml.StartElement:
				if t.Name.Local != "key" {
					return nil, fmt.Errorf("expected <key> inside <dict>, got <%s>", t.Name.Local)
				}
				var k string
				if err := dec.DecodeElement(&k, &t); err != nil {
					return nil, err
				}
				val, err := decodeXMLPlistNext(dec)
				if err != nil {
					return nil, err
				}
				m[k] = val
			}
		}
	case "array":
		var out []any
		for {
			tok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			switch t := tok.(type) {
			case xml.EndElement:
				return out, nil
			case xml.StartElement:
				v, err := decodeXMLPlistElem(dec, t)
				if err != nil {
					return nil, err
				}
				out = append(out, v)
			}
		}
	case "string":
		var s string
		if err := dec.DecodeElement(&s, &start); err != nil {
			return nil, err
		}
		return s, nil
	case "date":
		var s string
		if err := dec.DecodeElement(&s, &start); err != nil {
			return nil, err
		}
		s = strings.TrimSpace(s)
		ts, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return nil, fmt.Errorf("invalid plist date %q: %w", s, err)
		}
		return ts, nil
	case "true":
		if err := dec.Skip(); err != nil {
			return nil, err
		}
		return true, nil
	case "false":
		if err := dec.Skip(); err != nil {
			return nil, err
		}
		return false, nil
	default:
		if err := dec.Skip(); err != nil {
			return nil, err
		}
		return nil, nil
	}
}

// --- Minimal pure-Go Apple bplist00 root-dict string reader ---

func readBplistRootString(raw []byte, targetKey string) (string, error) {
	if len(raw) < 40 || !bytes.HasPrefix(raw, []byte("bplist00")) {
		return "", errors.New("not a bplist00 file")
	}
	trailer := raw[len(raw)-32:]
	offsetIntSize := int(trailer[6])
	objectRefSize := int(trailer[7])
	numObjects := binary.BigEndian.Uint64(trailer[8:16])
	topObject := binary.BigEndian.Uint64(trailer[16:24])
	offsetTableOffset := binary.BigEndian.Uint64(trailer[24:32])

	if !validBplistIntSize(offsetIntSize) || !validBplistIntSize(objectRefSize) {
		return "", errors.New("invalid bplist00 integer size")
	}
	if numObjects == 0 || numObjects > 100000 || topObject >= numObjects {
		return "", errors.New("invalid bplist00 object table bounds")
	}
	tableEnd := offsetTableOffset + numObjects*uint64(offsetIntSize)
	if offsetTableOffset < 8 || tableEnd < offsetTableOffset || tableEnd > uint64(len(raw)-32) {
		return "", errors.New("bplist00 offset table out of range")
	}

	readBE := func(pos, sz uint64) (uint64, error) {
		if pos+sz > uint64(len(raw)) || pos+sz < pos {
			return 0, errors.New("bplist00 read out of bounds")
		}
		var v uint64
		for i := uint64(0); i < sz; i++ {
			v = (v << 8) | uint64(raw[pos+i])
		}
		return v, nil
	}
	objOffset := func(idx uint64) (uint64, error) {
		if idx >= numObjects {
			return 0, errors.New("bplist00 object index out of range")
		}
		off, err := readBE(offsetTableOffset+idx*uint64(offsetIntSize), uint64(offsetIntSize))
		if err != nil || off < 8 || off >= offsetTableOffset {
			return 0, errors.New("bplist00 object offset out of range")
		}
		return off, nil
	}
	readCount := func(pos uint64, low byte) (uint64, uint64, error) {
		if low != 0x0f {
			return uint64(low), pos, nil
		}
		if pos >= offsetTableOffset {
			return 0, 0, errors.New("bplist00 truncated length marker")
		}
		im := raw[pos]
		if im&0xf0 != 0x10 {
			return 0, 0, errors.New("bplist00 invalid extended length marker")
		}
		exp := im & 0x0f
		if exp > 3 {
			return 0, 0, errors.New("bplist00 unsupported extended length size")
		}
		sz := uint64(1) << exp
		n, err := readBE(pos+1, sz)
		if err != nil {
			return 0, 0, err
		}
		return n, pos + 1 + sz, nil
	}
	readStringObj := func(idx uint64) (string, error) {
		off, err := objOffset(idx)
		if err != nil {
			return "", err
		}
		marker := raw[off]
		hi, lo := marker&0xf0, marker&0x0f
		cnt, bodyPos, err := readCount(off+1, lo)
		if err != nil {
			return "", err
		}
		switch hi {
		case 0x50: // ASCII string
			if bodyPos+cnt > offsetTableOffset || bodyPos+cnt < bodyPos {
				return "", errors.New("bplist00 ASCII string out of bounds")
			}
			return string(raw[bodyPos : bodyPos+cnt]), nil
		case 0x60: // UTF-16BE string
			byteLen := cnt * 2
			if cnt > uint64(len(raw))/2 || bodyPos+byteLen > offsetTableOffset {
				return "", errors.New("bplist00 UTF-16 string out of bounds")
			}
			u16 := make([]uint16, cnt)
			for i := uint64(0); i < cnt; i++ {
				u16[i] = binary.BigEndian.Uint16(raw[bodyPos+i*2 : bodyPos+i*2+2])
			}
			return string(utf16.Decode(u16)), nil
		default:
			return "", errors.New("bplist00 object is not a string")
		}
	}

	rootOff, err := objOffset(topObject)
	if err != nil {
		return "", err
	}
	rootMarker := raw[rootOff]
	if rootMarker&0xf0 != 0xd0 {
		return "", errors.New("bplist00 root is not a dictionary")
	}
	cnt, refsPos, err := readCount(rootOff+1, rootMarker&0x0f)
	if err != nil {
		return "", err
	}
	if cnt > numObjects {
		return "", errors.New("bplist00 dict size exceeds object count")
	}
	refSz := uint64(objectRefSize)
	valsPos := refsPos + cnt*refSz
	if valsPos+cnt*refSz > offsetTableOffset {
		return "", errors.New("bplist00 dict refs out of bounds")
	}
	for i := uint64(0); i < cnt; i++ {
		kRef, err := readBE(refsPos+i*refSz, refSz)
		if err != nil {
			return "", err
		}
		k, err := readStringObj(kRef)
		if err != nil {
			continue
		}
		if k == targetKey {
			vRef, err := readBE(valsPos+i*refSz, refSz)
			if err != nil {
				return "", err
			}
			val, err := readStringObj(vRef)
			if err != nil {
				return "", fmt.Errorf("bplist00 %s is not a string: %w", targetKey, err)
			}
			return strings.TrimSpace(val), nil
		}
	}
	return "", fmt.Errorf("bplist00 missing %s", targetKey)
}

func validBplistIntSize(sz int) bool {
	return sz == 1 || sz == 2 || sz == 4 || sz == 8
}
