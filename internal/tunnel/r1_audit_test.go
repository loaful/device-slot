package tunnel

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/envelope"
)

// TestR1AuditContracts verifies G2-A8a (handshake WS close reason stripping),
// G2-A4 (receive-side 128 KiB plaintext frame ceiling), and G2-A5 (duplicate
// JSON key rejection in decodeCtlMessage).
func TestR1AuditContracts(t *testing.T) {
	t.Run("G2_A8a_handshake_ws_close_reason_never_leaks_text", func(t *testing.T) {
		const secretReason = "secret-token-xyz 192.168.1.99 internal-broker-hostname"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
			if err != nil {
				return
			}
			_ = ws.Close(websocket.StatusCode(4001), secretReason)
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
		ws, _, err := websocket.Dial(ctx, wsURL, nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer ws.CloseNow()

		_, _, readErr := ws.Read(ctx)
		if readErr == nil {
			t.Fatalf("expected close error from server")
		}
		wrapped := wrapHandshakeReadErr("read server hello", readErr)
		msg := wrapped.Error()
		if !strings.Contains(msg, "code 4001") {
			t.Fatalf("wrapped error %q missing numeric close code 4001", msg)
		}
		for _, leaked := range []string{"secret-token", "192.168.1.99", "internal-broker-hostname"} {
			if strings.Contains(msg, leaked) {
				t.Fatalf("wrapped handshake error leaked remote close reason %q: %q", leaked, msg)
			}
		}
	})

	t.Run("G2_A4_receive_rejects_plaintext_above_128KiB", func(t *testing.T) {
		srvCh := make(chan *websocket.Conn, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
				CompressionMode:    websocket.CompressionDisabled,
				InsecureSkipVerify: true,
			})
			if err != nil {
				return
			}
			ws.SetReadLimit(maxWireMessageSize)
			srvCh <- ws
			<-r.Context().Done()
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
		cWS, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{CompressionMode: websocket.CompressionDisabled})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		cWS.SetReadLimit(maxWireMessageSize)
		defer cWS.CloseNow()
		sWS := <-srvCh
		defer sWS.CloseNow()

		eph := make([]byte, 32)
		staticDH := make([]byte, 32)
		_, _ = rand.Read(eph)
		_, _ = rand.Read(staticDH)
		tr := sha256.Sum256([]byte("g2-a4"))
		keys, err := deriveSessionKeys(eph, staticDH, tr[:], "sl-a4", 1, ChannelData, 0)
		if err != nil {
			t.Fatal(err)
		}
		sender, err := newEncryptedConn(newWSFrameConn(cWS), "sl-a4", 1, 0, keys.c2hKey, keys.h2cKey, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer sender.Close()
		receiver, err := newEncryptedConn(newWSFrameConn(sWS), "sl-a4", 1, 0, keys.h2cKey, keys.c2hKey, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer receiver.Close()

		// Forge a valid AEAD-encrypted frame with plaintext length = maxFramePayload + 1.
		oversized := bytes.Repeat([]byte("Z"), maxFramePayload+1)
		sender.txMu.Lock()
		werr := sender.writeFrameLocked(frameTypeData, oversized)
		sender.txMu.Unlock()
		if werr != nil {
			t.Fatalf("write oversized frame: %v", werr)
		}

		buf := make([]byte, 1024)
		_, rerr := receiver.Read(buf)
		if rerr == nil || !strings.Contains(rerr.Error(), "exceeds max") {
			t.Fatalf("receiver Read = %v, want plaintext exceeds max error", rerr)
		}
	})

	t.Run("G2_A5_ctl_rejects_duplicate_json_keys", func(t *testing.T) {
		dup := []byte(`{"type":"ack","type":"challenge","nonce":"abc","attempt":1}`)
		if _, err := decodeCtlMessage(dup); err == nil || !strings.Contains(err.Error(), "duplicate key") {
			t.Fatalf("decodeCtlMessage(dup) = %v, want duplicate key error", err)
		}
		valid := []byte(`{"type":"challenge","nonce":"abc","attempt":1}`)
		msg, err := decodeCtlMessage(valid)
		if err != nil || msg.Type != CtlTypeChallenge || msg.Nonce != "abc" || msg.Attempt != 1 {
			t.Fatalf("decodeCtlMessage(valid) = (%+v, %v)", msg, err)
		}
	})

	t.Run("peer_error_text_stripped_in_handshake_io_and_ctl_decode", func(t *testing.T) {
		const sentinel = "PEER-ERR-SENTINEL-TUNNEL-6c1b90"

		wrapped := wrapHandshakeIOErr("write tunnel client hello", errors.New("Application error 0x42 (remote): "+sentinel))
		if envelope.As(wrapped).Code != envelope.CodeBrokerUnreachable {
			t.Fatalf("wrapHandshakeIOErr code = %q, want %q", envelope.As(wrapped).Code, envelope.CodeBrokerUnreachable)
		}
		if strings.Contains(wrapped.Error(), sentinel) {
			t.Fatalf("wrapHandshakeIOErr leaked peer sentinel: %q", wrapped.Error())
		}

		badCtlPayloads := [][]byte{
			[]byte(`{"type":"challenge","nonce":"a","attempt":1,"` + sentinel + `":true}`),
			[]byte(`{"` + sentinel + `":1,"` + sentinel + `":2}`),
			[]byte(`{"type":"` + sentinel + `"}`),
			[]byte(`{"type":"owner_revoked","lease_id":"sl-1","fence":1,"cause":"` + sentinel + `"}`),
			[]byte(`{"type":"progress","phase":"` + sentinel + `"}`),
		}
		for i, raw := range badCtlPayloads {
			_, err := decodeCtlMessage(raw)
			if err == nil || envelope.As(err).Code != envelope.CodeTicketInvalid {
				t.Fatalf("case %d: decodeCtlMessage = %v, want CodeTicketInvalid", i, err)
			}
			if strings.Contains(err.Error(), sentinel) {
				t.Fatalf("case %d: decodeCtlMessage leaked peer sentinel: %q", i, err.Error())
			}
		}
	})
}
