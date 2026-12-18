package screen

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
)

type wireVectorFile struct {
	Protocol  string `json:"protocol"`
	Constants struct {
		VideoHeaderBytes     int            `json:"video_header_bytes"`
		MaxWireRecordBytes   int            `json:"max_wire_record_bytes"`
		MaxControlRecordBody int            `json:"max_control_record_body"`
		Flags                map[string]int `json:"flags"`
		RecordTypes          map[string]int `json:"record_types"`
	} `json:"constants"`
	ValidRecords   []validWireVector   `json:"valid_records"`
	InvalidRecords []invalidWireVector `json:"invalid_records"`
}

type validWireVector struct {
	Name       string          `json:"name"`
	RecordType uint8           `json:"record_type"`
	Kind       string          `json:"kind"`
	WireHex    string          `json:"wire_hex"`
	Payload    json.RawMessage `json:"payload,omitempty"`
	Video      *videoVector    `json:"video,omitempty"`
}

type videoVector struct {
	Epoch        uint32 `json:"epoch"`
	Seq          string `json:"seq"`
	PTSUS        string `json:"pts_us"`
	Flags        uint8  `json:"flags"`
	CaptureAgeMs uint32 `json:"capture_age_ms"`
	AnnexBHex    string `json:"annexb_hex"`
}

type invalidWireVector struct {
	Name    string `json:"name"`
	Stage   string `json:"stage"`
	Kind    string `json:"kind,omitempty"`
	WireHex string `json:"wire_hex"`
	Reason  string `json:"reason"`
}

func loadWireVectors(t *testing.T) wireVectorFile {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "wire_vectors.json"))
	if err != nil {
		t.Fatalf("read wire_vectors.json: %v", err)
	}
	var vf wireVectorFile
	if err := json.Unmarshal(raw, &vf); err != nil {
		t.Fatalf("unmarshal wire_vectors.json: %v", err)
	}
	return vf
}

func TestWireConformanceConstants(t *testing.T) {
	vf := loadWireVectors(t)
	if vf.Protocol != WireProtocol {
		t.Fatalf("protocol mismatch: vector=%q go=%q", vf.Protocol, WireProtocol)
	}
	if vf.Constants.VideoHeaderBytes != videoHeaderSize {
		t.Fatalf("video_header_bytes=%d want %d", vf.Constants.VideoHeaderBytes, videoHeaderSize)
	}
	if vf.Constants.MaxWireRecordBytes != maxWireRecordBytes {
		t.Fatalf("max_wire_record_bytes=%d want %d", vf.Constants.MaxWireRecordBytes, maxWireRecordBytes)
	}
	if vf.Constants.MaxControlRecordBody != maxControlRecordBody {
		t.Fatalf("max_control_record_body=%d want %d", vf.Constants.MaxControlRecordBody, maxControlRecordBody)
	}
	if vf.Constants.Flags["config"] != int(FlagVideoConfig) ||
		vf.Constants.Flags["keyframe"] != int(FlagVideoKeyFrame) ||
		vf.Constants.Flags["snapshot"] != int(FlagVideoSnapshot) {
		t.Fatalf("video flags mismatch: %+v", vf.Constants.Flags)
	}
	wantTypes := map[string]RecordType{
		"hello":   RecordHello,
		"video":   RecordVideo,
		"input":   RecordInput,
		"ack":     RecordAck,
		"control": RecordControl,
		"end":     RecordEnd,
		"status":  RecordStatus,
	}
	for name, want := range wantTypes {
		if got := vf.Constants.RecordTypes[name]; got != int(want) {
			t.Fatalf("record type %s=%d want %d", name, got, want)
		}
	}
}

func TestWireConformanceValidVectors(t *testing.T) {
	vf := loadWireVectors(t)
	if len(vf.ValidRecords) == 0 {
		t.Fatal("wire_vectors.json has no valid_records")
	}

	for _, tc := range vf.ValidRecords {
		t.Run(tc.Name, func(t *testing.T) {
			wantWire, err := hex.DecodeString(tc.WireHex)
			if err != nil {
				t.Fatalf("decode wire_hex: %v", err)
			}

			raw, err := ReadRawRecord(bytes.NewReader(wantWire))
			if err != nil {
				t.Fatalf("ReadRawRecord failed: %v", err)
			}
			if uint8(raw.Type) != tc.RecordType {
				t.Fatalf("record type = 0x%02x want 0x%02x", raw.Type, tc.RecordType)
			}

			var reencoded bytes.Buffer
			switch tc.Kind {
			case "hello":
				var want HelloMessage
				got, err := DecodeHelloRecord(raw.Body)
				if err != nil {
					t.Fatalf("DecodeHelloRecord: %v", err)
				}
				if err := DecodeJSONRecord(tc.Payload, &want); err != nil {
					t.Fatalf("decode vector payload: %v", err)
				}
				gotJSON, _ := json.Marshal(got)
				wantJSON, _ := json.Marshal(want)
				if !bytes.Equal(gotJSON, wantJSON) {
					t.Fatalf("hello mismatch:\n got: %s\nwant: %s", gotJSON, wantJSON)
				}
				if err := WriteJSONRecord(&reencoded, RecordHello, got); err != nil {
					t.Fatalf("WriteJSONRecord(hello): %v", err)
				}

			case "video":
				if tc.Video == nil {
					t.Fatal("missing video field in vector")
				}
				got, err := DecodeVideoRecord(raw.Body)
				if err != nil {
					t.Fatalf("DecodeVideoRecord: %v", err)
				}
				wantSeq, err := strconv.ParseUint(tc.Video.Seq, 10, 64)
				if err != nil {
					t.Fatalf("parse seq: %v", err)
				}
				wantPTS, err := strconv.ParseUint(tc.Video.PTSUS, 10, 64)
				if err != nil {
					t.Fatalf("parse pts_us: %v", err)
				}
				wantAnnexB, err := hex.DecodeString(tc.Video.AnnexBHex)
				if err != nil {
					t.Fatalf("decode annexb_hex: %v", err)
				}
				if got.Epoch != tc.Video.Epoch ||
					got.Seq != wantSeq ||
					got.PTS != wantPTS ||
					got.Flags != tc.Video.Flags ||
					got.CaptureAgeMs != tc.Video.CaptureAgeMs ||
					!bytes.Equal(got.AnnexB, wantAnnexB) {
					t.Fatalf("video mismatch:\n got: %+v (annexb=%x)\nwant: epoch=%d seq=%d pts=%d flags=0x%02x age=%d annexb=%x",
						got, got.AnnexB, tc.Video.Epoch, wantSeq, wantPTS, tc.Video.Flags, tc.Video.CaptureAgeMs, wantAnnexB)
				}
				if err := WriteVideoRecord(&reencoded, got); err != nil {
					t.Fatalf("WriteVideoRecord: %v", err)
				}

			case "input":
				var got, want InputMessage
				if err := DecodeJSONRecord(raw.Body, &got); err != nil {
					t.Fatalf("DecodeJSONRecord(input): %v", err)
				}
				if err := DecodeJSONRecord(tc.Payload, &want); err != nil {
					t.Fatalf("decode vector payload: %v", err)
				}
				gotJSON, _ := json.Marshal(got)
				wantJSON, _ := json.Marshal(want)
				if !bytes.Equal(gotJSON, wantJSON) {
					t.Fatalf("input mismatch:\n got: %s\nwant: %s", gotJSON, wantJSON)
				}
				if err := WriteJSONRecord(&reencoded, RecordInput, got); err != nil {
					t.Fatalf("WriteJSONRecord(input): %v", err)
				}

			case "ack":
				var got, want AckMessage
				if err := DecodeJSONRecord(raw.Body, &got); err != nil {
					t.Fatalf("DecodeJSONRecord(ack): %v", err)
				}
				if err := DecodeJSONRecord(tc.Payload, &want); err != nil {
					t.Fatalf("decode vector payload: %v", err)
				}
				if got != want {
					t.Fatalf("ack mismatch:\n got: %+v\nwant: %+v", got, want)
				}
				if err := WriteJSONRecord(&reencoded, RecordAck, got); err != nil {
					t.Fatalf("WriteJSONRecord(ack): %v", err)
				}

			case "control":
				var got, want ControlMessage
				if err := DecodeJSONRecord(raw.Body, &got); err != nil {
					t.Fatalf("DecodeJSONRecord(control): %v", err)
				}
				if err := DecodeJSONRecord(tc.Payload, &want); err != nil {
					t.Fatalf("decode vector payload: %v", err)
				}
				if got != want {
					t.Fatalf("control mismatch:\n got: %+v\nwant: %+v", got, want)
				}
				if err := WriteJSONRecord(&reencoded, RecordControl, got); err != nil {
					t.Fatalf("WriteJSONRecord(control): %v", err)
				}

			case "end":
				var got, want EndMessage
				if err := DecodeJSONRecord(raw.Body, &got); err != nil {
					t.Fatalf("DecodeJSONRecord(end): %v", err)
				}
				if err := DecodeJSONRecord(tc.Payload, &want); err != nil {
					t.Fatalf("decode vector payload: %v", err)
				}
				if got != want {
					t.Fatalf("end mismatch:\n got: %+v\nwant: %+v", got, want)
				}
				if err := WriteJSONRecord(&reencoded, RecordEnd, got); err != nil {
					t.Fatalf("WriteJSONRecord(end): %v", err)
				}

			case "status":
				var want StatusMessage
				got, err := DecodeStatusRecord(raw.Body)
				if err != nil {
					t.Fatalf("DecodeStatusRecord: %v", err)
				}
				if err := DecodeJSONRecord(tc.Payload, &want); err != nil {
					t.Fatalf("decode vector payload: %v", err)
				}
				if got != want {
					t.Fatalf("status mismatch:\n got: %+v\nwant: %+v", got, want)
				}
				if err := WriteJSONRecord(&reencoded, RecordStatus, got); err != nil {
					t.Fatalf("WriteJSONRecord(status): %v", err)
				}

			default:
				t.Fatalf("unknown vector kind %q", tc.Kind)
			}

			if !bytes.Equal(reencoded.Bytes(), wantWire) {
				t.Fatalf("byte-for-byte round-trip mismatch:\n got: %x\nwant: %x", reencoded.Bytes(), wantWire)
			}
		})
	}
}

func TestWireConformanceInvalidVectors(t *testing.T) {
	vf := loadWireVectors(t)
	if len(vf.InvalidRecords) == 0 {
		t.Fatal("wire_vectors.json has no invalid_records")
	}

	for _, tc := range vf.InvalidRecords {
		t.Run(tc.Name, func(t *testing.T) {
			rawBytes, err := hex.DecodeString(tc.WireHex)
			if err != nil {
				t.Fatalf("decode wire_hex: %v", err)
			}

			raw, err := ReadRawRecord(bytes.NewReader(rawBytes))
			if tc.Stage == "frame" {
				if err == nil {
					t.Fatalf("expected frame rejection (%s), but ReadRawRecord succeeded: type=0x%02x len=%d", tc.Reason, raw.Type, len(raw.Body))
				}
				return
			}
			if err != nil {
				t.Fatalf("expected frame to parse before body rejection (%s), got frame error: %v", tc.Reason, err)
			}

			switch tc.Kind {
			case "video":
				if _, derr := DecodeVideoRecord(raw.Body); derr == nil {
					t.Fatalf("expected DecodeVideoRecord error (%s)", tc.Reason)
				}
			case "hello":
				if _, derr := DecodeHelloRecord(raw.Body); derr == nil {
					t.Fatalf("expected DecodeJSONRecord(hello) error (%s)", tc.Reason)
				}
			case "input":
				var dst InputMessage
				if derr := DecodeJSONRecord(raw.Body, &dst); derr == nil {
					t.Fatalf("expected DecodeJSONRecord(input) error (%s)", tc.Reason)
				}
			case "ack":
				var dst AckMessage
				if derr := DecodeJSONRecord(raw.Body, &dst); derr == nil {
					t.Fatalf("expected DecodeJSONRecord(ack) error (%s)", tc.Reason)
				}
			case "control":
				var dst ControlMessage
				if derr := DecodeJSONRecord(raw.Body, &dst); derr == nil {
					t.Fatalf("expected DecodeJSONRecord(control) error (%s)", tc.Reason)
				}
			case "end":
				var dst EndMessage
				if derr := DecodeJSONRecord(raw.Body, &dst); derr == nil {
					t.Fatalf("expected DecodeJSONRecord(end) error (%s)", tc.Reason)
				}
			case "status":
				if _, derr := DecodeStatusRecord(raw.Body); derr == nil {
					t.Fatalf("expected DecodeStatusRecord error (%s)", tc.Reason)
				}
			case "unknown":
				switch raw.Type {
				case RecordHello, RecordVideo, RecordInput, RecordAck, RecordControl, RecordEnd, RecordStatus:
					t.Fatalf("expected unknown record type (%s), got valid 0x%02x", tc.Reason, raw.Type)
				}
			default:
				t.Fatalf("unknown invalid vector kind %q", tc.Kind)
			}
		})
	}
}

func TestWireConformanceUnknownRecordTypeReturnsServiceNotAllowed(t *testing.T) {
	vf := loadWireVectors(t)
	var unknownWire []byte
	for _, tc := range vf.InvalidRecords {
		if tc.Name == "unknown_record_type_0xff" {
			var err error
			unknownWire, err = hex.DecodeString(tc.WireHex)
			if err != nil {
				t.Fatalf("decode wire_hex: %v", err)
			}
			break
		}
	}
	if len(unknownWire) == 0 {
		t.Fatal("unknown_record_type_0xff vector not found")
	}

	fake := startFakeUpstreamADB(t, "fake-unknown-type")
	bridge := newTestBridge(t, fake, adbproto.Policy{Profile: adbproto.ProfileFull}, "lease-unknown-type", 1)
	defer bridge.Revoke(envelope.CodeLeaseExpired)

	sess, err := StartSession(context.Background(), SessionConfig{
		Bridge:   bridge,
		StateDir: t.TempDir(),
		Rights:   RightsInteract,
		Path:     PathDirect,
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer func() { _ = sess.Close() }()

	sockDir, err := os.MkdirTemp("/tmp", "ds-wt-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	srv, err := StartSocketServer(SocketServerConfig{
		Session:            sess,
		ExplicitSocketPath: filepath.Join(sockDir, "screen.sock"),
	})
	if err != nil {
		t.Fatalf("StartSocketServer: %v", err)
	}
	defer func() { _ = srv.Close() }()

	conn, err := net.DialTimeout("unix", srv.SocketPath(), 3*time.Second)
	if err != nil {
		t.Fatalf("dial screen.sock: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))

	helloRec, err := ReadRawRecord(conn)
	if err != nil || helloRec.Type != RecordHello {
		t.Fatalf("expected initial hello, got type=0x%02x err=%v", helloRec.Type, err)
	}
	if _, err := conn.Write(unknownWire); err != nil {
		t.Fatalf("write unknown record: %v", err)
	}
	ackRec, err := ReadRawRecord(conn)
	if err != nil {
		t.Fatalf("read ack for unknown record: %v", err)
	}
	if ackRec.Type != RecordAck {
		t.Fatalf("expected RecordAck, got type 0x%02x", ackRec.Type)
	}
	var ack AckMessage
	if err := DecodeJSONRecord(ackRec.Body, &ack); err != nil {
		t.Fatalf("decode ack: %v", err)
	}
	if ack.OK || ack.Code != envelope.CodeServiceNotAllowed {
		t.Fatalf("expected service_not_allowed ack, got %+v", ack)
	}
}
