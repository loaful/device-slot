package lend_test

import (
	"context"
	"crypto/ed25519"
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
	"github.com/loaful/device-slot/internal/tunnel"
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
		"turns:turn.example.com:5349",
		"TURNS:turn.example.com:5349",
		"turn:turn.example.com:3478?transport=tcp",
		"turn:turn.example.com:3478?transport=tls",
		"turn:turn.example.com:3478?transport=udp&foo=bar",
		"turn:user:pass@turn.example.com:3478",
		"turn:user@turn.example.com:3478",
		"stun:turn.example.com:3478",
		"https://turn.example.com:3478",
		"turn://turn.example.com:3478",
		"turn:turn.example.com:3478/path",
		"turn:turn.example.com:3478#frag",
		"turn:[2001:db8::1]:3478",
		"turn:turn.example.com:0",
		"turn:turn.example.com:70000",
		"turn:bad_host.example.com:3478",
	}
	for _, raw := range invalid {
		if got, err := lend.ValidateTURNURI(raw); err == nil {
			t.Errorf("ValidateTURNURI(%q) = %q, want error", raw, got)
		} else if envelope.As(err).Code != envelope.CodeInvalidInput {
			t.Errorf("ValidateTURNURI(%q) code = %q, want invalid_input", raw, envelope.As(err).Code)
		}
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

type fakeCaptureDirectProvider struct {
	establishHostCalls atomic.Int32
	sawTURNURI         atomic.Value
	sawTURNCred        atomic.Bool
}

func (f *fakeCaptureDirectProvider) EstablishCaller(_ context.Context, _ lend.DirectAttemptParams) (*lend.DirectResult, error) {
	return nil, &lend.DirectFallbackError{Reason: tunnel.FallbackICETimeout}
}

func (f *fakeCaptureDirectProvider) EstablishHost(_ context.Context, p lend.DirectAttemptParams, _ <-chan lend.PathCandidates) (*lend.DirectResult, error) {
	f.establishHostCalls.Add(1)
	f.sawTURNURI.Store(p.TURNURI)
	f.sawTURNCred.Store(p.TURNCredential != nil)
	return nil, &lend.DirectFallbackError{Reason: tunnel.FallbackICETimeout}
}

func TestNegotiateHostZeroTURNCredentialReadsUnderForcedRelayAndDirect(t *testing.T) {
	_, brokerURL := startTestLendBroker(t)

	for _, mode := range []lend.TransportMode{lend.TransportRelay, lend.TransportDirect} {
		t.Run("forced_"+string(mode), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			bp := setupPipeBootstrappedPair(t, ctx, brokerURL, mode, mode)
			dataDialer, err := lend.NewLendDataDialer(brokerURL, bp.hostBoot.Grant.DataRouteID, nil)
			if err != nil {
				t.Fatal(err)
			}
			callerPub := bp.sec.CallerPriv.Public().(ed25519.PublicKey)

			var credCalls atomic.Int32
			fakeDir := &fakeCaptureDirectProvider{}
			turnCred := func(now time.Time) (lend.TURNCredential, error) {
				credCalls.Add(1)
				return lend.DeriveTURNRESTCredential("unused-secret", now, 10*time.Minute)
			}

			if mode == lend.TransportRelay {
				hDone := make(chan error, 1)
				go func() {
					res, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
						Boot:              bp.hostBoot,
						HostPriv:          bp.hostPriv,
						HostEphPriv:       bp.hostEph,
						ExpectedCallerPub: callerPub,
						DataDialer:        dataDialer,
						Direct:            fakeDir,
						TURNURI:           "turn:198.51.100.50:3478",
						TURNCredential:    turnCred,
						LeaseDL:           bp.leaseDL,
						CtlDL:             bp.ctlDL,
					})
					if res.Session != nil {
						_ = res.Session.Close()
					}
					hDone <- err
				}()
				cSess, cerr := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
					Boot:       bp.callerBoot,
					Secret:     bp.sec,
					DataDialer: dataDialer,
					Direct:     fakeDir,
					LeaseDL:    bp.leaseDL,
					CtlDL:      bp.ctlDL,
				})
				if cerr != nil {
					t.Fatalf("caller forced relay negotiate: %v", cerr)
				}
				_ = cSess.Close()
				if herr := <-hDone; herr != nil {
					t.Fatalf("host forced relay negotiate: %v", herr)
				}
				if fakeDir.establishHostCalls.Load() != 0 {
					t.Fatalf("forced relay invoked DirectProvider %d times, want 0", fakeDir.establishHostCalls.Load())
				}
			} else {
				_, _ = lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
					Boot:              bp.hostBoot,
					HostPriv:          bp.hostPriv,
					HostEphPriv:       bp.hostEph,
					ExpectedCallerPub: callerPub,
					DataDialer:        dataDialer,
					Direct:            fakeDir,
					TURNURI:           "turn:198.51.100.50:3478",
					TURNCredential:    turnCred,
					LeaseDL:           bp.leaseDL,
					CtlDL:             bp.ctlDL,
				})
				if fakeDir.establishHostCalls.Load() != 1 {
					t.Fatalf("forced direct EstablishHost calls = %d, want 1", fakeDir.establishHostCalls.Load())
				}
				if gotURI, _ := fakeDir.sawTURNURI.Load().(string); gotURI != "" {
					t.Fatalf("forced direct passed TURNURI=%q to EstablishHost, want empty", gotURI)
				}
				if fakeDir.sawTURNCred.Load() {
					t.Fatal("forced direct passed non-nil TURNCredential to EstablishHost")
				}
			}
			if credCalls.Load() != 0 {
				t.Fatalf("forced %s made %d TURN credential reads, want 0", mode, credCalls.Load())
			}
		})
	}
}
