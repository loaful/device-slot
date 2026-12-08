package lend_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/tunnel"
)

func TestCallerSecretAndInvitationRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	sec, err := lend.NewCallerSecret("wss://RELAY.Example.COM:443/slot/", 5*time.Minute, now)
	if err != nil {
		t.Fatalf("NewCallerSecret: %v", err)
	}
	if sec.BrokerURL != "https://relay.example.com/slot" {
		t.Fatalf("BrokerURL = %q, want canonical https://relay.example.com/slot", sec.BrokerURL)
	}
	if len(sec.RID) != 32 {
		t.Fatalf("RID len = %d, want 32", len(sec.RID))
	}
	if sec.CallerFingerprint() != tunnel.KeyFingerprint(sec.CallerPub) {
		t.Fatalf("fingerprint mismatch: %q != %q", sec.CallerFingerprint(), tunnel.KeyFingerprint(sec.CallerPub))
	}

	direct, err := sec.DirectURL()
	if err != nil {
		t.Fatalf("DirectURL: %v", err)
	}
	if !strings.HasPrefix(direct, lend.DirectURLPrefix) || len(direct) > lend.MaxInvitationURLBytes {
		t.Fatalf("unexpected DirectURL (%d bytes): %q", len(direct), direct)
	}

	web, err := sec.WebURL("")
	if err != nil {
		t.Fatalf("WebURL(default): %v", err)
	}
	if !strings.HasPrefix(web, "https://relay.example.com/slot/open#v=2&") || len(web) > lend.MaxInvitationURLBytes {
		t.Fatalf("unexpected WebURL (%d bytes): %q", len(web), web)
	}

	// Custom independent open_origin works while keeping broker b unchanged.
	altWeb, err := sec.WebURL("https://open.pages.example/")
	if err != nil {
		t.Fatalf("WebURL(custom): %v", err)
	}
	if !strings.HasPrefix(altWeb, "https://open.pages.example/open#v=2&") {
		t.Fatalf("unexpected custom WebURL: %q", altWeb)
	}

	for name, raw := range map[string]string{
		"direct": direct,
		"web":    web,
		"altWeb": altWeb,
	} {
		inv, err := lend.ParseInvitationURL(raw)
		if err != nil {
			t.Fatalf("ParseInvitationURL(%s): %v", name, err)
		}
		if inv.Version != 2 || inv.BrokerURL != sec.BrokerURL || inv.RID != sec.RID || inv.ExpiresAtUnix != sec.ExpiresAt.Unix() {
			t.Fatalf("%s parsed mismatch: %+v", name, inv)
		}
		if !bytes.Equal(inv.CallerPub, sec.CallerPub) {
			t.Fatalf("%s CallerPub mismatch", name)
		}
		if !bytes.Equal(inv.InviteSeed, sec.InviteSeed) {
			t.Fatalf("%s InviteSeed mismatch", name)
		}
		pPub, _, err := inv.RecipientKey()
		if err != nil {
			t.Fatalf("%s RecipientKey: %v", name, err)
		}
		if !bytes.Equal(pPub, sec.RecipientPub) {
			t.Fatalf("%s RecipientPub mismatch", name)
		}
	}
}

func TestOfferTTLAndClockBounds(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	if _, err := lend.NewCallerSecret("https://relay.example.com/slot", 0, now); err == nil {
		t.Fatal("expected error for 0 ttl")
	}
	if _, err := lend.NewCallerSecret("https://relay.example.com/slot", 10*time.Minute+time.Second, now); err == nil {
		t.Fatal("expected error for ttl > 10m")
	}
	sec, err := lend.NewCallerSecret("https://relay.example.com/slot", 10*time.Minute, now)
	if err != nil {
		t.Fatalf("10m ttl rejected: %v", err)
	}
	if sec.IsExpiredAt(now.Add(9*time.Minute), 9*time.Minute) {
		t.Fatal("offer expired early")
	}
	// Monotonic expiry triggers even if wall clock jumps backwards.
	if !sec.IsExpiredAt(now.Add(-1*time.Hour), 10*time.Minute) {
		t.Fatal("monotonic expiry failed when wall clock jumped backwards")
	}
	// Wall-clock expiry triggers even if monotonic clock paused during sleep.
	if !sec.IsExpiredAt(now.Add(10*time.Minute), 5*time.Second) {
		t.Fatal("wall-clock expiry failed when monotonic clock lagged (sleep)")
	}

	// Provider clock bounds: allow up to 2m past, refuse >2m past; allow up to 12m future, refuse >12m future.
	exp := now.Unix()
	if err := lend.ValidateProviderClock(exp, now.Add(2*time.Minute)); err != nil {
		t.Fatalf("2m past should be within skew: %v", err)
	}
	if err := lend.ValidateProviderClock(exp, now.Add(2*time.Minute+time.Second)); err == nil || envelope.As(err).Code != envelope.CodeDeviceCodeExpired {
		t.Fatalf("2m1s past should expire with device_code_expired, got %v", err)
	}
	if err := lend.ValidateProviderClock(now.Add(12*time.Minute).Unix(), now); err != nil {
		t.Fatalf("12m future should be within 10m+2m skew: %v", err)
	}
	if err := lend.ValidateProviderClock(now.Add(12*time.Minute+time.Second).Unix(), now); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("12m1s future should fail with invalid_input, got %v", err)
	}
}

func TestSecretsNeverLeakInErrorsStringsOrJSON(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	sec, err := lend.NewCallerSecret("https://relay.example.com/slot", 5*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	inv := sec.Invitation()
	iB64 := base64.RawURLEncoding.EncodeToString(sec.InviteSeed)
	cPrivB64 := base64.RawURLEncoding.EncodeToString(sec.CallerPriv)

	// Check both pointer and copied value method sets (S1-1): copying CallerSecret
	// or Invitation must never leak I, Csk, or raw decimal byte slices via fmt or json.
	secVal := *sec
	seedDec := fmt.Sprint(sec.InviteSeed[:6])
	seedDec = strings.TrimSuffix(seedDec, "]")
	privDec := fmt.Sprint(sec.CallerPriv[:6])
	privDec = strings.TrimSuffix(privDec, "]")

	for _, formatted := range []string{
		sec.String(),
		fmt.Sprintf("%v", sec),
		fmt.Sprintf("%+v", sec),
		fmt.Sprintf("%#v", sec),
		secVal.String(),
		fmt.Sprintf("%v", secVal),
		fmt.Sprintf("%+v", secVal),
		fmt.Sprintf("%#v", secVal),
		inv.String(),
		fmt.Sprintf("%v", inv),
		fmt.Sprintf("%+v", inv),
		fmt.Sprintf("%#v", inv),
		fmt.Sprintf("%+v", &inv),
	} {
		if strings.Contains(formatted, iB64) || strings.Contains(formatted, cPrivB64) ||
			strings.Contains(formatted, seedDec) || strings.Contains(formatted, privDec) {
			t.Fatalf("formatted output leaked secret: %s", formatted)
		}
	}
	if _, err := json.Marshal(sec); err == nil {
		t.Fatal("*CallerSecret marshaled to JSON")
	}
	if _, err := json.Marshal(secVal); err == nil {
		t.Fatal("CallerSecret value marshaled to JSON")
	}
	if _, err := json.Marshal(inv); err == nil {
		t.Fatal("Invitation value marshaled to JSON")
	}
	if _, err := json.Marshal(&inv); err == nil {
		t.Fatal("*Invitation marshaled to JSON")
	}

	// Malformed link carrying real I must never quote I in parser errors.
	direct, err := sec.DirectURL()
	if err != nil {
		t.Fatal(err)
	}
	badURL := direct + "&evil=1"
	_, perr := lend.ParseDirectURL(badURL)
	if perr == nil {
		t.Fatal("expected refusal for unknown key")
	}
	if strings.Contains(perr.Error(), iB64) || strings.Contains(perr.Error(), badURL) {
		t.Fatalf("parser error quoted secret/raw link: %v", perr)
	}
}

func TestParseInvitationRefusesSmuggledInputs(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	sec, err := lend.NewCallerSecret("https://relay.example.com/slot", 5*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	direct, err := sec.DirectURL()
	if err != nil {
		t.Fatal(err)
	}
	web, err := sec.WebURL("")
	if err != nil {
		t.Fatal(err)
	}
	_, frag, _ := strings.Cut(web, "#")

	cases := map[string]string{
		"empty":                 "",
		"uppercase scheme":      "DEVICE-SLOT://lend?" + frag,
		"v1 approve link":       "device-slot://approve?v=1&host=h&req=apr-0123456789ab",
		"direct userinfo":       "device-slot://owner@lend?" + frag,
		"direct port":           "device-slot://lend:443?" + frag,
		"direct path":           "device-slot://lend/extra?" + frag,
		"direct fragment":       direct + "#extra",
		"direct duplicate":      direct + "&v=2",
		"direct unknown":        direct + "&foo=bar",
		"direct percent":        strings.Replace(direct, "v=2", "v=%32", 1),
		"direct trailing amp":   direct + "&",
		"direct missing eq":     direct + "&bare",
		"web query before hash": "https://relay.example.com/slot/open?i=leak#" + frag,
		"web bare query":        "https://relay.example.com/slot/open?#" + frag,
		"web missing hash":      "https://relay.example.com/slot/open",
		"web userinfo":          "https://u:p@relay.example.com/slot/open#" + frag,
		"web non-loopback http": "http://relay.example.com/slot/open#" + frag,
		"web wrong path":        "https://relay.example.com/slot/other#" + frag,
		"web unclean path":      "https://relay.example.com/slot//open#" + frag,
		"web uppercase host":    "https://Relay.Example.com/slot/open#" + frag,
		"web default port":      "https://relay.example.com:443/slot/open#" + frag,
		"web over 512 bytes":    "https://relay.example.com/" + strings.Repeat("a", 300) + "/open#" + frag,
		"leading space":         " " + direct,
		"trailing newline":      direct + "\n",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if inv, err := lend.ParseInvitationURL(raw); err == nil {
				t.Fatalf("ParseInvitationURL(%q) unexpectedly succeeded: %+v", raw, inv)
			}
		})
	}
}

// TestLendInvitationAgreesWithOpenPageVectors pins Go's v2 fragment parser to
// internal/broker/testdata/openpage_v2_vectors.json, the same file tested
// against openpage.html's JS approvalLink in deploy/cf-broker/test-page.
func TestLendInvitationAgreesWithOpenPageVectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.FromSlash("../broker/testdata/openpage_v2_vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Vectors []struct {
			Name   string `json:"name"`
			Hash   string `json:"hash"`
			Search string `json:"search"`
			Link   string `json:"link"`
		} `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Vectors) < 30 {
		t.Fatalf("only %d v2 vectors", len(file.Vectors))
	}
	checked := 0
	for _, v := range file.Vectors {
		if v.Search != "" {
			continue
		}
		checked++
		inv, err := lend.ParseFragmentParams(v.Hash)
		if v.Link == "" {
			if err == nil {
				t.Errorf("%s: Go accepts a v2 fragment the page refuses: %v", v.Name, inv)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: Go refuses a v2 fragment the page opens: %v", v.Name, err)
			continue
		}
		got, err := lend.BuildDirectURL(inv)
		if err != nil || got != v.Link {
			t.Errorf("%s: Go builds %q (%v), page opens %q", v.Name, got, err, v.Link)
		}
		// Direct URL must round-trip identically too.
		if inv2, err := lend.ParseDirectURL(v.Link); err != nil {
			t.Errorf("%s: ParseDirectURL(%q) failed: %v", v.Name, v.Link, err)
		} else if inv2.BrokerURL != inv.BrokerURL || inv2.RID != inv.RID || inv2.ExpiresAtUnix != inv.ExpiresAtUnix {
			t.Errorf("%s: ParseDirectURL mismatch", v.Name)
		}
	}
	if checked == 0 {
		t.Fatal("no v2 vector checked")
	}

	// S1-5: ParseFragmentParams strictly requires the leading '#'.
	firstValid := file.Vectors[0]
	if _, err := lend.ParseFragmentParams(strings.TrimPrefix(firstValid.Hash, "#")); err == nil {
		t.Fatal("ParseFragmentParams accepted fragment without leading '#'")
	}
}

func TestBrokerNormalizationRejectsAmbiguousWHATWGHostsAndAllowsCleanPathPunctuation(t *testing.T) {
	// S1-3: non-canonical IPv4 spellings browsers rewrite (WHATWG "ends in a number").
	for _, bad := range []string{
		"https://0xc0000201/slot",
		"https://0x7f000001/slot",
		"https://0x1/slot",
		"https://0x/slot",
		"https://foo.0x1/slot",
		"https://foo.123/slot",
		"https://127.0x1/slot",
		"https://0177.0.0.1/slot",
		"https://127.1/slot",
		"https://2130706433/slot",
	} {
		if got, err := lend.NormalizeBrokerURL(bad); err == nil {
			t.Fatalf("NormalizeBrokerURL(%q) = %q, want refusal for ambiguous host", bad, got)
		}
	}

	// S1-4: clean unescaped RFC 3986 path punctuation accepted by existing brokers.
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	for _, okBroker := range []string{
		"https://relay.example.com/slot+prod",
		"https://relay.example.com/slot:v2",
		"https://relay.example.com/slot@team",
		"https://relay.example.com/slot(prod)",
		"https://relay.example.com/slot'prod",
		"https://relay.example.com/slot!$&'()*+,;=:~@._-",
		"https://192.0.2.1/slot+prod",
	} {
		sec, err := lend.NewCallerSecret(okBroker, 5*time.Minute, now)
		if err != nil {
			t.Fatalf("NewCallerSecret(%q): %v", okBroker, err)
		}
		if sec.BrokerURL != okBroker {
			t.Fatalf("BrokerURL = %q, want %q", sec.BrokerURL, okBroker)
		}
		web, err := sec.WebURL("")
		if err != nil {
			t.Fatalf("WebURL(%q): %v", okBroker, err)
		}
		if inv, err := lend.ParseWebURL(web); err != nil || inv.BrokerURL != okBroker {
			t.Fatalf("ParseWebURL(%q) = %v, %v", okBroker, inv, err)
		}
		if got, err := lend.MatchConfiguredBroker(okBroker, []string{okBroker}); err != nil || got != okBroker {
			t.Fatalf("MatchConfiguredBroker(%q) = %q, %v", okBroker, got, err)
		}
	}
}

func TestBrokerExactMatchZeroDialsAndNoRedirects(t *testing.T) {
	configured := []string{
		"wss://Relay.Example.COM:443/slot/",
		"http://127.0.0.1:9000/slot",
	}

	// Exact normalized matches succeed.
	for _, okBroker := range []string{
		"https://relay.example.com/slot",
		"http://127.0.0.1:9000/slot",
	} {
		got, err := lend.MatchConfiguredBroker(okBroker, configured)
		if err != nil || got != okBroker {
			t.Fatalf("MatchConfiguredBroker(%q) = %q, %v", okBroker, got, err)
		}
	}

	// Non-exact or unknown brokers fail closed with guard_refused.
	noMatch := []string{
		"https://evil.example.com/slot",
		"https://relay.example.com/slot2",
		"https://relay.example.com/slot/extra",
		"https://relay.example.com:8443/slot",
		"https://relay.example.com",
		"http://localhost:9000/slot", // exact string match: localhost != 127.0.0.1
	}
	for _, bad := range noMatch {
		if _, err := lend.MatchConfiguredBroker(bad, configured); err == nil {
			t.Fatalf("MatchConfiguredBroker(%q) unexpectedly matched", bad)
		} else if envelope.As(err).Code != envelope.CodeGuardRefused {
			t.Fatalf("MatchConfiguredBroker(%q) code = %s, want guard_refused", bad, envelope.As(err).Code)
		}
	}

	// Non-canonical invitation broker URL is refused as invalid_input.
	if _, err := lend.MatchConfiguredBroker("https://relay.example.com/slot/", configured); err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("non-canonical inv broker err = %v, want invalid_input", err)
	}

	// NoRedirectHTTPClient refuses 3xx redirects without following to target.
	var targetHits atomic.Int64
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/secret", http.StatusFound)
	}))
	defer redirectSrv.Close()

	client := lend.NoRedirectHTTPClient(redirectSrv.Client())
	resp, err := client.Get(redirectSrv.URL + "/slot/v1/lend")
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err == nil {
		t.Fatal("NoRedirectHTTPClient followed redirect")
	}
	if targetHits.Load() != 0 {
		t.Fatalf("redirect target was hit %d times, want 0", targetHits.Load())
	}
}
