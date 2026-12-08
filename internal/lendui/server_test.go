package lendui_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/lendui"
	"github.com/loaful/device-slot/internal/tunnel"
)

func samplePrompt() lend.ConsentPrompt {
	return lend.ConsentPrompt{
		RID:               "0123456789abcdef0123456789abcdef",
		Broker:            "https://broker.example.test/slot",
		CallerFingerprint: "abcd1234ef567890",
		CallerLabel:       tunnel.UnverifiedRemoteCallerLabel,
		RequestedRights:   lend.RightsDebug,
		RequestedTTL:      15 * time.Minute,
		MaxGrantTTL:       15 * time.Minute,
		AdvisoryCommand:   `adb shell echo "<script>alert(1)</script>"`,
		OfferExpiresAt:    time.Now().Add(5 * time.Minute).UTC(),
		Devices: []lend.DeviceOption{
			{Serial: "USB-UNAUTH", State: "unauthorized", Model: "Pixel_8", TransportID: 5},
			{Serial: "USB-OFF", State: "offline", Model: "Pixel_7", TransportID: 6},
			{Serial: "USB-OK", State: "device", Model: "Pixel_9_Pro", TransportID: 7},
		},
	}
}

func assertSecurityHeaders(t *testing.T, resp *http.Response) {
	t.Helper()
	csp := resp.Header.Get("Content-Security-Policy")
	for _, want := range []string{
		"default-src 'none'",
		"script-src 'self'",
		"style-src 'self'",
		"connect-src 'self'",
		"frame-ancestors 'none'",
	} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP missing %q: %q", want, csp)
		}
	}
	if strings.Contains(csp, "unsafe-inline") {
		t.Errorf("CSP must not allow unsafe-inline: %q", csp)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	if got := resp.Header.Get("Referrer-Policy"); got != "no-referrer" {
		t.Errorf("Referrer-Policy = %q, want no-referrer", got)
	}
	if got := resp.Header.Get("X-Frame-Options"); got != "DENY" {
		t.Errorf("X-Frame-Options = %q, want DENY", got)
	}
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := resp.Header.Get("Set-Cookie"); got != "" {
		t.Errorf("unexpected Set-Cookie header: %q", got)
	}
	for k := range resp.Header {
		if strings.HasPrefix(strings.ToLower(k), "access-control-") {
			t.Errorf("unexpected CORS header %s: %q", k, resp.Header.Get(k))
		}
	}
}

func extractBootFromURL(t *testing.T, launchURL, wantHost string) string {
	t.Helper()
	prefix := "http://" + wantHost + "/#boot="
	if !strings.HasPrefix(launchURL, prefix) {
		t.Fatalf("launch URL %q does not start with %q", launchURL, prefix)
	}
	tok := strings.TrimPrefix(launchURL, prefix)
	raw, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil || len(raw) != 32 {
		t.Fatalf("boot token %q is not 256-bit base64url (len=%d err=%v)", tok, len(raw), err)
	}
	return tok
}

func exchangeBoot(t *testing.T, client *http.Client, srv *lendui.Server, bootTok string) string {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.Origin()+"/api/session", strings.NewReader(`{"boot":"`+bootTok+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", srv.Origin())
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	assertSecurityHeaders(t, resp)
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST /api/session status %d: %s", resp.StatusCode, body)
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(out.Token)
	if err != nil || len(raw) != 32 {
		t.Fatalf("session token %q is not 256-bit base64url", out.Token)
	}
	return out.Token
}

func doAuthedPOST(t *testing.T, client *http.Client, srv *lendui.Server, token, path, body string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.Origin()+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", srv.Origin())
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set(lendui.HeaderSessionToken, token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	assertSecurityHeaders(t, resp)
	return resp, raw
}

func TestLendUISecurityBoundaryFakeBrowser(t *testing.T) {
	srv, err := lendui.Start(lendui.Config{
		Prompt:           samplePrompt(),
		KeepAwakeDefault: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	if !strings.HasPrefix(srv.Host(), "127.0.0.1:") {
		t.Fatalf("unexpected bound host %q", srv.Host())
	}
	client := &http.Client{Timeout: 5 * time.Second}

	launchURL, err := srv.MintLaunchURL()
	if err != nil {
		t.Fatal(err)
	}
	bootTok := extractBootFromURL(t, launchURL, srv.Host())

	// 1. Static bootstrap assets are public, stateless, carry zero caller/device
	// secrets, and obey strict CSP & no-inline-script rules.
	for _, tc := range []struct {
		path string
		ct   string
	}{
		{"/", "text/html"},
		{"/app.js", "application/javascript"},
		{"/app.css", "text/css"},
	} {
		resp, err := client.Get(srv.Origin() + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		assertSecurityHeaders(t, resp)
		if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), tc.ct) {
			t.Fatalf("GET %s = %d ct=%q", tc.path, resp.StatusCode, resp.Header.Get("Content-Type"))
		}
		text := string(body)
		for _, secret := range []string{bootTok, "abcd1234ef567890", "USB-OK", "Pixel_9_Pro", "<script>alert(1)</script>"} {
			if strings.Contains(text, secret) {
				t.Fatalf("static asset %s leaked dynamic state %q", tc.path, secret)
			}
		}
		if tc.path == "/app.js" {
			for _, sink := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval("} {
				if strings.Contains(text, sink) {
					t.Fatalf("app.js uses unsafe DOM sink %q", sink)
				}
			}
		}
	}

	// 2. Wrong Host rejected on both static and API routes (DNS rebinding guard);
	// X-Forwarded-Host is ignored.
	for _, badHost := range []string{"localhost:80", "localhost:" + strings.Split(srv.Host(), ":")[1], "evil.test", "127.0.0.1", "[::1]:80"} {
		for _, p := range []string{"/", "/api/state"} {
			req, _ := http.NewRequest(http.MethodGet, srv.Origin()+p, nil)
			req.Host = badHost
			req.Header.Set("X-Forwarded-Host", srv.Host())
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			assertSecurityHeaders(t, resp)
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("bad Host %q on %s = %d, want 403", badHost, p, resp.StatusCode)
			}
		}
	}

	// 3. OPTIONS rejected with 405 and zero CORS headers.
	optReq, _ := http.NewRequest(http.MethodOptions, srv.Origin()+"/api/grant", nil)
	optReq.Header.Set("Origin", "https://evil.example")
	optResp, err := client.Do(optReq)
	if err != nil {
		t.Fatal(err)
	}
	optResp.Body.Close()
	assertSecurityHeaders(t, optResp)
	if optResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("OPTIONS = %d, want 405", optResp.StatusCode)
	}

	// 4. Single-use boot exchange + replay rejection.
	sessTok := exchangeBoot(t, client, srv, bootTok)
	replayResp, _ := doAuthedPOST(t, client, srv, "", "/api/session", `{"boot":"`+bootTok+`"}`)
	if replayResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("replayed #boot token = %d, want 401", replayResp.StatusCode)
	}

	// 5. Missing/wrong session token (and Cookie header alone) rejected on state & mutations.
	for _, p := range []string{"/api/state"} {
		req, _ := http.NewRequest(http.MethodGet, srv.Origin()+p, nil)
		req.Header.Set("Cookie", "session="+sessTok)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		assertSecurityHeaders(t, resp)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauthenticated GET %s = %d, want 401", p, resp.StatusCode)
		}
	}
	if resp, _ := doAuthedPOST(t, client, srv, "", "/api/deny", `{}`); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing token POST /api/deny = %d, want 401", resp.StatusCode)
	}
	if resp, _ := doAuthedPOST(t, client, srv, "wrong-token", "/api/deny", `{}`); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token POST /api/deny = %d, want 401", resp.StatusCode)
	}

	// 6. GET mutations rejected with 405 and zero side effects.
	for _, p := range []string{"/api/session", "/api/refresh", "/api/grant", "/api/deny", "/api/cancel", "/api/stop"} {
		req, _ := http.NewRequest(http.MethodGet, srv.Origin()+p, nil)
		req.Header.Set(lendui.HeaderSessionToken, sessTok)
		req.Header.Set("Origin", srv.Origin())
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		assertSecurityHeaders(t, resp)
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("GET %s = %d, want 405", p, resp.StatusCode)
		}
	}

	// 7. Cross-origin POST, missing Origin, wrong Sec-Fetch-Site, and non-JSON Content-Type rejected.
	badMutationCases := []struct {
		name   string
		origin string
		sfs    string
		ct     string
		want   int
	}{
		{"cross_origin", "https://evil.example", "same-origin", "application/json", http.StatusForbidden},
		{"missing_origin", "", "same-origin", "application/json", http.StatusForbidden},
		{"cross_site_fetch", srv.Origin(), "cross-site", "application/json", http.StatusForbidden},
		{"missing_sfs", srv.Origin(), "", "application/json", http.StatusForbidden},
		{"text_plain_ct", srv.Origin(), "same-origin", "text/plain", http.StatusUnsupportedMediaType},
		{"form_urlencoded_ct", srv.Origin(), "same-origin", "application/x-www-form-urlencoded", http.StatusUnsupportedMediaType},
	}
	for _, tc := range badMutationCases {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodPost, srv.Origin()+"/api/grant", strings.NewReader(`{"serial":"USB-OK","rights":"debug"}`))
			req.Header.Set(lendui.HeaderSessionToken, sessTok)
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.sfs != "" {
				req.Header.Set("Sec-Fetch-Site", tc.sfs)
			}
			if tc.ct != "" {
				req.Header.Set("Content-Type", tc.ct)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			assertSecurityHeaders(t, resp)
			if resp.StatusCode != tc.want {
				t.Fatalf("%s status = %d, want %d", tc.name, resp.StatusCode, tc.want)
			}
		})
	}

	// 8. Authenticated GET /api/state returns escaped JSON (< and > HTML-escaped) and still pending.
	stateReq, _ := http.NewRequest(http.MethodGet, srv.Origin()+"/api/state", nil)
	stateReq.Header.Set(lendui.HeaderSessionToken, sessTok)
	stateReq.Header.Set("Sec-Fetch-Site", "same-origin")
	stateResp, err := client.Do(stateReq)
	if err != nil {
		t.Fatal(err)
	}
	stateRaw, _ := io.ReadAll(stateResp.Body)
	stateResp.Body.Close()
	assertSecurityHeaders(t, stateResp)
	if stateResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/state = %d: %s", stateResp.StatusCode, stateRaw)
	}
	if strings.Contains(string(stateRaw), "<script>") {
		t.Fatalf("JSON response did not HTML-escape caller text: %s", stateRaw)
	}
	var snap lendui.StateSnapshot
	if err := json.Unmarshal(stateRaw, &snap); err != nil {
		t.Fatal(err)
	}
	if snap.Phase != lendui.PhasePending || snap.CallerLabel != tunnel.UnverifiedRemoteCallerLabel || snap.CallerFingerprint != "abcd1234ef567890" {
		t.Fatalf("unexpected state snapshot: %+v", snap)
	}

	// 9. Tab close / reload before Grant sends NOTHING; WaitDecision stays pending.
	shortCtx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	if _, err := srv.WaitDecision(shortCtx); err == nil {
		t.Fatal("WaitDecision returned without an explicit user action")
	}
}

func TestLendUILifecycleRefreshGrantTabCloseReopenStopAndCallerReleased(t *testing.T) {
	t.Run("refresh_grant_reopen_stop_and_post_close_invalidation", func(t *testing.T) {
		var (
			mu       sync.Mutex
			curDevs  = []lend.DeviceOption{{Serial: "USB-UNAUTH", State: "unauthorized", Model: "Pixel_9", TransportID: 5}}
			stopped  atomic.Bool
			stopDone = make(chan struct{})
		)
		prompt := samplePrompt()
		prompt.Devices = curDevs

		srv, err := lendui.Start(lendui.Config{
			Prompt:           prompt,
			KeepAwakeDefault: true,
			RefreshDevices: func(context.Context) ([]lend.DeviceOption, error) {
				mu.Lock()
				defer mu.Unlock()
				return append([]lend.DeviceOption(nil), curDevs...), nil
			},
			OnStop: func(context.Context) error {
				stopped.Store(true)
				close(stopDone)
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()

		client := &http.Client{Timeout: 5 * time.Second}
		url1, err := srv.MintLaunchURL()
		if err != nil {
			t.Fatal(err)
		}
		tok1 := exchangeBoot(t, client, srv, extractBootFromURL(t, url1, srv.Host()))

		// Fetch initial state to obtain the unauthorized device's selection_token.
		initReq, _ := http.NewRequest(http.MethodGet, srv.Origin()+"/api/state", nil)
		initReq.Header.Set(lendui.HeaderSessionToken, tok1)
		initResp, err := client.Do(initReq)
		if err != nil {
			t.Fatal(err)
		}
		var initSnap lendui.StateSnapshot
		_ = json.NewDecoder(initResp.Body).Decode(&initSnap)
		initResp.Body.Close()
		if len(initSnap.Devices) != 1 || initSnap.Devices[0].SelectionToken == "" {
			t.Fatalf("initial snapshot missing selection_token: %+v", initSnap)
		}
		unauthTok := initSnap.Devices[0].SelectionToken

		// Granting an unauthorized phone fails closed (409).
		if resp, _ := doAuthedPOST(t, client, srv, tok1, "/api/grant", `{"serial":"USB-UNAUTH","selection_token":"`+unauthTok+`","rights":"debug","keep_awake":true}`); resp.StatusCode != http.StatusConflict {
			t.Fatalf("grant unauthorized phone = %d, want 409", resp.StatusCode)
		}
		// Negative TTL fails closed (400).
		if resp, _ := doAuthedPOST(t, client, srv, tok1, "/api/grant", `{"serial":"USB-UNAUTH","selection_token":"`+unauthTok+`","rights":"debug","ttl_sec":-10}`); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("negative ttl = %d, want 400", resp.StatusCode)
		}

		// Owner authorizes phone (transport_id bumps 5 -> 9) and clicks Check Again.
		mu.Lock()
		curDevs = []lend.DeviceOption{{Serial: "USB-UNAUTH", State: "device", Model: "Pixel_9", TransportID: 9}}
		mu.Unlock()
		resp, raw := doAuthedPOST(t, client, srv, tok1, "/api/refresh", `{}`)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST /api/refresh = %d: %s", resp.StatusCode, raw)
		}
		var snap lendui.StateSnapshot
		if err := json.Unmarshal(raw, &snap); err != nil || len(snap.Devices) != 1 || !snap.Devices[0].Ready {
			t.Fatalf("refresh snapshot = %+v (%v)", snap, err)
		}
		if snap.Devices[0].SelectionToken == "" || snap.Devices[0].SelectionToken == unauthTok {
			t.Fatalf("selection_token did not rotate on authorize/transport change: old=%q new=%q", unauthTok, snap.Devices[0].SelectionToken)
		}

		// WaitDecision receives Grant with updated TransportID=9 and KeepAwake=true.
		decCh := make(chan lendui.Decision, 1)
		go func() {
			dec, derr := srv.WaitDecision(context.Background())
			if derr != nil {
				t.Errorf("WaitDecision: %v", derr)
				return
			}
			decCh <- dec
		}()
		resp, raw = doAuthedPOST(t, client, srv, tok1, "/api/grant", `{"serial":"USB-UNAUTH","selection_token":"`+snap.Devices[0].SelectionToken+`","rights":"debug","ttl_sec":300,"keep_awake":true}`)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST /api/grant = %d: %s", resp.StatusCode, raw)
		}
		dec := <-decCh
		if dec.Selection.Action != lend.ActionGrant || dec.Selection.Serial != "USB-UNAUTH" || dec.Selection.TransportID != 9 || dec.Selection.TTL != 5*time.Minute || !dec.KeepAwake {
			t.Fatalf("unexpected grant decision: %+v", dec)
		}

		// Worker activates lease -> page shows active state.
		now := time.Now().UTC()
		srv.SetActive(lend.ActiveLendInfo{
			LeaseID:   "sl-active-1",
			Serial:    "USB-UNAUTH",
			Model:     "Pixel_9",
			Fence:     3,
			Rights:    lend.RightsDebug,
			CallerFP:  prompt.CallerFingerprint,
			Broker:    prompt.Broker,
			StartedAt: now,
			ExpiresAt: now.Add(5 * time.Minute),
		}, lendui.KeepAwakeActive)

		// Tab closes after Grant -> reopen mints a fresh #boot= URL -> new session sees active countdown -> Stop revokes!
		url2, err := srv.MintLaunchURL()
		if err != nil {
			t.Fatal(err)
		}
		if url2 == url1 {
			t.Fatal("reopen minted identical #boot URL")
		}
		tok2 := exchangeBoot(t, client, srv, extractBootFromURL(t, url2, srv.Host()))

		stReq, _ := http.NewRequest(http.MethodGet, srv.Origin()+"/api/state", nil)
		stReq.Header.Set(lendui.HeaderSessionToken, tok2)
		stResp, err := client.Do(stReq)
		if err != nil {
			t.Fatal(err)
		}
		var activeSnap lendui.StateSnapshot
		_ = json.NewDecoder(stResp.Body).Decode(&activeSnap)
		stResp.Body.Close()
		if activeSnap.Phase != lendui.PhaseActive || activeSnap.Active == nil || activeSnap.Active.LeaseID != "sl-active-1" || !activeSnap.KeepAwakeActive {
			t.Fatalf("reopened active snapshot = %+v", activeSnap)
		}

		stopResp, stopRaw := doAuthedPOST(t, client, srv, tok2, "/api/stop", `{}`)
		if stopResp.StatusCode != http.StatusOK {
			t.Fatalf("POST /api/stop = %d: %s", stopResp.StatusCode, stopRaw)
		}
		<-stopDone
		if !stopped.Load() {
			t.Fatal("OnStop not called")
		}
		var endedSnap lendui.StateSnapshot
		_ = json.Unmarshal(stopRaw, &endedSnap)
		if endedSnap.Phase != lendui.PhaseEnded || endedSnap.TerminalCause != lend.CauseOwnerRevoked {
			t.Fatalf("post-stop snapshot = %+v", endedSnap)
		}

		// Close invalidates all tokens and closes the loopback listener.
		if err := srv.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := srv.MintLaunchURL(); err == nil {
			t.Fatal("MintLaunchURL succeeded after Close")
		}
		if _, err := client.Get(srv.Origin() + "/"); err == nil {
			t.Fatal("listener still accepting connections after Close")
		}
	})

	t.Run("caller_released_wakes_long_poll_and_delivery_wait", func(t *testing.T) {
		srv, err := lendui.Start(lendui.Config{Prompt: samplePrompt(), KeepAwakeDefault: false})
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()

		client := &http.Client{Timeout: 5 * time.Second}
		u, _ := srv.MintLaunchURL()
		tok := exchangeBoot(t, client, srv, extractBootFromURL(t, u, srv.Host()))

		now := time.Now().UTC()
		srv.SetActive(lend.ActiveLendInfo{
			LeaseID:   "sl-cr-1",
			Serial:    "USB-OK",
			Model:     "Pixel_9_Pro",
			Fence:     1,
			Rights:    lend.RightsDebug,
			StartedAt: now,
			ExpiresAt: now.Add(5 * time.Minute),
		}, lendui.KeepAwakeOff)

		// Read active version, then start long-poll ?wait_version=<v>.
		req1, _ := http.NewRequest(http.MethodGet, srv.Origin()+"/api/state", nil)
		req1.Header.Set(lendui.HeaderSessionToken, tok)
		r1, err := client.Do(req1)
		if err != nil {
			t.Fatal(err)
		}
		var s1 lendui.StateSnapshot
		_ = json.NewDecoder(r1.Body).Decode(&s1)
		r1.Body.Close()

		gotEnded := make(chan lendui.StateSnapshot, 1)
		go func() {
			req2, _ := http.NewRequest(http.MethodGet, srv.Origin()+"/api/state?wait_version="+jsonNumber(s1.Version), nil)
			req2.Header.Set(lendui.HeaderSessionToken, tok)
			r2, err := client.Do(req2)
			if err != nil {
				t.Errorf("long-poll: %v", err)
				return
			}
			var s2 lendui.StateSnapshot
			_ = json.NewDecoder(r2.Body).Decode(&s2)
			r2.Body.Close()
			gotEnded <- s2
		}()

		time.Sleep(40 * time.Millisecond)
		srv.SetEnded(lend.CauseCallerReleased, "caller released", time.Now().UTC())
		srv.WaitEndedDelivered(context.Background(), 2*time.Second)

		select {
		case s2 := <-gotEnded:
			if s2.Phase != lendui.PhaseEnded || s2.TerminalCause != lend.CauseCallerReleased {
				t.Fatalf("caller_released snapshot = %+v", s2)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("long-poll did not receive caller_released")
		}
	})

	t.Run("deny_and_cancel_actions", func(t *testing.T) {
		for _, tc := range []struct {
			path      string
			wantAct   lend.ConsentAction
			wantCause string
		}{
			{"/api/deny", lend.ActionDeny, "denied"},
			{"/api/cancel", lend.ActionCancel, "cancelled"},
		} {
			srv, err := lendui.Start(lendui.Config{Prompt: samplePrompt()})
			if err != nil {
				t.Fatal(err)
			}
			client := &http.Client{Timeout: 5 * time.Second}
			u, _ := srv.MintLaunchURL()
			tok := exchangeBoot(t, client, srv, extractBootFromURL(t, u, srv.Host()))
			resp, raw := doAuthedPOST(t, client, srv, tok, tc.path, `{}`)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s = %d: %s", tc.path, resp.StatusCode, raw)
			}
			dec, err := srv.WaitDecision(context.Background())
			if err != nil || dec.Selection.Action != tc.wantAct {
				t.Fatalf("%s decision = (%+v, %v), want %s", tc.path, dec, err, tc.wantAct)
			}
			var snap lendui.StateSnapshot
			_ = json.Unmarshal(raw, &snap)
			if snap.Phase != lendui.PhaseEnded || snap.TerminalCause != tc.wantCause {
				t.Fatalf("%s snapshot = %+v", tc.path, snap)
			}
			_ = srv.Close()
		}
	})
}

func TestLendUISelectionTokenPreventsHotPlugSwap(t *testing.T) {
	var (
		mu      sync.Mutex
		curDevs = []lend.DeviceOption{{Serial: "USB-SWAP", State: "device", Model: "Pixel_8", TransportID: 5}}
	)
	prompt := samplePrompt()
	prompt.Devices = append([]lend.DeviceOption(nil), curDevs...)

	srv, err := lendui.Start(lendui.Config{
		Prompt:           prompt,
		KeepAwakeDefault: true,
		RefreshDevices: func(context.Context) ([]lend.DeviceOption, error) {
			mu.Lock()
			defer mu.Unlock()
			return append([]lend.DeviceOption(nil), curDevs...), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	u, err := srv.MintLaunchURL()
	if err != nil {
		t.Fatal(err)
	}
	tok := exchangeBoot(t, client, srv, extractBootFromURL(t, u, srv.Host()))

	stReq, _ := http.NewRequest(http.MethodGet, srv.Origin()+"/api/state", nil)
	stReq.Header.Set(lendui.HeaderSessionToken, tok)
	stResp, err := client.Do(stReq)
	if err != nil {
		t.Fatal(err)
	}
	var snapA lendui.StateSnapshot
	_ = json.NewDecoder(stResp.Body).Decode(&snapA)
	stResp.Body.Close()
	if len(snapA.Devices) != 1 || snapA.Devices[0].SelectionToken == "" || snapA.Devices[0].TransportID != 5 {
		t.Fatalf("initial snapshot = %+v", snapA)
	}
	tokA := snapA.Devices[0].SelectionToken

	// Missing selection_token fails closed (400).
	if resp, _ := doAuthedPOST(t, client, srv, tok, "/api/grant", `{"serial":"USB-SWAP","rights":"debug","ttl_sec":300}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing selection_token = %d, want 400", resp.StatusCode)
	}

	// Device is swapped behind the same serial (transport_id 5 -> 12, model changes).
	mu.Lock()
	curDevs = []lend.DeviceOption{{Serial: "USB-SWAP", State: "device", Model: "Pixel_9_Pro", TransportID: 12}}
	mu.Unlock()
	refResp, refRaw := doAuthedPOST(t, client, srv, tok, "/api/refresh", `{}`)
	if refResp.StatusCode != http.StatusOK {
		t.Fatalf("refresh = %d: %s", refResp.StatusCode, refRaw)
	}
	var snapB lendui.StateSnapshot
	_ = json.Unmarshal(refRaw, &snapB)
	if len(snapB.Devices) != 1 || snapB.Devices[0].SelectionToken == "" || snapB.Devices[0].SelectionToken == tokA {
		t.Fatalf("swapped device token did not change: old=%q new=%+v", tokA, snapB.Devices)
	}
	tokB := snapB.Devices[0].SelectionToken

	// Stale selection_token from pre-swap device must be rejected with 409 + fresh state.
	staleResp, staleRaw := doAuthedPOST(t, client, srv, tok, "/api/grant", `{"serial":"USB-SWAP","selection_token":"`+tokA+`","rights":"debug","ttl_sec":300}`)
	if staleResp.StatusCode != http.StatusConflict {
		t.Fatalf("stale selection_token grant = %d: %s, want 409", staleResp.StatusCode, staleRaw)
	}
	var conflictBody struct {
		Error string               `json:"error"`
		State lendui.StateSnapshot `json:"state"`
	}
	if err := json.Unmarshal(staleRaw, &conflictBody); err != nil || len(conflictBody.State.Devices) != 1 || conflictBody.State.Devices[0].SelectionToken != tokB {
		t.Fatalf("409 conflict payload = %s (%v)", staleRaw, err)
	}
	shortCtx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if _, err := srv.WaitDecision(shortCtx); err == nil {
		t.Fatal("stale selection_token unexpectedly produced a Grant decision")
	}

	// Stable refresh keeps the same selection_token.
	refResp2, refRaw2 := doAuthedPOST(t, client, srv, tok, "/api/refresh", `{}`)
	if refResp2.StatusCode != http.StatusOK {
		t.Fatalf("second refresh = %d", refResp2.StatusCode)
	}
	var snapB2 lendui.StateSnapshot
	_ = json.Unmarshal(refRaw2, &snapB2)
	if len(snapB2.Devices) != 1 || snapB2.Devices[0].SelectionToken != tokB {
		t.Fatalf("stable refresh changed token: got %q want %q", snapB2.Devices[0].SelectionToken, tokB)
	}

	// Re-confirmed grant with the fresh token succeeds and pins TransportID=12.
	decCh := make(chan lendui.Decision, 1)
	go func() {
		dec, derr := srv.WaitDecision(context.Background())
		if derr != nil {
			t.Errorf("WaitDecision: %v", derr)
			return
		}
		decCh <- dec
	}()
	okResp, okRaw := doAuthedPOST(t, client, srv, tok, "/api/grant", `{"serial":"USB-SWAP","selection_token":"`+tokB+`","rights":"debug","ttl_sec":300,"keep_awake":false}`)
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("fresh token grant = %d: %s", okResp.StatusCode, okRaw)
	}
	dec := <-decCh
	if dec.Selection.Action != lend.ActionGrant || dec.Selection.Serial != "USB-SWAP" || dec.Selection.TransportID != 12 {
		t.Fatalf("grant decision = %+v, want TransportID=12", dec)
	}
}

func TestLendUIKeepAwakeStatusUpdates(t *testing.T) {
	srv, err := lendui.Start(lendui.Config{Prompt: samplePrompt(), KeepAwakeDefault: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	u, _ := srv.MintLaunchURL()
	tok := exchangeBoot(t, client, srv, extractBootFromURL(t, u, srv.Host()))

	now := time.Now().UTC()
	srv.SetActive(lend.ActiveLendInfo{
		LeaseID:   "sl-ka-1",
		Serial:    "USB-OK",
		Model:     "Pixel_9_Pro",
		Fence:     2,
		Rights:    lend.RightsDebug,
		StartedAt: now,
		ExpiresAt: now.Add(5 * time.Minute),
	}, lendui.KeepAwakeStarting)

	fetchState := func(waitVer uint64) lendui.StateSnapshot {
		t.Helper()
		url := srv.Origin() + "/api/state"
		if waitVer > 0 {
			url += "?wait_version=" + jsonNumber(waitVer)
		}
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		req.Header.Set(lendui.HeaderSessionToken, tok)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var s lendui.StateSnapshot
		if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}

	s0 := fetchState(0)
	if s0.KeepAwakeActive || s0.KeepAwakeStatus != lendui.KeepAwakeStarting {
		t.Fatalf("starting keep-awake snapshot = %+v", s0)
	}

	nextCh := make(chan lendui.StateSnapshot, 1)
	go func() { nextCh <- fetchState(s0.Version) }()
	time.Sleep(30 * time.Millisecond)
	srv.SetKeepAwakeState(true, lendui.KeepAwakeActive)
	s1 := <-nextCh
	if !s1.KeepAwakeActive || s1.KeepAwakeStatus != lendui.KeepAwakeActive {
		t.Fatalf("active keep-awake snapshot = %+v", s1)
	}

	go func() { nextCh <- fetchState(s1.Version) }()
	time.Sleep(30 * time.Millisecond)
	srv.SetKeepAwakeState(false, lendui.KeepAwakeEnded)
	s2 := <-nextCh
	if s2.Phase != lendui.PhaseActive || s2.KeepAwakeActive || s2.KeepAwakeStatus != lendui.KeepAwakeEnded {
		t.Fatalf("ended keep-awake snapshot = %+v", s2)
	}

	go func() { nextCh <- fetchState(s2.Version) }()
	time.Sleep(30 * time.Millisecond)
	srv.SetKeepAwakeState(false, lendui.KeepAwakeUnavailable)
	s3 := <-nextCh
	if s3.Phase != lendui.PhaseActive || s3.KeepAwakeActive || s3.KeepAwakeStatus != lendui.KeepAwakeUnavailable {
		t.Fatalf("unavailable keep-awake snapshot = %+v", s3)
	}
}

// TestLendUIAppJSClientBehavior executes the real assets/app.js in a minimal
// DOM + fetch sandbox under Node.js (when available) to verify client-side
// regressions: S1 hot-plug selection invalidation (no silent auto-reselect),
// S3 transient poll failure keeping view-active + Stop + retry recovery, and
// S5 truthful keep-awake ended/unavailable status rendering.
func TestLendUIAppJSClientBehavior(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH; skipping app.js client execution test")
	}
	appJSPath, err := filepath.Abs(filepath.Join("assets", "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	harness := `
const fs = require("fs");
const vm = require("vm");
const assert = require("assert");

const code = fs.readFileSync(process.argv[1], "utf8");

function makeElement(id) {
  return {
    id,
    hidden: false,
    disabled: false,
    checked: false,
    textContent: "",
    className: "",
    type: "",
    name: "",
    value: "",
    children: [],
    listeners: {},
    focused: false,
    get firstChild() { return this.children[0] || null; },
    appendChild(child) { this.children.push(child); return child; },
    removeChild(child) {
      const idx = this.children.indexOf(child);
      if (idx >= 0) this.children.splice(idx, 1);
      return child;
    },
    addEventListener(ev, fn) {
      (this.listeners[ev] = this.listeners[ev] || []).push(fn);
    },
    click() {
      for (const fn of (this.listeners.click || [])) fn();
    },
    dispatch(ev) {
      for (const fn of (this.listeners[ev] || [])) fn();
    },
    focus() { this.focused = true; }
  };
}

const ids = [
  "caller-badge", "view-loading", "view-auth-error", "view-pending", "view-granting",
  "view-active", "view-ended", "meta-caller", "meta-fp", "meta-broker", "meta-rights",
  "meta-deadline", "advisory-block", "meta-advisory", "discovery-error", "device-list",
  "device-empty", "picker-status", "btn-refresh", "keep-awake", "keep-awake-desc",
  "consent-text", "action-error", "btn-cancel", "btn-deny", "btn-grant",
  "btn-stop-granting", "active-countdown", "active-until", "active-device", "active-fp",
  "active-rights", "active-lease", "active-keep-awake", "active-error", "btn-stop",
  "ended-heading", "ended-summary", "ended-meta", "ended-device", "ended-cause", "ended-at"
];
const elements = {};
for (const id of ids) elements[id] = makeElement(id);

const basePending = {
  version: 1,
  phase: "pending",
  now_unix: 1700000000,
  caller_label: "[UNVERIFIED REMOTE CALLER]",
  caller_fingerprint: "abcd1234ef567890",
  broker: "https://broker.example.test/slot",
  requested_rights: "debug",
  requested_ttl_sec: 300,
  max_grant_ttl_sec: 300,
  effective_ttl_sec: 300,
  keep_awake_default: true,
  keep_awake_active: false,
  keep_awake_status: "off",
  devices: [{
    serial: "USB-1",
    state: "device",
    model: "Pixel_8",
    display_name: "Pixel_8",
    transport_id: 5,
    selection_token: "tok-a",
    ready: true
  }]
};

const activeStartingKA = {
  ...basePending,
  version: 5,
  phase: "active",
  keep_awake_active: false,
  keep_awake_status: "starting",
  active: {
    lease_id: "sl-1",
    serial: "USB-1",
    model: "Pixel_9",
    fence: 2,
    rights: "debug",
    started_at: "2026-01-01T00:00:00Z",
    expires_at: "2026-01-01T00:05:00Z",
    expires_unix: 1700000300,
    ttl_sec: 300
  }
};

const activeEndedKA = {
  ...activeStartingKA,
  version: 6,
  keep_awake_status: "ended"
};

const activeUnavailKA = {
  ...activeEndedKA,
  version: 7,
  keep_awake_status: "unavailable"
};

const endedCallerReleased = {
  ...activeUnavailKA,
  version: 8,
  phase: "ended",
  terminal_cause: "caller_released",
  ended_at: "2026-01-01T00:01:00Z"
};

let stateQueue = [
  { ok: true, body: basePending },
  // Background long-poll 1: swapped device behind same serial -> clears selection!
  { ok: true, body: { ...basePending, version: 2, devices: [{ serial: "USB-1", state: "device", model: "Pixel_9", display_name: "Pixel_9", transport_id: 12, selection_token: "tok-b", ready: true }] } },
  // Background long-poll 2: empty list, then plugged back in -> must NOT auto-select!
  { ok: true, body: { ...basePending, version: 3, devices: [] } },
  { ok: true, body: { ...basePending, version: 4, devices: [{ serial: "USB-1", state: "device", model: "Pixel_9", display_name: "Pixel_9", transport_id: 12, selection_token: "tok-b", ready: true }] } },
  // After Grant, poll sees active with keep_awake_status=starting first
  { ok: true, body: activeStartingKA },
  // Then keep_awake_status=ended
  { ok: true, body: activeEndedKA },
  // Transient network failure while active -> MUST stay on view-active with Stop enabled!
  { failNetwork: true },
  // Retry recovers with keep_awake_status=unavailable
  { ok: true, body: activeUnavailKA },
  // Final confirmed server terminal snapshot: caller_released
  { ok: true, body: endedCallerReleased }
];

let grantPayloads = [];
let scheduled = [];
let nextTimerId = 1;
let bootSeq = 0;

function jsonResp(status, body) {
  return {
    ok: status >= 200 && status < 300,
    status,
    json: async () => body
  };
}

let stage = "init";
let sawTransientErrorOnActive = false;
let sawEndedKAText = false;
let sawUnavailKAText = false;

const sandbox = {
  console,
  Date,
  Math,
  JSON,
  Error,
  RegExp,
  String,
  Number,
  Boolean,
  encodeURIComponent,
  AbortController: class { constructor() { this.signal = { aborted: false }; } abort() { this.signal.aborted = true; } },
  setTimeout(fn) { const id = nextTimerId++; scheduled.push({ id, fn }); return id; },
  clearTimeout() {},
  setInterval() { return nextTimerId++; },
  clearInterval() {},
  document: {
    readyState: "complete",
    getElementById: (id) => elements[id],
    createElement: () => makeElement(""),
    addEventListener() {}
  },
  window: {
    location: { hash: "#boot=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", pathname: "/" },
    history: { replaceState() {} }
  },
  fetch: async (url, opts) => {
    if (url === "/api/session") {
      bootSeq++;
      return jsonResp(200, { token: "sess-token-1" });
    }
    if (url === "/api/grant") {
      const payload = JSON.parse(opts.body);
      grantPayloads.push(payload);
      return jsonResp(200, { ...basePending, version: 4, phase: "granting" });
    }
    if (url.startsWith("/api/state")) {
      const next = stateQueue.shift();
      if (!next) throw new Error("unexpected extra /api/state call");
      if (next.failNetwork) {
        throw new TypeError("Failed to fetch");
      }
      return jsonResp(200, next.body);
    }
    return jsonResp(200, basePending);
  }
};

async function flushMicrotasks() {
  for (let i = 0; i < 15; i++) await Promise.resolve();
}

async function runNextTimer() {
  assert(scheduled.length > 0, "expected scheduled timer");
  const t = scheduled.shift();
  t.fn();
  await flushMicrotasks();
}

(async () => {
  vm.runInNewContext(code, sandbox);
  await flushMicrotasks();

  // After boot + initial state (v1) + immediate poll tick (v2 swapped device):
  // v1 auto-selected tok-a; v2 swapped to tok-b -> selection MUST be cleared and Grant disabled!
  assert.strictEqual(bootSeq, 1, "expected 1 session boot");
  assert.strictEqual(elements["view-pending"].hidden, false, "expected pending view");
  assert.strictEqual(elements["btn-grant"].disabled, true, "Grant must be disabled after identity swap");
  assert(elements["picker-status"].textContent.includes("Selected phone changed"), "expected change warning, got: " + elements["picker-status"].textContent);

  // Poll v3 (empty) then v4 (single ready phone returns) -> MUST still NOT auto-select!
  await runNextTimer(); // v3
  assert.strictEqual(elements["btn-grant"].disabled, true, "Grant disabled when empty");
  await runNextTimer(); // v4
  assert.strictEqual(elements["btn-grant"].disabled, true, "Grant must NOT auto-select replacement after unplug/replug");

  // Explicitly select the replacement phone radio -> Grant enables and sends tok-b!
  const radio = elements["device-list"].children[0].children[0];
  radio.checked = true;
  radio.dispatch("change");
  assert.strictEqual(elements["btn-grant"].disabled, false, "Grant enabled after explicit re-selection");
  elements["btn-grant"].click();
  await flushMicrotasks();
  assert.strictEqual(grantPayloads.length, 1, "expected 1 grant POST");
  assert.strictEqual(grantPayloads[0].selection_token, "tok-b", "grant must send fresh selection_token");

  // Poll v5: active with keep_awake_status=starting (before caffeinate start ack)
  await runNextTimer();
  assert.strictEqual(elements["view-active"].hidden, false, "expected view-active");
  assert(elements["active-keep-awake"].textContent.includes("Starting"), "expected Starting keep-awake text, got: " + elements["active-keep-awake"].textContent);

  // Poll v6: active with keep_awake_status=ended
  await runNextTimer();
  assert(elements["active-keep-awake"].textContent.includes("Ended"), "expected Ended keep-awake text, got: " + elements["active-keep-awake"].textContent);
  sawEndedKAText = true;

  // Poll next: transient network error -> MUST keep view-active visible, view-ended hidden, Stop enabled, inline warning shown!
  await runNextTimer();
  assert.strictEqual(elements["view-active"].hidden, false, "view-active must stay visible on transient error");
  assert.strictEqual(elements["view-ended"].hidden, true, "view-ended must stay hidden on transient error");
  assert.strictEqual(elements["btn-stop"].disabled, false, "Stop button must remain enabled on transient error");
  assert.strictEqual(elements["active-error"].hidden, false, "inline retry warning must be visible");
  assert(elements["active-error"].textContent.includes("retrying"), "expected retry message, got: " + elements["active-error"].textContent);
  sawTransientErrorOnActive = true;

  // Retry succeeds with keep_awake_status=unavailable -> clears active-error & shows Unavailable!
  await runNextTimer();
  assert.strictEqual(elements["active-error"].hidden, true, "active-error must clear after poll recovery");
  assert(elements["active-keep-awake"].textContent.includes("Unavailable"), "expected Unavailable keep-awake text, got: " + elements["active-keep-awake"].textContent);
  sawUnavailKAText = true;

  // Final poll: confirmed caller_released -> transitions cleanly to view-ended!
  await runNextTimer();
  assert.strictEqual(elements["view-ended"].hidden, false, "expected view-ended after confirmed caller_released");
  assert.strictEqual(elements["ended-heading"].textContent, "Caller released");
  assert(sawEndedKAText && sawTransientErrorOnActive && sawUnavailKAText);
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`
	cmd := exec.Command(nodePath, "-e", harness, appJSPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("app.js behavior harness failed: %v\n%s", err, out)
	}
}

func jsonNumber(v uint64) string {
	b, _ := json.Marshal(v)
	return string(bytes.TrimSpace(b))
}
