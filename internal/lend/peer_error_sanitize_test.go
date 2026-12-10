package lend

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

func TestPeerErrorSanitizationAcrossBootstrapSignalingAndNegotiation(t *testing.T) {
	const sentinel = "PEER-ERR-SENTINEL-LEND-4d8a11"

	t.Run("wrapBootstrapErr_strips_ws_close_reason_and_raw_errors", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
			if err != nil {
				return
			}
			_ = ws.Close(websocket.StatusPolicyViolation, sentinel)
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer ws.CloseNow()

		_, _, readErr := ws.Read(ctx)
		if readErr == nil {
			t.Fatal("expected websocket close error")
		}
		wrapped := wrapBootstrapErr("read lend signaling message", readErr)
		if envelope.As(wrapped).Code != envelope.CodeBrokerUnreachable {
			t.Fatalf("wrapBootstrapErr(wsClose) code = %q, want %q", envelope.As(wrapped).Code, envelope.CodeBrokerUnreachable)
		}
		if !strings.Contains(wrapped.Error(), "code 1008") {
			t.Fatalf("wrapBootstrapErr(wsClose) = %q, want numeric close code 1008", wrapped.Error())
		}
		if strings.Contains(wrapped.Error(), sentinel) {
			t.Fatalf("wrapBootstrapErr(wsClose) leaked peer sentinel: %q", wrapped.Error())
		}

		rawErr := errors.New("untrusted peer detail: " + sentinel)
		wrappedRaw := wrapBootstrapErr("provider TLS handshake failed", rawErr)
		if envelope.As(wrappedRaw).Code != envelope.CodeApprovalBindingFailed {
			t.Fatalf("wrapBootstrapErr(raw) code = %q, want %q", envelope.As(wrappedRaw).Code, envelope.CodeApprovalBindingFailed)
		}
		if strings.Contains(wrappedRaw.Error(), sentinel) {
			t.Fatalf("wrapBootstrapErr(raw) leaked peer sentinel: %q", wrappedRaw.Error())
		}
	})

	t.Run("sanitizeCommitError_and_sanitizeSignalingError_strip_peer_text", func(t *testing.T) {
		peerErr := errors.New("Application error 0x42 (remote): " + sentinel)

		cErr := sanitizeCommitError("direct commit unacknowledged; grant aborted", peerErr)
		if envelope.As(cErr).Code != envelope.CodeBrokerUnreachable {
			t.Fatalf("sanitizeCommitError code = %q, want %q", envelope.As(cErr).Code, envelope.CodeBrokerUnreachable)
		}
		if strings.Contains(cErr.Error(), sentinel) {
			t.Fatalf("sanitizeCommitError leaked peer sentinel: %q", cErr.Error())
		}

		sErr := sanitizeSignalingError("/v1/lend signaling lost before commit", peerErr)
		if envelope.As(sErr).Code != envelope.CodeBrokerUnreachable {
			t.Fatalf("sanitizeSignalingError code = %q, want %q", envelope.As(sErr).Code, envelope.CodeBrokerUnreachable)
		}
		if strings.Contains(sErr.Error(), sentinel) {
			t.Fatalf("sanitizeSignalingError leaked peer sentinel: %q", sErr.Error())
		}

		toErr := sanitizeCommitError("direct commit unacknowledged; grant aborted", context.DeadlineExceeded)
		if envelope.As(toErr).Code != envelope.CodeBrokerUnreachable || !strings.Contains(toErr.Error(), "timed out") {
			t.Fatalf("sanitizeCommitError(DeadlineExceeded) = %v", toErr)
		}
	})

	t.Run("DirectFallbackError_Error_strips_inner_text_while_preserving_Unwrap", func(t *testing.T) {
		inner := errors.New("peer detail " + sentinel)
		fe := &DirectFallbackError{
			Reason: tunnel.FallbackQUICFailed,
			Err:    inner,
		}
		if strings.Contains(fe.Error(), sentinel) {
			t.Fatalf("DirectFallbackError.Error() leaked inner error text: %q", fe.Error())
		}
		if !errors.Is(fe, inner) {
			t.Fatal("DirectFallbackError lost Unwrap() chain")
		}
		got, ok := AsDirectFallbackError(fe)
		if !ok || got.Reason != tunnel.FallbackQUICFailed {
			t.Fatalf("AsDirectFallbackError = (%+v, %v)", got, ok)
		}
	})

	t.Run("strict_JSON_and_PathChoose_strip_peer_field_and_value_names", func(t *testing.T) {
		var dst PathChoose
		unknownField := []byte(`{"type":"path_choose","v":3,"rid":"r1","path":"relay","attempt":1,"reason":"ice_timeout","` + sentinel + `":1}`)
		err := decodeStrictJSON(unknownField, &dst)
		if err == nil || envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
			t.Fatalf("decodeStrictJSON(unknown) = %v, want CodeApprovalBindingFailed", err)
		}
		if strings.Contains(err.Error(), sentinel) {
			t.Fatalf("decodeStrictJSON(unknown) leaked sentinel key: %q", err.Error())
		}

		dupKey := []byte(`{"` + sentinel + `":1,"` + sentinel + `":2}`)
		err = checkNoDuplicateJSONKeys(dupKey)
		if err == nil || envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
			t.Fatalf("checkNoDuplicateJSONKeys(dup) = %v, want CodeApprovalBindingFailed", err)
		}
		if strings.Contains(err.Error(), sentinel) {
			t.Fatalf("checkNoDuplicateJSONKeys(dup) leaked sentinel key: %q", err.Error())
		}

		badChoose := PathChoose{
			Type:    msgTypePathChoose,
			Version: ProtocolVersion,
			RID:     "rid-1",
			Path:    tunnel.PathKind(sentinel),
			Attempt: 1,
			Reason:  tunnel.FallbackICETimeout,
		}
		err = badChoose.Validate("rid-1")
		if err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
			t.Fatalf("PathChoose.Validate(bad path) = %v, want CodeInvalidInput", err)
		}
		if strings.Contains(err.Error(), sentinel) {
			t.Fatalf("PathChoose.Validate leaked sentinel path: %q", err.Error())
		}
	})
}
