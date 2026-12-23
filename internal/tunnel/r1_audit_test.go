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

// TestR1AuditContracts verifies G2-A8a (handshake WS close reason stripping)
// and G2-A4 (receive-side 128 KiB plaintext frame ceiling).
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
		keys, err := deriveSessionKeys(eph, staticDH, tr[:], "sl-a4", 1, "d1", 0)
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

	t.Run("peer_error_text_stripped", func(t *testing.T) {
		const sentinel = "PEER-ERR-SENTINEL-TUNNEL-6c1b90"

		wrapped := wrapHandshakeIOErr("write tunnel client hello", errors.New("Application error 0x42 (remote): "+sentinel))
		if envelope.As(wrapped).Code != envelope.CodeBrokerUnreachable {
			t.Fatalf("wrapHandshakeIOErr code = %q, want %q", envelope.As(wrapped).Code, envelope.CodeBrokerUnreachable)
		}
		if strings.Contains(wrapped.Error(), sentinel) {
			t.Fatalf("wrapHandshakeIOErr leaked peer sentinel: %q", wrapped.Error())
		}

		dctx, dcancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer dcancel()
		// Post-handshake wsFrameConn reads must strip peer close reason while
		// preserving numeric close status.
		closeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ws, werr := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
			if werr != nil {
				return
			}
			_ = ws.Close(websocket.StatusCode(4002), sentinel)
		}))
		defer closeSrv.Close()
		ws, _, err := websocket.Dial(dctx, "ws"+strings.TrimPrefix(closeSrv.URL, "http"), nil)
		if err != nil {
			t.Fatalf("dial closeSrv: %v", err)
		}
		defer ws.CloseNow()
		fc := newWSFrameConn(ws)
		if _, rerr := fc.ReadMessage(dctx); rerr == nil {
			t.Fatal("expected wsFrameConn close error")
		} else {
			if websocket.CloseStatus(rerr) != websocket.StatusCode(4002) || fc.LastCloseCode() != 4002 {
				t.Fatalf("wsFrameConn lost close code: status=%d last=%d", websocket.CloseStatus(rerr), fc.LastCloseCode())
			}
			if strings.Contains(rerr.Error(), sentinel) {
				t.Fatalf("wsFrameConn.ReadMessage leaked close reason sentinel: %q", rerr.Error())
			}
		}
		if merr := fc.sanitizeCloseErr(errors.New("malformed close payload: " + sentinel)); merr == nil || strings.Contains(merr.Error(), sentinel) {
			t.Fatalf("wsFrameConn.sanitizeCloseErr leaked malformed payload sentinel: %v", merr)
		}

		// Ticket and PathAttribution validation must strip untrusted peer field text.
		if terr := validateTicketFields(&Ticket{LeaseID: "bad " + sentinel}); terr == nil || strings.Contains(terr.Error(), sentinel) {
			t.Fatalf("validateTicketFields leaked sentinel or returned nil: %v", terr)
		}
		badAttr := PathAttribution{
			SelectedPair:   SelectedPairAttribution{LocalType: CandidateType(sentinel), RemoteType: CandidateTypeHost, Family: AddrFamilyIPv4},
			FallbackReason: FallbackReason(sentinel),
		}
		if aerr := badAttr.Validate(); aerr == nil || strings.Contains(aerr.Error(), sentinel) {
			t.Fatalf("PathAttribution.Validate leaked sentinel or returned nil: %v", aerr)
		}
	})
}
