package lend_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
)

func TestValidateTURNURI(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"turn:turn.example.com:3478", "turn:turn.example.com:3478"},
		{"turn:TURN.Example.COM", "turn:turn.example.com:3478"},
		{"turn:198.51.100.50:45678", "turn:198.51.100.50:45678"},
		{"turn:turn.example.com:3478?transport=udp", "turn:turn.example.com:3478"},
		{"turn:turn.example.com?transport=UDP", "turn:turn.example.com:3478"},
	}
	for _, tc := range valid {
		got, err := lend.ValidateTURNURI(tc.in)
		if err != nil {
			t.Errorf("ValidateTURNURI(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ValidateTURNURI(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		"",
		" turn:turn.example.com:3478",
		"turn:turn.example.com:3478 ",
		"turn:turn.example.com:3478\n",
		"turns:turn.example.com:5349",
		"TURNS:turn.example.com:5349",
		"turn:turn.example.com:3478?transport=tcp",
		"turn:turn.example.com:3478?transport=tls",
		"turn:turn.example.com:3478?transport=udp&foo=bar",
		"turn:turn.example.com:3478?secret=SUPERSECRETQUERY99",
		"turn:user:pass@turn.example.com:3478",
		"turn:user@turn.example.com:3478",
		"stun:turn.example.com:3478",
		"https://turn.example.com:3478",
		"turn://turn.example.com:3478",
		"turn:turn.example.com:3478/path",
		"turn:turn.example.com:3478#frag",
		"turn:[2001:db8::1]:3478",
		"turn:[::ffff:198.51.100.50]:3478",
		"turn:turn.example.com:+3478",
		"turn:turn.example.com:-1",
		"turn:turn.example.com:0",
		"turn:turn.example.com:70000",
		"turn:bad_host.example.com:3478",
	}
	for _, raw := range invalid {
		if got, err := lend.ValidateTURNURI(raw); err == nil {
			t.Errorf("ValidateTURNURI(%q) = %q, want error", raw, got)
		} else {
			if envelope.As(err).Code != envelope.CodeInvalidInput {
				t.Errorf("ValidateTURNURI(%q) code = %q, want invalid_input", raw, envelope.As(err).Code)
			}
			// G4S1-F1: error text must NEVER echo query secrets or credentials.
			if strings.Contains(err.Error(), "SUPERSECRETQUERY99") || strings.Contains(err.Error(), "user:pass") {
				t.Errorf("ValidateTURNURI(%q) echoed sensitive input in error: %v", raw, err)
			}
		}
	}
}

func TestValidateTURNSecretPreservesExactBytes(t *testing.T) {
	// G4S1-F12: leading/trailing spaces are part of the HMAC key and must not be trimmed.
	raw := "  secret-with-edge-spaces  "
	got, err := lend.ValidateTURNSecret(raw)
	if err != nil {
		t.Fatalf("ValidateTURNSecret(%q): %v", raw, err)
	}
	if got != raw {
		t.Fatalf("ValidateTURNSecret altered secret: got %q, want %q", got, raw)
	}
	for _, bad := range []string{"", "line1\nline2", "has\rcarriage", "has\x00nul", "has\ttab"} {
		if _, err := lend.ValidateTURNSecret(bad); err == nil {
			t.Errorf("ValidateTURNSecret(%q) succeeded, want error", bad)
		}
	}
}

func TestComputeTURNCredentialTTLCoversLeaseExpiry(t *testing.T) {
	// G4S1-F2: TURN REST username expiry must cover the full granted lease
	// duration + skew/cleanup margin so pion/turn Refresh and Lifetime=0
	// Deallocate never fail mid-lease.
	now := time.Unix(1770000000, 0).UTC()
	cases := []struct {
		name string
		exp  int64
		want time.Duration
	}{
		{"zero_expiry_uses_default", 0, lend.DefaultTURNCredentialTTL},
		{"short_2m_lease_clamped_to_10m", now.Add(2 * time.Minute).Unix(), lend.DefaultTURNCredentialTTL},
		{"default_30m_lease_gets_35m", now.Add(30 * time.Minute).Unix(), 35 * time.Minute},
		{"hard_cap_2h_lease_gets_2h5m", now.Add(2 * time.Hour).Unix(), 2*time.Hour + 5*time.Minute},
		{"over_cap_5h_clamped_to_max", now.Add(5 * time.Hour).Unix(), lend.MaxTURNCredentialTTL},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := lend.ComputeTURNCredentialTTL(tc.exp, now); got != tc.want {
				t.Fatalf("ComputeTURNCredentialTTL = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDeriveTURNRESTCredentialFormatAndNoSecretInError(t *testing.T) {
	now := time.Unix(1770000000, 0).UTC()
	secret := "owner-scoped-turn-secret-sentinel-99"
	cred1, err := lend.DeriveTURNRESTCredential(secret, now, 10*time.Minute)
	if err != nil {
		t.Fatalf("DeriveTURNRESTCredential: %v", err)
	}
	cred2, err := lend.DeriveTURNRESTCredential(secret, now, 10*time.Minute)
	if err != nil {
		t.Fatalf("DeriveTURNRESTCredential 2: %v", err)
	}
	if cred1.Username == cred2.Username {
		t.Fatalf("expected distinct random opaque IDs across derivations, got %q", cred1.Username)
	}

	parts := strings.Split(cred1.Username, ":")
	if len(parts) != 2 {
		t.Fatalf("username %q does not match <expiry>:<opaque>", cred1.Username)
	}
	exp, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || exp != now.Add(10*time.Minute).Unix() {
		t.Fatalf("expiry = %q (err=%v), want %d", parts[0], err, now.Add(10*time.Minute).Unix())
	}
	if len(parts[1]) != 16 {
		t.Fatalf("opaque id %q len = %d, want 16 hex chars", parts[1], len(parts[1]))
	}
	mac := hmac.New(sha1.New, []byte(secret))
	_, _ = mac.Write([]byte(cred1.Username))
	wantPass := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if cred1.Password != wantPass {
		t.Fatalf("derived password = %q, want HMAC-SHA1 base64 %q", cred1.Password, wantPass)
	}

	// Secret with forbidden control char must fail without echoing secret bytes.
	badSecret := "sentinel-secret-do-not-echo\x00tail"
	if _, err := lend.DeriveTURNRESTCredential(badSecret, now, 0); err == nil {
		t.Fatal("expected control-char secret to fail")
	} else if strings.Contains(err.Error(), "sentinel-secret-do-not-echo") {
		t.Fatalf("error echoed secret: %v", err)
	}
}

func TestConfigTURNPersistenceValidationAndRedaction(t *testing.T) {
	dir := t.TempDir()

	// Half-configured TURN fails closed.
	if _, err := (lend.Config{Version: 1, TURNURI: "turn:turn.example.test:3478"}).Normalize(); err == nil {
		t.Fatal("expected turn_uri without turn_secret to fail")
	}
	if _, err := (lend.Config{Version: 1, TURNSecret: "secret-only"}).Normalize(); err == nil {
		t.Fatal("expected turn_secret without turn_uri to fail")
	}

	cfg := lend.Config{
		Version:    1,
		Brokers:    []string{"https://relay.example.com/slot"},
		TURNURI:    "turn:turn.example.test:3478?transport=udp",
		TURNSecret: "turn-secret-sentinel-xyz",
	}
	changed, err := lend.SaveConfig(dir, cfg)
	if err != nil || !changed {
		t.Fatalf("SaveConfig: changed=%v err=%v", changed, err)
	}
	fi, err := os.Stat(lend.ConfigPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("config.json perm = %#o, want 0600", fi.Mode().Perm())
	}

	loaded, existed, err := lend.LoadConfig(dir)
	if err != nil || !existed {
		t.Fatalf("LoadConfig: existed=%v err=%v", existed, err)
	}
	if !loaded.HasTURN() || loaded.TURNURI != "turn:turn.example.test:3478" || loaded.TURNSecret != "turn-secret-sentinel-xyz" {
		t.Fatalf("unexpected loaded TURN config: %+v", loaded)
	}

	red := loaded.Redacted()
	if red.TURNURI != "" || red.TURNSecret != "" || red.HasTURN() {
		t.Fatalf("Redacted() leaked TURN fields: %+v", red)
	}
}

// The owner's TURN server is for auto mode only: under forced relay no round
// runs, and under forced direct the Host's round knows of no TURN server. The
// credential is not even made.
func TestNegotiateTURNOnlyInAutoMode(t *testing.T) {
	const uri = "turn:198.51.100.50:3478"
	for _, mode := range []lend.TransportMode{lend.TransportRelay, lend.TransportDirect, lend.TransportAuto} {
		t.Run(string(mode), func(t *testing.T) {
			_, brokerURL := startTestLendBroker(t)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			bp := setupPipeBootstrappedPair(t, ctx, brokerURL, mode, mode)
			var made atomic.Int32
			direct := newFakeDirect()
			c, h := negotiateBoth(t, ctx, bp, brokerURL, direct, func(_ bool, p *lend.NegotiateParams) {
				// On the Caller's side as well, where it must have no effect.
				p.TURNURI = uri
				p.TURNCredential = func(now time.Time, ttl time.Duration) (lend.TURNCredential, error) {
					made.Add(1)
					return lend.DeriveTURNRESTCredential("unused-secret", now, ttl)
				}
			})
			mustBoth(t, c, h)
			cr, hr := &direct.caller, &direct.host
			if mode == lend.TransportRelay {
				if cr.rounds.Load() != 0 || hr.rounds.Load() != 0 {
					t.Fatalf("forced relay ran %d and %d rounds", cr.rounds.Load(), hr.rounds.Load())
				}
			} else {
				if cr.rounds.Load() != 1 || hr.rounds.Load() != 1 {
					t.Fatalf("%d and %d rounds, want one each", cr.rounds.Load(), hr.rounds.Load())
				}
				if cr.first.TURNURI != "" || cr.first.TURNCredential != nil {
					t.Fatal("the Caller's round was given a TURN server")
				}
				if got := hr.first.TURNURI == uri && hr.first.TURNCredential != nil; got != (mode == lend.TransportAuto) {
					t.Fatalf("the Host's round got TURN URI %q (credential %v)", hr.first.TURNURI, hr.first.TURNCredential != nil)
				}
			}
			if n := made.Load(); n != 0 {
				t.Fatalf("%d TURN credentials made outside a round", n)
			}
		})
	}
}
