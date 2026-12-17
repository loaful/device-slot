package lend

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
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

	t.Run("wrapBootstrapErr_preserves_codes_and_strips_ws_close_reason", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			wsCode   websocket.StatusCode
			wantCode envelope.Code
			wantStr  string
		}{
			{"policy_violation_stays_binding_failed", websocket.StatusPolicyViolation, envelope.CodeApprovalBindingFailed, "code 1008"},
			{"going_away_stays_broker_unreachable", websocket.StatusGoingAway, envelope.CodeBrokerUnreachable, "code 1001"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
					if err != nil {
						return
					}
					_ = ws.Close(tc.wsCode, sentinel)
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
				if envelope.As(wrapped).Code != tc.wantCode {
					t.Fatalf("wrapBootstrapErr(wsClose) code = %q, want %q", envelope.As(wrapped).Code, tc.wantCode)
				}
				if !strings.Contains(wrapped.Error(), tc.wantStr) {
					t.Fatalf("wrapBootstrapErr(wsClose) = %q, want %q", wrapped.Error(), tc.wantStr)
				}
				if strings.Contains(wrapped.Error(), sentinel) {
					t.Fatalf("wrapBootstrapErr(wsClose) leaked peer sentinel: %q", wrapped.Error())
				}
			})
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

	t.Run("mapLendDialError_strips_broker_handshake_header_text", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer ln.Close()
		go func() {
			conn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			defer conn.Close()
			buf := make([]byte, 2048)
			_, _ = conn.Read(buf)
			_, _ = conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + sentinel + "\r\n\r\n"))
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, resp, rawErr := websocket.Dial(ctx, "ws://"+ln.Addr().String()+"/v1/lend", nil)
		if rawErr == nil {
			t.Fatal("expected websocket dial handshake error")
		}
		if !strings.Contains(rawErr.Error(), sentinel) {
			t.Fatalf("expected raw websocket.Dial error to carry broker header sentinel before sanitization, got %q", rawErr.Error())
		}
		mapped := mapLendDialError("caller", resp, rawErr, time.Now())
		if envelope.As(mapped).Code != envelope.CodeBrokerUnreachable {
			t.Fatalf("mapLendDialError code = %q, want %q", envelope.As(mapped).Code, envelope.CodeBrokerUnreachable)
		}
		if strings.Contains(mapped.Error(), sentinel) {
			t.Fatalf("mapLendDialError leaked broker header sentinel: %q", mapped.Error())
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

	t.Run("strict_JSON_Request_Grant_and_PathChoose_strip_peer_field_and_value_names", func(t *testing.T) {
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

		pub1, _, _ := ed25519.GenerateKey(rand.Reader)
		pub2, _, _ := ed25519.GenerateKey(rand.Reader)
		xPriv, _ := tunnel.GenerateX25519Keypair()
		baseReq := Request{
			Type:               msgTypeRequest,
			Version:            ProtocolVersion,
			RID:                "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			BrokerID:           "https://broker.example.test/slot",
			CallerPub:          pub1,
			RecipientPub:       pub2,
			CallerDataPub:      xPriv.PublicKey().Bytes(),
			RightsVersion:      RightsVersion,
			Rights:             Rights(sentinel),
			Platform:           PlatformFilterAll,
			Kind:               KindFilterAny,
			TTLSec:             60,
			Transport:          TransportAuto,
			OfferExpiresAtUnix: time.Now().Add(time.Minute).Unix(),
		}
		err = baseReq.Validate()
		if err == nil || envelope.As(err).Code != envelope.CodeInvalidInput || envelope.As(err).Message != "unknown lend rights" {
			t.Fatalf("Request.Validate(bad rights) = %v, want CodeInvalidInput(unknown lend rights)", err)
		}
		if strings.Contains(err.Error(), sentinel) {
			t.Fatalf("Request.Validate(bad rights) leaked sentinel: %q", err.Error())
		}

		baseReq.Rights = RightsInfo
		baseReq.Platform = PlatformFilter(sentinel)
		err = baseReq.Validate()
		if err == nil || envelope.As(err).Code != envelope.CodeInvalidInput || envelope.As(err).Message != "lend request invalid platform" {
			t.Fatalf("Request.Validate(bad platform) = %v, want CodeInvalidInput(lend request invalid platform)", err)
		}
		if strings.Contains(err.Error(), sentinel) {
			t.Fatalf("Request.Validate(bad platform) leaked sentinel: %q", err.Error())
		}

		baseReq.Platform = PlatformFilterAll
		baseReq.Kind = KindFilter(sentinel)
		err = baseReq.Validate()
		if err == nil || envelope.As(err).Code != envelope.CodeInvalidInput || envelope.As(err).Message != "lend request invalid kind" {
			t.Fatalf("Request.Validate(bad kind) = %v, want CodeInvalidInput(lend request invalid kind)", err)
		}
		if strings.Contains(err.Error(), sentinel) {
			t.Fatalf("Request.Validate(bad kind) leaked sentinel: %q", err.Error())
		}

		baseReq.Kind = KindFilterAny
		baseReq.Transport = TransportMode(sentinel)
		err = baseReq.Validate()
		if err == nil || envelope.As(err).Code != envelope.CodeInvalidInput || envelope.As(err).Message != "lend request invalid transport" {
			t.Fatalf("Request.Validate(bad transport) = %v, want CodeInvalidInput(lend request invalid transport)", err)
		}
		if strings.Contains(err.Error(), sentinel) {
			t.Fatalf("Request.Validate(bad transport) leaked sentinel: %q", err.Error())
		}

		badGrant := &Grant{
			Type:               msgTypeGrant,
			Version:            ProtocolVersion,
			RID:                baseReq.RID,
			HostPubKey:         pub1,
			DataRouteID:        "dr-1234567890",
			EffectiveTransport: TransportMode(sentinel),
		}
		_, err = verifyGrantTicketCommon(badGrant, msgTypeGrant, baseReq.CallerDataPub, TransportAuto, time.Now())
		if err == nil || envelope.As(err).Code != envelope.CodeApprovalBindingFailed || envelope.As(err).Message != "invalid effective_transport in grant" {
			t.Fatalf("verifyGrantTicketCommon(bad transport) = %v, want CodeApprovalBindingFailed(invalid effective_transport in grant)", err)
		}
		if strings.Contains(err.Error(), sentinel) {
			t.Fatalf("verifyGrantTicketCommon leaked sentinel: %q", err.Error())
		}
	})
}
