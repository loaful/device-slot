package tunnel

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"

	"github.com/loaful/device-slot/internal/envelope"
)

const (
	// maxCtlMessageBytes strictly bounds every control-lane JSON record (spec §5.3).
	maxCtlMessageBytes = 16 * 1024
	maxCtlNonceBytes   = 64

	CtlTypeChallenge      = "challenge"
	CtlTypeAck            = "ack"
	CtlTypeCommit         = "commit"
	CtlTypeCommitAck      = "commit_ack"
	CtlTypeOwnerRevoked   = "owner_revoked"
	CtlTypeCallerReleased = "caller_released"
	CtlTypeTerminalAck    = "terminal_ack"
	CtlTypeProgress       = "progress"
	CtlTypeDataRXAck      = "data_rx_ack"
)

// CtlMessage is a bounded, typed control-lane record carried 1:1 over the
// independent ctl EncryptedConn (spec §5.3, §5.4).
type CtlMessage struct {
	Type      string     `json:"type"`
	LeaseID   string     `json:"lease_id,omitempty"`
	Fence     uint64     `json:"fence,omitempty"`
	Nonce     string     `json:"nonce,omitempty"`
	Attempt   uint32     `json:"attempt,omitempty"`
	Path      PathKind   `json:"path,omitempty"`
	Epoch     uint64     `json:"epoch,omitempty"`
	Cause     CloseCause `json:"cause,omitempty"`
	DataRXSeq uint64     `json:"data_rx_seq,omitempty"`
	Phase     ClosePhase `json:"phase,omitempty"`
	Bytes     uint64     `json:"bytes,omitempty"`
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
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return envelope.New(envelope.CodeTicketInvalid, "ctl message must be a JSON object")
	}
	seen := map[string]struct{}{}
	for dec.More() {
		kTok, err := dec.Token()
		if err != nil {
			return err
		}
		key, ok := kTok.(string)
		if !ok {
			return envelope.New(envelope.CodeTicketInvalid, "non-string key in ctl message")
		}
		if _, dup := seen[key]; dup {
			return envelope.New(envelope.CodeTicketInvalid, "duplicate key %q in ctl message", key)
		}
		seen[key] = struct{}{}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil { // closing '}'
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return envelope.New(envelope.CodeTicketInvalid, "trailing data in ctl message")
	}
	return nil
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
		return CtlMessage{}, envelope.New(envelope.CodeTicketInvalid, "malformed ctl message: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var msg CtlMessage
	if err := dec.Decode(&msg); err != nil {
		return CtlMessage{}, envelope.New(envelope.CodeTicketInvalid, "malformed ctl message: %v", err)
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
	switch msg.Type {
	case CtlTypeChallenge, CtlTypeAck:
		if msg.Nonce == "" || len(msg.Nonce) > maxCtlNonceBytes || msg.Attempt == 0 {
			return envelope.New(envelope.CodeTicketInvalid, "malformed ctl %s message", msg.Type)
		}
	case CtlTypeCommit, CtlTypeCommitAck:
		if msg.LeaseID == "" || msg.Fence == 0 || !msg.Path.Valid() || msg.Epoch == 0 {
			return envelope.New(envelope.CodeTicketInvalid, "malformed ctl %s message", msg.Type)
		}
	case CtlTypeOwnerRevoked, CtlTypeCallerReleased, CtlTypeTerminalAck:
		if msg.LeaseID == "" || msg.Fence == 0 {
			return envelope.New(envelope.CodeTicketInvalid, "malformed ctl %s message", msg.Type)
		}
		if msg.Cause != "" && !msg.Cause.Valid() {
			return envelope.New(envelope.CodeTicketInvalid, "invalid ctl terminal cause %q", msg.Cause)
		}
	case CtlTypeProgress:
		if msg.Phase != "" && !msg.Phase.Valid() {
			return envelope.New(envelope.CodeTicketInvalid, "invalid ctl progress phase %q", msg.Phase)
		}
	case CtlTypeDataRXAck:
		if msg.DataRXSeq == 0 {
			return envelope.New(envelope.CodeTicketInvalid, "ctl data_rx_ack missing data_rx_seq")
		}
	default:
		return envelope.New(envelope.CodeTicketInvalid, "unknown ctl message type %q", msg.Type)
	}
	return nil
}
