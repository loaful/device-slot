package tunnel

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/loaful/device-slot/internal/envelope"
)

const (
	// maxCtlMessageBytes strictly bounds every control-lane JSON record (spec §5.3).
	maxCtlMessageBytes = 16 * 1024
	maxCtlNonceBytes   = 64
	maxCtlJSONDepth    = 8
	maxCtlJSONKeys     = 64

	CtlTypeChallenge = "challenge"
	CtlTypeAck       = "ack"
	CtlTypeCommit    = "commit"
	CtlTypeCommitAck = "commit_ack"
	// CtlTypeCommitConfirm is the Caller's first record after an identical
	// CommitAck: it tells the Host its ack arrived (v0.9.0 spec §8 rgen).
	CtlTypeCommitConfirm  = "commit_confirm"
	CtlTypeAttribution    = "attribution"
	CtlTypeOwnerRevoked   = "owner_revoked"
	CtlTypeCallerReleased = "caller_released"
	CtlTypeTerminalAck    = "terminal_ack"
	CtlTypeProgress       = "progress"
	CtlTypeDataRXAck      = "data_rx_ack"
	// CtlTypeScreen carries one relay screen input or ack record (v0.9.0
	// spec §12).
	CtlTypeScreen = "screen"
	// Governance (v0.9.0 spec §9): paired echoes, the candidate prepare
	// note, and the Host's confirmed screen video sequence.
	CtlTypeEcho     = "echo"
	CtlTypeEchoAck  = "echo_ack"
	CtlTypePrepare  = "prepare"
	CtlTypeScreenTx = "screen_tx"
	// CtlTypePathStats is the Host's cumulative QUIC packets sent (Bytes)
	// and lost (DataRXSeq) on this carrier, at 4 Hz: the Host
	// sends the bulk of a lease's packets, so the Caller's bin loss covers
	// both directions.
	CtlTypePathStats = "path_stats"
	// CtlTypeBootPhase streams closed-enum iOS simulator boot-on-grant phase
	// transitions from Host to Caller (v1.0.0 spec §§2.2, 4.2).
	CtlTypeBootPhase = "boot_phase"

	// Closed simulator boot phase values carried on CtlTypeBootPhase.
	BootPhaseStarting  = "starting"
	BootPhaseBooting   = "booting"
	BootPhaseMigration = "migration"
	BootPhaseReady     = "ready"
	BootPhaseFailed    = "failed"
)

// ValidBootPhase reports whether p is a closed-enum simulator boot phase.
func ValidBootPhase(p string) bool {
	switch p {
	case BootPhaseStarting, BootPhaseBooting, BootPhaseMigration, BootPhaseReady, BootPhaseFailed:
		return true
	default:
		return false
	}
}

// CtlMessage is a bounded, typed control-lane record carried 1:1 over the
// independent ctl EncryptedConn (spec §5.3, §5.4, v0.7.0 spec §1 D2).
type CtlMessage struct {
	Type    string   `json:"type"`
	LeaseID string   `json:"lease_id,omitempty"`
	Fence   uint64   `json:"fence,omitempty"`
	Nonce   string   `json:"nonce,omitempty"`
	Attempt uint32   `json:"attempt,omitempty"`
	Path    PathKind `json:"path,omitempty"`
	Epoch   uint64   `json:"epoch,omitempty"`
	// Base is the highest epoch the Caller issued before this Commit (0 for
	// the activation commit); the Host accepts Commit(base, epoch) only for
	// epoch = base+1 with its floor in {base-1, base} (v0.9.0 spec §6.3).
	Base        uint64           `json:"base,omitempty"`
	Cause       CloseCause       `json:"cause,omitempty"`
	DataRXSeq   uint64           `json:"data_rx_seq,omitempty"`
	Phase       ClosePhase       `json:"phase,omitempty"`
	Bytes       uint64           `json:"bytes,omitempty"`
	Attribution *PathAttribution `json:"attribution,omitempty"`
	Gen         uint32           `json:"gen,omitempty"`
	Screen      []byte           `json:"screen,omitempty"`
	BootPhase   string           `json:"boot_phase,omitempty"`
}

func randomCtlNonce() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func marshalCtlMessage(msg CtlMessage) ([]byte, error) {
	if err := validateCtlMessage(msg); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "marshal ctl message: %v", err)
	}
	if len(raw) > maxCtlMessageBytes {
		return nil, envelope.New(envelope.CodeInvalidInput, "ctl message length %d exceeds max %d", len(raw), maxCtlMessageBytes)
	}
	return raw, nil
}

func rejectDuplicateJSONKeys(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return envelope.New(envelope.CodeTicketInvalid, "ctl message must be a JSON object")
	}
	if err := walkCtlJSONObject(dec, 1); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return envelope.New(envelope.CodeTicketInvalid, "trailing data in ctl message")
	}
	return nil
}

func walkCtlJSONObject(dec *json.Decoder, depth int) error {
	if depth > maxCtlJSONDepth {
		return envelope.New(envelope.CodeTicketInvalid, "ctl message exceeds maximum JSON depth")
	}
	var seen []string
	for dec.More() {
		kTok, err := dec.Token()
		if err != nil {
			return err
		}
		key, ok := kTok.(string)
		if !ok {
			return envelope.New(envelope.CodeTicketInvalid, "non-string key in ctl message")
		}
		if len(seen) >= maxCtlJSONKeys {
			return envelope.New(envelope.CodeTicketInvalid, "ctl message object exceeds maximum key count")
		}
		for _, prev := range seen {
			if strings.EqualFold(prev, key) {
				return envelope.New(envelope.CodeTicketInvalid, "duplicate key in ctl message")
			}
		}
		seen = append(seen, key)
		if err := walkCtlJSONValue(dec, depth); err != nil {
			return err
		}
	}
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '}' {
		return envelope.New(envelope.CodeTicketInvalid, "unterminated JSON object in ctl message")
	}
	return nil
}

func walkCtlJSONValue(dec *json.Decoder, depth int) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		return walkCtlJSONObject(dec, depth+1)
	case '[':
		if depth+1 > maxCtlJSONDepth {
			return envelope.New(envelope.CodeTicketInvalid, "ctl message exceeds maximum JSON depth")
		}
		for dec.More() {
			if err := walkCtlJSONValue(dec, depth+1); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil {
			return err
		}
		if endDelim, ok := endTok.(json.Delim); !ok || endDelim != ']' {
			return envelope.New(envelope.CodeTicketInvalid, "unterminated JSON array in ctl message")
		}
		return nil
	default:
		return envelope.New(envelope.CodeTicketInvalid, "unexpected JSON delimiter in ctl message")
	}
}

func decodeCtlMessage(raw []byte) (CtlMessage, error) {
	if len(raw) == 0 || len(raw) > maxCtlMessageBytes {
		return CtlMessage{}, envelope.New(envelope.CodeTicketInvalid, "invalid ctl message size %d", len(raw))
	}
	if err := rejectDuplicateJSONKeys(raw); err != nil {
		var envErr *envelope.Error
		if errors.As(err, &envErr) {
			return CtlMessage{}, envErr
		}
		return CtlMessage{}, envelope.New(envelope.CodeTicketInvalid, "malformed ctl message")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var msg CtlMessage
	if err := dec.Decode(&msg); err != nil {
		return CtlMessage{}, envelope.New(envelope.CodeTicketInvalid, "malformed ctl message")
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return CtlMessage{}, envelope.New(envelope.CodeTicketInvalid, "trailing data in ctl message")
	}
	if err := validateCtlMessage(msg); err != nil {
		return CtlMessage{}, err
	}
	return msg, nil
}

func validateCtlMessage(msg CtlMessage) error {
	if msg.Type != CtlTypeAttribution && msg.Attribution != nil {
		return envelope.New(envelope.CodeTicketInvalid, "unexpected attribution payload on ctl message")
	}
	if msg.Type != CtlTypeScreen && msg.Screen != nil || msg.Type != CtlTypeScreen && msg.Type != CtlTypeScreenTx && msg.Gen != 0 {
		return envelope.New(envelope.CodeTicketInvalid, "unexpected screen payload on ctl message")
	}
	if msg.Type != CtlTypeCommit && msg.Type != CtlTypeCommitAck && msg.Type != CtlTypeCommitConfirm && msg.Base != 0 {
		return envelope.New(envelope.CodeTicketInvalid, "unexpected commit base on ctl message")
	}
	if msg.Type != CtlTypeBootPhase && msg.BootPhase != "" {
		return envelope.New(envelope.CodeTicketInvalid, "unexpected boot_phase on ctl message")
	}
	switch msg.Type {
	case CtlTypeChallenge, CtlTypeAck:
		if msg.Nonce == "" || len(msg.Nonce) > maxCtlNonceBytes || msg.Attempt == 0 {
			return envelope.New(envelope.CodeTicketInvalid, "malformed ctl %s message", msg.Type)
		}
	case CtlTypeCommit, CtlTypeCommitAck, CtlTypeCommitConfirm:
		if msg.LeaseID == "" || msg.Fence == 0 || !msg.Path.Valid() || msg.Epoch == 0 || msg.Base >= msg.Epoch {
			return envelope.New(envelope.CodeTicketInvalid, "malformed ctl %s message", msg.Type)
		}
	case CtlTypeAttribution:
		if msg.LeaseID == "" || msg.Fence == 0 || msg.Attribution == nil {
			return envelope.New(envelope.CodeTicketInvalid, "malformed ctl attribution message")
		}
		if msg.Nonce != "" || msg.Attempt != 0 || msg.Path != "" || msg.Epoch != 0 ||
			msg.Cause != "" || msg.DataRXSeq != 0 || msg.Phase != "" || msg.Bytes != 0 {
			return envelope.New(envelope.CodeTicketInvalid, "ctl attribution message carries unrelated fields")
		}
		if err := msg.Attribution.Validate(); err != nil {
			return err
		}
	case CtlTypeOwnerRevoked, CtlTypeCallerReleased, CtlTypeTerminalAck:
		if msg.LeaseID == "" || msg.Fence == 0 {
			return envelope.New(envelope.CodeTicketInvalid, "malformed ctl %s message", msg.Type)
		}
		if msg.Cause != "" && !msg.Cause.Valid() {
			return envelope.New(envelope.CodeTicketInvalid, "invalid ctl terminal cause")
		}
	case CtlTypeProgress:
		if msg.Phase != "" && !msg.Phase.Valid() {
			return envelope.New(envelope.CodeTicketInvalid, "invalid ctl progress phase")
		}
	case CtlTypeDataRXAck:
		if msg.DataRXSeq == 0 {
			return envelope.New(envelope.CodeTicketInvalid, "ctl data_rx_ack missing data_rx_seq")
		}
	case CtlTypeScreen:
		if msg.Gen == 0 || len(msg.Screen) == 0 || len(msg.Screen) > maxCtlScreenPayload ||
			msg.LeaseID != "" || msg.Fence != 0 || msg.Nonce != "" || msg.Attempt != 0 || msg.Path != "" ||
			msg.Epoch != 0 || msg.Cause != "" || msg.DataRXSeq != 0 || msg.Phase != "" || msg.Bytes != 0 {
			return envelope.New(envelope.CodeTicketInvalid, "malformed ctl screen message")
		}
	case CtlTypeEcho, CtlTypeEchoAck:
		if msg.Nonce == "" || len(msg.Nonce) > maxCtlNonceBytes || msg.LeaseID != "" || msg.Fence != 0 ||
			msg.Attempt != 0 || msg.Path != "" || msg.Epoch != 0 || msg.Bytes != 0 || msg.DataRXSeq != 0 {
			return envelope.New(envelope.CodeTicketInvalid, "malformed ctl %s message", msg.Type)
		}
	case CtlTypePrepare:
		if !msg.Path.Valid() || msg.Attempt == 0 || msg.Nonce != "" || msg.LeaseID != "" || msg.Fence != 0 ||
			msg.Epoch != 0 || msg.Bytes != 0 || msg.DataRXSeq != 0 || (msg.Phase != "" && msg.Phase != CtlPhaseStop) {
			return envelope.New(envelope.CodeTicketInvalid, "malformed ctl prepare message")
		}
	case CtlTypePathStats:
		if msg.Bytes == 0 || msg.Nonce != "" || msg.LeaseID != "" || msg.Fence != 0 || msg.Attempt != 0 ||
			msg.Path != "" || msg.Epoch != 0 || msg.Gen != 0 || msg.Phase != "" {
			return envelope.New(envelope.CodeTicketInvalid, "malformed ctl path_stats message")
		}
	case CtlTypeScreenTx:
		if msg.Gen == 0 || msg.Bytes == 0 || msg.Nonce != "" || msg.LeaseID != "" || msg.Fence != 0 ||
			msg.Attempt != 0 || msg.Path != "" || msg.Epoch != 0 || msg.DataRXSeq != 0 {
			return envelope.New(envelope.CodeTicketInvalid, "malformed ctl screen_tx message")
		}
	case CtlTypeBootPhase:
		if !ValidBootPhase(msg.BootPhase) || msg.Nonce != "" || msg.LeaseID != "" || msg.Fence != 0 ||
			msg.Attempt != 0 || msg.Path != "" || msg.Epoch != 0 || msg.Cause != "" ||
			msg.DataRXSeq != 0 || msg.Phase != "" || msg.Bytes != 0 {
			return envelope.New(envelope.CodeTicketInvalid, "malformed ctl boot_phase message")
		}
	default:
		return envelope.New(envelope.CodeTicketInvalid, "unknown ctl message type")
	}
	return nil
}
