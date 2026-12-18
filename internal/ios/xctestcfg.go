package ios

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/loaful/device-slot/internal/envelope"
)

// BuildXCTestConfigurationPlist encodes a minimal Apple NSKeyedArchiver binary
// plist (`bplist00`) for XCTestConfiguration pointing at testBundlePath
// (e.g. `<RunnerApp>/PlugIns/WebDriverAgentRunner.xctest`).
//
// Verified live against iOS 27.0 / Xcode 27.0 CoreSimulator XCTRunner:
// launching WebDriverAgentRunner-Runner.app via `simctl --set <dir> launch`
// with SIMCTL_CHILD_XCTestConfigurationFilePath pointing at this file starts
// `-[UITestingUITests testRunner]` inside any custom CoreSimulator device set
// without touching ~/Library/Developer/CoreSimulator/Devices.
func BuildXCTestConfigurationPlist(testBundlePath, productModuleName string) ([]byte, error) {
	if testBundlePath == "" || !filepath.IsAbs(testBundlePath) {
		return nil, envelope.New(envelope.CodeInvalidInput, "XCTestConfiguration requires absolute test bundle path")
	}
	if productModuleName == "" {
		productModuleName = "WebDriverAgentRunner"
	}
	var sessionUUID [16]byte
	if _, err := rand.Read(sessionUUID[:]); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "generate XCTestConfiguration UUID: %v", err)
	}
	// RFC 4122 v4 UUID bits.
	sessionUUID[6] = (sessionUUID[6] & 0x0f) | 0x40
	sessionUUID[8] = (sessionUUID[8] & 0x3f) | 0x80

	w := &bplistWriter{}
	// Match Apple NSKeyedArchiver object graph layout (UIDs 0..11).
	objects := []any{
		"$null", // 0
		bpDict{ // 1: root XCTestConfiguration
			{"$class", bpUID(10)},
			{"aggregateStatisticsBeforeCrash", bpUID(9)},
			{"automationFrameworkPath", bpUID(0)},
			{"baselineFileRelativePath", bpUID(0)},
			{"baselineFileURL", bpUID(0)},
			{"disablePerformanceMetrics", true},
			{"initializeForUITesting", true},
			{"pathToXcodeReportingSocket", bpUID(0)},
			{"productModuleName", bpUID(7)},
			{"reportActivities", false},
			{"reportResultsToIDE", false},
			{"sessionIdentifier", bpUID(5)},
			{"systemAttachmentLifetime", int64(2)},
			{"targetApplicationBundleID", bpUID(0)},
			{"targetApplicationPath", bpUID(0)},
			{"testBundleRelativePath", bpUID(8)},
			{"testBundleURL", bpUID(2)},
			{"testsMustRunOnMainThread", true},
			{"testsToRun", bpUID(0)},
			{"testsToSkip", bpUID(0)},
			{"treatMissingBaselinesAsFailures", false},
			{"userAttachmentLifetime", int64(1)},
		},
		bpDict{ // 2: NSURL
			{"$class", bpUID(4)},
			{"NS.base", bpUID(0)},
			{"NS.relative", bpUID(3)},
		},
		"file://" + testBundlePath, // 3
		bpDict{ // 4: NSURL class
			{"$classes", []any{"NSURL", "NSObject"}},
			{"$classname", "NSURL"},
		},
		bpDict{ // 5: NSUUID
			{"$class", bpUID(6)},
			{"NS.uuidbytes", sessionUUID[:]},
		},
		bpDict{ // 6: NSUUID class
			{"$classes", []any{"NSUUID", "NSObject"}},
			{"$classname", "NSUUID"},
		},
		productModuleName,                     // 7
		"PlugIns/WebDriverAgentRunner.xctest", // 8
		bpDict{ // 9: empty NSDictionary
			{"$class", bpUID(11)},
			{"NS.keys", []any{}},
			{"NS.objects", []any{}},
		},
		bpDict{ // 10: XCTestConfiguration class
			{"$classes", []any{"XCTestConfiguration", "NSObject"}},
			{"$classname", "XCTestConfiguration"},
		},
		bpDict{ // 11: NSDictionary class
			{"$classes", []any{"NSDictionary", "NSObject"}},
			{"$classname", "NSDictionary"},
		},
	}

	root := bpDict{
		{"$archiver", "NSKeyedArchiver"},
		{"$objects", objects},
		{"$top", bpDict{{"root", bpUID(1)}}},
		{"$version", int64(100000)},
	}
	return w.encode(root)
}

type bpUID uint32

type bpKV struct {
	Key string
	Val any
}

type bpDict []bpKV

type bplistWriter struct {
	objs []any
}

func (w *bplistWriter) intern(v any) int {
	idx := len(w.objs)
	w.objs = append(w.objs, v)
	switch x := v.(type) {
	case []any:
		refs := make([]int, len(x))
		for i, elem := range x {
			refs[i] = w.intern(elem)
		}
		w.objs[idx] = bpEncodedArray(refs)
	case bpDict:
		krefs := make([]int, len(x))
		vrefs := make([]int, len(x))
		for i, kv := range x {
			krefs[i] = w.intern(kv.Key)
			vrefs[i] = w.intern(kv.Val)
		}
		w.objs[idx] = bpEncodedDict{keys: krefs, vals: vrefs}
	}
	return idx
}

type bpEncodedArray []int
type bpEncodedDict struct {
	keys []int
	vals []int
}

func (w *bplistWriter) encode(root any) ([]byte, error) {
	w.objs = nil
	topIdx := w.intern(root)
	numObjs := len(w.objs)
	refSize := 1
	if numObjs > 255 {
		refSize = 2
	}

	var buf bytes.Buffer
	buf.WriteString("bplist00")
	offsets := make([]uint64, numObjs)
	for i, obj := range w.objs {
		offsets[i] = uint64(buf.Len())
		if err := writeBPObj(&buf, obj, refSize); err != nil {
			return nil, err
		}
	}

	offsetTableOffset := uint64(buf.Len())
	offsetIntSize := 1
	switch {
	case offsetTableOffset > 0xffffffff:
		offsetIntSize = 8
	case offsetTableOffset > 0xffff:
		offsetIntSize = 4
	case offsetTableOffset > 0xff:
		offsetIntSize = 2
	}
	for _, off := range offsets {
		writeBigUint(&buf, off, offsetIntSize)
	}

	// 32-byte trailer: 6 zero pad bytes, offsetIntSize(1), objectRefSize(1),
	// numObjects(8), topObject(8), offsetTableOffset(8).
	var trailer [32]byte
	trailer[6] = byte(offsetIntSize)
	trailer[7] = byte(refSize)
	binary.BigEndian.PutUint64(trailer[8:16], uint64(numObjs))
	binary.BigEndian.PutUint64(trailer[16:24], uint64(topIdx))
	binary.BigEndian.PutUint64(trailer[24:32], offsetTableOffset)
	buf.Write(trailer[:])
	return buf.Bytes(), nil
}

func writeBPObj(buf *bytes.Buffer, obj any, refSize int) error {
	switch v := obj.(type) {
	case bool:
		if v {
			buf.WriteByte(0x09)
		} else {
			buf.WriteByte(0x08)
		}
	case int64:
		switch {
		case v >= 0 && v <= 0xff:
			buf.WriteByte(0x10)
			buf.WriteByte(byte(v))
		case v >= 0 && v <= 0xffff:
			buf.WriteByte(0x11)
			writeBigUint(buf, uint64(v), 2)
		case v >= 0 && v <= 0xffffffff:
			buf.WriteByte(0x12)
			writeBigUint(buf, uint64(v), 4)
		default:
			buf.WriteByte(0x13)
			writeBigUint(buf, uint64(v), 8)
		}
	case bpUID:
		if v <= 0xff {
			buf.WriteByte(0x80)
			buf.WriteByte(byte(v))
		} else {
			buf.WriteByte(0x81)
			writeBigUint(buf, uint64(v), 2)
		}
	case []byte:
		writeBPCountHeader(buf, 0x40, len(v))
		buf.Write(v)
	case string:
		isASCII := true
		for i := 0; i < len(v); i++ {
			if v[i] >= 0x80 {
				isASCII = false
				break
			}
		}
		if isASCII {
			writeBPCountHeader(buf, 0x50, len(v))
			buf.WriteString(v)
		} else {
			// UTF-16BE string (type 0x60).
			runes := []rune(v)
			var u16 []uint16
			for _, r := range runes {
				if r <= 0xffff {
					u16 = append(u16, uint16(r))
				} else {
					r -= 0x10000
					u16 = append(u16, uint16(0xd800+(r>>10)), uint16(0xdc00+(r&0x3ff)))
				}
			}
			writeBPCountHeader(buf, 0x60, len(u16))
			for _, c := range u16 {
				writeBigUint(buf, uint64(c), 2)
			}
		}
	case bpEncodedArray:
		writeBPCountHeader(buf, 0xa0, len(v))
		for _, ref := range v {
			writeBigUint(buf, uint64(ref), refSize)
		}
	case bpEncodedDict:
		writeBPCountHeader(buf, 0xd0, len(v.keys))
		for _, k := range v.keys {
			writeBigUint(buf, uint64(k), refSize)
		}
		for _, val := range v.vals {
			writeBigUint(buf, uint64(val), refSize)
		}
	default:
		return fmt.Errorf("unsupported bplist object type %T", obj)
	}
	return nil
}

func writeBPCountHeader(buf *bytes.Buffer, hiNibble byte, count int) {
	if count < 15 {
		buf.WriteByte(hiNibble | byte(count))
		return
	}
	buf.WriteByte(hiNibble | 0x0f)
	switch {
	case count <= 0xff:
		buf.WriteByte(0x10)
		buf.WriteByte(byte(count))
	case count <= 0xffff:
		buf.WriteByte(0x11)
		writeBigUint(buf, uint64(count), 2)
	default:
		buf.WriteByte(0x12)
		writeBigUint(buf, uint64(count), 4)
	}
}

func writeBigUint(buf *bytes.Buffer, v uint64, nbytes int) {
	var tmp [8]byte
	binary.BigEndian.PutUint64(tmp[:], v)
	buf.Write(tmp[8-nbytes:])
}

// WritePerLeaseXCTestRun reads an Xcode-generated XML .xctestrun file,
// expands __TESTROOT__ to the original .xctestrun's parent directory so the
// copy can live inside the per-lease staging directory, injects the given WDA
// EnvironmentVariables (USE_PORT, MJPEG_SERVER_PORT, UPGRADE_TIMESTAMP,
// USE_IP, WDA_PRODUCT_BUNDLE_IDENTIFIER), and writes the resulting file with
// mode 0600 to dstPath.
func WritePerLeaseXCTestRun(srcPath, dstPath string, envOverrides map[string]string) error {
	raw, err := os.ReadFile(srcPath)
	if err != nil {
		return envelope.New(envelope.CodeInternal, "read xctestrun %s: %v", filepath.Base(srcPath), err)
	}
	testRoot := filepath.Dir(filepath.Clean(srcPath))
	text := strings.ReplaceAll(string(raw), "__TESTROOT__", testRoot)

	// Inject or replace each key inside the EnvironmentVariables <dict>.
	updated, err := patchXCTestRunEnv(text, envOverrides)
	if err != nil {
		return err
	}
	if err := os.WriteFile(dstPath, []byte(updated), 0o600); err != nil {
		return envelope.New(envelope.CodeInternal, "write per-lease xctestrun: %v", err)
	}
	return nil
}

func patchXCTestRunEnv(xmlText string, envOverrides map[string]string) (string, error) {
	if len(envOverrides) == 0 {
		return xmlText, nil
	}
	anchor := "<key>EnvironmentVariables</key>"
	idx := strings.Index(xmlText, anchor)
	if idx < 0 {
		return "", envelope.New(envelope.CodeInternal, "xctestrun missing EnvironmentVariables section")
	}
	dictStartRel := strings.Index(xmlText[idx:], "<dict>")
	if dictStartRel < 0 {
		return "", envelope.New(envelope.CodeInternal, "xctestrun EnvironmentVariables missing <dict>")
	}
	dictStart := idx + dictStartRel + len("<dict>")
	dictEndRel := strings.Index(xmlText[dictStart:], "</dict>")
	if dictEndRel < 0 {
		return "", envelope.New(envelope.CodeInternal, "xctestrun EnvironmentVariables missing </dict>")
	}
	dictEnd := dictStart + dictEndRel
	inner := xmlText[dictStart:dictEnd]

	// Replace existing keys or append missing ones deterministically.
	keys := make([]string, 0, len(envOverrides))
	for k := range envOverrides {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		val := envOverrides[k]
		var escK, escV bytes.Buffer
		_ = xml.EscapeText(&escK, []byte(k))
		_ = xml.EscapeText(&escV, []byte(val))
		keyTag := "<key>" + escK.String() + "</key>"
		if pos := strings.Index(inner, keyTag); pos >= 0 {
			afterKey := pos + len(keyTag)
			sOpen := strings.Index(inner[afterKey:], "<string>")
			sClose := -1
			if sOpen >= 0 {
				sClose = strings.Index(inner[afterKey+sOpen:], "</string>")
			}
			if sOpen >= 0 && sClose >= 0 {
				vStart := afterKey + sOpen + len("<string>")
				vEnd := afterKey + sOpen + sClose
				inner = inner[:vStart] + escV.String() + inner[vEnd:]
				continue
			}
		}
		inner += "\n\t\t\t" + keyTag + "\n\t\t\t<string>" + escV.String() + "</string>"
	}
	return xmlText[:dictStart] + inner + xmlText[dictEnd:], nil
}
