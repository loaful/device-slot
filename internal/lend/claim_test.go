package lend_test

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/tunnel"
)

type claimVector struct {
	Name     string `json:"name"`
	Hash     string `json:"hash"`
	Search   string `json:"search"`
	Href     string `json:"href"`
	Link     string `json:"link"`
	Rights   string `json:"rights"`
	Platform string `json:"platform"`
	Kind     string `json:"kind"`
	Screen   bool   `json:"screen"`
	TTL      int    `json:"ttl"`
	Expiry   int64  `json:"expiry"`
}

// TestClaimURLVectorsMatchOpenPage keeps lend.ParseClaimURL in exact
// agreement with openpage.html's claimOffer on the shared vectors.
func TestClaimURLVectorsMatchOpenPage(t *testing.T) {
	raw, err := os.ReadFile(filepath.FromSlash("../broker/testdata/openpage_claim_vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Vectors []claimVector `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Vectors) < 40 {
		t.Fatalf("only %d vectors", len(file.Vectors))
	}
	for _, v := range file.Vectors {
		href := v.Href
		if v.Search != "" {
			href = strings.Replace(href, "#", v.Search+"#", 1)
		}
		o, err := lend.ParseClaimURL(href)
		if v.Link == "" {
			if err == nil {
				t.Errorf("%s: parsed a refused vector", v.Name)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", v.Name, err)
			continue
		}
		native, err := lend.BuildClaimNativeURL(o)
		if err != nil || native != v.Link {
			t.Errorf("%s: native = %q, %v; want %q", v.Name, native, err, v.Link)
		}
		if string(o.Rights) != v.Rights || o.Platform != v.Platform || o.DeviceKind != v.Kind ||
			o.RequireScreen != v.Screen || o.TTLSec != v.TTL || o.ExpiresAtUnix != v.Expiry {
			t.Errorf("%s: terms = %+v", v.Name, o)
		}
		// The native form parses to the same offer.
		o2, err := lend.ParseClaimURL(v.Link)
		if err != nil || o2.RID != o.RID || o2.BrokerURL != o.BrokerURL {
			t.Errorf("%s: native reparse: %v", v.Name, err)
		}
	}
}

func newTestOffer(t *testing.T, broker string, terms lend.OfferTerms) *lend.OfferSecret {
	t.Helper()
	sec, err := lend.NewOfferSecret(broker, 2*time.Minute, terms, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return sec
}

var androidInteract = lend.OfferTerms{
	Rights: lend.RightsInteract, Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical,
	RequireScreen: true, TTL: 30 * time.Minute,
}

func TestClaimOfferRoundTripAndSecretHygiene(t *testing.T) {
	sec := newTestOffer(t, "https://relay.example.com/slot", androidInteract)
	link, err := sec.ClaimURL()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(link, "https://relay.example.com/slot/open#v=1&") || len(link) > 512 {
		t.Fatalf("claim url = %q", link)
	}
	if !lend.IsClaimURL(link) {
		t.Fatal("IsClaimURL(claim_url) = false")
	}
	o, err := lend.ParseClaimURL(link)
	if err != nil {
		t.Fatal(err)
	}
	if o.RID != sec.Offer.RID || !o.OfferPub.Equal(sec.Offer.OfferPub) || string(o.ClaimSeed) != string(sec.Offer.ClaimSeed) {
		t.Fatal("round trip lost fields")
	}
	seedB64 := base64.RawURLEncoding.EncodeToString(sec.Offer.ClaimSeed)
	for _, s := range []string{fmt.Sprint(sec), fmt.Sprintf("%#v", sec), fmt.Sprintf("%v", *sec), fmt.Sprint(o), fmt.Sprintf("%#v", o)} {
		if strings.Contains(s, seedB64) || strings.Contains(s, fmt.Sprint(sec.Offer.ClaimSeed)) || strings.Contains(s, sec.Offer.RID) {
			t.Fatalf("formatted secret leaks the seed or the rid: %s", s)
		}
	}
	if _, err := json.Marshal(sec); err == nil {
		t.Fatal("OfferSecret marshaled")
	}
	if _, err := json.Marshal(o); err == nil {
		t.Fatal("ClaimOffer marshaled")
	}
	// A parse error never quotes the link.
	bad := strings.Replace(link, "&a=interact", "&a=full", 1)
	if _, err := lend.ParseClaimURL(bad); err == nil || strings.Contains(err.Error(), seedB64) || strings.Contains(err.Error(), "full") {
		t.Fatalf("bad-link error = %v", err)
	}
	// A lend invitation is never a claim link.
	cs, err := lend.NewCallerSecret("https://relay.example.com/slot", time.Minute, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	web, _ := cs.WebURL("")
	if lend.IsClaimURL(web) {
		t.Fatal("IsClaimURL(lend web url) = true")
	}
	if _, err := lend.ParseClaimURL(web); err == nil {
		t.Fatal("lend link parsed as a claim")
	}
}

func TestNewOfferSecretRefusesInvalidTerms(t *testing.T) {
	for name, terms := range map[string]lend.OfferTerms{
		"info with screen":      {Rights: lend.RightsInfo, Platform: "android", DeviceKind: "physical", RequireScreen: true, TTL: time.Minute},
		"view without screen":   {Rights: lend.RightsView, Platform: "android", DeviceKind: "physical", TTL: time.Minute},
		"android simulator":     {Rights: lend.RightsDebug, Platform: "android", DeviceKind: "simulator", TTL: time.Minute},
		"ttl over hard cap":     {Rights: lend.RightsDebug, Platform: "ios", DeviceKind: "physical", TTL: 3 * time.Hour},
		"ttl under minimum":     {Rights: lend.RightsDebug, Platform: "ios", DeviceKind: "physical", TTL: 5 * time.Second},
		"fractional ttl":        {Rights: lend.RightsDebug, Platform: "ios", DeviceKind: "physical", TTL: 90500 * time.Millisecond},
		"unknown rights (full)": {Rights: lend.Rights("full"), Platform: "ios", DeviceKind: "physical", TTL: time.Minute},
	} {
		if _, err := lend.NewOfferSecret("https://relay.example.com/slot", time.Minute, terms, time.Now()); err == nil {
			t.Errorf("%s: minted", name)
		}
	}
	if _, err := lend.NewOfferSecret("https://relay.example.com/slot", 11*time.Minute, androidInteract, time.Now()); err == nil {
		t.Error("claim window over 10 minutes minted")
	}
}

var iosDebug = lend.OfferTerms{
	Rights: lend.RightsDebug, Platform: tunnel.PlatformIOS, DeviceKind: tunnel.DeviceKindSimulator,
	RequireScreen: true, TTL: 20 * time.Minute,
}

// alteredOffers returns validly re-signable variants of o: a link holder who
// edits the fragment mints a fresh C and signs the altered terms, so the
// signature alone never distinguishes them from the frozen offer.
func alteredOffers(t *testing.T, o lend.ClaimOffer) map[string]lend.ClaimOffer {
	t.Helper()
	other, err := lend.NewOfferSecret("https://relay.example.com/slot", 2*time.Minute, iosDebug, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	set := func(f func(*lend.ClaimOffer)) lend.ClaimOffer { c := o; f(&c); return c }
	return map[string]lend.ClaimOffer{
		"rights narrowed": set(func(c *lend.ClaimOffer) { c.Rights = lend.RightsInteract }),
		"ttl narrowed":    set(func(c *lend.ClaimOffer) { c.TTLSec = 60 }),
		"kind changed":    set(func(c *lend.ClaimOffer) { c.DeviceKind = tunnel.DeviceKindPhysical }),
		"screen dropped":  set(func(c *lend.ClaimOffer) { c.RequireScreen = false }),
		"expiry moved":    set(func(c *lend.ClaimOffer) { c.ExpiresAtUnix++ }),
		"rid changed":     set(func(c *lend.ClaimOffer) { c.RID = other.Offer.RID }),
		"broker changed":  set(func(c *lend.ClaimOffer) { c.BrokerURL = "https://other.example.com/slot" }),
		"offer key":       set(func(c *lend.ClaimOffer) { c.OfferPub = other.Offer.OfferPub }),
		"claim seed":      set(func(c *lend.ClaimOffer) { c.ClaimSeed = other.Offer.ClaimSeed }),
	}
}

func TestClaimRequestMatchesOnlyItsFrozenOffer(t *testing.T) {
	sec := newTestOffer(t, "https://relay.example.com/slot", iosDebug)
	cr, csec, err := lend.NewClaimRequest(sec.Offer, lend.TransportAuto, true, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := cr.MatchesOffer(sec.Offer); err != nil {
		t.Fatalf("own request refused: %v", err)
	}
	if !ed25519.PublicKey(cr.CallerPub).Equal(csec.CallerPub) || csec.CallerDataPriv == nil {
		t.Fatal("caller secret does not carry the request's C/Xc")
	}
	for name, alt := range alteredOffers(t, sec.Offer) {
		acr, _, err := lend.NewClaimRequest(alt, lend.TransportAuto, true, time.Now())
		if err != nil {
			t.Fatalf("%s: mint: %v", name, err)
		}
		if _, err := acr.Verify(); err != nil {
			t.Fatalf("%s: the altered request must be validly signed: %v", name, err)
		}
		if err := acr.MatchesOffer(sec.Offer); claimCode(err) != envelope.CodeApprovalBindingFailed {
			t.Errorf("%s: MatchesOffer = %v", name, err)
		}
	}
	// A tampered signature fails even with every term intact.
	bad := cr
	bad.Sig = append([]byte(nil), cr.Sig...)
	bad.Sig[0] ^= 1
	if err := bad.MatchesOffer(sec.Offer); err == nil {
		t.Fatal("tampered signature matched")
	}
	bad = cr
	bad.Transport = lend.TransportRelay // negotiated, but still signed
	if err := bad.MatchesOffer(sec.Offer); err == nil {
		t.Fatal("unsigned transport edit matched")
	}
}

// claimPair runs both sides of device-slot-claim/1 over a loopback pair.
func claimPair(t *testing.T, sec *lend.OfferSecret, o lend.ClaimOffer, cr lend.ClaimRequest,
	picker func(context.Context, lend.ClaimRequest) (lend.ProviderDecision, error),
) (*lend.BootstrapResult, error, *lend.BootstrapResult, error) {
	t.Helper()
	a, b := bufferedConnPair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	type out struct {
		res *lend.BootstrapResult
		err error
	}
	offerCh := make(chan out, 1)
	go func() {
		res, err := lend.RunOfferBootstrap(ctx, a, sec, lend.ProviderBootstrapOptions{HandshakeTimeout: 2 * time.Second, AcceptTimeout: 2 * time.Second}, picker)
		offerCh <- out{res, err}
	}()
	cres, cerr := lend.RunClaimBootstrap(ctx, b, o, cr, lend.ClaimBootstrapOptions{HandshakeTimeout: 2 * time.Second, DecisionTimeout: 3 * time.Second})
	if cerr != nil {
		_ = b.Close()
	}
	oo := <-offerCh
	for _, r := range []*lend.BootstrapResult{oo.res, cres} {
		if r != nil && r.Signaling != nil {
			t.Cleanup(func() { _ = r.Signaling.Close() })
		}
	}
	return oo.res, oo.err, cres, cerr
}

func grantPicker(t *testing.T, spec lend.GrantSpec) func(context.Context, lend.ClaimRequest) (lend.ProviderDecision, error) {
	return func(_ context.Context, cr lend.ClaimRequest) (lend.ProviderDecision, error) {
		g, _, _, err := lend.BuildSignedClaimGrant(cr, spec)
		if err != nil {
			t.Errorf("BuildSignedClaimGrant: %v", err)
			return lend.ProviderDecision{}, err
		}
		return lend.ProviderDecision{Grant: g}, nil
	}
}

func claimSpec(terms lend.OfferTerms) lend.GrantSpec {
	return lend.GrantSpec{
		Serial: "PIXEL9PRO001", LeaseID: "lease-claim-1", Fence: 7,
		Platform: terms.Platform, DeviceKind: terms.DeviceKind, Rights: terms.Rights, TTL: terms.TTL,
	}
}

func TestClaimBootstrapGrantsTheFrozenOfferAndRequiresCallerSig(t *testing.T) {
	sec := newTestOffer(t, "https://relay.example.com/slot", androidInteract)
	o, err := lend.ParseClaimURL(mustClaimURL(t, sec))
	if err != nil {
		t.Fatal(err)
	}
	cr, csec, err := lend.NewClaimRequest(o, lend.TransportAuto, true, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ores, oerr, cres, cerr := claimPair(t, sec, o, cr, grantPicker(t, claimSpec(androidInteract)))
	if oerr != nil || cerr != nil {
		t.Fatalf("offer err %v, claim err %v", oerr, cerr)
	}
	tk := cres.Grant.Ticket
	if !ed25519.PublicKey(tk.CallerIDPub).Equal(csec.CallerPub) || string(tk.CallerPubKey) != string(csec.CallerDataPriv.PublicKey().Bytes()) {
		t.Fatal("ticket does not bind the claimer's fresh C and Xc")
	}
	if tk.Executor != "lend" || lend.Rights(tk.Rights) != lend.RightsInteract || tk.ExpiresAtUnix-tk.IssuedAtUnix != 1800 {
		t.Fatalf("ticket terms = executor %q rights %q ttl %d", tk.Executor, tk.Rights, tk.ExpiresAtUnix-tk.IssuedAtUnix)
	}
	if !ores.Token.Valid() || !cres.Token.Valid() || !ores.Token.RequiresCallerSig() || !cres.Token.RequiresCallerSig() {
		t.Fatal("claim tokens must be valid and require CallerSig")
	}
	if ores.Signaling == nil || cres.Signaling == nil {
		t.Fatal("claim bootstrap must keep signaling open")
	}
}

func mustClaimURL(t *testing.T, sec *lend.OfferSecret) string {
	t.Helper()
	u, err := sec.ClaimURL()
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func claimCode(err error) envelope.Code {
	if err == nil {
		return ""
	}
	return envelope.As(err).Code
}

func isFresh(err error) bool {
	var cbe *lend.ClaimBootstrapError
	return errors.As(err, &cbe) && cbe.Fresh
}

func TestClaimBootstrapWrongSeedOrPinNeverConsumes(t *testing.T) {
	sec := newTestOffer(t, "https://relay.example.com/slot", androidInteract)
	called := false
	picker := func(context.Context, lend.ClaimRequest) (lend.ProviderDecision, error) {
		called = true
		return lend.ProviderDecision{}, nil
	}
	wrongSeed := sec.Offer
	wrongSeed.ClaimSeed = make([]byte, 32)
	cr, _, err := lend.NewClaimRequest(wrongSeed, lend.TransportAuto, true, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, oerr, _, cerr := claimPair(t, sec, wrongSeed, cr, picker)
	if oerr == nil || cerr == nil || !isFresh(oerr) || called {
		t.Fatalf("wrong seed: offer %v (fresh %v), claim %v, picker called %v", oerr, isFresh(oerr), cerr, called)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("wrong-seed refusal took %s", d)
	}

	wrongPin := sec.Offer
	other := newTestOffer(t, "https://relay.example.com/slot", androidInteract)
	wrongPin.OfferPub = other.Offer.OfferPub
	cr, _, _ = lend.NewClaimRequest(wrongPin, lend.TransportAuto, true, time.Now())
	_, oerr, _, cerr = claimPair(t, sec, wrongPin, cr, picker)
	if oerr == nil || cerr == nil || !isFresh(oerr) || called {
		t.Fatalf("wrong pin: offer %v, claim %v, picker called %v", oerr, cerr, called)
	}
}

func TestClaimBootstrapMismatchedRequestIsDeniedWithoutConsuming(t *testing.T) {
	sec := newTestOffer(t, "https://relay.example.com/slot", iosDebug)
	for name, alt := range alteredOffers(t, sec.Offer) {
		if name == "claim seed" || name == "offer key" {
			continue // these fail at the TLS pins (TestClaimBootstrapWrongSeedOrPinNeverConsumes)
		}
		t.Run(name, func(t *testing.T) {
			cr, _, err := lend.NewClaimRequest(alt, lend.TransportAuto, true, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			_, oerr, _, cerr := claimPair(t, sec, alt, cr, func(context.Context, lend.ClaimRequest) (lend.ProviderDecision, error) {
				t.Error("picker ran on a mismatched request")
				return lend.ProviderDecision{}, nil
			})
			if !isFresh(oerr) || claimCode(oerr) != envelope.CodeApprovalBindingFailed {
				t.Fatalf("offer err = %v", oerr)
			}
			want := envelope.CodeLeaseNotApproved
			if name == "rid changed" {
				// The Deny names the offer's rid, which the claimer refuses.
				want = envelope.CodeApprovalBindingFailed
			}
			if claimCode(cerr) != want {
				t.Fatalf("claim err = %v, want %s", cerr, want)
			}
		})
	}
}

// TestClaimBootstrapPickerDenyNeverSeals: picker validates a matching
// ClaimRequest before it seals the offer (spec §4.3), so its closed-enum Deny
// (no transport intersection) is authenticated and leaves the offer
// claimable, while a picker error after the seal is terminal.
func TestClaimBootstrapPickerDenyNeverSeals(t *testing.T) {
	sec := newTestOffer(t, "https://relay.example.com/slot", androidInteract)
	cr, _, _ := lend.NewClaimRequest(sec.Offer, lend.TransportDirect, true, time.Now())
	_, oerr, _, cerr := claimPair(t, sec, sec.Offer, cr, func(context.Context, lend.ClaimRequest) (lend.ProviderDecision, error) {
		return lend.ProviderDecision{Deny: true, DenyCode: envelope.CodeCapabilityUnsupported}, nil
	})
	if !isFresh(oerr) || claimCode(oerr) != envelope.CodeCapabilityUnsupported {
		t.Fatalf("offer err = %v, want a fresh capability_unsupported", oerr)
	}
	if claimCode(cerr) != envelope.CodeCapabilityUnsupported {
		t.Fatalf("claim err = %v", cerr)
	}

	cr2, _, _ := lend.NewClaimRequest(sec.Offer, lend.TransportRelay, true, time.Now())
	_, oerr, _, _ = claimPair(t, sec, sec.Offer, cr2, func(context.Context, lend.ClaimRequest) (lend.ProviderDecision, error) {
		return lend.ProviderDecision{}, envelope.New(envelope.CodeDeviceCodeExpired, "lend offer ended before the claim")
	})
	if oerr == nil || isFresh(oerr) {
		t.Fatalf("offer err = %v, want a terminal picker error", oerr)
	}
}

func TestClaimGrantRefusesTermsOtherThanTheOffer(t *testing.T) {
	sec := newTestOffer(t, "https://relay.example.com/slot", androidInteract)
	cr, _, _ := lend.NewClaimRequest(sec.Offer, lend.TransportAuto, true, time.Now())
	for name, spec := range map[string]lend.GrantSpec{
		"narrower rights": func() lend.GrantSpec { s := claimSpec(androidInteract); s.Rights = lend.RightsView; return s }(),
		"shorter ttl":     func() lend.GrantSpec { s := claimSpec(androidInteract); s.TTL = time.Minute; return s }(),
		"other kind": func() lend.GrantSpec {
			s := claimSpec(androidInteract)
			s.DeviceKind = tunnel.DeviceKindEmulator
			return s
		}(),
	} {
		if _, _, _, err := lend.BuildSignedClaimGrant(cr, spec); err == nil {
			t.Errorf("%s: signed", name)
		}
	}
	// A lend/7 grant for the same request fields never verifies as a claim grant.
	g, _, _, err := lend.BuildSignedClaimGrant(cr, claimSpec(androidInteract))
	if err != nil {
		t.Fatal(err)
	}
	if err := lend.VerifyClaimGrant(g, cr, time.Now()); err != nil {
		t.Fatalf("own claim grant refused: %v", err)
	}
	cr2, _, _ := lend.NewClaimRequest(sec.Offer, lend.TransportAuto, true, time.Now())
	if err := lend.VerifyClaimGrant(g, cr2, time.Now()); err == nil {
		t.Fatal("a grant for another claimer's C verified")
	}
}

func TestClaimOverLoopbackBroker(t *testing.T) {
	ts, brokerURL := startLoopbackBroker(t, nil, nil)
	_ = ts
	sec := newTestOffer(t, brokerURL, androidInteract)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	offerWS, err := lend.DialClaimOffer(ctx, sec, time.Now(), nil)
	if err != nil {
		t.Fatalf("DialClaimOffer: %v", err)
	}
	defer offerWS.CloseNow()
	o, err := lend.ParseClaimURL(mustClaimURL(t, sec))
	if err != nil {
		t.Fatal(err)
	}
	// The Mac checks its trusted list before any dial.
	if _, err := lend.DialClaim(ctx, o, []string{"https://other.example.com/slot"}, time.Now(), nil); claimCode(err) != envelope.CodeGuardRefused {
		t.Fatalf("untrusted broker: %v", err)
	}
	claimWS, err := lend.DialClaim(ctx, o, []string{brokerURL}, time.Now(), nil)
	if err != nil {
		t.Fatalf("DialClaim: %v", err)
	}
	defer claimWS.CloseNow()
	cr, _, _ := lend.NewClaimRequest(o, lend.TransportRelay, false, time.Now())
	type out struct {
		res *lend.BootstrapResult
		err error
	}
	ch := make(chan out, 1)
	go func() {
		res, err := lend.RunOfferBootstrap(ctx, lend.WSToNetConn(ctx, offerWS), sec, lend.ProviderBootstrapOptions{}, grantPicker(t, claimSpec(androidInteract)))
		ch <- out{res, err}
	}()
	cres, cerr := lend.RunClaimBootstrap(ctx, lend.WSToNetConn(ctx, claimWS), o, cr, lend.ClaimBootstrapOptions{})
	oo := <-ch
	if cerr != nil || oo.err != nil {
		t.Fatalf("claim %v, offer %v", cerr, oo.err)
	}
	defer cres.Signaling.Close()
	defer oo.res.Signaling.Close()
	// Single use: a second claimer finds the route paired.
	if _, err := lend.DialClaim(ctx, o, []string{brokerURL}, time.Now(), nil); claimCode(err) != envelope.CodeLendRouteOccupied {
		t.Fatalf("second claim: %v", err)
	}
}

func TestDialClaimOfferFailsClosedAgainstAnOldBroker(t *testing.T) {
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A pre-claim broker refuses role=offer as an invalid query.
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer old.Close()
	sec := newTestOffer(t, old.URL+"/slot", androidInteract)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := lend.DialClaimOffer(ctx, sec, time.Now(), nil)
	if claimCode(err) != envelope.CodeCapabilityUnsupported || !strings.Contains(err.Error(), "upgrade the broker") {
		t.Fatalf("old broker: %v", err)
	}
}

// TestClaimHostRequiresCallerSigOnTheDataLane: on a claim session the Host
// requires CallerSig by the ticket's C, so a data-lane hello without it (or
// signed by another key) is refused, and the C-signed hello is admitted.
// A Direction 2 token requires nothing.
func TestClaimHostRequiresCallerSigOnTheDataLane(t *testing.T) {
	_, brokerURL := startLoopbackBroker(t, nil, nil)
	sec := newTestOffer(t, brokerURL, androidInteract)
	o := sec.Offer
	cr, csec, _ := lend.NewClaimRequest(o, lend.TransportRelay, false, time.Now())
	var hostPriv ed25519.PrivateKey
	var hostEph *ecdh.PrivateKey
	picker := func(_ context.Context, cr lend.ClaimRequest) (lend.ProviderDecision, error) {
		g, hp, he, err := lend.BuildSignedClaimGrant(cr, claimSpec(androidInteract))
		hostPriv, hostEph = hp, he
		return lend.ProviderDecision{Grant: g}, err
	}
	ores, oerr, cres, cerr := claimPair(t, sec, o, cr, picker)
	if oerr != nil || cerr != nil {
		t.Fatalf("bootstrap: %v / %v", oerr, cerr)
	}
	want := lend.HostCallerSigPub(ores)
	if !want.Equal(csec.CallerPub) {
		t.Fatal("HostCallerSigPub(claim) is not the ticket's C")
	}
	if lend.HostCallerSigPub(&lend.BootstrapResult{Grant: ores.Grant}) != nil {
		t.Fatal("a non-claim token requires CallerSig")
	}
	g := cres.Grant
	_, otherPriv, _ := ed25519.GenerateKey(nil)
	for _, tc := range []struct {
		name   string
		signer ed25519.PrivateKey
		ok     bool
	}{
		{"unsigned", nil, false},
		{"signed by another key", otherPriv, false},
		{"signed by C", csec.CallerPriv, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			route := g.DataRouteID + "-" + strings.ReplaceAll(tc.name, " ", "-")
			dialer, err := lend.NewLendDataDialer(brokerURL, route, nil)
			if err != nil {
				t.Fatal(err)
			}
			mux := tunnel.MuxConfig{DialData: dialer}
			hostCh := make(chan error, 1)
			go func() {
				tr, err := tunnel.DialHostTransport(ctx, tunnel.HostAuth{
					Ticket: g.Ticket, Route: route, HostPriv: hostPriv, HostEphPriv: hostEph,
					CheckFence:            func(string, uint64) error { return nil },
					ExpectedCallerEd25519: want,
				}, mux)
				if tr != nil {
					defer tr.Close()
				}
				hostCh <- err
			}()
			ctr, _ := tunnel.DialCallerTransport(ctx, g.Ticket, tunnel.CallerAuth{
				Route: route, DisklessX25519Priv: csec.CallerDataPriv, ExpectedHostPub: g.HostPubKey, Ed25519Priv: tc.signer,
			}, mux)
			if ctr != nil {
				defer ctr.Close()
			}
			herr := <-hostCh
			if tc.ok && herr != nil {
				t.Fatalf("host refused the C-signed hello: %v", herr)
			}
			if !tc.ok && claimCode(herr) != envelope.CodeApprovalBindingFailed {
				t.Fatalf("host admitted a %s hello: %v", tc.name, herr)
			}
		})
	}
}

// relayNegotiate runs NegotiateHostSession and NegotiateCallerSession over
// forced relay through the loopback broker (the production HostAuth wiring).
func relayNegotiate(t *testing.T, brokerURL string, hostBoot, callerBoot *lend.BootstrapResult,
	hostPriv ed25519.PrivateKey, hostEph *ecdh.PrivateKey, expectedCallerPub ed25519.PublicKey, sec *lend.CallerSecret,
) (hostErr, callerErr error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	tk := hostBoot.Grant.Ticket
	expWall := time.Unix(tk.ExpiresAtUnix, 0).UTC()
	leaseDL := tunnel.NewDualDeadline(tk.LeaseID, expWall, expWall.Sub(time.Unix(tk.IssuedAtUnix, 0).UTC()), time.Now, nil)
	ctlDL := leaseDL.WithGrace(tunnel.DefaultCtlTerminalGrace)
	dialer := func() tunnel.DataChannelDialer {
		d, err := lend.NewLendDataDialer(brokerURL, hostBoot.Grant.DataRouteID, nil)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	hostCh := make(chan error, 1)
	callerDone := make(chan struct{})
	go func() {
		res, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
			Boot: hostBoot, HostPriv: hostPriv, HostEphPriv: hostEph, ExpectedCallerPub: expectedCallerPub,
			DataDialer: dialer(), PostAcceptCap: 4 * time.Second, LeaseDL: leaseDL, CtlDL: ctlDL,
		})
		if err == nil {
			<-callerDone // the CommitAck is still on its way to the Caller
			_ = res.Session.Close()
		}
		hostCh <- err
	}()
	sess, cerr := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		Boot: callerBoot, Secret: sec, DataDialer: dialer(), HappyEyeballsDelay: -1,
		PostAcceptCap: 4 * time.Second, LeaseDL: leaseDL, CtlDL: ctlDL,
	})
	close(callerDone)
	if cerr == nil {
		defer sess.Close()
	}
	return <-hostCh, cerr
}

func withCallerPriv(sec *lend.CallerSecret, priv ed25519.PrivateKey) *lend.CallerSecret {
	cp := *sec
	cp.CallerPriv = priv
	return &cp
}

// TestCallerSigRuleFollowsBootstrapPurpose witnesses spec §9.11 through the
// production NegotiateHostSession wiring: a claim session refuses a relay
// hello without a valid CallerSig by the ticket's C; a Direction 2 session
// still admits a v1.0.0-shaped Caller that sends no CallerSig at all.
func TestCallerSigRuleFollowsBootstrapPurpose(t *testing.T) {
	_, brokerURL := startLoopbackBroker(t, nil, nil)
	_, otherPriv, _ := ed25519.GenerateKey(nil)

	t.Run("lend/7 unsigned caller is admitted", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		bp := setupPipeBootstrappedPair(t, ctx, brokerURL, lend.TransportRelay, lend.TransportAuto)
		herr, cerr := relayNegotiate(t, brokerURL, bp.hostBoot, bp.callerBoot, bp.hostPriv, bp.hostEph, bp.sec.CallerPub, withCallerPriv(bp.sec, nil))
		if herr != nil || cerr != nil {
			t.Fatalf("host %v, caller %v", herr, cerr)
		}
	})

	for _, tc := range []struct {
		name string
		priv func(*lend.CallerSecret) ed25519.PrivateKey
		ok   bool
	}{
		{"claim unsigned caller is refused", func(*lend.CallerSecret) ed25519.PrivateKey { return nil }, false},
		{"claim caller signed by another key is refused", func(*lend.CallerSecret) ed25519.PrivateKey { return otherPriv }, false},
		{"claim caller signed by C is admitted", func(s *lend.CallerSecret) ed25519.PrivateKey { return s.CallerPriv }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sec := newTestOffer(t, brokerURL, androidInteract)
			cr, csec, err := lend.NewClaimRequest(sec.Offer, lend.TransportRelay, false, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			var hostPriv ed25519.PrivateKey
			var hostEph *ecdh.PrivateKey
			ores, oerr, cres, cerr := claimPair(t, sec, sec.Offer, cr, func(_ context.Context, cr lend.ClaimRequest) (lend.ProviderDecision, error) {
				g, hp, he, err := lend.BuildSignedClaimGrant(cr, claimSpec(androidInteract))
				hostPriv, hostEph = hp, he
				return lend.ProviderDecision{Grant: g}, err
			})
			if oerr != nil || cerr != nil {
				t.Fatalf("bootstrap: %v / %v", oerr, cerr)
			}
			herr, nerr := relayNegotiate(t, brokerURL, ores, cres, hostPriv, hostEph, nil, withCallerPriv(csec, tc.priv(csec)))
			if tc.ok {
				if herr != nil || nerr != nil {
					t.Fatalf("host %v, caller %v", herr, nerr)
				}
				return
			}
			if herr == nil {
				t.Fatal("host admitted a claim Caller without a valid CallerSig")
			}
			// The refusing lane's approval_binding_failed races the sibling
			// lane's teardown, so the surfaced code is not stable here; the
			// exact code is pinned by TestClaimHostRequiresCallerSigOnTheDataLane.
			if nerr == nil {
				t.Fatal("caller reports a live session the host refused")
			}
		})
	}
}

// TestClaimAndLendALPNsNeverCrossWire: a lend/7 peer and a claim/1 peer fail
// at the TLS handshake in both directions, fast, and never consume the offer.
func TestClaimAndLendALPNsNeverCrossWire(t *testing.T) {
	t.Run("claim client against a lend/7 caller", func(t *testing.T) {
		lsec, err := lend.NewCallerSecret("https://relay.example.com/slot", time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		offer, err := lend.NewCallerOffer(lsec, lend.RightsDebug, time.Minute, "", lend.CallerOfferOptions{})
		if err != nil {
			t.Fatal(err)
		}
		osec := newTestOffer(t, "https://relay.example.com/slot", androidInteract)
		cr, _, _ := lend.NewClaimRequest(osec.Offer, lend.TransportAuto, true, time.Now())
		a, b := bufferedConnPair(t)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv := make(chan error, 1)
		go func() {
			_, _, err := offer.ServeBootstrapConnWithSignaling(ctx, a, func() { _ = a.Close() })
			srv <- err
		}()
		start := time.Now()
		_, cerr := lend.RunClaimBootstrap(ctx, b, osec.Offer, cr, lend.ClaimBootstrapOptions{HandshakeTimeout: 3 * time.Second})
		_ = b.Close()
		if cerr == nil || time.Since(start) > time.Second {
			t.Fatalf("claim client err %v after %s", cerr, time.Since(start))
		}
		if <-srv == nil {
			t.Fatal("lend/7 caller accepted a claim client")
		}
		if offer.IsConsumed() {
			t.Fatal("lend/7 offer consumed by a cross-wired claim client")
		}
	})
	t.Run("lend/7 provider against a claim offer", func(t *testing.T) {
		osec := newTestOffer(t, "https://relay.example.com/slot", androidInteract)
		lsec, err := lend.NewCallerSecret("https://relay.example.com/slot", time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		a, b := bufferedConnPair(t)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv := make(chan error, 1)
		go func() {
			_, err := lend.RunOfferBootstrap(ctx, a, osec, lend.ProviderBootstrapOptions{HandshakeTimeout: 3 * time.Second}, func(context.Context, lend.ClaimRequest) (lend.ProviderDecision, error) {
				t.Error("picker ran for a cross-wired lend/7 provider")
				return lend.ProviderDecision{}, nil
			})
			srv <- err
		}()
		start := time.Now()
		_, perr := lend.RunProviderBootstrapWithSignaling(ctx, b, lsec.Invitation(), lend.ProviderBootstrapOptions{HandshakeTimeout: 3 * time.Second}, func(context.Context, lend.Request) (lend.ProviderDecision, error) {
			t.Error("lend/7 picker ran against a claim offer")
			return lend.ProviderDecision{}, nil
		})
		_ = b.Close()
		if perr == nil || time.Since(start) > time.Second {
			t.Fatalf("lend/7 provider err %v after %s", perr, time.Since(start))
		}
		if oerr := <-srv; !isFresh(oerr) {
			t.Fatalf("offer err = %v, want fresh", oerr)
		}
	})
}

// TestClaimAndLendGrantsNeverCrossVerify: the purpose-bound request digest
// keeps a claim grant from verifying as a lend/7 grant for the same fields,
// and the reverse.
func TestClaimAndLendGrantsNeverCrossVerify(t *testing.T) {
	sec := newTestOffer(t, "https://relay.example.com/slot", androidInteract)
	cr, _, err := lend.NewClaimRequest(sec.Offer, lend.TransportAuto, true, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	asLend := cr.Request
	asLend.Type = "request"
	if _, err := lend.CanonicalRequestHash(asLend); err != nil {
		t.Fatalf("the claim's request fields must form a valid lend/7 request: %v", err)
	}
	spec := claimSpec(androidInteract)
	claimGrant, _, _, err := lend.BuildSignedClaimGrant(cr, spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := lend.VerifyGrant(claimGrant, asLend, time.Now()); err == nil {
		t.Fatal("a claim grant verified as a lend/7 grant")
	}
	lendGrant, _, _, err := lend.BuildSignedGrant(asLend, spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := lend.VerifyGrant(lendGrant, asLend, time.Now()); err != nil {
		t.Fatalf("control: lend/7 grant refused: %v", err)
	}
	if err := lend.VerifyClaimGrant(lendGrant, cr, time.Now()); err == nil {
		t.Fatal("a lend/7 grant verified as a claim grant")
	}
}
