package lendui_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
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
		{"/tokens.css", "text/css"},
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
			if strings.Contains(text, "—") {
				t.Fatalf("app.js contains em-dash")
			}
		}
		if tc.path == "/" {
			if strings.Contains(text, "—") {
				t.Fatalf("index.html contains em-dash")
			}
		}
		if tc.path == "/app.css" {
			if !strings.Contains(text, "color-scheme: light dark") {
				t.Fatalf("app.css missing color-scheme: light dark")
			}
			if strings.Contains(text, "transition: all") {
				t.Fatalf("app.css must not use transition: all")
			}
			if !strings.Contains(text, "prefers-reduced-motion: reduce") {
				t.Fatalf("app.css must honor prefers-reduced-motion: reduce")
			}
		}
		if tc.path == "/tokens.css" {
			if !strings.Contains(text, "color-scheme: light dark") {
				t.Fatalf("tokens.css missing color-scheme: light dark")
			}
			if !strings.Contains(text, "prefers-color-scheme: dark") || !strings.Contains(text, `:not([data-theme="light"])`) {
				t.Fatalf("tokens.css must follow the OS into dark except on a page pinned to light")
			}
			if strings.Contains(text, "—") {
				t.Fatalf("tokens.css contains em-dash")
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

		// Owner authorizes phone (transport_id bumps 5 -> 9) and the page refreshes.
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

func TestLendUIConnectingPhaseSecurityAndTransitions(t *testing.T) {
	// Invalid InitialPhase fails closed.
	if _, err := lendui.Start(lendui.Config{InitialPhase: "bogus"}); err == nil {
		t.Fatal("expected error for invalid InitialPhase")
	}

	t.Run("strict_readonly_connecting_409_and_set_pending_transition", func(t *testing.T) {
		// Even if Prompt is accidentally passed alongside PhaseConnecting, Start must ignore it until SetPending.
		srv, err := lendui.Start(lendui.Config{
			InitialPhase:     lendui.PhaseConnecting,
			Prompt:           samplePrompt(),
			KeepAwakeDefault: true,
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

		req, _ := http.NewRequest(http.MethodGet, srv.Origin()+"/api/state", nil)
		req.Header.Set(lendui.HeaderSessionToken, tok)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var snap lendui.StateSnapshot
		if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()

		if snap.Phase != lendui.PhaseConnecting {
			t.Fatalf("initial phase = %q, want connecting", snap.Phase)
		}
		if len(snap.Devices) != 0 || snap.CallerLabel != "" || snap.CallerFingerprint != "" || snap.Broker != "" || snap.RequestedRights != "" || snap.AdvisoryCommand != "" || snap.Active != nil {
			t.Fatalf("connecting snapshot leaked pre-auth data: %+v", snap)
		}

		// /api/grant (empty or populated), /api/deny, /api/refresh, /api/stop MUST all fail closed with 409 Conflict.
		for _, tc := range []struct {
			path string
			body string
		}{
			{"/api/grant", `{}`},
			{"/api/grant", `{"serial":"USB-OK","selection_token":"tok","rights":"debug","ttl_sec":300}`},
			{"/api/deny", `{}`},
			{"/api/refresh", `{}`},
			{"/api/stop", `{}`},
		} {
			r, raw := doAuthedPOST(t, client, srv, tok, tc.path, tc.body)
			if r.StatusCode != http.StatusConflict {
				t.Fatalf("POST %s (%s) during connecting = %d (%s), want 409 Conflict", tc.path, tc.body, r.StatusCode, raw)
			}
		}

		// Long-poll wakes cleanly when SetPending transitions connecting -> pending.
		type pollRes struct {
			snap lendui.StateSnapshot
			err  error
		}
		pollCh := make(chan pollRes, 1)
		go func() {
			preq, _ := http.NewRequest(http.MethodGet, srv.Origin()+"/api/state?wait_version="+jsonNumber(snap.Version), nil)
			preq.Header.Set(lendui.HeaderSessionToken, tok)
			presp, perr := client.Do(preq)
			if perr != nil {
				pollCh <- pollRes{err: perr}
				return
			}
			defer presp.Body.Close()
			var ps lendui.StateSnapshot
			if derr := json.NewDecoder(presp.Body).Decode(&ps); derr != nil {
				pollCh <- pollRes{err: derr}
				return
			}
			pollCh <- pollRes{snap: ps}
		}()

		time.Sleep(30 * time.Millisecond)
		if !srv.SetPending(samplePrompt()) {
			t.Fatal("SetPending returned false from connecting")
		}
		select {
		case res := <-pollCh:
			if res.err != nil {
				t.Fatalf("long-poll after SetPending: %v", res.err)
			}
			if res.snap.Phase != lendui.PhasePending || len(res.snap.Devices) != 3 || res.snap.CallerFingerprint != "abcd1234ef567890" {
				t.Fatalf("unexpected pending snapshot after SetPending: %+v", res.snap)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for connecting -> pending transition")
		}
	})

	t.Run("cancel_during_connecting_aborts_and_blocks_set_pending", func(t *testing.T) {
		var cancelled atomic.Bool
		srv, err := lendui.Start(lendui.Config{
			InitialPhase: lendui.PhaseConnecting,
			OnCancel:     func() { cancelled.Store(true) },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()

		client := &http.Client{Timeout: 5 * time.Second}
		u, _ := srv.MintLaunchURL()
		tok := exchangeBoot(t, client, srv, extractBootFromURL(t, u, srv.Host()))

		r, raw := doAuthedPOST(t, client, srv, tok, "/api/cancel", `{}`)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("POST /api/cancel during connecting = %d: %s", r.StatusCode, raw)
		}
		var snap lendui.StateSnapshot
		if err := json.Unmarshal(raw, &snap); err != nil {
			t.Fatal(err)
		}
		if snap.Phase != lendui.PhaseEnded || snap.TerminalCause != "cancelled" {
			t.Fatalf("cancel connecting snapshot = %+v, want ended/cancelled", snap)
		}
		if !cancelled.Load() {
			t.Fatal("OnCancel was not invoked")
		}
		if srv.SetPending(samplePrompt()) {
			t.Fatal("SetPending must return false after cancel during connecting")
		}
	})

	t.Run("fast_pre_picker_ended_waits_for_opening_boot_tab", func(t *testing.T) {
		srv, err := lendui.Start(lendui.Config{InitialPhase: lendui.PhaseConnecting})
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()

		u, err := srv.MintLaunchURL()
		if err != nil {
			t.Fatal(err)
		}
		// Failure occurs BEFORE the browser has exchanged #boot= (0 sessions, 1 pending boot).
		srv.SetEnded("broker_unreachable", "dial broker failed", time.Now().UTC())

		waitDone := make(chan struct{})
		go func() {
			srv.WaitEndedDelivered(context.Background(), 2*time.Second)
			close(waitDone)
		}()

		// Confirm WaitEndedDelivered holds while the browser is still launching.
		select {
		case <-waitDone:
			t.Fatal("WaitEndedDelivered returned before pending boot tab observed ended")
		case <-time.After(60 * time.Millisecond):
		}

		client := &http.Client{Timeout: 5 * time.Second}
		tok := exchangeBoot(t, client, srv, extractBootFromURL(t, u, srv.Host()))
		req, _ := http.NewRequest(http.MethodGet, srv.Origin()+"/api/state", nil)
		req.Header.Set(lendui.HeaderSessionToken, tok)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var snap lendui.StateSnapshot
		if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if snap.Phase != lendui.PhaseEnded || snap.TerminalCause != "broker_unreachable" || snap.OfferExpiresAt != "" {
			t.Fatalf("pre-picker ended snapshot = %+v", snap)
		}

		select {
		case <-waitDone:
		case <-time.After(1 * time.Second):
			t.Fatal("WaitEndedDelivered did not unblock after ended was observed")
		}
	})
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
	harness := fakePageJS(t) + `
const fs = require("fs");
const vm = require("vm");
const assert = require("assert");

const code = fs.readFileSync(process.argv[1], "utf8");

const elements = {};
for (const id of PAGE_IDS) elements[id] = makeElement(id);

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
let pendingPollDeferred = null;

function deferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}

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
  navigator: ZH_NAVIGATOR,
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
  setTimeout(fn, ms) { const id = nextTimerId++; scheduled.push({ id, fn, ms }); return id; },
  clearTimeout() {},
  setInterval() { return nextTimerId++; },
  clearInterval() {},
  document: {
    readyState: "complete",
    documentElement: { lang: "zh-CN" },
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
    if (url === "/api/state") {
      const next = stateQueue.shift();
      if (!next) throw new Error("unexpected extra initial /api/state call");
      return jsonResp(200, next.body);
    }
    if (url.startsWith("/api/state?wait_version=")) {
      pendingPollDeferred = deferred();
      return pendingPollDeferred.promise;
    }
    return jsonResp(200, basePending);
  }
};

async function flushMicrotasks() {
  for (let i = 0; i < 15; i++) await Promise.resolve();
}

async function deliverNextPoll() {
  assert(pendingPollDeferred !== null, "expected an in-flight long-poll chained immediately");
  const d = pendingPollDeferred;
  pendingPollDeferred = null;
  const next = stateQueue.shift();
  if (!next) throw new Error("unexpected extra /api/state call");
  if (next.failNetwork) {
    d.reject(new TypeError("Failed to fetch"));
  } else {
    d.resolve(jsonResp(200, next.body));
  }
  await flushMicrotasks();
}

async function runNextTimer() {
  assert(scheduled.length > 0, "expected scheduled backoff timer");
  const t = scheduled.shift();
  t.fn();
  await flushMicrotasks();
}

(async () => {
  vm.runInNewContext(code, sandbox);
  await flushMicrotasks();
  // Deliver background long-poll 1 (swapped device behind same serial -> clears selection).
  await deliverNextPoll();
  assert.strictEqual(scheduled.length, 0, "successful long-poll must chain immediately without setTimeout");

  // The page speaks the browser's language: Chinese here, then English after the toggle.
  assert.strictEqual(bootSeq, 1, "expected 1 session boot");
  assert.strictEqual(sandbox.document.documentElement.lang, "zh-CN", "expected the browser's zh-CN");
  assert.strictEqual(elements["view-pending"].hidden, false, "expected pending view");
  assert.strictEqual(elements["btn-grant"].disabled, true, "Grant must be disabled after identity swap");
  assert(elements["picker-status"].textContent.includes("设备变了"), "expected zh change warning, got: " + elements["picker-status"].textContent);

  elements["btn-lang-en"].click();
  assert.strictEqual(sandbox.document.documentElement.lang, "en", "expected en after toggle");
  assert(elements["picker-status"].textContent.includes("Device changed"), "expected change warning, got: " + elements["picker-status"].textContent);

  // Poll v3 (empty) then v4 (single ready phone returns) -> MUST still NOT auto-select!
  await deliverNextPoll(); // v3
  assert.strictEqual(scheduled.length, 0, "v3 poll must chain immediately without setTimeout");
  assert.strictEqual(elements["btn-grant"].disabled, true, "Grant disabled when empty");
  await deliverNextPoll(); // v4
  assert.strictEqual(scheduled.length, 0, "v4 poll must chain immediately without setTimeout");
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
  await deliverNextPoll();
  assert.strictEqual(elements["view-active"].hidden, false, "expected view-active");
  assert(elements["active-keep-awake"].textContent.includes("Starting"), "expected Starting keep-awake text, got: " + elements["active-keep-awake"].textContent);

  // Poll v6: active with keep_awake_status=ended
  await deliverNextPoll();
  assert(elements["active-keep-awake"].textContent.includes("No longer prevented"), "expected ended keep-awake text, got: " + elements["active-keep-awake"].textContent);
  assert.strictEqual(elements["active-awake-warn"].hidden, false, "a Mac that may sleep must be said on the page");
  sawEndedKAText = true;

  // Poll next: transient network error -> MUST keep view-active visible, view-ended hidden, Stop enabled, inline warning shown, AND schedule setTimeout backoff!
  await deliverNextPoll();
  assert.strictEqual(scheduled.length, 1, "error branch must schedule setTimeout backoff");
  assert.strictEqual(scheduled[0].ms, 500, "initial error backoff must be 500ms");
  assert.strictEqual(elements["view-active"].hidden, false, "view-active must stay visible on transient error");
  assert.strictEqual(elements["view-ended"].hidden, true, "view-ended must stay hidden on transient error");
  assert.strictEqual(elements["btn-stop"].disabled, false, "Stop button must remain enabled on transient error");
  assert.strictEqual(elements["active-error"].hidden, false, "inline retry warning must be visible");
  assert(elements["active-error"].textContent.includes("retrying"), "expected retry message, got: " + elements["active-error"].textContent);
  sawTransientErrorOnActive = true;

  // Retry succeeds with keep_awake_status=unavailable -> clears active-error & shows Unavailable!
  await runNextTimer();
  await deliverNextPoll();
  assert.strictEqual(scheduled.length, 0, "recovered poll must chain immediately without setTimeout");
  assert.strictEqual(elements["active-error"].hidden, true, "active-error must clear after poll recovery");
  assert(elements["active-keep-awake"].textContent.includes("Could not prevent"), "expected unavailable keep-awake text, got: " + elements["active-keep-awake"].textContent);
  sawUnavailKAText = true;

  // Final poll: confirmed caller_released -> transitions cleanly to view-ended!
  await deliverNextPoll();
  assert.strictEqual(elements["view-ended"].hidden, false, "expected view-ended after confirmed caller_released");
  assert.strictEqual(elements["ended-heading"].textContent, "Pixel 9 was returned");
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

// TestLendUIAppJSI18nAndStrictActionLocks exercises assets/app.js under Node.js
// across connecting -> pending -> granting -> active -> ended to prove:
//  1. The page speaks the browser's language, and a live zh/en switch keeps the
//     picked device, the keep-awake choice and any request in flight.
//  2. An action in flight locks every conflicting control and sends one POST on
//     a double click, unlocks on error, and survives concurrent long-polls.
//  3. The background device refresh locks nothing, never overlaps itself, and
//     never puts an older device list back on screen.
func TestLendUIAppJSI18nAndStrictActionLocks(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH; skipping app.js i18n/locking harness")
	}
	appJSPath, err := filepath.Abs(filepath.Join("assets", "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	harness := fakePageJS(t) + `
const fs = require("fs");
const vm = require("vm");
const assert = require("assert");

const code = fs.readFileSync(process.argv[1], "utf8");


function jsonResp(status, body) {
  return { ok: status >= 200 && status < 300, status, json: async () => body };
}

function deferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}

async function flush() {
  for (let i = 0; i < 20; i++) await Promise.resolve();
}

function makeMemoryStorage(initial) {
  const map = new Map(Object.entries(initial || {}));
  return {
    getItem: (k) => (map.has(k) ? map.get(k) : null),
    setItem: (k, v) => { map.set(k, String(v)); },
    removeItem: (k) => { map.delete(k); },
    _map: map
  };
}

function bootHarness(fetchImpl, opts) {
  opts = opts || {};
  const body = { id: "__body__" };
  const document = {
    readyState: "complete",
    documentElement: { lang: "zh-CN" },
    body,
    activeElement: body,
    getElementById: (id) => elements[id],
    createElement: () => makeElement("", document),
    addEventListener() {}
  };
  const elements = {};
  for (const id of PAGE_IDS) elements[id] = makeElement(id, document);
  const scheduled = [];
  const intervals = new Map();
  let nextTimerId = 1;
  const sessionStorage = opts.sessionStorage || makeMemoryStorage();
  const sandbox = {
    console, Date, Math, JSON, Error, RegExp, String, Number, Boolean, encodeURIComponent,
    navigator: opts.navigator || ZH_NAVIGATOR,
    AbortController: class { constructor() { this.signal = { aborted: false }; } abort() { this.signal.aborted = true; } },
    setTimeout(fn) { const id = nextTimerId++; scheduled.push({ id, fn }); return id; },
    clearTimeout() {},
    setInterval(fn, ms) { const id = nextTimerId++; intervals.set(id, { id, fn, ms }); return id; },
    clearInterval(id) { intervals.delete(id); },
    document,
    window: {
      location: { hash: opts.hash !== undefined ? opts.hash : "#boot=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", pathname: "/" },
      history: { replaceState() {} },
      sessionStorage
    },
    fetch: fetchImpl
  };
  vm.runInNewContext(code, sandbox);
  return {
    elements,
    document,
    scheduled,
    intervals,
    sessionStorage,
    async runTimer() {
      assert(scheduled.length > 0, "expected scheduled timer");
      const t = scheduled.shift();
      t.fn();
      await flush();
    },
    async runInterval(ms) {
      for (const entry of intervals.values()) {
        if (ms === undefined || entry.ms === ms) {
          entry.fn();
          await flush();
          return;
        }
      }
      throw new Error("expected active interval for ms=" + ms);
    }
  };
}

const CONNECTING_SNAP = {
  version: 1,
  phase: "connecting",
  now_unix: 1700000000,
  keep_awake_default: true,
  keep_awake_status: "off",
  devices: []
};

const PENDING_SNAP = {
  version: 2,
  phase: "pending",
  now_unix: 1700000000,
  caller_label: "[UNVERIFIED REMOTE CALLER]",
  caller_fingerprint: "abcd1234ef567890",
  broker: "https://broker.example.test/slot",
  requested_rights: "debug",
  requested_ttl_sec: 300,
  max_grant_ttl_sec: 300,
  effective_ttl_sec: 300,
  advisory_command: "adb shell echo hi",
  keep_awake_default: true,
  keep_awake_active: false,
  keep_awake_status: "off",
  devices: [
    { serial: "USB-1", state: "device", model: "Pixel_9", display_name: "Pixel_9", transport_id: 1, selection_token: "tok-1", ready: true },
    { serial: "USB-2", state: "device", model: "Pixel_8", display_name: "Pixel_8", transport_id: 2, selection_token: "tok-2", ready: true },
    { serial: "USB-3", state: "unauthorized", model: "Pixel_7", display_name: "Pixel_7", transport_id: 3, selection_token: "tok-3", ready: false }
  ]
};

const GRANTING_SNAP = { ...PENDING_SNAP, version: 4, phase: "granting" };

const ACTIVE_SNAP = {
  ...PENDING_SNAP,
  version: 5,
  phase: "active",
  keep_awake_active: true,
  keep_awake_status: "active",
  active: {
    lease_id: "sl-1",
    serial: "USB-2",
    model: "Pixel_8",
    fence: 3,
    rights: "debug",
    started_at: "2026-01-01T00:00:00Z",
    expires_at: "2026-01-01T00:05:00Z",
    expires_unix: 1700000300,
    ttl_sec: 300
  }
};

const ENDED_STOPPED = {
  ...ACTIVE_SNAP,
  version: 7,
  phase: "ended",
  terminal_cause: "owner_revoked",
  ended_at: "2026-01-01T00:01:00Z"
};

function assertAllPendingControlsLocked(elements, contextMsg) {
  assert.strictEqual(elements["view-pending"].getAttribute("aria-busy"), "true", contextMsg + ": view-pending aria-busy");
  for (const id of ["btn-deny", "btn-grant", "keep-awake"]) {
    assert.strictEqual(elements[id].disabled, true, contextMsg + ": " + id + " must be disabled");
  }
  const rows = elements["device-list"].children;
  assert(rows.length === 3, contextMsg + ": expected 3 device rows");
  for (let i = 0; i < rows.length; i++) {
    assert.strictEqual(rows[i].children[0].disabled, true, contextMsg + ": radio[" + i + "] must be disabled");
  }
}

function assertPendingControlsUnlockedWithSelection(elements, contextMsg) {
  assert.strictEqual(elements["view-pending"].getAttribute("aria-busy"), "false", contextMsg + ": view-pending aria-busy false");
  for (const id of ["btn-deny", "btn-grant", "keep-awake"]) {
    assert.strictEqual(elements[id].disabled, false, contextMsg + ": " + id + " must be enabled");
  }
  const rows = elements["device-list"].children;
  assert.strictEqual(rows[0].children[0].disabled, false, contextMsg + ": ready radio[0] enabled");
  assert.strictEqual(rows[1].children[0].disabled, false, contextMsg + ": ready radio[1] enabled");
  assert.strictEqual(rows[2].children[0].disabled, true, contextMsg + ": unauthorized radio[2] stays disabled");
}

(async () => {
  // === Scenario A: Full single-page lifecycle + zh/en live switching + strict locks on cancel/deny/grant/stop ===
  const postCounts = { "/api/refresh": 0, "/api/deny": 0, "/api/cancel": 0, "/api/grant": 0, "/api/stop": 0 };
  let inflight = {};
  let nextPollDeferred = null;

  const h = bootHarness(async (url) => {
    if (url === "/api/session") return jsonResp(200, { token: "tok-sess" });
    if (url === "/api/state") {
      return jsonResp(200, CONNECTING_SNAP);
    }
    if (url.startsWith("/api/state?wait_version=")) {
      nextPollDeferred = deferred();
      return nextPollDeferred.promise;
    }
    if (Object.prototype.hasOwnProperty.call(postCounts, url)) {
      postCounts[url]++;
      inflight[url] = deferred();
      return inflight[url].promise;
    }
    throw new Error("unexpected fetch " + url);
  });

  await flush();

  // 1. Connecting view: the browser's zh-CN.
  assert.strictEqual(h.document.documentElement.lang, "zh-CN");
  assert.strictEqual(h.elements["view-connecting"].hidden, false);
  assert.strictEqual(h.elements["view-connecting"].getAttribute("aria-busy"), "true");
  assert.strictEqual(h.elements["connecting-heading"].textContent, "正在连接对方");

  // Connecting Cancel: locks button, sends at most 1 POST on double-click, re-enables on error.
  h.elements["btn-cancel-connecting"].click();
  h.elements["btn-cancel-connecting"].click();
  assert.strictEqual(postCounts["/api/cancel"], 1, "double-click cancel-connecting must send 1 POST");
  assert.strictEqual(h.elements["btn-cancel-connecting"].disabled, true);
  assert.strictEqual(h.elements["btn-cancel-connecting"].textContent, "正在取消");
  // Live language toggle while cancel-connecting is in flight updates label without unlocking!
  h.elements["btn-lang-en"].click();
  assert.strictEqual(h.elements["btn-cancel-connecting"].textContent, "Cancelling");
  assert.strictEqual(h.elements["btn-cancel-connecting"].disabled, true);
  h.elements["btn-lang-zh"].click();
  // Fail cancel-connecting -> re-enables cleanly.
  inflight["/api/cancel"].resolve(jsonResp(500, { error: "temp cancel fail" }));
  await flush();
  assert.strictEqual(h.elements["btn-cancel-connecting"].disabled, false);
  assert.strictEqual(h.elements["connecting-error"].hidden, false);

  // 2. Long-poll delivers connecting -> pending in the SAME single page!
  nextPollDeferred.resolve(jsonResp(200, PENDING_SNAP));
  await flush();
  assert.strictEqual(h.elements["view-pending"].hidden, false);
  assert.strictEqual(h.elements["view-connecting"].hidden, true);

  // Select second ready phone (USB-2) and uncheck keep-awake.
  const radio1 = h.elements["device-list"].children[1].children[0];
  radio1.checked = true;
  radio1.dispatch("change");
  h.elements["keep-awake"].checked = false;
  h.elements["keep-awake"].dispatch("change");
  assertPendingControlsUnlockedWithSelection(h.elements, "after selecting USB-2");
  assert.strictEqual(h.elements["btn-grant"].textContent, "借出 Pixel 8");

  // Live toggle zh -> en preserves selected phone (USB-2), unchecked keep-awake, and protocol identifiers verbatim!
  h.elements["btn-lang-en"].click();
  assert.strictEqual(h.document.documentElement.lang, "en");
  assert.strictEqual(h.elements["meta-fp"].textContent, "abcd1234ef567890");
  assert.strictEqual(h.elements["meta-broker"].textContent, "https://broker.example.test/slot");
  assert.strictEqual(h.elements["meta-advisory"].textContent, "adb shell echo hi");
  assert.strictEqual(h.elements["keep-awake"].checked, false, "keep-awake choice preserved across toggle");
  assert.strictEqual(h.elements["device-list"].children[1].children[0].checked, true, "selected phone preserved across toggle");
  assert.strictEqual(h.elements["btn-grant"].textContent, "Lend Pixel 8");
  h.elements["btn-lang-zh"].click();
  assert.strictEqual(h.elements["keep-awake"].checked, false);
  assert.strictEqual(h.elements["device-list"].children[1].children[0].checked, true);

  // 3. Background refresh in flight: nothing locks, it never overlaps itself, and an error leaves the page as it was.
  await h.runInterval(2500);
  await h.runInterval(2500);
  assert.strictEqual(postCounts["/api/refresh"], 1, "a refresh in flight must not start another");
  assertPendingControlsUnlockedWithSelection(h.elements, "during background refresh");
  inflight["/api/refresh"].resolve(jsonResp(500, { error: "adb busy" }));
  await flush();
  assertPendingControlsUnlockedWithSelection(h.elements, "after refresh error");

  // 4. Deny in-flight: locks ALL controls, sends 1 POST on double-click, re-enables cleanly on error.
  h.elements["btn-deny"].click();
  assertAllPendingControlsLocked(h.elements, "during deny");
  assert.strictEqual(h.elements["btn-deny"].textContent, "正在拒绝");
  h.elements["btn-deny"].click();
  h.elements["btn-grant"].click();
  await h.runInterval(2500);
  assert.strictEqual(postCounts["/api/refresh"], 1, "no refresh may start while an action is in flight");
  assert.strictEqual(postCounts["/api/deny"], 1);
  assert.strictEqual(postCounts["/api/grant"], 0);
  inflight["/api/deny"].resolve(jsonResp(500, { error: "deny temp fail" }));
  await flush();
  assertPendingControlsUnlockedWithSelection(h.elements, "after deny error");
  assert.strictEqual(h.elements["action-error"].hidden, false);

  // 5. Grant in-flight: locks ALL controls, immune to concurrent pending long-poll, double-click sends 1 POST, error re-enables, success transitions to granting.
  h.elements["btn-grant"].click();
  assertAllPendingControlsLocked(h.elements, "during grant");
  assert.strictEqual(h.elements["btn-grant"].textContent, "正在借出");
  h.elements["btn-grant"].click();
  h.elements["btn-deny"].click();
  assert.strictEqual(postCounts["/api/grant"], 1);
  // Concurrent long-poll delivers another pending snapshot -> MUST stay locked while grant is in flight!
  assert.strictEqual(h.scheduled.length, 0, "successful long-poll must chain immediately without setTimeout");
  nextPollDeferred.resolve(jsonResp(200, { ...PENDING_SNAP, version: 3 }));
  await flush();
  assertAllPendingControlsLocked(h.elements, "during grant after concurrent pending long-poll");
  // Resolve grant -> granting view with aria-busy=true and spinner.
  inflight["/api/grant"].resolve(jsonResp(200, GRANTING_SNAP));
  await flush();
  assert.strictEqual(h.elements["view-granting"].hidden, false);
  assert.strictEqual(h.elements["view-granting"].getAttribute("aria-busy"), "true");

  // Stop from view-granting fails -> shows error in #granting-error and re-enables button.
  h.elements["btn-stop-granting"].click();
  h.elements["btn-stop-granting"].click();
  assert.strictEqual(postCounts["/api/stop"], 1);
  assert.strictEqual(h.elements["btn-stop-granting"].disabled, true);
  assert.strictEqual(h.elements["btn-stop-granting"].textContent, "正在收回");
  inflight["/api/stop"].resolve(jsonResp(500, { error: "stop failed during granting" }));
  await flush();
  assert.strictEqual(h.elements["btn-stop-granting"].disabled, false);
  assert.strictEqual(h.elements["granting-error"].hidden, false);
  assert(h.elements["granting-error"].textContent.includes("stop failed during granting"));

  // 6. Long-poll transitions granting -> active; Stop in active locks & resists concurrent active long-poll.
  assert.strictEqual(h.scheduled.length, 0, "granting long-poll must chain immediately without setTimeout");
  nextPollDeferred.resolve(jsonResp(200, ACTIVE_SNAP));
  await flush();
  assert.strictEqual(h.elements["view-active"].hidden, false);
  assert.strictEqual(h.elements["view-active"].getAttribute("aria-busy"), "false");
  assert.strictEqual(h.elements["active-fp"].textContent, "abcd1234ef567890");
  assert.strictEqual(h.elements["active-lease"].textContent, "sl-1，第 3 次");

  h.elements["btn-stop"].click();
  h.elements["btn-stop"].click();
  assert.strictEqual(postCounts["/api/stop"], 2);
  assert.strictEqual(h.elements["view-active"].getAttribute("aria-busy"), "true");
  assert.strictEqual(h.elements["btn-stop"].disabled, true);
  assert.strictEqual(h.elements["btn-stop"].textContent, "正在收回");
  // Concurrent active long-poll MUST NOT prematurely unlock Stop!
  assert.strictEqual(h.scheduled.length, 0, "active long-poll must chain immediately without setTimeout");
  nextPollDeferred.resolve(jsonResp(200, { ...ACTIVE_SNAP, version: 6 }));
  await flush();
  assert.strictEqual(h.elements["btn-stop"].disabled, true, "Stop must stay locked across concurrent active poll");

  // Resolve Stop -> ended view.
  inflight["/api/stop"].resolve(jsonResp(200, ENDED_STOPPED));
  await flush();
  assert.strictEqual(h.elements["view-ended"].hidden, false);
  assert.strictEqual(h.elements["ended-heading"].textContent, "已收回 Pixel 8");
  assert(h.elements["ended-summary"].textContent.includes("借出了 1 分钟"), h.elements["ended-summary"].textContent);
  h.elements["btn-lang-en"].click();
  assert.strictEqual(h.elements["ended-heading"].textContent, "You took back Pixel 8");
  assert.strictEqual(h.elements["ended-cause"].textContent, "owner_revoked");

  // === Scenario B: Direct connecting -> ended (broker_unreachable) says what failed in plain words ===
  const errH = bootHarness(async (url) => {
    if (url === "/api/session") return jsonResp(200, { token: "tok-err" });
    if (url.startsWith("/api/state")) {
      return jsonResp(200, {
        version: 2,
        phase: "ended",
        now_unix: 1700000000,
        devices: [],
        terminal_cause: "broker_unreachable",
        terminal_detail: "dial tcp 127.0.0.1:9999: connection refused",
        ended_at: "2026-01-01T00:00:05Z"
      });
    }
    throw new Error("unexpected " + url);
  });
  await flush();
  assert.strictEqual(errH.elements["view-ended"].hidden, false);
  assert.strictEqual(errH.elements["ended-heading"].textContent, "连不上中继服务");
  assert.strictEqual(errH.elements["ended-detail"].hidden, false);
  errH.elements["btn-lang-en"].click();
  assert.strictEqual(errH.elements["ended-heading"].textContent, "Could not reach the relay service");

  // === Scenario C: Connecting -> cancelled says nothing was lent ===
  const cancelConnH = bootHarness(async (url) => {
    if (url === "/api/session") return jsonResp(200, { token: "tok-c" });
    if (url === "/api/state") return jsonResp(200, { version: 1, phase: "connecting", now_unix: 1700000000, devices: [] });
    if (url.startsWith("/api/state?wait_version=")) return new Promise(() => {});
    if (url === "/api/cancel") {
      return jsonResp(200, { version: 2, phase: "ended", now_unix: 1700000001, devices: [], terminal_cause: "cancelled", ended_at: "2026-01-01T00:00:01Z" });
    }
    throw new Error("unexpected " + url);
  });
  await flush();
  cancelConnH.elements["btn-cancel-connecting"].click();
  await flush();
  assert.strictEqual(cancelConnH.elements["view-ended"].hidden, false);
  assert.strictEqual(cancelConnH.elements["ended-heading"].textContent, "已取消");
  assert(cancelConnH.elements["ended-summary"].textContent.startsWith("没有借出任何设备"));

  // === Scenario D: Stop 409 carrying ended state transitions immediately & stale lower version never regresses ===
  let stalePoll = null;
  const raceH = bootHarness(async (url) => {
    if (url === "/api/session") return jsonResp(200, { token: "tok-r" });
    if (url === "/api/state") return jsonResp(200, { ...ACTIVE_SNAP, version: 5 });
    if (url.startsWith("/api/state?wait_version=")) {
      stalePoll = deferred();
      return stalePoll.promise;
    }
    if (url === "/api/stop") {
      return jsonResp(409, { error: "already ended", state: { ...ENDED_STOPPED, version: 6 } });
    }
    throw new Error("unexpected " + url);
  });
  await flush();
  raceH.elements["btn-stop"].click();
  await flush();
  assert.strictEqual(raceH.elements["view-ended"].hidden, false, "409 with ended state must transition to ended");
  // Resolve the stale in-flight poll with older version 5 -> MUST NOT regress view back to active!
  stalePoll.resolve(jsonResp(200, { ...ACTIVE_SNAP, version: 5 }));
  await flush();
  assert.strictEqual(raceH.elements["view-ended"].hidden, false, "stale lower version must not regress ended view");
  assert.strictEqual(raceH.elements["view-active"].hidden, true);

  // === Scenario E (S1): the owner can decide while a slow device refresh is still running ===
  let autoRefreshDef = null;
  let autoDenyCount = 0;
  const autoH = bootHarness(async (url) => {
    if (url === "/api/session") return jsonResp(200, { token: "tok-auto" });
    if (url === "/api/state") return jsonResp(200, { ...PENDING_SNAP, version: 2 });
    if (url.startsWith("/api/state?wait_version=")) return new Promise(() => {});
    if (url === "/api/refresh") {
      autoRefreshDef = deferred();
      return autoRefreshDef.promise;
    }
    if (url === "/api/deny") {
      autoDenyCount++;
      return jsonResp(200, { ...PENDING_SNAP, version: 4, phase: "ended", terminal_cause: "denied" });
    }
    throw new Error("unexpected " + url);
  });
  await flush();
  await autoH.runInterval(2500);
  autoH.elements["btn-deny"].click();
  await flush();
  assert.strictEqual(autoDenyCount, 1, "Deny must go out while a refresh is running");
  assert.strictEqual(autoH.elements["view-ended"].hidden, false);
  autoRefreshDef.resolve(jsonResp(409, { error: "request is no longer pending", state: { ...PENDING_SNAP, version: 3 } }));
  await flush();
  assert.strictEqual(autoH.elements["view-ended"].hidden, false, "a late refresh must not bring the request back");

  // === Scenario F (S2): a refresh that answers with an older version never replaces a newer list ===
  let s2Poll = null;
  let s2Refresh = null;
  const staleActH = bootHarness(async (url) => {
    if (url === "/api/session") return jsonResp(200, { token: "tok-s2" });
    if (url === "/api/state") return jsonResp(200, { ...PENDING_SNAP, version: 2 });
    if (url.startsWith("/api/state?wait_version=")) {
      s2Poll = deferred();
      return s2Poll.promise;
    }
    if (url === "/api/refresh") {
      s2Refresh = deferred();
      return s2Refresh.promise;
    }
    throw new Error("unexpected " + url);
  });
  await flush();
  staleActH.elements["device-list"].children[1].children[0].checked = true;
  staleActH.elements["device-list"].children[1].children[0].dispatch("change");
  await staleActH.runInterval(2500);
  s2Poll.resolve(jsonResp(200, { ...PENDING_SNAP, version: 4 }));
  await flush();
  s2Refresh.resolve(jsonResp(200, { ...PENDING_SNAP, version: 3, devices: [] }));
  await flush();
  assert.strictEqual(staleActH.elements["device-list"].children.length, 3, "a stale empty list must be discarded");
  assertPendingControlsUnlockedWithSelection(staleActH.elements, "S2 after stale v3 response");

  // S8: the notice that the picked device changed outlives a stale refresh.
  await staleActH.runInterval(2500);
  s2Poll.resolve(jsonResp(200, {
    ...PENDING_SNAP,
    version: 5,
    devices: [
      PENDING_SNAP.devices[0],
      { ...PENDING_SNAP.devices[1], selection_token: "tok-2-swapped" },
      PENDING_SNAP.devices[2]
    ]
  }));
  await flush();
  s2Refresh.resolve(jsonResp(200, { ...PENDING_SNAP, version: 4 }));
  await flush();
  assert(staleActH.elements["picker-status"].textContent.includes("设备变了"), "S8: stale refresh must keep the device-change notice");
  assert.strictEqual(staleActH.elements["btn-grant"].disabled, true, "S8: a swapped device must be picked again");

  // === Scenario G (S3): Language toggle after 401 keeps auth-error; late 401 after Ended never replaces Ended ===
  let s3Poll = null;
  const authLossH = bootHarness(async (url) => {
    if (url === "/api/session") return jsonResp(200, { token: "tok-s3a" });
    if (url === "/api/state") return jsonResp(200, { ...PENDING_SNAP, version: 2 });
    if (url.startsWith("/api/state?wait_version=")) {
      s3Poll = deferred();
      return s3Poll.promise;
    }
    throw new Error("unexpected " + url);
  });
  await flush();
  assert.strictEqual(authLossH.elements["view-pending"].hidden, false);
  s3Poll.resolve(jsonResp(401, { error: "unauthorized" }));
  await flush();
  assert.strictEqual(authLossH.elements["view-auth-error"].hidden, false);
  assert.strictEqual(authLossH.elements["view-pending"].hidden, true);
  authLossH.elements["btn-lang-en"].click();
  assert.strictEqual(authLossH.elements["view-auth-error"].hidden, false, "lang toggle after 401 must keep auth-error visible");
  assert.strictEqual(authLossH.elements["view-pending"].hidden, true, "lang toggle after 401 must not restore stale picker");
  assert.strictEqual(authLossH.elements["auth-error-heading"].textContent, "This page is no longer valid");

  let late401Poll = null;
  let late401Signal = null;
  const termPollH = bootHarness(async (url, opts) => {
    if (url === "/api/session") return jsonResp(200, { token: "tok-s3b" });
    if (url === "/api/state") return jsonResp(200, { ...ACTIVE_SNAP, version: 5 });
    if (url.startsWith("/api/state?wait_version=")) {
      late401Signal = opts && opts.signal;
      late401Poll = deferred();
      return late401Poll.promise;
    }
    if (url === "/api/stop") {
      return jsonResp(200, { ...ENDED_STOPPED, version: 6 });
    }
    throw new Error("unexpected " + url);
  });
  await flush();
  termPollH.elements["btn-stop"].click();
  await flush();
  assert.strictEqual(termPollH.elements["view-ended"].hidden, false);
  assert.strictEqual(late401Signal && late401Signal.aborted, true, "accepting terminal snapshot must abort outstanding poll");
  // Even if the in-flight poll still settles with 401, Ended MUST stay visible!
  late401Poll.resolve(jsonResp(401, { error: "session invalidated" }));
  await flush();
  assert.strictEqual(termPollH.elements["view-ended"].hidden, false, "late 401 poll must not replace confirmed Ended view");
  assert.strictEqual(termPollH.elements["view-auth-error"].hidden, true);

  // === Scenario H (S4): Stopping during granting (never Active) says nothing was lent ===
  const grantStopH = bootHarness(async (url) => {
    if (url === "/api/session") return jsonResp(200, { token: "tok-s4" });
    if (url === "/api/state") return jsonResp(200, { ...GRANTING_SNAP, version: 4 });
    if (url.startsWith("/api/state?wait_version=")) return new Promise(() => {});
    if (url === "/api/stop") {
      return jsonResp(200, {
        ...PENDING_SNAP,
        version: 5,
        phase: "ended",
        terminal_cause: "owner_revoked",
        ended_at: "2026-01-01T00:00:10Z"
      });
    }
    throw new Error("unexpected " + url);
  });
  await flush();
  assert.strictEqual(grantStopH.elements["view-granting"].hidden, false);
  grantStopH.elements["btn-stop-granting"].click();
  await flush();
  assert.strictEqual(grantStopH.elements["view-ended"].hidden, false);
  assert.strictEqual(grantStopH.elements["ended-heading"].textContent, "已停止，没有借出设备");

  // === Scenario I (S5): Explicit failed cause uses localized heading/summary in zh and en + optional raw detail ===
  const failedH = bootHarness(async (url) => {
    if (url === "/api/session") return jsonResp(200, { token: "tok-s5" });
    if (url.startsWith("/api/state")) {
      return jsonResp(200, {
        version: 2,
        phase: "ended",
        now_unix: 1700000000,
        devices: [],
        terminal_cause: "failed",
        terminal_detail: "unexpected transport EOF",
        ended_at: "2026-01-01T00:00:09Z"
      });
    }
    throw new Error("unexpected " + url);
  });
  await flush();
  assert.strictEqual(failedH.elements["view-ended"].hidden, false);
  assert.strictEqual(failedH.elements["ended-heading"].textContent, "借出失败");
  assert(failedH.elements["ended-summary"].textContent.includes("没有完成"), "failed summary must be localized zh, got: " + failedH.elements["ended-summary"].textContent);
  assert.strictEqual(failedH.elements["ended-details"].open, true, "the only place that names the reason must be open");
  assert.strictEqual(failedH.elements["ended-detail"].hidden, false, "raw diagnostic must remain visible in ended-detail");
  assert.strictEqual(failedH.elements["ended-detail"].textContent, "unexpected transport EOF");
  assert.strictEqual(failedH.elements["ended-cause"].textContent, "failed");
  failedH.elements["btn-lang-en"].click();
  assert.strictEqual(failedH.elements["ended-heading"].textContent, "Lending failed");
  assert(failedH.elements["ended-summary"].textContent.includes("could not be completed"), "failed summary must be localized en");
  assert.strictEqual(failedH.elements["ended-detail"].textContent, "unexpected transport EOF");
  assert.strictEqual(failedH.elements["ended-cause"].textContent, "failed");

  // === Scenario J (S6): Poll 401 arriving BEFORE in-flight Stop 200 Ended MUST still show confirmed Ended ===
  let s6Poll = null;
  let s6Stop = null;
  const s6H = bootHarness(async (url) => {
    if (url === "/api/session") return jsonResp(200, { token: "tok-s6" });
    if (url === "/api/state") return jsonResp(200, { ...ACTIVE_SNAP, version: 5 });
    if (url.startsWith("/api/state?wait_version=")) {
      s6Poll = deferred();
      return s6Poll.promise;
    }
    if (url === "/api/stop") {
      s6Stop = deferred();
      return s6Stop.promise;
    }
    throw new Error("unexpected " + url);
  });
  await flush();
  s6H.elements["btn-stop"].click();
  // Poll 401 arrives FIRST while Stop is still in flight
  s6Poll.resolve(jsonResp(401, { error: "session invalidated" }));
  await flush();
  assert.strictEqual(s6H.elements["view-auth-error"].hidden, false);
  // Stop 200 with confirmed terminal Ended arrives SECOND -> MUST supersede auth-error!
  s6Stop.resolve(jsonResp(200, { ...ENDED_STOPPED, version: 6 }));
  await flush();
  assert.strictEqual(s6H.elements["view-ended"].hidden, false, "S6: confirmed terminal Stop response must replace racing poll 401");
  assert.strictEqual(s6H.elements["view-auth-error"].hidden, true);
  s6H.elements["btn-lang-en"].click();
  assert.strictEqual(s6H.elements["view-ended"].hidden, false, "S6: lang toggle on recovered Ended view must keep Ended visible");
  assert.strictEqual(s6H.elements["ended-heading"].textContent, "You took back Pixel 8");

  // === Scenario K (S7): a background refresh keeps keyboard focus where it was ===
  let s7Refresh = null;
  const s7H = bootHarness(async (url) => {
    if (url === "/api/session") return jsonResp(200, { token: "tok-s7" });
    if (url === "/api/state") return jsonResp(200, { ...PENDING_SNAP, version: 2 });
    if (url.startsWith("/api/state?wait_version=")) return new Promise(() => {});
    if (url === "/api/refresh") {
      s7Refresh = deferred();
      return s7Refresh.promise;
    }
    throw new Error("unexpected " + url);
  });
  await flush();
  // K1: Focus on #keep-awake is never disturbed.
  s7H.elements["keep-awake"].focus();
  await s7H.runInterval(2500);
  assert.strictEqual(s7H.document.activeElement, s7H.elements["keep-awake"]);
  s7Refresh.resolve(jsonResp(200, { ...PENDING_SNAP, version: 3 }));
  await flush();
  assert.strictEqual(s7H.document.activeElement, s7H.elements["keep-awake"], "S7: focus must stay on #keep-awake");

  // K2: Focused device radio (USB-2, tok-2) survives DOM rebuild with identical identity token.
  const radioUSB2 = s7H.elements["device-list"].children[1].children[0];
  radioUSB2.focus();
  assert.strictEqual(s7H.document.activeElement, radioUSB2);
  await s7H.runInterval(2500);
  // Rebuild device DOM by changing unrelated USB-3 state while keeping USB-2 + tok-2 intact.
  s7Refresh.resolve(jsonResp(200, {
    ...PENDING_SNAP,
    version: 4,
    devices: [
      PENDING_SNAP.devices[0],
      PENDING_SNAP.devices[1],
      { ...PENDING_SNAP.devices[2], state: "offline" }
    ]
  }));
  await flush();
  const rebuiltUSB2 = s7H.elements["device-list"].children[1].children[0];
  assert.notStrictEqual(rebuiltUSB2, radioUSB2, "DOM should have rebuilt device list");
  assert.strictEqual(s7H.document.activeElement, rebuiltUSB2, "S7: focus must move to the rebuilt radio matching same serial + selection_token");

  // K3: Focused radio whose selection_token changed (swapped phone!) MUST NOT receive restored focus.
  await s7H.runInterval(2500);
  s7Refresh.resolve(jsonResp(200, {
    ...PENDING_SNAP,
    version: 5,
    devices: [
      PENDING_SNAP.devices[0],
      { ...PENDING_SNAP.devices[1], selection_token: "tok-2-different" },
      PENDING_SNAP.devices[2]
    ]
  }));
  await flush();
  assert.strictEqual(s7H.document.activeElement, s7H.document.body, "S7: must not restore focus to a swapped device with different selection_token");

  // K4: If the user explicitly moved focus to another control (#btn-lang-en) during auto-refresh, do NOT steal focus back.
  s7H.elements["keep-awake"].focus();
  await s7H.runInterval(2500);
  s7H.elements["btn-lang-en"].focus();
  assert.strictEqual(s7H.document.activeElement, s7H.elements["btn-lang-en"]);
  s7Refresh.resolve(jsonResp(200, { ...PENDING_SNAP, version: 6 }));
  await flush();
  assert.strictEqual(s7H.document.activeElement, s7H.elements["btn-lang-en"], "S7: must not yank focus away if user moved focus during auto-refresh");

  // === An English browser reads English without touching the switch ===
  const enH = bootHarness(async (url) => {
    if (url === "/api/session") return jsonResp(200, { token: "tok-en" });
    if (url === "/api/state") return jsonResp(200, CONNECTING_SNAP);
    return new Promise(() => {});
  }, { navigator: { languages: ["en-US", "zh-CN"] } });
  await flush();
  assert.strictEqual(enH.document.documentElement.lang, "en");
  assert.strictEqual(enH.elements["connecting-heading"].textContent, "Connecting to the borrower");

  // === Scenario L: Same-tab reload recovery via sessionStorage (pending + active + 401/ended cleanup + empty tab rejection) ===
  // L1: Initial boot stores session token in sessionStorage; reloading the same tab (empty hash, same storage)
  //     skips /api/session and restores the live active view with Stop button.
  const sharedStorage = makeMemoryStorage();
  let l1BootCalls = 0;
  let l1StateTok = "";
  const l1Init = bootHarness(async (url, req) => {
    if (url === "/api/session") {
      l1BootCalls++;
      return jsonResp(200, { token: "tok-reload-1" });
    }
    if (url === "/api/state") return jsonResp(200, { ...PENDING_SNAP, version: 2 });
    if (url.startsWith("/api/state?wait_version=")) return new Promise(() => {});
    throw new Error("unexpected " + url);
  }, { sessionStorage: sharedStorage });
  await flush();
  assert.strictEqual(l1BootCalls, 1);
  assert.strictEqual(sharedStorage.getItem("device-slot-lend-session"), "tok-reload-1");
  assert.strictEqual(l1Init.elements["view-pending"].hidden, false);

  const l1Reload = bootHarness(async (url, req) => {
    if (url === "/api/session") throw new Error("reload must not replay /api/session");
    if (url === "/api/state") {
      l1StateTok = req.headers["X-Device-Slot-Token"];
      return jsonResp(200, { ...ACTIVE_SNAP, version: 5 });
    }
    if (url.startsWith("/api/state?wait_version=")) return new Promise(() => {});
    throw new Error("unexpected " + url);
  }, { hash: "", sessionStorage: sharedStorage });
  await flush();
  assert.strictEqual(l1StateTok, "tok-reload-1");
  assert.strictEqual(l1Reload.elements["view-active"].hidden, false, "same-tab reload must restore active view");
  assert.strictEqual(l1Reload.elements["view-auth-error"].hidden, true);

  // L2: New tab with empty hash and empty sessionStorage stays unauthenticated (zero network calls).
  let l2Calls = 0;
  const l2NewTab = bootHarness(async () => {
    l2Calls++;
    throw new Error("new tab without boot or stored session must not fetch");
  }, { hash: "" });
  await flush();
  assert.strictEqual(l2Calls, 0);
  assert.strictEqual(l2NewTab.elements["view-auth-error"].hidden, false);

  // L3: Stale stored token rejected with 401 clears sessionStorage and enters auth-error.
  const staleStorage = makeMemoryStorage({ "device-slot-lend-session": "tok-stale" });
  const l3Stale = bootHarness(async (url) => {
    if (url === "/api/state") return jsonResp(401, { error: "unauthorized" });
    throw new Error("unexpected " + url);
  }, { hash: "", sessionStorage: staleStorage });
  await flush();
  assert.strictEqual(l3Stale.elements["view-auth-error"].hidden, false);
  assert.strictEqual(staleStorage.getItem("device-slot-lend-session"), null, "401 must clear stale sessionStorage token");

  // L4: Reaching ended phase clears sessionStorage so closed sessions leave no stored token.
  const endStorage = makeMemoryStorage({ "device-slot-lend-session": "tok-ending" });
  const l4End = bootHarness(async (url) => {
    if (url === "/api/state") return jsonResp(200, { ...ENDED_STOPPED, version: 6 });
    throw new Error("unexpected " + url);
  }, { hash: "", sessionStorage: endStorage });
  await flush();
  assert.strictEqual(l4End.elements["view-ended"].hidden, false);
  assert.strictEqual(endStorage.getItem("device-slot-lend-session"), null, "ended phase must clear sessionStorage token");
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`
	cmd := exec.Command(nodePath, "-e", harness, appJSPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("app.js i18n/locking harness failed: %v\n%s", err, out)
	}
}

func jsonNumber(v uint64) string {
	b, _ := json.Marshal(v)
	return string(bytes.TrimSpace(b))
}

func TestLendUIAllFourRightsCopyAndSubsetEnforcement(t *testing.T) {
	// 1. The page names what every rights tier opens, and what it does not, in
	//    both languages (which line shows for which tier: lend_format.test.ts).
	rawJS, err := os.ReadFile(filepath.Join("assets", "app.js"))
	if err != nil {
		t.Fatalf("read assets/app.js: %v", err)
	}
	js := string(rawJS)
	for _, want := range []string{
		"在设备上运行任意命令", "Run any command on the device",
		"安装应用，读取应用数据", "Install apps and read app data",
		"查看并操作屏幕", "See and use the screen",
		"只能看屏幕，不能操作", "Watch the screen, not touch it",
		"不能安装应用，不能运行命令", "No installing apps, no running commands",
		"只能查看型号、系统版本等信息", "Only see the model, system version and similar details",
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("assets/app.js missing truthful rights copy %q", want)
		}
	}

	// 2. Verify Server accepts valid view and interact grants and enforces
	//    the spec §3.3 partial order (view ⊂ interact ⊂ debug; info ⊄ view/interact).
	for _, tc := range []struct {
		name      string
		requested lend.Rights
		grant     lend.Rights
		wantCode  int
	}{
		{name: "view_exact", requested: lend.RightsView, grant: lend.RightsView, wantCode: http.StatusOK},
		{name: "interact_exact", requested: lend.RightsInteract, grant: lend.RightsInteract, wantCode: http.StatusOK},
		{name: "interact_downgrade_to_view", requested: lend.RightsInteract, grant: lend.RightsView, wantCode: http.StatusOK},
		{name: "view_escalate_to_interact_refused", requested: lend.RightsView, grant: lend.RightsInteract, wantCode: http.StatusBadRequest},
		{name: "view_to_info_incomparable_refused", requested: lend.RightsView, grant: lend.RightsInfo, wantCode: http.StatusBadRequest},
		{name: "info_to_view_incomparable_refused", requested: lend.RightsInfo, grant: lend.RightsView, wantCode: http.StatusBadRequest},
		{name: "full_unknown_refused", requested: lend.RightsDebug, grant: lend.Rights("full"), wantCode: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dev := lend.DeviceOption{Serial: "USB-UI-1", State: "device", Model: "Pixel_8", TransportID: 1}
			prompt := lend.ConsentPrompt{
				RID:               "0123456789abcdef0123456789abcdef",
				Broker:            "https://broker.example/slot",
				CallerFingerprint: "0123456789abcdef",
				CallerLabel:       "[UNVERIFIED REMOTE CALLER]",
				RequestedRights:   tc.requested,
				RequestedTTL:      10 * time.Minute,
				MaxGrantTTL:       10 * time.Minute,
				OfferExpiresAt:    time.Date(2026, 12, 8, 12, 5, 0, 0, time.UTC),
				Devices:           []lend.DeviceOption{dev},
			}
			srv, err := lendui.Start(lendui.Config{
				Prompt: prompt,
				Now:    func() time.Time { return time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC) },
			})
			if err != nil {
				t.Fatal(err)
			}
			defer srv.Close()

			decCh := make(chan lendui.Decision, 1)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() {
				dec, _ := srv.WaitDecision(ctx)
				decCh <- dec
			}()

			client := &http.Client{Timeout: 3 * time.Second}
			launchURL, err := srv.MintLaunchURL()
			if err != nil {
				t.Fatal(err)
			}
			bootTok := extractBootFromURL(t, launchURL, srv.Host())
			tok := exchangeBoot(t, client, srv, bootTok)

			req, _ := http.NewRequest(http.MethodGet, srv.Origin()+"/api/state", nil)
			req.Header.Set(lendui.HeaderSessionToken, tok)
			stResp, gerr := client.Do(req)
			if gerr != nil {
				t.Fatal(gerr)
			}
			var st struct {
				Phase   string `json:"phase"`
				Devices []struct {
					Serial         string `json:"serial"`
					SelectionToken string `json:"selection_token"`
				} `json:"devices"`
			}
			_ = json.NewDecoder(stResp.Body).Decode(&st)
			stResp.Body.Close()
			if st.Phase != "pending" || len(st.Devices) != 1 || st.Devices[0].SelectionToken == "" {
				t.Fatalf("unexpected pending state: %+v", st)
			}
			selToken := st.Devices[0].SelectionToken

			body := fmt.Sprintf(`{"serial":"USB-UI-1","selection_token":%q,"rights":%q,"ttl_sec":300}`, selToken, string(tc.grant))
			postReq, _ := http.NewRequest(http.MethodPost, srv.Origin()+"/api/grant", strings.NewReader(body))
			postReq.Header.Set(lendui.HeaderSessionToken, tok)
			postReq.Header.Set("Origin", srv.Origin())
			postReq.Header.Set("Sec-Fetch-Site", "same-origin")
			postReq.Header.Set("Content-Type", "application/json")
			resp, perr := client.Do(postReq)
			if perr != nil {
				t.Fatal(perr)
			}
			resp.Body.Close()
			if resp.StatusCode != tc.wantCode {
				t.Fatalf("POST /api/grant(%s -> %s) status=%d want %d", tc.requested, tc.grant, resp.StatusCode, tc.wantCode)
			}
			if tc.wantCode == http.StatusOK {
				dec := <-decCh
				if dec.Selection.Action != lend.ActionGrant || dec.Selection.Rights != tc.grant {
					t.Fatalf("got decision %+v, want grant %q", dec, tc.grant)
				}
			}
		})
	}
}

func TestAttributionSnapshotAndDOMRendering(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	srv, err := lendui.Start(lendui.Config{
		Prompt: samplePrompt(),
		Now:    func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	launchURL, err := srv.MintLaunchURL()
	if err != nil {
		t.Fatal(err)
	}
	bootTok := strings.TrimPrefix(launchURL, srv.Origin()+"/#boot=")
	client := &http.Client{Timeout: 3 * time.Second}

	// Exchange #boot token for in-memory session token.
	req, _ := http.NewRequest(http.MethodPost, srv.Origin()+"/api/session", strings.NewReader(`{"boot":"`+bootTok+`"}`))
	req.Header.Set("Origin", srv.Origin())
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var sessOut struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&sessOut)
	resp.Body.Close()
	if sessOut.Token == "" {
		t.Fatal("missing session token")
	}

	getState := func() lendui.StateSnapshot {
		sreq, _ := http.NewRequest(http.MethodGet, srv.Origin()+"/api/state", nil)
		sreq.Header.Set("Origin", srv.Origin())
		sreq.Header.Set("Sec-Fetch-Site", "same-origin")
		sreq.Header.Set(lendui.HeaderSessionToken, sessOut.Token)
		sresp, err := client.Do(sreq)
		if err != nil {
			t.Fatal(err)
		}
		defer sresp.Body.Close()
		var snap lendui.StateSnapshot
		if err := json.NewDecoder(sresp.Body).Decode(&snap); err != nil {
			t.Fatal(err)
		}
		return snap
	}

	ownerAttr := tunnel.PathAttribution{
		NegotiateMS:     360,
		DirectAttemptMS: 290,
		Phases: tunnel.PhaseMilestones{
			GatherMS:          12,
			FirstRemoteWaveMS: 25,
			ICESelectedMS:     90,
			QUICMS:            180,
			WSSetupMS:         45,
			CommitMS:          14,
		},
		Candidates: tunnel.CandidateCounts{
			Collected: tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 2, Srflx: 1}},
			Sent:      tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 2, Srflx: 1}},
			Accepted:  tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 1, Srflx: 1}},
		},
		SelectedPair: tunnel.SelectedPairAttribution{
			LocalType:  tunnel.CandidateTypeHost,
			RemoteType: tunnel.CandidateTypeSrflx,
			Family:     tunnel.AddrFamilyIPv4,
		},
		FallbackReason: tunnel.FallbackQUICHandshakeTimeout,
	}
	callerAttr := tunnel.PathAttribution{
		NegotiateMS:     395,
		DirectAttemptMS: 310,
		Phases: tunnel.PhaseMilestones{
			GatherMS:          18,
			FirstRemoteWaveMS: 31,
			ICESelectedMS:     95,
			QUICMS:            200,
			WSSetupMS:         52,
			CommitMS:          16,
		},
		Candidates: tunnel.CandidateCounts{
			Collected: tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 1, Srflx: 1}},
			Sent:      tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 1, Srflx: 1}},
			Accepted:  tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 2, Srflx: 1}},
		},
		SelectedPair: tunnel.SelectedPairAttribution{
			LocalType:  tunnel.CandidateTypeSrflx,
			RemoteType: tunnel.CandidateTypeHost,
			Family:     tunnel.AddrFamilyIPv4,
		},
		FallbackReason: tunnel.FallbackQUICHandshakeTimeout,
	}

	srv.SetActive(lend.ActiveLendInfo{
		LeaseID:          "sl-ui-attr",
		Serial:           "USB-UI-1",
		Model:            "Pixel_9",
		Fence:            4,
		Rights:           lend.RightsDebug,
		Path:             string(tunnel.PathRelay),
		FallbackReason:   tunnel.FallbackQUICHandshakeTimeout,
		OwnerAttribution: &ownerAttr,
		StartedAt:        now,
		ExpiresAt:        now.Add(10 * time.Minute),
	}, lendui.KeepAwakeOff)

	actSnap := getState()
	if actSnap.Active == nil || actSnap.Active.FallbackReason != string(tunnel.FallbackQUICHandshakeTimeout) {
		t.Fatalf("active snapshot missing fallback_reason: %+v", actSnap.Active)
	}

	rep := tunnel.CloseReport{
		Cause:           tunnel.CauseCallerReleased,
		Phase:           tunnel.PhaseActive,
		Path:            tunnel.PathRelay,
		FallbackReason:  tunnel.FallbackQUICHandshakeTimeout,
		SetupMS:         45,
		NegotiateMS:     360,
		DirectAttemptMS: 290,
		Attribution:     &ownerAttr,
		PeerAttribution: &callerAttr,
	}
	srv.SetEndedWithReport(lend.CauseCallerReleased, "caller released", now.Add(time.Minute), &rep)

	endSnap := getState()
	if endSnap.OwnerAttribution == nil || endSnap.CallerAttribution == nil {
		t.Fatalf("ended snapshot missing separate attributions: owner=%+v caller=%+v", endSnap.OwnerAttribution, endSnap.CallerAttribution)
	}
	if endSnap.OwnerAttribution.NegotiateMS != 360 || endSnap.CallerAttribution.NegotiateMS != 395 {
		t.Fatalf("ended snapshot owner/caller negotiate_ms mismatch: owner=%d caller=%d",
			endSnap.OwnerAttribution.NegotiateMS, endSnap.CallerAttribution.NegotiateMS)
	}

	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping DOM attribution rendering check")
	}
	appJS, err := os.ReadFile("assets/app.js")
	if err != nil {
		t.Fatal(err)
	}
	endJSON, err := json.Marshal(endSnap)
	if err != nil {
		t.Fatal(err)
	}
	actJSON, err := json.Marshal(actSnap)
	if err != nil {
		t.Fatal(err)
	}

	script := fakePageJS(t) + fmt.Sprintf(`
const assert = require("assert");
const vm = require("vm");
const elements = {};
for (const id of PAGE_IDS) elements[id] = makeElement(id);

const actSnap = %s;
const endSnap = %s;
let pollCount = 0;
const sandbox = {
  console, setTimeout, clearTimeout, setInterval, clearInterval, AbortController, navigator: ZH_NAVIGATOR,
  document: {
    readyState: "complete",
    documentElement: makeElement("html"),
    body: makeElement("body"),
    getElementById: (id) => elements[id] || null,
    createElement: (tag) => makeElement(tag),
    addEventListener: () => {}
  },
  window: {
    location: { hash: "#boot=" + "a".repeat(48), pathname: "/" },
    history: { replaceState: () => {} }
  },
  fetch: async (url) => {
    if (url === "/api/session") {
      return { ok: true, status: 200, json: async () => ({ token: "tok" }) };
    }
    pollCount++;
    const body = pollCount === 1 ? actSnap : endSnap;
    return { ok: true, status: 200, json: async () => body };
  }
};
vm.runInNewContext(%q, sandbox);
setTimeout(() => {
  assert.strictEqual(elements["ended-path"].textContent, "经中继服务 (quic_handshake_timeout)");
  assert.strictEqual(elements["ended-path"].hidden, false);
  assert.ok(elements["ended-timing"].textContent.includes("negotiate=360ms"));
  assert.ok(elements["ended-timing"].textContent.includes("direct=290ms"));
  assert.ok(elements["ended-timing"].textContent.includes("setup=45ms"));
  assert.ok(elements["ended-owner-attr"].textContent.includes("neg=360ms"));
  assert.ok(elements["ended-owner-attr"].textContent.includes("quic=180ms"));
  assert.ok(elements["ended-owner-attr"].textContent.includes("pair=host/srflx/ipv4"));
  assert.ok(elements["ended-caller-attr"].textContent.includes("neg=395ms"));
  assert.ok(elements["ended-caller-attr"].textContent.includes("quic=200ms"));
  assert.ok(elements["ended-caller-attr"].textContent.includes("pair=srflx/host/ipv4"));
  // Switch to English and check labels update cleanly.
  for (const fn of elements["btn-lang-en"].listeners.click || []) fn();
  assert.strictEqual(elements["dt-ended-owner-attr"].textContent, "This Mac’s record");
  assert.strictEqual(elements["dt-ended-caller-attr"].textContent, "Their record");
  process.exit(0);
}, 250);
`, string(actJSON), string(endJSON), string(appJS))

	cmd := exec.Command(nodePath, "-e", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node DOM attribution test failed: %v\n%s", err, string(out))
	}
}

func TestHandleStopPreAdmissionOrdering(t *testing.T) {
	getSelectionToken := func(t *testing.T, client *http.Client, srv *lendui.Server, tok, serial string) string {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, srv.Origin()+"/api/state", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(lendui.HeaderSessionToken, tok)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/state = %d: %s", resp.StatusCode, raw)
		}
		var snap lendui.StateSnapshot
		if err := json.Unmarshal(raw, &snap); err != nil {
			t.Fatalf("decode state: %v", err)
		}
		for _, d := range snap.Devices {
			if d.Serial == serial && d.SelectionToken != "" {
				return d.SelectionToken
			}
		}
		t.Fatalf("serial %q selection token missing in %+v", serial, snap.Devices)
		return ""
	}

	t.Run("stop_before_grant_cancels_offer_and_rejects_late_grant", func(t *testing.T) {
		var onStopCalls atomic.Int32
		srv, err := lendui.Start(lendui.Config{
			Prompt: samplePrompt(),
			OnStop: func(context.Context) error {
				onStopCalls.Add(1)
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()

		u, err := srv.MintLaunchURL()
		if err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Timeout: 5 * time.Second}
		tok := exchangeBoot(t, client, srv, extractBootFromURL(t, u, srv.Host()))
		selTok := getSelectionToken(t, client, srv, tok, "USB-OK")

		// Stop arrives BEFORE Grant is admitted -> cancels the pending offer cleanly.
		stopResp, stopRaw := doAuthedPOST(t, client, srv, tok, "/api/stop", `{}`)
		if stopResp.StatusCode != http.StatusOK {
			t.Fatalf("POST /api/stop during pending = %d: %s", stopResp.StatusCode, stopRaw)
		}
		var stopSnap lendui.StateSnapshot
		if err := json.Unmarshal(stopRaw, &stopSnap); err != nil {
			t.Fatalf("decode stop snap: %v", err)
		}
		if stopSnap.Phase != lendui.PhaseEnded || stopSnap.TerminalCause != "cancelled" {
			t.Fatalf("stop snapshot = %+v, want ended/cancelled", stopSnap)
		}
		if onStopCalls.Load() != 0 {
			t.Fatalf("OnStop called %d times on pre-admission Stop, want 0", onStopCalls.Load())
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		dec, err := srv.WaitDecision(ctx)
		if err != nil {
			t.Fatalf("WaitDecision: %v", err)
		}
		if dec.Selection.Action != lend.ActionCancel {
			t.Fatalf("decision = %+v, want ActionCancel", dec.Selection)
		}

		// Late Grant arriving after Stop must fail closed with 409 Conflict.
		grantBody := fmt.Sprintf(`{"serial":"USB-OK","selection_token":%q,"rights":"debug","ttl_sec":900}`, selTok)
		grantResp, grantRaw := doAuthedPOST(t, client, srv, tok, "/api/grant", grantBody)
		if grantResp.StatusCode != http.StatusConflict {
			t.Fatalf("late POST /api/grant = %d (%s), want 409", grantResp.StatusCode, grantRaw)
		}
	})

	t.Run("grant_before_stop_invokes_revocation_barrier", func(t *testing.T) {
		var onStopCalls atomic.Int32
		srv, err := lendui.Start(lendui.Config{
			Prompt: samplePrompt(),
			OnStop: func(context.Context) error {
				onStopCalls.Add(1)
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()

		u, err := srv.MintLaunchURL()
		if err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Timeout: 5 * time.Second}
		tok := exchangeBoot(t, client, srv, extractBootFromURL(t, u, srv.Host()))
		selTok := getSelectionToken(t, client, srv, tok, "USB-OK")

		grantBody := fmt.Sprintf(`{"serial":"USB-OK","selection_token":%q,"rights":"debug","ttl_sec":900}`, selTok)
		grantResp, grantRaw := doAuthedPOST(t, client, srv, tok, "/api/grant", grantBody)
		if grantResp.StatusCode != http.StatusOK {
			t.Fatalf("POST /api/grant = %d: %s", grantResp.StatusCode, grantRaw)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		dec, err := srv.WaitDecision(ctx)
		if err != nil {
			t.Fatalf("WaitDecision: %v", err)
		}
		if dec.Selection.Action != lend.ActionGrant {
			t.Fatalf("decision = %+v, want ActionGrant", dec.Selection)
		}

		stopResp, stopRaw := doAuthedPOST(t, client, srv, tok, "/api/stop", `{}`)
		if stopResp.StatusCode != http.StatusOK {
			t.Fatalf("POST /api/stop during granting = %d: %s", stopResp.StatusCode, stopRaw)
		}
		var stopSnap lendui.StateSnapshot
		if err := json.Unmarshal(stopRaw, &stopSnap); err != nil {
			t.Fatalf("decode stop snap: %v", err)
		}
		if stopSnap.Phase != lendui.PhaseEnded || stopSnap.TerminalCause != lend.CauseOwnerRevoked {
			t.Fatalf("stop snapshot = %+v, want ended/owner_revoked", stopSnap)
		}
		if onStopCalls.Load() != 1 {
			t.Fatalf("OnStop called %d times, want 1", onStopCalls.Load())
		}
	})
}
