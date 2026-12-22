package lend_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/tunnel"
)

func startLoopbackBroker(t *testing.T, observer broker.Observer, middleware func(http.Handler) http.Handler) (*httptest.Server, string) {
	t.Helper()
	srv, err := broker.NewServer(broker.Config{
		BrokerID:   "test-lend-broker",
		PathPrefix: "/slot",
		Observer:   observer,
	})
	if err != nil {
		t.Fatalf("broker.NewServer: %v", err)
	}
	h := srv.Handler()
	if middleware != nil {
		h = middleware(h)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(func() {
		_ = srv.Close(context.Background())
		ts.Close()
	})
	return ts, ts.URL + "/slot"
}

// bufferedConnPair returns two connected loopback TCP sockets so simultaneous
// TLS fatal alerts during negative handshake tests cannot write-write deadlock
// on an unbuffered net.Pipe.
func bufferedConnPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen loopback: %v", err)
	}
	defer func() { _ = ln.Close() }()
	type acceptRes struct {
		c   net.Conn
		err error
	}
	ch := make(chan acceptRes, 1)
	go func() {
		c, aerr := ln.Accept()
		ch <- acceptRes{c: c, err: aerr}
	}()
	c1, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("net.Dial loopback: %v", err)
	}
	ar := <-ch
	if ar.err != nil {
		_ = c1.Close()
		t.Fatalf("ln.Accept loopback: %v", ar.err)
	}
	t.Cleanup(func() {
		_ = c1.Close()
		_ = ar.c.Close()
	})
	return c1, ar.c
}

func writeTestFrame(w io.Writer, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	buf := make([]byte, 4+len(raw))
	binary.BigEndian.PutUint32(buf[:4], uint32(len(raw)))
	copy(buf[4:], raw)
	_, err = w.Write(buf)
	return err
}

func readTestFrame(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func makeTestCASignedEd25519Cert(t *testing.T) tls.Certificate {
	t.Helper()
	caPub, caPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(100),
		Subject:               pkix.Name{CommonName: "Fake Web PKI CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caPub, caPriv)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leafPub, leafPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(200),
		Subject:               pkix.Name{CommonName: "ca-signed-leaf"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, leafPub, caPriv)
	if err != nil {
		t.Fatal(err)
	}
	leafCert, err := x509.ParseCertificate(leafDER)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{
		Certificate: [][]byte{leafDER, caDER},
		PrivateKey:  leafPriv,
		Leaf:        leafCert,
	}
}

func makeSelfSignedCert(t *testing.T, priv ed25519.PrivateKey) tls.Certificate {
	t.Helper()
	now := time.Now().UTC()
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(42),
		Subject:               pkix.Name{CommonName: "test-self-signed"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	pub := priv.Public().(ed25519.PublicKey)
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
		Leaf:        leaf,
	}
}

func TestBootstrapHappyPathAndBulkDataOverLoopbackBroker(t *testing.T) {
	_, brokerURL := startLoopbackBroker(t, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	for _, tc := range []struct {
		name        string
		reqRights   lend.Rights
		grantRights lend.Rights
		reqTTL      time.Duration
		grantTTL    time.Duration
		wantProfile adbproto.Profile
		useWebLink  bool
	}{
		{
			name:        "debug_direct_and_bulk_tunnel",
			reqRights:   lend.RightsDebug,
			grantRights: lend.RightsDebug,
			reqTTL:      15 * time.Minute,
			grantTTL:    10 * time.Minute,
			wantProfile: adbproto.ProfileFull,
			useWebLink:  false,
		},
		{
			name:        "narrowed_debug_to_info_via_web_link",
			reqRights:   lend.RightsDebug,
			grantRights: lend.RightsInfo,
			reqTTL:      15 * time.Minute,
			grantTTL:    5 * time.Minute,
			wantProfile: adbproto.ProfileInfo,
			useWebLink:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			secret, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
			if err != nil {
				t.Fatalf("NewCallerSecret: %v", err)
			}
			waitingCh := make(chan struct{}, 1)
			offer, err := lend.NewCallerOffer(secret, tc.reqRights, tc.reqTTL, "adb shell getprop ro.product.model", lend.CallerOfferOptions{
				OnWaiting: func() {
					select {
					case waitingCh <- struct{}{}:
					default:
					}
				},
			})
			if err != nil {
				t.Fatalf("NewCallerOffer: %v", err)
			}

			type callerRes struct {
				grant *lend.Grant
				err   error
			}
			callerCh := make(chan callerRes, 1)
			go func() {
				g, gerr := offer.WaitForGrant(ctx, nil)
				callerCh <- callerRes{grant: g, err: gerr}
			}()

			// Link is emitted only after `/v1/lend` wait is open (spec §3).
			select {
			case <-waitingCh:
			case <-ctx.Done():
				t.Fatalf("timed out waiting for caller /v1/lend wait to open")
			}

			var rawLink string
			if tc.useWebLink {
				rawLink, err = secret.WebURL("")
			} else {
				rawLink, err = secret.DirectURL()
			}
			if err != nil {
				t.Fatalf("build link: %v", err)
			}
			inv, err := lend.ParseInvitationURL(rawLink)
			if err != nil {
				t.Fatalf("ParseInvitationURL: %v", err)
			}

			hostWS, err := lend.DialLendHost(ctx, inv, []string{brokerURL}, time.Now(), nil)
			if err != nil {
				t.Fatalf("DialLendHost: %v", err)
			}
			hostConn := lend.WSToNetConn(ctx, hostWS)

			var (
				hostPriv    ed25519.PrivateKey
				rolledBack  atomic.Bool
				capturedReq lend.Request
				hostGrant   *lend.Grant
				hostAuth    tunnel.HostAuth
			)
			hostGrant, err = lend.RunProviderBootstrap(ctx, hostConn, inv, lend.ProviderBootstrapOptions{}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
				capturedReq = req
				g, hPriv, hEph, berr := lend.BuildSignedGrant(req, lend.GrantSpec{
					Serial:  "PIXEL9PRO001",
					LeaseID: "lease-lend-" + tc.name,
					Fence:   11,
					Rights:  tc.grantRights,
					TTL:     tc.grantTTL,
					DeviceProps: map[string]string{
						"ro.product.model": "Pixel 9 Pro",
					},
				})
				if berr != nil {
					return lend.ProviderDecision{}, berr
				}
				hostPriv = hPriv
				hostAuth = tunnel.HostAuth{
					Ticket:      g.Ticket,
					Route:       g.DataRouteID,
					HostPriv:    hostPriv,
					HostEphPriv: hEph,
					CheckFence: func(leaseID string, fence uint64) error {
						if leaseID != g.Ticket.LeaseID || fence != g.Ticket.Fence {
							return envelope.New(envelope.CodeSuperseded, "fence mismatch")
						}
						return nil
					},
				}
				return lend.ProviderDecision{
					Grant:      g,
					OnRollback: func() { rolledBack.Store(true) },
				}, nil
			})
			_ = hostConn.Close()
			_ = hostWS.CloseNow()
			if err != nil {
				t.Fatalf("RunProviderBootstrap: %v", err)
			}
			if rolledBack.Load() {
				t.Fatalf("unexpected rollback on successful Accept")
			}

			cres := <-callerCh
			if cres.err != nil {
				t.Fatalf("CallerOffer.WaitForGrant: %v", cres.err)
			}
			if !offer.IsConsumed() {
				t.Fatalf("expected CallerOffer rid to be consumed after Accept")
			}
			if capturedReq.RID != secret.RID || capturedReq.AdvisoryCommand != "adb shell getprop ro.product.model" {
				t.Fatalf("provider captured unexpected request: %+v", capturedReq)
			}
			if cres.grant.DataRouteID == "" || cres.grant.DataRouteID == secret.RID {
				t.Fatalf("expected fresh opaque data_route_id distinct from rid, got %q", cres.grant.DataRouteID)
			}
			if adbproto.Profile(cres.grant.Ticket.Capabilities.Profile) != tc.wantProfile {
				t.Fatalf("expected profile %q, got %q", tc.wantProfile, cres.grant.Ticket.Capabilities.Profile)
			}
			if cres.grant.Ticket.CallerLabel != tunnel.UnverifiedRemoteCallerLabel || !cres.grant.Ticket.Diskless {
				t.Fatalf("unexpected lend ticket identity: label=%q diskless=%v", cres.grant.Ticket.CallerLabel, cres.grant.Ticket.Diskless)
			}

			// Now verify post-Accept bulk data flows on the fresh opaque `/v1/data` route
			// via the existing tunnel package.
			dialer, err := lend.NewLendDataDialer(brokerURL, cres.grant.DataRouteID, nil)
			if err != nil {
				t.Fatalf("NewLendDataDialer: %v", err)
			}
			muxCfg := tunnel.MuxConfig{DialData: dialer}

			type hostTRes struct {
				tr  tunnel.StreamTransport
				err error
			}
			hostTCh := make(chan hostTRes, 1)
			go func() {
				tr, terr := tunnel.DialHostTransport(ctx, hostAuth, muxCfg)
				hostTCh <- hostTRes{tr: tr, err: terr}
			}()

			callerTr, err := tunnel.DialCallerTransport(ctx, cres.grant.Ticket, tunnel.CallerAuth{Route: cres.grant.DataRouteID,
				DisklessX25519Priv: secret.CallerDataPriv,
				ExpectedHostPub:    cres.grant.HostPubKey,
			}, muxCfg)
			if err != nil {
				t.Fatalf("DialCallerTransport: %v", err)
			}
			defer func() { _ = callerTr.Close() }()

			htr := <-hostTCh
			if htr.err != nil {
				t.Fatalf("DialHostTransport: %v", htr.err)
			}
			defer func() { _ = htr.tr.Close() }()

			// Round-trip bytes across an E2EE yamux stream over `/v1/data`.
			wantMsg := []byte("hello-over-post-accept-lend-data-tunnel:" + hostGrant.Ticket.LeaseID)
			echoErr := make(chan error, 1)
			go func() {
				st, aerr := htr.tr.AcceptStream(ctx)
				if aerr != nil {
					echoErr <- aerr
					return
				}
				defer func() { _ = st.Close() }()
				buf := make([]byte, len(wantMsg))
				if _, rerr := io.ReadFull(st, buf); rerr != nil {
					echoErr <- rerr
					return
				}
				_, werr := st.Write(buf)
				echoErr <- werr
			}()

			cStream, err := callerTr.OpenStream(ctx)
			if err != nil {
				t.Fatalf("OpenStream: %v", err)
			}
			defer func() { _ = cStream.Close() }()
			if _, err := cStream.Write(wantMsg); err != nil {
				t.Fatalf("Write stream: %v", err)
			}
			got := make([]byte, len(wantMsg))
			if _, err := io.ReadFull(cStream, got); err != nil {
				t.Fatalf("ReadFull stream: %v", err)
			}
			if !bytes.Equal(got, wantMsg) {
				t.Fatalf("stream echo mismatch: got %q want %q", got, wantMsg)
			}
			if err := <-echoErr; err != nil {
				t.Fatalf("host stream echo: %v", err)
			}
		})
	}
}

func TestBootstrapBothWayPinningAndTLSConstraints(t *testing.T) {
	now := time.Now().UTC()
	brokerURL := "https://relay.example.com/slot"
	secret, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	inv := secret.Invitation()
	pPub, pPriv, err := inv.RecipientKey()
	if err != nil {
		t.Fatal(err)
	}
	_, wrongCPriv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	wrongPPub, wrongPPriv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	_ = wrongPPub

	t.Run("empty_or_short_pins_refused", func(t *testing.T) {
		if _, err := lend.CallerServerTLSConfig(secret.CallerPriv, nil, now); err == nil {
			t.Fatalf("CallerServerTLSConfig accepted nil pin")
		}
		if _, err := lend.CallerServerTLSConfig(secret.CallerPriv, make([]byte, 16), now); err == nil {
			t.Fatalf("CallerServerTLSConfig accepted short pin")
		}
		if _, err := lend.ProviderClientTLSConfig(pPriv, nil, now); err == nil {
			t.Fatalf("ProviderClientTLSConfig accepted nil pin")
		}
		if _, err := lend.ProviderClientTLSConfig(pPriv, make([]byte, 16), now); err == nil {
			t.Fatalf("ProviderClientTLSConfig accepted short pin")
		}
	})

	t.Run("wrong_C_rejected_by_provider_before_picker", func(t *testing.T) {
		srvCfg, err := lend.CallerServerTLSConfig(wrongCPriv, pPub, now)
		if err != nil {
			t.Fatal(err)
		}
		cPipe, sPipe := bufferedConnPair(t)

		srvErrCh := make(chan error, 1)
		go func() {
			sTLS := tls.Server(sPipe, srvCfg)
			defer func() { _ = sTLS.Close() }()
			srvErrCh <- sTLS.Handshake()
		}()

		var pickerCalled atomic.Bool
		_, err = lend.RunProviderBootstrap(context.Background(), cPipe, inv, lend.ProviderBootstrapOptions{
			Now:              func() time.Time { return now },
			HandshakeTimeout: 2 * time.Second,
		}, func(context.Context, lend.Request) (lend.ProviderDecision, error) {
			pickerCalled.Store(true)
			return lend.ProviderDecision{}, nil
		})
		if err == nil {
			t.Fatalf("expected Provider to reject wrong Caller key C")
		}
		if pickerCalled.Load() {
			t.Fatalf("picker must NOT run when Caller key C fails verification")
		}
		<-srvErrCh
	})

	t.Run("wrong_P_rejected_by_caller_and_provider_never_opens_picker", func(t *testing.T) {
		offer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "", lend.CallerOfferOptions{
			Now:              func() time.Time { return now },
			HandshakeTimeout: 2 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		badInv := inv
		badInv.InviteSeed = append([]byte(nil), wrongPPriv.Seed()...)

		cPipe, sPipe := bufferedConnPair(t)

		type srvRes struct {
			terminal bool
			err      error
		}
		srvCh := make(chan srvRes, 1)
		go func() {
			_, term, serr := offer.ServeBootstrapConn(context.Background(), sPipe)
			srvCh <- srvRes{terminal: term, err: serr}
		}()

		var pickerCalled atomic.Bool
		_, perr := lend.RunProviderBootstrap(context.Background(), cPipe, badInv, lend.ProviderBootstrapOptions{
			Now:              func() time.Time { return now },
			HandshakeTimeout: 2 * time.Second,
		}, func(context.Context, lend.Request) (lend.ProviderDecision, error) {
			pickerCalled.Store(true)
			return lend.ProviderDecision{}, nil
		})
		if perr == nil {
			t.Fatalf("expected Provider with wrong P to fail bootstrap")
		}
		if pickerCalled.Load() {
			t.Fatalf("picker MUST NOT open on TLS client handshake success before Request (codex F1)")
		}
		sres := <-srvCh
		if sres.err == nil {
			t.Fatalf("expected Caller to reject wrong P")
		}
		if sres.terminal || offer.IsConsumed() {
			t.Fatalf("wrong P handshake failure must NOT consume rid (terminal=%v consumed=%v)", sres.terminal, offer.IsConsumed())
		}
	})

	t.Run("wrong_or_missing_ALPN_rejected_both_ways", func(t *testing.T) {
		srvCfg, err := lend.CallerServerTLSConfig(secret.CallerPriv, pPub, now)
		if err != nil {
			t.Fatal(err)
		}
		cliCfg, err := lend.ProviderClientTLSConfig(pPriv, secret.CallerPub, now)
		if err != nil {
			t.Fatal(err)
		}

		for _, alpn := range [][]string{{"device-slot-lend/1"}, {"h2"}, nil} {
			// Bad client ALPN against Caller server.
			c1, s1 := bufferedConnPair(t)
			badCli := cliCfg.Clone()
			badCli.NextProtos = alpn
			badCli.VerifyConnection = nil // let server enforce ALPN
			errCh := make(chan error, 1)
			go func() {
				sTLS := tls.Server(s1, srvCfg)
				defer func() { _ = sTLS.Close() }()
				errCh <- sTLS.Handshake()
			}()
			cTLS := tls.Client(c1, badCli)
			_ = cTLS.Handshake()
			_ = cTLS.Close()
			if serr := <-errCh; serr == nil {
				t.Fatalf("Caller server accepted client ALPN %v", alpn)
			}

			// Bad server ALPN against Provider client.
			c2, s2 := bufferedConnPair(t)
			badSrv := srvCfg.Clone()
			badSrv.NextProtos = alpn
			badSrv.VerifyConnection = nil // let client enforce ALPN
			go func() {
				sTLS := tls.Server(s2, badSrv)
				defer func() { _ = sTLS.Close() }()
				_ = sTLS.Handshake()
			}()
			cTLS2 := tls.Client(c2, cliCfg)
			cerr := cTLS2.Handshake()
			_ = cTLS2.Close()
			if cerr == nil {
				t.Fatalf("Provider client accepted server ALPN %v", alpn)
			}
		}
	})

	t.Run("tls12_refused_both_ways", func(t *testing.T) {
		srvCfg, err := lend.CallerServerTLSConfig(secret.CallerPriv, pPub, now)
		if err != nil {
			t.Fatal(err)
		}
		cliCfg, err := lend.ProviderClientTLSConfig(pPriv, secret.CallerPub, now)
		if err != nil {
			t.Fatal(err)
		}

		// TLS 1.2 client -> Caller TLS 1.3 server.
		c1, s1 := bufferedConnPair(t)
		tls12Cli := &tls.Config{
			MinVersion:         tls.VersionTLS12,
			MaxVersion:         tls.VersionTLS12,
			NextProtos:         []string{lend.LendALPN},
			InsecureSkipVerify: true,
			Certificates:       []tls.Certificate{makeSelfSignedCert(t, pPriv)},
		}
		errCh := make(chan error, 1)
		go func() {
			sTLS := tls.Server(s1, srvCfg)
			defer func() { _ = sTLS.Close() }()
			errCh <- sTLS.Handshake()
		}()
		cTLS := tls.Client(c1, tls12Cli)
		_ = cTLS.Handshake()
		_ = cTLS.Close()
		if serr := <-errCh; serr == nil {
			t.Fatalf("Caller server accepted TLS 1.2 client")
		}

		// TLS 1.2 server -> Provider TLS 1.3 client.
		c2, s2 := bufferedConnPair(t)
		tls12Srv := &tls.Config{
			MinVersion:   tls.VersionTLS12,
			MaxVersion:   tls.VersionTLS12,
			NextProtos:   []string{lend.LendALPN},
			Certificates: []tls.Certificate{makeSelfSignedCert(t, secret.CallerPriv)},
		}
		go func() {
			sTLS := tls.Server(s2, tls12Srv)
			defer func() { _ = sTLS.Close() }()
			_ = sTLS.Handshake()
		}()
		cTLS2 := tls.Client(c2, cliCfg)
		cerr := cTLS2.Handshake()
		_ = cTLS2.Close()
		if cerr == nil {
			t.Fatalf("Provider client accepted TLS 1.2 server")
		}
	})

	t.Run("web_pki_ca_chain_and_missing_client_cert_rejected", func(t *testing.T) {
		caSigned := makeTestCASignedEd25519Cert(t)
		srvCfg, err := lend.CallerServerTLSConfig(secret.CallerPriv, pPub, now)
		if err != nil {
			t.Fatal(err)
		}
		cliCfg, err := lend.ProviderClientTLSConfig(pPriv, secret.CallerPub, now)
		if err != nil {
			t.Fatal(err)
		}

		// Server presenting CA-signed chain -> Provider rejects.
		c1, s1 := bufferedConnPair(t)
		go func() {
			sTLS := tls.Server(s1, &tls.Config{
				MinVersion:   tls.VersionTLS13,
				MaxVersion:   tls.VersionTLS13,
				NextProtos:   []string{lend.LendALPN},
				Certificates: []tls.Certificate{caSigned},
			})
			defer func() { _ = sTLS.Close() }()
			_ = sTLS.Handshake()
		}()
		cTLS := tls.Client(c1, cliCfg)
		if err := cTLS.Handshake(); err == nil {
			t.Fatalf("Provider client accepted CA-signed cert chain instead of pinned C")
		}
		_ = cTLS.Close()

		// Client presenting CA-signed chain -> Caller rejects.
		c2, s2 := bufferedConnPair(t)
		errCh := make(chan error, 1)
		go func() {
			sTLS := tls.Server(s2, srvCfg)
			defer func() { _ = sTLS.Close() }()
			errCh <- sTLS.Handshake()
		}()
		cTLS2 := tls.Client(c2, &tls.Config{
			MinVersion:         tls.VersionTLS13,
			MaxVersion:         tls.VersionTLS13,
			NextProtos:         []string{lend.LendALPN},
			InsecureSkipVerify: true,
			Certificates:       []tls.Certificate{caSigned},
		})
		_ = cTLS2.Handshake()
		_ = cTLS2.Close()
		if serr := <-errCh; serr == nil {
			t.Fatalf("Caller server accepted CA-signed client cert chain")
		}

		// Client presenting NO certificate -> Caller rejects.
		c3, s3 := bufferedConnPair(t)
		errCh3 := make(chan error, 1)
		go func() {
			sTLS := tls.Server(s3, srvCfg)
			defer func() { _ = sTLS.Close() }()
			errCh3 <- sTLS.Handshake()
		}()
		cTLS3 := tls.Client(c3, &tls.Config{
			MinVersion:         tls.VersionTLS13,
			MaxVersion:         tls.VersionTLS13,
			NextProtos:         []string{lend.LendALPN},
			InsecureSkipVerify: true,
		})
		_ = cTLS3.Handshake()
		_ = cTLS3.Close()
		if serr := <-errCh3; serr == nil {
			t.Fatalf("Caller server accepted client without certificate")
		}
	})

	t.Run("no_tls_resumption_or_session_tickets", func(t *testing.T) {
		srvCfg, err := lend.CallerServerTLSConfig(secret.CallerPriv, pPub, now)
		if err != nil {
			t.Fatal(err)
		}
		cliCfg, err := lend.ProviderClientTLSConfig(pPriv, secret.CallerPub, now)
		if err != nil {
			t.Fatal(err)
		}
		if !srvCfg.SessionTicketsDisabled {
			t.Fatalf("Caller server must set SessionTicketsDisabled=true")
		}
		if cliCfg.ClientSessionCache != nil {
			t.Fatalf("Provider client must set ClientSessionCache=nil")
		}

		// Even if a rogue client enables a session cache, the Caller server must
		// issue zero tickets so a second handshake never resumes.
		cachedCli := cliCfg.Clone()
		cachedCli.ClientSessionCache = tls.NewLRUClientSessionCache(8)
		cachedCli.ServerName = "resume-attempt.invalid"
		for attempt := 1; attempt <= 2; attempt++ {
			cPipe, sPipe := bufferedConnPair(t)
			srvErr := make(chan error, 1)
			go func() {
				sTLS := tls.Server(sPipe, srvCfg)
				defer func() { _ = sTLS.Close() }()
				if err := sTLS.Handshake(); err != nil {
					srvErr <- err
					return
				}
				_, _ = sTLS.Write([]byte("ok"))
				srvErr <- nil
			}()
			cTLS := tls.Client(cPipe, cachedCli)
			if err := cTLS.Handshake(); err != nil {
				t.Fatalf("attempt %d handshake: %v", attempt, err)
			}
			var buf [2]byte
			if _, err := io.ReadFull(cTLS, buf[:]); err != nil {
				t.Fatalf("attempt %d read: %v", attempt, err)
			}
			if cTLS.ConnectionState().DidResume {
				t.Fatalf("attempt %d unexpectedly resumed TLS session", attempt)
			}
			_ = cTLS.Close()
			if err := <-srvErr; err != nil {
				t.Fatalf("attempt %d server: %v", attempt, err)
			}
		}
	})
}

func TestProviderRequestBeforePickerOrdering(t *testing.T) {
	now := time.Now().UTC()
	brokerURL := "https://relay.example.com/slot"
	secret, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	inv := secret.Invitation()
	pPub, _, err := inv.RecipientKey()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("silent_close_after_tls_never_opens_picker", func(t *testing.T) {
		srvCfg, err := lend.CallerServerTLSConfig(secret.CallerPriv, pPub, now)
		if err != nil {
			t.Fatal(err)
		}
		cPipe, sPipe := bufferedConnPair(t)

		go func() {
			sTLS := tls.Server(sPipe, srvCfg)
			_ = sTLS.Handshake()
			_ = sTLS.Close()
		}()

		var pickerCalled atomic.Bool
		_, err = lend.RunProviderBootstrap(context.Background(), cPipe, inv, lend.ProviderBootstrapOptions{
			Now:              func() time.Time { return now },
			HandshakeTimeout: 2 * time.Second,
		}, func(context.Context, lend.Request) (lend.ProviderDecision, error) {
			pickerCalled.Store(true)
			return lend.ProviderDecision{}, nil
		})
		if err == nil {
			t.Fatalf("expected failure when Caller closes before Request")
		}
		if pickerCalled.Load() {
			t.Fatalf("picker must NOT run when no Request arrived")
		}
	})

	badReqs := []struct {
		name    string
		payload func(base lend.Request) any
	}{
		{
			name: "mismatched_rid",
			payload: func(r lend.Request) any {
				r.RID = "0123456789abcdef0123456789abcdef"
				if r.RID == secret.RID {
					r.RID = "fedcba9876543210fedcba9876543210"
				}
				return r
			},
		},
		{
			name: "mismatched_broker_id",
			payload: func(r lend.Request) any {
				r.BrokerID = "https://other.example.com/slot"
				return r
			},
		},
		{
			name: "mismatched_caller_pub",
			payload: func(r lend.Request) any {
				otherPub, _, _ := tunnel.GenerateEd25519Keypair()
				r.CallerPub = otherPub
				return r
			},
		},
		{
			name: "mismatched_recipient_pub",
			payload: func(r lend.Request) any {
				otherPub, _, _ := tunnel.GenerateEd25519Keypair()
				r.RecipientPub = otherPub
				return r
			},
		},
		{
			name: "mismatched_offer_expires_at",
			payload: func(r lend.Request) any {
				r.OfferExpiresAtUnix = secret.ExpiresAt.Unix() - 1
				return r
			},
		},
		{
			name: "unknown_rights",
			payload: func(r lend.Request) any {
				r.Rights = lend.Rights("root")
				return r
			},
		},
		{
			name: "unknown_json_field",
			payload: func(r lend.Request) any {
				raw, _ := json.Marshal(r)
				var m map[string]any
				_ = json.Unmarshal(raw, &m)
				m["extra_smuggled"] = true
				return m
			},
		},
	}

	baseOffer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "adb devices", lend.CallerOfferOptions{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range badReqs {
		t.Run("bad_request_"+tc.name, func(t *testing.T) {
			srvCfg, err := lend.CallerServerTLSConfig(secret.CallerPriv, pPub, now)
			if err != nil {
				t.Fatal(err)
			}
			cPipe, sPipe := bufferedConnPair(t)

			go func() {
				sTLS := tls.Server(sPipe, srvCfg)
				defer func() { _ = sTLS.Close() }()
				if herr := sTLS.Handshake(); herr == nil {
					_ = writeTestFrame(sTLS, tc.payload(baseOffer.Request))
				}
			}()

			var pickerCalled atomic.Bool
			_, err = lend.RunProviderBootstrap(context.Background(), cPipe, inv, lend.ProviderBootstrapOptions{
				Now:              func() time.Time { return now },
				HandshakeTimeout: 2 * time.Second,
			}, func(context.Context, lend.Request) (lend.ProviderDecision, error) {
				pickerCalled.Store(true)
				return lend.ProviderDecision{}, nil
			})
			if err == nil {
				t.Fatalf("expected Provider to refuse bad Request %s", tc.name)
			}
			if pickerCalled.Load() {
				t.Fatalf("picker must NOT run on invalid Request %s", tc.name)
			}
		})
	}
}

func TestGrantBindingSwappedRequestAndAlteredGrant(t *testing.T) {
	now := time.Now().UTC()
	brokerURL := "https://relay.example.com/slot"
	secret, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	offer, err := lend.NewCallerOffer(secret, lend.RightsInfo, 10*time.Minute, "adb shell getprop ro.product.model", lend.CallerOfferOptions{
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	baseReq := offer.Request

	makeGrant := func(req lend.Request, rights lend.Rights, ttl time.Duration) (*lend.Grant, ed25519.PrivateKey) {
		g, hPriv, _, gerr := lend.BuildSignedGrant(req, lend.GrantSpec{
			Serial:   "SER001",
			LeaseID:  "lease-001",
			Fence:    5,
			Rights:   rights,
			TTL:      ttl,
			IssuedAt: now,
		})
		if gerr != nil {
			t.Fatalf("BuildSignedGrant: %v", gerr)
		}
		return g, hPriv
	}

	// Sanity check baseline passes.
	validGrant, _ := makeGrant(baseReq, lend.RightsInfo, 10*time.Minute)
	if err := lend.VerifyGrant(validGrant, baseReq, now.Add(time.Second)); err != nil {
		t.Fatalf("baseline VerifyGrant failed: %v", err)
	}

	t.Run("swapped_request_rejected_and_no_accept_sent", func(t *testing.T) {
		swappedReq := baseReq
		swappedReq.AdvisoryCommand = "adb shell rm -rf /sdcard/*"
		swappedGrant, _ := makeGrant(swappedReq, lend.RightsInfo, 10*time.Minute)
		if err := lend.VerifyGrant(swappedGrant, baseReq, now.Add(time.Second)); err == nil {
			t.Fatalf("VerifyGrant accepted Grant built for swapped Request")
		} else if envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
			t.Fatalf("expected CodeApprovalBindingFailed, got %v", err)
		}

		// Also verify over a live TLS 1.3 bootstrap that Caller sends NO Accept
		// and does not consume rid when receiving a swapped-Request Grant.
		cPipe, sPipe := bufferedConnPair(t)
		_, pPriv, err := secret.Invitation().RecipientKey()
		if err != nil {
			t.Fatal(err)
		}
		cliCfg, err := lend.ProviderClientTLSConfig(pPriv, secret.CallerPub, now)
		if err != nil {
			t.Fatal(err)
		}
		peerCh := make(chan error, 1)
		go func() {
			cTLS := tls.Client(cPipe, cliCfg)
			defer func() { _ = cTLS.Close() }()
			if herr := cTLS.Handshake(); herr != nil {
				peerCh <- herr
				return
			}
			if _, rerr := readTestFrame(cTLS); rerr != nil {
				peerCh <- rerr
				return
			}
			if werr := writeTestFrame(cTLS, swappedGrant); werr != nil {
				peerCh <- werr
				return
			}
			// Caller must close without sending Accept.
			raw, rerr := readTestFrame(cTLS)
			if rerr == nil {
				peerCh <- errors.New("unexpected Accept received from Caller: " + string(raw))
				return
			}
			peerCh <- nil
		}()

		g, terminal, serr := offer.ServeBootstrapConn(context.Background(), sPipe)
		if g != nil || serr == nil {
			t.Fatalf("expected Caller to reject swapped-Request Grant, got grant=%v err=%v", g, serr)
		}
		if terminal || offer.IsConsumed() {
			t.Fatalf("invalid Grant must not consume rid (terminal=%v consumed=%v)", terminal, offer.IsConsumed())
		}
		if perr := <-peerCh; perr != nil {
			t.Fatalf("adversarial provider observed unexpected behavior: %v", perr)
		}
	})

	// Mutate every committed field of Grant & Ticket (both unsigned and re-signed where relevant).
	alterCases := []struct {
		name   string
		mutate func(g *lend.Grant, hPriv ed25519.PrivateKey)
	}{
		{name: "rid", mutate: func(g *lend.Grant, _ ed25519.PrivateKey) { g.RID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" }},
		{name: "broker_id", mutate: func(g *lend.Grant, _ ed25519.PrivateKey) { g.BrokerID = "https://other.example.com/slot" }},
		{name: "data_route_id_changed", mutate: func(g *lend.Grant, _ ed25519.PrivateKey) { g.DataRouteID = "dr-tampered-route" }},
		{name: "data_route_id_equals_rid", mutate: func(g *lend.Grant, _ ed25519.PrivateKey) { g.DataRouteID = baseReq.RID }},
		{name: "host_pub_swapped", mutate: func(g *lend.Grant, _ ed25519.PrivateKey) {
			otherPub, otherPriv, _ := tunnel.GenerateEd25519Keypair()
			g.HostPubKey = otherPub
			_ = tunnel.SignTicket(g.Ticket, otherPriv)
		}},
		{name: "serial_mutated_resigned", mutate: func(g *lend.Grant, hPriv ed25519.PrivateKey) {
			g.Ticket.Serial = "OTHER_PHONE"
			_ = tunnel.SignTicket(g.Ticket, hPriv)
		}},
		{name: "lease_id_mutated_resigned", mutate: func(g *lend.Grant, hPriv ed25519.PrivateKey) {
			g.Ticket.LeaseID = "lease-other"
			_ = tunnel.SignTicket(g.Ticket, hPriv)
		}},
		{name: "fence_mutated_resigned", mutate: func(g *lend.Grant, hPriv ed25519.PrivateKey) {
			g.Ticket.Fence++
			_ = tunnel.SignTicket(g.Ticket, hPriv)
		}},
		{name: "expires_at_mutated_resigned", mutate: func(g *lend.Grant, hPriv ed25519.PrivateKey) {
			g.Ticket.ExpiresAtUnix -= 5
			_ = tunnel.SignTicket(g.Ticket, hPriv)
		}},
		{name: "ttl_escalated_with_matching_digest", mutate: func(g *lend.Grant, _ ed25519.PrivateKey) {
			bigReq := baseReq
			bigReq.TTLSec = int((20 * time.Minute) / time.Second)
			escalated, _ := makeGrant(bigReq, lend.RightsInfo, 20*time.Minute)
			*g = *escalated
		}},
		{name: "rights_escalated_info_to_debug", mutate: func(g *lend.Grant, _ ed25519.PrivateKey) {
			debugReq := baseReq
			debugReq.Rights = lend.RightsDebug
			escalated, _ := makeGrant(debugReq, lend.RightsDebug, 10*time.Minute)
			*g = *escalated
		}},
		{name: "future_issued_at", mutate: func(g *lend.Grant, hPriv ed25519.PrivateKey) {
			g.Ticket.IssuedAtUnix = now.Add(10 * time.Minute).Unix()
			g.Ticket.ExpiresAtUnix = now.Add(20 * time.Minute).Unix()
			_ = tunnel.SignTicket(g.Ticket, hPriv)
		}},
		{name: "host_eph_pub_mutated_resigned", mutate: func(g *lend.Grant, hPriv ed25519.PrivateKey) {
			k, _ := tunnel.GenerateX25519Keypair()
			g.Ticket.HostEphPubKey = k.PublicKey().Bytes()
			_ = tunnel.SignTicket(g.Ticket, hPriv)
		}},
		{name: "caller_data_pub_mutated_resigned", mutate: func(g *lend.Grant, hPriv ed25519.PrivateKey) {
			k, _ := tunnel.GenerateX25519Keypair()
			g.Ticket.CallerPubKey = k.PublicKey().Bytes()
			_ = tunnel.SignTicket(g.Ticket, hPriv)
		}},
		{name: "grant_digest_flipped", mutate: func(g *lend.Grant, hPriv ed25519.PrivateKey) {
			g.Ticket.GrantDigest[0] ^= 0xff
			_ = tunnel.SignTicket(g.Ticket, hPriv)
		}},
		{name: "host_signature_flipped", mutate: func(g *lend.Grant, _ ed25519.PrivateKey) {
			g.Ticket.HostSignature[0] ^= 0x01
		}},
		{name: "rights_version_tampered", mutate: func(g *lend.Grant, _ ed25519.PrivateKey) {
			g.Ticket.RightsVersion = 99
		}},
		{name: "rights_emptied", mutate: func(g *lend.Grant, _ ed25519.PrivateKey) {
			g.Ticket.Rights = ""
		}},
		{name: "allow_forward_enabled", mutate: func(g *lend.Grant, _ ed25519.PrivateKey) {
			g.Ticket.Capabilities.AllowForward = true
		}},
	}

	for _, tc := range alterCases {
		t.Run("altered_grant_"+tc.name, func(t *testing.T) {
			g, hPriv := makeGrant(baseReq, lend.RightsInfo, 10*time.Minute)
			tc.mutate(g, hPriv)
			if err := lend.VerifyGrant(g, baseReq, now.Add(time.Second)); err == nil {
				t.Fatalf("VerifyGrant unexpectedly accepted altered Grant (%s)", tc.name)
			}
		})
	}
}

func TestRIDLifecycleReentryReplayAndDeny(t *testing.T) {
	_, brokerURL := startLoopbackBroker(t, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	t.Run("rogue_tls_and_cancel_do_not_consume_rid_then_grant_consumes_and_blocks_replay", func(t *testing.T) {
		secret, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		waitingCh := make(chan struct{}, 8)
		offer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "adb devices", lend.CallerOfferOptions{
			OnWaiting: func() { waitingCh <- struct{}{} },
		})
		if err != nil {
			t.Fatal(err)
		}

		type res struct {
			grant *lend.Grant
			err   error
		}
		callerCh := make(chan res, 1)
		go func() {
			g, gerr := offer.WaitForGrant(ctx, nil)
			callerCh <- res{grant: g, err: gerr}
		}()

		waitForAttempt := func() {
			t.Helper()
			select {
			case <-waitingCh:
			case <-ctx.Done():
				t.Fatalf("timed out waiting for caller /v1/lend wait")
			}
		}

		inv := secret.Invitation()

		// Attempt 1: Rogue host with wrong I' pairs and fails TLS -> rid NOT consumed.
		waitForAttempt()
		badInv := inv
		_, wrongPPriv, err := tunnel.GenerateEd25519Keypair()
		if err != nil {
			t.Fatal(err)
		}
		badInv.InviteSeed = append([]byte(nil), wrongPPriv.Seed()...)
		ws1, err := dialFreedRID(ctx, badInv, brokerURL)
		if err != nil {
			t.Fatalf("rogue DialLendHost: %v", err)
		}
		c1 := lend.WSToNetConn(ctx, ws1)
		var roguePicker atomic.Bool
		_, err = lend.RunProviderBootstrap(ctx, c1, badInv, lend.ProviderBootstrapOptions{HandshakeTimeout: 2 * time.Second}, func(context.Context, lend.Request) (lend.ProviderDecision, error) {
			roguePicker.Store(true)
			return lend.ProviderDecision{}, nil
		})
		_ = c1.Close()
		_ = ws1.CloseNow()
		if err == nil || roguePicker.Load() {
			t.Fatalf("rogue host should have failed before picker (err=%v picker=%v)", err, roguePicker.Load())
		}

		// Attempt 2: Legitimate owner opens picker and Cancels -> rid NOT consumed, Caller re-enters wait.
		waitForAttempt()
		ws2, err := dialFreedRID(ctx, inv, brokerURL)
		if err != nil {
			t.Fatalf("cancel DialLendHost: %v", err)
		}
		c2 := lend.WSToNetConn(ctx, ws2)
		_, err = lend.RunProviderBootstrap(ctx, c2, inv, lend.ProviderBootstrapOptions{}, func(context.Context, lend.Request) (lend.ProviderDecision, error) {
			return lend.ProviderDecision{}, nil // silent Cancel
		})
		_ = c2.Close()
		_ = ws2.CloseNow()
		if err == nil || envelope.As(err).Code != envelope.CodeLeaseNotApproved {
			t.Fatalf("expected CodeLeaseNotApproved on Cancel, got %v", err)
		}
		if offer.IsConsumed() {
			t.Fatalf("Cancel must NOT consume rid")
		}

		// Attempt 3: Legitimate owner clicks same link again and Grants -> succeeds & consumes rid!
		waitForAttempt()
		ws3, err := dialFreedRID(ctx, inv, brokerURL)
		if err != nil {
			t.Fatalf("grant DialLendHost: %v", err)
		}
		c3 := lend.WSToNetConn(ctx, ws3)
		_, err = lend.RunProviderBootstrap(ctx, c3, inv, lend.ProviderBootstrapOptions{}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
			g, _, _, berr := lend.BuildSignedGrant(req, lend.GrantSpec{
				Serial:  "SER-REENTRY",
				LeaseID: "lease-reentry-1",
				Fence:   1,
				Rights:  lend.RightsDebug,
				TTL:     10 * time.Minute,
			})
			if berr != nil {
				return lend.ProviderDecision{}, berr
			}
			return lend.ProviderDecision{Grant: g}, nil
		})
		_ = c3.Close()
		_ = ws3.CloseNow()
		if err != nil {
			t.Fatalf("grant RunProviderBootstrap after re-entry: %v", err)
		}

		cres := <-callerCh
		if cres.err != nil || cres.grant == nil {
			t.Fatalf("CallerOffer.WaitForGrant failed after re-entry: grant=%v err=%v", cres.grant, cres.err)
		}
		if !offer.IsConsumed() {
			t.Fatalf("expected rid consumed after Accept")
		}

		// Replay test 1: CallerOffer refuses any further WaitForGrant or ServeBootstrapConn.
		if _, rerr := offer.WaitForGrant(ctx, nil); envelope.As(rerr).Code != envelope.CodeSuperseded {
			t.Fatalf("expected CodeSuperseded on WaitForGrant replay, got %v", rerr)
		}
		pA, pB := net.Pipe()
		defer func() { _ = pA.Close(); _ = pB.Close() }()
		if _, term, rerr := offer.ServeBootstrapConn(ctx, pA); !term || envelope.As(rerr).Code != envelope.CodeSuperseded {
			t.Fatalf("expected terminal CodeSuperseded on ServeBootstrapConn replay, got term=%v err=%v", term, rerr)
		}

		// Replay test 2: Late second Host dialing same rid gets 404 (no caller waiting).
		if _, herr := dialFreedRID(ctx, inv, brokerURL); envelope.As(herr).Code != envelope.CodeNotFound {
			t.Fatalf("expected CodeNotFound on replayed rid host dial, got %v", herr)
		}
	})

	t.Run("authenticated_deny_consumes_rid_and_exits_lease_not_approved", func(t *testing.T) {
		secret, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		waitingCh := make(chan struct{}, 2)
		offer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "", lend.CallerOfferOptions{
			OnWaiting: func() { waitingCh <- struct{}{} },
		})
		if err != nil {
			t.Fatal(err)
		}
		callerErrCh := make(chan error, 1)
		go func() {
			_, gerr := offer.WaitForGrant(ctx, nil)
			callerErrCh <- gerr
		}()

		select {
		case <-waitingCh:
		case <-ctx.Done():
			t.Fatalf("timed out waiting for caller wait")
		}

		inv := secret.Invitation()
		ws, err := dialFreedRID(ctx, inv, brokerURL)
		if err != nil {
			t.Fatalf("DialLendHost: %v", err)
		}
		hConn := lend.WSToNetConn(ctx, ws)
		_, perr := lend.RunProviderBootstrap(ctx, hConn, inv, lend.ProviderBootstrapOptions{}, func(context.Context, lend.Request) (lend.ProviderDecision, error) {
			return lend.ProviderDecision{Deny: true, DenyReason: "owner clicked Deny\x1b[31m"}, nil
		})
		_ = hConn.Close()
		_ = ws.CloseNow()
		if envelope.As(perr).Code != envelope.CodeLeaseNotApproved {
			t.Fatalf("expected Provider CodeLeaseNotApproved on Deny, got %v", perr)
		}

		cerr := <-callerErrCh
		ae := envelope.As(cerr)
		if ae.Code != envelope.CodeLeaseNotApproved {
			t.Fatalf("expected Caller CodeLeaseNotApproved (exit 3) on Deny, got %v", cerr)
		}
		if strings.Contains(ae.Message, "\x1b") {
			t.Fatalf("Deny reason must sanitize control characters, got %q", ae.Message)
		}
		if !offer.IsConsumed() {
			t.Fatalf("authenticated Deny must consume rid")
		}
		if _, rerr := offer.WaitForGrant(ctx, nil); envelope.As(rerr).Code != envelope.CodeSuperseded {
			t.Fatalf("expected CodeSuperseded on WaitForGrant after Deny, got %v", rerr)
		}
		if _, herr := dialFreedRID(ctx, inv, brokerURL); envelope.As(herr).Code != envelope.CodeNotFound {
			t.Fatalf("expected CodeNotFound on second host dial after Deny, got %v", herr)
		}
	})

	t.Run("monotonic_expiry_even_if_wall_clock_jumps_backward", func(t *testing.T) {
		t0 := time.Now()
		secret, err := lend.NewCallerSecret(brokerURL, 2*time.Second, t0)
		if err != nil {
			t.Fatal(err)
		}
		if secret.IsExpiredAt(t0.Add(-5*time.Minute), 1*time.Second) {
			t.Fatalf("should not be expired before OfferTTL")
		}
		if !secret.IsExpiredAt(t0.Add(-5*time.Minute), 2*time.Second) {
			t.Fatalf("must expire when monotonic elapsed reaches OfferTTL even if wall clock jumped backward")
		}
		if !secret.IsExpiredAt(t0.Add(3*time.Second), 500*time.Millisecond) {
			t.Fatalf("must expire when wall clock passes ExpiresAt even if monotonic elapsed is smaller")
		}
	})
}

func TestLateMissingAndMismatchedAcceptRollsBack(t *testing.T) {
	now := time.Now().UTC()
	brokerURL := "https://relay.example.com/slot"

	newPair := func(t *testing.T) (*lend.CallerSecret, *lend.CallerOffer, lend.Invitation, *tls.Config) {
		t.Helper()
		secret, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
		if err != nil {
			t.Fatal(err)
		}
		offer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "", lend.CallerOfferOptions{
			Now: func() time.Time { return now },
		})
		if err != nil {
			t.Fatal(err)
		}
		inv := secret.Invitation()
		pPub, _, err := inv.RecipientKey()
		if err != nil {
			t.Fatal(err)
		}
		srvCfg, err := lend.CallerServerTLSConfig(secret.CallerPriv, pPub, now)
		if err != nil {
			t.Fatal(err)
		}
		return secret, offer, inv, srvCfg
	}

	makeDecision := func(t *testing.T, rolledBack *atomic.Bool) func(context.Context, lend.Request) (lend.ProviderDecision, error) {
		return func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
			g, _, _, err := lend.BuildSignedGrant(req, lend.GrantSpec{
				Serial:   "SER-ACCEPT",
				LeaseID:  "lease-accept-1",
				Fence:    9,
				Rights:   lend.RightsDebug,
				TTL:      10 * time.Minute,
				IssuedAt: now,
			})
			if err != nil {
				return lend.ProviderDecision{}, err
			}
			return lend.ProviderDecision{
				Grant:      g,
				OnRollback: func() { rolledBack.Store(true) },
			}, nil
		}
	}

	t.Run("late_accept_rolls_back", func(t *testing.T) {
		secret, offer, inv, srvCfg := newPair(t)
		cPipe, sPipe := bufferedConnPair(t)

		go func() {
			sTLS := tls.Server(sPipe, srvCfg)
			defer func() { _ = sTLS.Close() }()
			if err := sTLS.Handshake(); err != nil {
				return
			}
			if err := writeTestFrame(sTLS, offer.Request); err != nil {
				return
			}
			rawG, err := readTestFrame(sTLS)
			if err != nil {
				return
			}
			var g lend.Grant
			if err := json.Unmarshal(rawG, &g); err != nil {
				return
			}
			time.Sleep(250 * time.Millisecond)
			_ = writeTestFrame(sTLS, lend.Accept{
				Type:        "accept",
				Version:     lend.ProtocolVersion,
				RID:         secret.RID,
				GrantDigest: g.Ticket.GrantDigest,
			})
		}()

		var rolledBack atomic.Bool
		g, err := lend.RunProviderBootstrap(context.Background(), cPipe, inv, lend.ProviderBootstrapOptions{
			Now:           func() time.Time { return now },
			AcceptTimeout: 80 * time.Millisecond,
		}, makeDecision(t, &rolledBack))
		if g != nil || err == nil {
			t.Fatalf("expected late Accept to fail, got grant=%v err=%v", g, err)
		}
		if envelope.As(err).Code != envelope.CodeDeviceCodeExpired {
			t.Fatalf("expected CodeDeviceCodeExpired on late Accept, got %v", err)
		}
		if !rolledBack.Load() {
			t.Fatalf("late Accept MUST invoke OnRollback")
		}
	})

	t.Run("missing_accept_eof_rolls_back", func(t *testing.T) {
		_, offer, inv, srvCfg := newPair(t)
		cPipe, sPipe := bufferedConnPair(t)

		go func() {
			sTLS := tls.Server(sPipe, srvCfg)
			defer func() { _ = sTLS.Close() }()
			if err := sTLS.Handshake(); err != nil {
				return
			}
			_ = writeTestFrame(sTLS, offer.Request)
			_, _ = readTestFrame(sTLS) // read Grant, then drop without Accept
		}()

		var rolledBack atomic.Bool
		_, err := lend.RunProviderBootstrap(context.Background(), cPipe, inv, lend.ProviderBootstrapOptions{
			Now:           func() time.Time { return now },
			AcceptTimeout: 2 * time.Second,
		}, makeDecision(t, &rolledBack))
		if err == nil || envelope.As(err).Code != envelope.CodeLeaseNotApproved {
			t.Fatalf("expected CodeLeaseNotApproved on missing Accept, got %v", err)
		}
		if !rolledBack.Load() {
			t.Fatalf("missing Accept MUST invoke OnRollback")
		}
	})

	t.Run("mismatched_accept_digest_rolls_back", func(t *testing.T) {
		secret, offer, inv, srvCfg := newPair(t)
		cPipe, sPipe := bufferedConnPair(t)

		go func() {
			sTLS := tls.Server(sPipe, srvCfg)
			defer func() { _ = sTLS.Close() }()
			if err := sTLS.Handshake(); err != nil {
				return
			}
			_ = writeTestFrame(sTLS, offer.Request)
			rawG, err := readTestFrame(sTLS)
			if err != nil {
				return
			}
			var g lend.Grant
			_ = json.Unmarshal(rawG, &g)
			badDigest := append([]byte(nil), g.Ticket.GrantDigest...)
			badDigest[0] ^= 0xff
			_ = writeTestFrame(sTLS, lend.Accept{
				Type:        "accept",
				Version:     lend.ProtocolVersion,
				RID:         secret.RID,
				GrantDigest: badDigest,
			})
		}()

		var rolledBack atomic.Bool
		_, err := lend.RunProviderBootstrap(context.Background(), cPipe, inv, lend.ProviderBootstrapOptions{
			Now:           func() time.Time { return now },
			AcceptTimeout: 2 * time.Second,
		}, makeDecision(t, &rolledBack))
		if err == nil || envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
			t.Fatalf("expected CodeApprovalBindingFailed on bad Accept digest, got %v", err)
		}
		if !rolledBack.Load() {
			t.Fatalf("mismatched Accept digest MUST invoke OnRollback")
		}
	})

	t.Run("ctx_cancel_while_waiting_accept_rolls_back_promptly", func(t *testing.T) {
		_, offer, inv, srvCfg := newPair(t)
		cPipe, sPipe := bufferedConnPair(t)

		grantRead := make(chan struct{})
		doneSrv := make(chan struct{})
		go func() {
			defer close(doneSrv)
			sTLS := tls.Server(sPipe, srvCfg)
			defer func() { _ = sTLS.Close() }()
			if err := sTLS.Handshake(); err != nil {
				return
			}
			_ = writeTestFrame(sTLS, offer.Request)
			if _, err := readTestFrame(sTLS); err == nil {
				close(grantRead)
				// Hang indefinitely without sending Accept.
				var b [1]byte
				_, _ = sTLS.Read(b[:])
			}
		}()

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-grantRead
			cancel()
		}()

		var rolledBack atomic.Bool
		start := time.Now()
		_, err := lend.RunProviderBootstrap(ctx, cPipe, inv, lend.ProviderBootstrapOptions{
			Now:           func() time.Time { return now },
			AcceptTimeout: 10 * time.Second,
		}, makeDecision(t, &rolledBack))
		if err == nil {
			t.Fatalf("expected error on ctx cancel")
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("ctx cancel took too long to unblock Accept wait: %s", time.Since(start))
		}
		if !rolledBack.Load() {
			t.Fatalf("ctx cancel during Accept wait MUST invoke OnRollback")
		}
		_ = cPipe.Close()
		<-doneSrv
	})
}

func TestBrokerExactMatchZeroDialsAndRedirectRefusal(t *testing.T) {
	now := time.Now().UTC()

	t.Run("exact_match_refusal_performs_zero_dials_and_redacts_secrets", func(t *testing.T) {
		var dialCount atomic.Int64
		spyClient := &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					dialCount.Add(1)
					return nil, errors.New("unexpected network dial to " + addr)
				},
			},
		}

		configured := []string{"https://relay.example.com/slot"}
		cases := []struct {
			name   string
			broker string
			cfg    []string
		}{
			{name: "different_host", broker: "https://evil.example.com/slot", cfg: configured},
			{name: "different_prefix", broker: "https://relay.example.com/other", cfg: configured},
			{name: "different_port", broker: "https://relay.example.com:8443/slot", cfg: configured},
			{name: "loopback_mismatch", broker: "http://127.0.0.1:49999/slot", cfg: configured},
			{name: "empty_configured", broker: "https://relay.example.com/slot", cfg: nil},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				secret, err := lend.NewCallerSecret(tc.broker, 5*time.Minute, now)
				if err != nil {
					t.Fatalf("NewCallerSecret(%s): %v", tc.broker, err)
				}
				inv := secret.Invitation()
				ws, err := lend.DialLendHost(context.Background(), inv, tc.cfg, now, spyClient)
				if ws != nil {
					_ = ws.CloseNow()
					t.Fatalf("expected DialLendHost to refuse unconfigured broker %s", tc.broker)
				}
				if envelope.As(err).Code != envelope.CodeGuardRefused {
					t.Fatalf("expected CodeGuardRefused, got %v", err)
				}
				errMsg := err.Error()
				if strings.Contains(errMsg, tc.broker) {
					t.Fatalf("refusal error must not quote untrusted broker URL: %s", errMsg)
				}
				if strings.Contains(errMsg, base64.RawURLEncoding.EncodeToString(inv.InviteSeed)) {
					t.Fatalf("refusal error leaked invite seed I")
				}
				if dialCount.Load() != 0 {
					t.Fatalf("expected ZERO network dials on broker mismatch, got %d", dialCount.Load())
				}
			})
		}
	})

	t.Run("http_and_ws_redirects_disabled_zero_target_hits", func(t *testing.T) {
		var targetHits atomic.Int64
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer target.Close()

		redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
		}))
		defer redirector.Close()

		brokerURL := redirector.URL + "/slot"
		secret, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
		if err != nil {
			t.Fatal(err)
		}

		if ws, err := lend.DialLendCaller(context.Background(), secret, now, nil); err == nil {
			_ = ws.CloseNow()
			t.Fatalf("DialLendCaller followed redirect")
		}
		if ws, err := lend.DialLendHost(context.Background(), secret.Invitation(), []string{brokerURL}, now, nil); err == nil {
			_ = ws.CloseNow()
			t.Fatalf("DialLendHost followed redirect")
		}
		dialer, err := lend.NewLendDataDialer(brokerURL, "dr-redirect-test", nil)
		if err != nil {
			t.Fatal(err)
		}
		if ws, err := dialer(context.Background(), "ignored", "mux-0", "caller"); err == nil {
			_ = ws.CloseNow()
			t.Fatalf("NewLendDataDialer followed redirect")
		}
		if targetHits.Load() != 0 {
			t.Fatalf("redirect target received %d requests; redirects must be disabled", targetHits.Load())
		}
	})
}

type canaryObserver struct {
	mu         sync.Mutex
	lendFrames [][]byte
	dataFrames [][]byte
}

func (c *canaryObserver) OnDataFrame(leaseID, channel, direction string, raw []byte) ([]byte, bool) {
	cp := append([]byte(nil), raw...)
	c.mu.Lock()
	if leaseID == "lend" {
		c.lendFrames = append(c.lendFrames, cp)
	} else {
		c.dataFrames = append(c.dataFrames, cp)
	}
	c.mu.Unlock()
	return nil, false
}

func findSeedLeak(haystack []byte, seed []byte) (string, bool) {
	needles := []struct {
		encoding string
		bytes    []byte
	}{
		{"raw", seed},
		{"base64url", []byte(base64.RawURLEncoding.EncodeToString(seed))},
		{"base64std", []byte(base64.StdEncoding.EncodeToString(seed))},
		{"hex", []byte(hex.EncodeToString(seed))},
	}
	for _, n := range needles {
		if bytes.Contains(haystack, n.bytes) {
			return n.encoding, true
		}
	}
	return "", false
}

func TestRelayCanaryInviteSeedNeverReachesBroker(t *testing.T) {
	obs := &canaryObserver{}

	type httpRecord struct {
		Method   string
		RawURL   string
		RawQuery string
		Headers  http.Header
		Body     []byte
	}
	var (
		httpMu   sync.Mutex
		requests []httpRecord
	)
	capture := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body []byte
			if r.Body != nil {
				body, _ = io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(body))
			}
			httpMu.Lock()
			requests = append(requests, httpRecord{
				Method:   r.Method,
				RawURL:   r.URL.String(),
				RawQuery: r.URL.RawQuery,
				Headers:  r.Header.Clone(),
				Body:     body,
			})
			httpMu.Unlock()
			next.ServeHTTP(w, r)
		})
	}

	_, brokerURL := startLoopbackBroker(t, obs, capture)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	secret, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// Positive control: prove findSeedLeak catches a planted leak in every encoding.
	for _, sample := range [][]byte{
		secret.InviteSeed,
		[]byte("prefix-" + base64.RawURLEncoding.EncodeToString(secret.InviteSeed) + "-suffix"),
		[]byte(base64.StdEncoding.EncodeToString(secret.InviteSeed)),
		[]byte(hex.EncodeToString(secret.InviteSeed)),
	} {
		if _, leaked := findSeedLeak(sample, secret.InviteSeed); !leaked {
			t.Fatalf("canary positive control failed to detect planted seed leak")
		}
	}

	// Fetch /slot/open just as a user's browser would (fragment never sent over HTTP).
	openResp, err := http.Get(brokerURL + "/open")
	if err != nil {
		t.Fatalf("GET /open: %v", err)
	}
	_, _ = io.ReadAll(openResp.Body)
	_ = openResp.Body.Close()

	waitingCh := make(chan struct{}, 1)
	offer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "adb shell getprop ro.product.model", lend.CallerOfferOptions{
		OnWaiting: func() {
			select {
			case waitingCh <- struct{}{}:
			default:
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	callerGrantCh := make(chan *lend.Grant, 1)
	callerErrCh := make(chan error, 1)
	go func() {
		g, gerr := offer.WaitForGrant(ctx, nil)
		if gerr != nil {
			callerErrCh <- gerr
			return
		}
		callerGrantCh <- g
	}()
	<-waitingCh

	webLink, err := secret.WebURL("")
	if err != nil {
		t.Fatal(err)
	}
	inv, err := lend.ParseInvitationURL(webLink)
	if err != nil {
		t.Fatal(err)
	}

	hostWS, err := lend.DialLendHost(ctx, inv, []string{brokerURL}, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	hostConn := lend.WSToNetConn(ctx, hostWS)

	var hostAuth tunnel.HostAuth
	_, err = lend.RunProviderBootstrap(ctx, hostConn, inv, lend.ProviderBootstrapOptions{}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
		g, hPriv, hEph, berr := lend.BuildSignedGrant(req, lend.GrantSpec{
			Serial:  "SER-CANARY",
			LeaseID: "lease-canary-1",
			Fence:   2,
			Rights:  lend.RightsDebug,
			TTL:     10 * time.Minute,
		})
		if berr != nil {
			return lend.ProviderDecision{}, berr
		}
		hostAuth = tunnel.HostAuth{
			Ticket:      g.Ticket,
			Route:       g.DataRouteID,
			HostPriv:    hPriv,
			HostEphPriv: hEph,
			CheckFence:  func(string, uint64) error { return nil },
		}
		return lend.ProviderDecision{Grant: g}, nil
	})
	_ = hostConn.Close()
	_ = hostWS.CloseNow()
	if err != nil {
		t.Fatalf("RunProviderBootstrap: %v", err)
	}

	var grant *lend.Grant
	select {
	case err := <-callerErrCh:
		t.Fatalf("WaitForGrant: %v", err)
	case grant = <-callerGrantCh:
	}

	// Run post-Accept data tunnel so `/v1/data` traffic is also captured by the canary.
	dialer, err := lend.NewLendDataDialer(brokerURL, grant.DataRouteID, nil)
	if err != nil {
		t.Fatal(err)
	}
	muxCfg := tunnel.MuxConfig{DialData: dialer}
	hostTrCh := make(chan tunnel.StreamTransport, 1)
	hostErrCh := make(chan error, 1)
	go func() {
		tr, terr := tunnel.DialHostTransport(ctx, hostAuth, muxCfg)
		if terr != nil {
			hostErrCh <- terr
			return
		}
		hostTrCh <- tr
	}()
	callerTr, err := tunnel.DialCallerTransport(ctx, grant.Ticket, tunnel.CallerAuth{Route: grant.DataRouteID,
		DisklessX25519Priv: secret.CallerDataPriv,
		ExpectedHostPub:    grant.HostPubKey,
	}, muxCfg)
	if err != nil {
		t.Fatalf("DialCallerTransport: %v", err)
	}
	defer func() { _ = callerTr.Close() }()
	var hostTr tunnel.StreamTransport
	select {
	case err := <-hostErrCh:
		t.Fatalf("DialHostTransport: %v", err)
	case hostTr = <-hostTrCh:
	}
	defer func() { _ = hostTr.Close() }()

	doneEcho := make(chan error, 1)
	go func() {
		st, aerr := hostTr.AcceptStream(ctx)
		if aerr != nil {
			doneEcho <- aerr
			return
		}
		defer func() { _ = st.Close() }()
		buf := make([]byte, 12)
		if _, rerr := io.ReadFull(st, buf); rerr != nil {
			doneEcho <- rerr
			return
		}
		_, werr := st.Write(buf)
		doneEcho <- werr
	}()
	st, err := callerTr.OpenStream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Write([]byte("canary-check")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 12)
	if _, err := io.ReadFull(st, got); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	if err := <-doneEcho; err != nil {
		t.Fatal(err)
	}

	// Inspect every HTTP request and every relayed WebSocket frame.
	httpMu.Lock()
	reqs := append([]httpRecord(nil), requests...)
	httpMu.Unlock()
	obs.mu.Lock()
	lendFrames := append([][]byte(nil), obs.lendFrames...)
	dataFrames := append([][]byte(nil), obs.dataFrames...)
	obs.mu.Unlock()

	if len(reqs) < 5 {
		t.Fatalf("expected >=5 captured broker HTTP requests (/open, 2x /v1/lend, 2x /v1/data), got %d", len(reqs))
	}
	if len(lendFrames) == 0 {
		t.Fatalf("canary observer captured zero /v1/lend frames")
	}
	if len(dataFrames) == 0 {
		t.Fatalf("canary observer captured zero /v1/data frames")
	}

	for _, r := range reqs {
		var flat bytes.Buffer
		flat.WriteString(r.Method + " " + r.RawURL + "\n")
		for k, vals := range r.Headers {
			for _, v := range vals {
				flat.WriteString(k + ": " + v + "\n")
			}
		}
		flat.Write(r.Body)
		if enc, leaked := findSeedLeak(flat.Bytes(), secret.InviteSeed); leaked {
			t.Fatalf("CRITICAL: invite seed I (%s) reached broker in HTTP request %s %s", enc, r.Method, r.RawURL)
		}
		if strings.Contains(r.RawURL, "/v1/data") && strings.Contains(r.RawURL, secret.RID) {
			t.Fatalf("/v1/data URL must use opaque data_route_id, not rid: %s", r.RawURL)
		}
	}
	for i, f := range lendFrames {
		if enc, leaked := findSeedLeak(f, secret.InviteSeed); leaked {
			t.Fatalf("CRITICAL: invite seed I (%s) appeared in /v1/lend frame #%d", enc, i)
		}
	}
	for i, f := range dataFrames {
		if enc, leaked := findSeedLeak(f, secret.InviteSeed); leaked {
			t.Fatalf("CRITICAL: invite seed I (%s) appeared in /v1/data frame #%d", enc, i)
		}
	}
}

type writeInterceptConn struct {
	net.Conn
	mu        sync.Mutex
	intercept func(p []byte) (handled bool, n int, err error)
}

func (w *writeInterceptConn) setIntercept(fn func(p []byte) (bool, int, error)) {
	w.mu.Lock()
	w.intercept = fn
	w.mu.Unlock()
}

func (w *writeInterceptConn) Write(p []byte) (int, error) {
	w.mu.Lock()
	fn := w.intercept
	w.mu.Unlock()
	if fn != nil {
		if handled, n, err := fn(p); handled {
			return n, err
		}
	}
	return w.Conn.Write(p)
}

func TestS3_1_UnsentAcceptWriteFailurePreservesRIDAndSingleAccept(t *testing.T) {
	now := time.Now().UTC()
	brokerURL := "https://relay.example.com/slot"

	t.Run("zero_byte_accept_write_failure_leaves_rid_unconsumed_and_reentry_succeeds", func(t *testing.T) {
		secret, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
		if err != nil {
			t.Fatal(err)
		}
		offer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "adb devices", lend.CallerOfferOptions{
			Now: func() time.Time { return now },
		})
		if err != nil {
			t.Fatal(err)
		}
		inv := secret.Invitation()

		// Attempt 1: fail Caller's underlying Write with 0 bytes right before Accept is sent.
		c1, s1 := bufferedConnPair(t)
		ic := &writeInterceptConn{Conn: s1}

		grantSent := make(chan struct{})
		provErr1 := make(chan error, 1)
		var rolledBack1 atomic.Bool
		go func() {
			_, perr := lend.RunProviderBootstrap(context.Background(), c1, inv, lend.ProviderBootstrapOptions{
				Now:           func() time.Time { return now },
				AcceptTimeout: 2 * time.Second,
			}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
				g, _, _, berr := lend.BuildSignedGrant(req, lend.GrantSpec{
					Serial:   "SER-S31-1",
					LeaseID:  "lease-s31-1",
					Fence:    1,
					Rights:   lend.RightsDebug,
					TTL:      10 * time.Minute,
					IssuedAt: now,
				})
				if berr != nil {
					return lend.ProviderDecision{}, berr
				}
				// Arm zero-byte failure on Caller's next write (which will be Accept).
				ic.setIntercept(func(_ []byte) (bool, int, error) {
					return true, 0, errors.New("injected zero-byte transport failure")
				})
				close(grantSent)
				return lend.ProviderDecision{
					Grant:      g,
					OnRollback: func() { rolledBack1.Store(true) },
				}, nil
			})
			provErr1 <- perr
		}()

		g1, term1, err1 := offer.ServeBootstrapConn(context.Background(), ic)
		<-grantSent
		if g1 != nil || err1 == nil {
			t.Fatalf("expected Accept write failure on attempt 1, got grant=%v err=%v", g1, err1)
		}
		if term1 {
			t.Fatalf("confirmed zero-byte Accept write failure must return terminal=false")
		}
		if offer.IsConsumed() {
			t.Fatalf("confirmed zero-byte Accept write failure must NOT consume rid")
		}
		_ = s1.Close()
		if perr := <-provErr1; perr == nil {
			t.Fatalf("expected provider 1 to fail without Accept")
		}
		if !rolledBack1.Load() {
			t.Fatalf("provider 1 must roll back when Accept was never sent")
		}

		// Attempt 2: re-enter with the SAME CallerOffer -> succeeds and consumes rid!
		c2, s2 := bufferedConnPair(t)
		provCh2 := make(chan error, 1)
		go func() {
			_, perr := lend.RunProviderBootstrap(context.Background(), c2, inv, lend.ProviderBootstrapOptions{
				Now:           func() time.Time { return now },
				AcceptTimeout: 2 * time.Second,
			}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
				g, _, _, berr := lend.BuildSignedGrant(req, lend.GrantSpec{
					Serial:   "SER-S31-2",
					LeaseID:  "lease-s31-2",
					Fence:    2,
					Rights:   lend.RightsDebug,
					TTL:      10 * time.Minute,
					IssuedAt: now,
				})
				if berr != nil {
					return lend.ProviderDecision{}, berr
				}
				return lend.ProviderDecision{Grant: g}, nil
			})
			provCh2 <- perr
		}()

		g2, term2, err2 := offer.ServeBootstrapConn(context.Background(), s2)
		if err2 != nil || g2 == nil || !term2 {
			t.Fatalf("re-entry after zero-byte Accept failure must succeed, got grant=%v term=%v err=%v", g2, term2, err2)
		}
		if !offer.IsConsumed() {
			t.Fatalf("expected rid to be consumed after successful Accept")
		}
		if perr := <-provCh2; perr != nil {
			t.Fatalf("provider 2 failed: %v", perr)
		}
	})

	t.Run("partial_tls_record_accept_write_failure_rolls_back_provider_and_allows_reentry", func(t *testing.T) {
		secret, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
		if err != nil {
			t.Fatal(err)
		}
		offer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "", lend.CallerOfferOptions{
			Now: func() time.Time { return now },
		})
		if err != nil {
			t.Fatal(err)
		}
		inv := secret.Invitation()
		c1, s1 := bufferedConnPair(t)
		ic := &writeInterceptConn{Conn: s1}

		var rolledBack1 atomic.Bool
		provErr1 := make(chan error, 1)
		go func() {
			_, perr := lend.RunProviderBootstrap(context.Background(), c1, inv, lend.ProviderBootstrapOptions{
				Now:           func() time.Time { return now },
				AcceptTimeout: 2 * time.Second,
			}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
				g, _, _, berr := lend.BuildSignedGrant(req, lend.GrantSpec{
					Serial:   "SER-PARTIAL-1",
					LeaseID:  "lease-partial-1",
					Fence:    1,
					Rights:   lend.RightsDebug,
					TTL:      10 * time.Minute,
					IssuedAt: now,
				})
				if berr != nil {
					return lend.ProviderDecision{}, berr
				}
				// Forward the first 4 bytes of the TLS 1.3 Accept record over
				// loopback TCP and then fail the write (missing AEAD tag).
				ic.setIntercept(func(p []byte) (bool, int, error) {
					n := 4
					if len(p) <= n {
						return true, 0, errors.New("unexpectedly short TLS record")
					}
					written, _ := s1.Write(p[:n])
					return true, written, errors.New("injected partial TLS record write failure")
				})
				return lend.ProviderDecision{
					Grant:      g,
					OnRollback: func() { rolledBack1.Store(true) },
				}, nil
			})
			provErr1 <- perr
		}()

		g1, term1, err1 := offer.ServeBootstrapConn(context.Background(), ic)
		_ = s1.Close()
		if g1 != nil || err1 == nil {
			t.Fatalf("expected partial TLS record write error, got grant=%v err=%v", g1, err1)
		}
		if term1 || offer.IsConsumed() {
			t.Fatalf("incomplete TLS record (4 bytes, no AEAD tag) must NOT consume rid (term=%v consumed=%v)", term1, offer.IsConsumed())
		}
		if perr := <-provErr1; perr == nil || !rolledBack1.Load() {
			t.Fatalf("provider must fail to authenticate truncated TLS Accept and roll back (err=%v rolledBack=%v)", perr, rolledBack1.Load())
		}

		// Re-entry with the SAME CallerOffer must succeed cleanly.
		c2, s2 := bufferedConnPair(t)
		provErr2 := make(chan error, 1)
		go func() {
			_, perr := lend.RunProviderBootstrap(context.Background(), c2, inv, lend.ProviderBootstrapOptions{
				Now:           func() time.Time { return now },
				AcceptTimeout: 2 * time.Second,
			}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
				g, _, _, berr := lend.BuildSignedGrant(req, lend.GrantSpec{
					Serial:   "SER-PARTIAL-2",
					LeaseID:  "lease-partial-2",
					Fence:    2,
					Rights:   lend.RightsDebug,
					TTL:      10 * time.Minute,
					IssuedAt: now,
				})
				if berr != nil {
					return lend.ProviderDecision{}, berr
				}
				return lend.ProviderDecision{Grant: g}, nil
			})
			provErr2 <- perr
		}()
		g2, term2, err2 := offer.ServeBootstrapConn(context.Background(), s2)
		if err2 != nil || g2 == nil || !term2 || !offer.IsConsumed() {
			t.Fatalf("re-entry after incomplete TLS Accept must succeed (g=%v term=%v consumed=%v err=%v)", g2, term2, offer.IsConsumed(), err2)
		}
		if perr := <-provErr2; perr != nil {
			t.Fatalf("provider 2 failed: %v", perr)
		}
	})

	t.Run("full_record_uncertain_accept_write_failure_fails_closed_and_consumes_rid", func(t *testing.T) {
		secret, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
		if err != nil {
			t.Fatal(err)
		}
		offer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "", lend.CallerOfferOptions{
			Now: func() time.Time { return now },
		})
		if err != nil {
			t.Fatal(err)
		}
		inv := secret.Invitation()
		c1, s1 := bufferedConnPair(t)
		ic := &writeInterceptConn{Conn: s1}

		provDone := make(chan struct{})
		go func() {
			defer close(provDone)
			_, _ = lend.RunProviderBootstrap(context.Background(), c1, inv, lend.ProviderBootstrapOptions{
				Now:           func() time.Time { return now },
				AcceptTimeout: 2 * time.Second,
			}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
				g, _, _, berr := lend.BuildSignedGrant(req, lend.GrantSpec{
					Serial:   "SER-UNCERTAIN",
					LeaseID:  "lease-uncertain",
					Fence:    1,
					Rights:   lend.RightsDebug,
					TTL:      10 * time.Minute,
					IssuedAt: now,
				})
				if berr != nil {
					return lend.ProviderDecision{}, berr
				}
				// Deliver the ENTIRE TLS record and still report a transport error
				// (n == len(p)): delivery is uncertain/succeeded -> must fail closed.
				ic.setIntercept(func(p []byte) (bool, int, error) {
					n, _ := s1.Write(p)
					return true, n, errors.New("injected post-full-write transport error")
				})
				return lend.ProviderDecision{Grant: g}, nil
			})
		}()

		g1, term1, err1 := offer.ServeBootstrapConn(context.Background(), ic)
		_ = s1.Close()
		<-provDone
		if g1 != nil || err1 == nil {
			t.Fatalf("expected uncertain full-write error, got grant=%v err=%v", g1, err1)
		}
		if !term1 || !offer.IsConsumed() {
			t.Fatalf("uncertain full-record Accept write (n==len(p)) must fail closed and consume rid (term=%v consumed=%v)", term1, offer.IsConsumed())
		}
	})

	t.Run("websocket_accept_write_failure_over_broker_allows_reentry", func(t *testing.T) {
		_, lbBrokerURL := startLoopbackBroker(t, nil, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		secret, err := lend.NewCallerSecret(lbBrokerURL, 5*time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		offer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "", lend.CallerOfferOptions{})
		if err != nil {
			t.Fatal(err)
		}
		inv := secret.Invitation()

		// Attempt 1 over real /v1/lend WebSocket: close Caller's WS right when
		// Provider sends Grant so WSToNetConn fails writing Accept.
		callerWS1, err := lend.DialLendCaller(ctx, secret, time.Now(), nil)
		if err != nil {
			t.Fatalf("DialLendCaller 1: %v", err)
		}
		callerConn1 := lend.WSToNetConn(ctx, callerWS1)
		icWS := &writeInterceptConn{Conn: callerConn1}

		var rolledBack1 atomic.Bool
		provErr1 := make(chan error, 1)
		go func() {
			hostWS1, herr := lend.DialLendHost(ctx, inv, []string{lbBrokerURL}, time.Now(), nil)
			if herr != nil {
				provErr1 <- herr
				return
			}
			hostConn1 := lend.WSToNetConn(ctx, hostWS1)
			_, perr := lend.RunProviderBootstrap(ctx, hostConn1, inv, lend.ProviderBootstrapOptions{
				AcceptTimeout: 2 * time.Second,
			}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
				g, _, _, berr := lend.BuildSignedGrant(req, lend.GrantSpec{
					Serial:  "SER-WS-1",
					LeaseID: "lease-ws-1",
					Fence:   1,
					Rights:  lend.RightsDebug,
					TTL:     10 * time.Minute,
				})
				if berr != nil {
					return lend.ProviderDecision{}, berr
				}
				// Request has already been read by Provider; Caller's next write
				// is Accept. Close callerWS1 right before WSToNetConn.Write runs.
				icWS.setIntercept(func(_ []byte) (bool, int, error) {
					_ = callerWS1.CloseNow()
					return false, 0, nil
				})
				return lend.ProviderDecision{
					Grant:      g,
					OnRollback: func() { rolledBack1.Store(true) },
				}, nil
			})
			_ = hostConn1.Close()
			_ = hostWS1.CloseNow()
			provErr1 <- perr
		}()

		g1, term1, err1 := offer.ServeBootstrapConn(ctx, icWS)
		_ = callerConn1.Close()
		_ = callerWS1.CloseNow()
		if g1 != nil || err1 == nil {
			t.Fatalf("expected WS Accept write failure on attempt 1, got grant=%v err=%v", g1, err1)
		}
		if term1 || offer.IsConsumed() {
			t.Fatalf("WSToNetConn closed before Accept flush must NOT consume rid (term=%v consumed=%v)", term1, offer.IsConsumed())
		}
		if perr := <-provErr1; perr == nil || !rolledBack1.Load() {
			t.Fatalf("provider 1 must roll back on WS Accept drop (err=%v rolledBack=%v)", perr, rolledBack1.Load())
		}

		// Attempt 2: re-enter via WaitForGrant over the same broker with same rid -> succeeds!
		waitingCh := make(chan struct{}, 2)
		offer.OnWaiting = func() {
			select {
			case waitingCh <- struct{}{}:
			default:
			}
		}
		type waitRes struct {
			g   *lend.Grant
			err error
		}
		waitCh := make(chan waitRes, 1)
		go func() {
			g, werr := offer.WaitForGrant(ctx, nil)
			waitCh <- waitRes{g: g, err: werr}
		}()
		select {
		case <-waitingCh:
		case <-ctx.Done():
			t.Fatalf("timed out waiting for caller re-entry on /v1/lend")
		}
		hostWS2, err := lend.DialLendHost(ctx, inv, []string{lbBrokerURL}, time.Now(), nil)
		if err != nil {
			t.Fatalf("DialLendHost 2: %v", err)
		}
		hostConn2 := lend.WSToNetConn(ctx, hostWS2)
		_, err = lend.RunProviderBootstrap(ctx, hostConn2, inv, lend.ProviderBootstrapOptions{}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
			g, _, _, berr := lend.BuildSignedGrant(req, lend.GrantSpec{
				Serial:  "SER-WS-2",
				LeaseID: "lease-ws-2",
				Fence:   2,
				Rights:  lend.RightsDebug,
				TTL:     10 * time.Minute,
			})
			if berr != nil {
				return lend.ProviderDecision{}, berr
			}
			return lend.ProviderDecision{Grant: g}, nil
		})
		_ = hostConn2.Close()
		_ = hostWS2.CloseNow()
		if err != nil {
			t.Fatalf("provider 2 failed after WS re-entry: %v", err)
		}
		wres := <-waitCh
		if wres.err != nil || wres.g == nil || !offer.IsConsumed() {
			t.Fatalf("caller WaitForGrant re-entry over broker failed (g=%v consumed=%v err=%v)", wres.g, offer.IsConsumed(), wres.err)
		}
	})

	t.Run("concurrent_attempts_emit_strictly_one_accept", func(t *testing.T) {
		secret, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
		if err != nil {
			t.Fatal(err)
		}
		offer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "", lend.CallerOfferOptions{
			Now: func() time.Time { return now },
		})
		if err != nil {
			t.Fatal(err)
		}
		inv := secret.Invitation()

		c1, s1 := bufferedConnPair(t)
		c2, s2 := bufferedConnPair(t)
		ic1 := &writeInterceptConn{Conn: s1}

		inFlightAccept := make(chan struct{})
		releaseAccept := make(chan struct{})
		var acceptBlockedOnce sync.Once

		// Provider 1 delivers Grant and pauses Caller 1 inside its Accept write.
		prov1Ch := make(chan error, 1)
		go func() {
			_, perr := lend.RunProviderBootstrap(context.Background(), c1, inv, lend.ProviderBootstrapOptions{
				Now:           func() time.Time { return now },
				AcceptTimeout: 5 * time.Second,
			}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
				g, _, _, berr := lend.BuildSignedGrant(req, lend.GrantSpec{
					Serial:   "SER-CONC-1",
					LeaseID:  "lease-conc-1",
					Fence:    1,
					Rights:   lend.RightsDebug,
					TTL:      10 * time.Minute,
					IssuedAt: now,
				})
				if berr != nil {
					return lend.ProviderDecision{}, berr
				}
				ic1.setIntercept(func(p []byte) (bool, int, error) {
					acceptBlockedOnce.Do(func() {
						close(inFlightAccept)
						<-releaseAccept
					})
					return false, 0, nil
				})
				return lend.ProviderDecision{Grant: g}, nil
			})
			prov1Ch <- perr
		}()

		type callRes struct {
			g    *lend.Grant
			term bool
			err  error
		}
		res1Ch := make(chan callRes, 1)
		go func() {
			g, term, serr := offer.ServeBootstrapConn(context.Background(), ic1)
			res1Ch <- callRes{g: g, term: term, err: serr}
		}()

		// Wait until Caller 1 has claimed Accept and is mid-write.
		<-inFlightAccept

		// Now run a concurrent Provider 2 + Caller 2 on the SAME CallerOffer.
		var prov2RolledBack atomic.Bool
		prov2Ch := make(chan error, 1)
		go func() {
			_, perr := lend.RunProviderBootstrap(context.Background(), c2, inv, lend.ProviderBootstrapOptions{
				Now:           func() time.Time { return now },
				AcceptTimeout: 2 * time.Second,
			}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
				g, _, _, berr := lend.BuildSignedGrant(req, lend.GrantSpec{
					Serial:   "SER-CONC-2",
					LeaseID:  "lease-conc-2",
					Fence:    2,
					Rights:   lend.RightsDebug,
					TTL:      10 * time.Minute,
					IssuedAt: now,
				})
				if berr != nil {
					return lend.ProviderDecision{}, berr
				}
				return lend.ProviderDecision{
					Grant:      g,
					OnRollback: func() { prov2RolledBack.Store(true) },
				}, nil
			})
			prov2Ch <- perr
		}()

		g2, term2, err2 := offer.ServeBootstrapConn(context.Background(), s2)
		if g2 != nil || term2 || envelope.As(err2).Code != envelope.CodeSuperseded {
			t.Fatalf("concurrent second Accept while first is in-flight must fail with non-terminal CodeSuperseded without sending Accept, got g=%v term=%v err=%v", g2, term2, err2)
		}
		// Release Caller 1's in-flight Accept write.
		close(releaseAccept)

		r1 := <-res1Ch
		if r1.err != nil || r1.g == nil || !r1.term {
			t.Fatalf("first Accept must succeed, got g=%v term=%v err=%v", r1.g, r1.term, r1.err)
		}
		if !offer.IsConsumed() {
			t.Fatalf("expected rid permanently consumed after first Accept committed")
		}
		if perr := <-prov1Ch; perr != nil {
			t.Fatalf("provider 1 failed: %v", perr)
		}
		if perr := <-prov2Ch; perr == nil || !prov2RolledBack.Load() {
			t.Fatalf("provider 2 must not receive Accept and must roll back (err=%v rolledBack=%v)", perr, prov2RolledBack.Load())
		}
		// A third attempt AFTER commit must fail with terminal=true CodeSuperseded.
		c3, _ := bufferedConnPair(t)
		if g3, term3, err3 := offer.ServeBootstrapConn(context.Background(), c3); g3 != nil || !term3 || envelope.As(err3).Code != envelope.CodeSuperseded {
			t.Fatalf("post-commit replay must return terminal CodeSuperseded, got g=%v term=%v err=%v", g3, term3, err3)
		}
	})
}

func TestS3_2_ProviderBoundsAndRechecksLeaseDeadlineOnAccept(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	brokerURL := "https://relay.example.com/slot"

	t.Run("grant_expires_before_accept_commit_triggers_rollback", func(t *testing.T) {
		secret, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, t0)
		if err != nil {
			t.Fatal(err)
		}
		inv := secret.Invitation()
		offer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "", lend.CallerOfferOptions{
			Now: func() time.Time { return t0 },
		})
		if err != nil {
			t.Fatal(err)
		}
		pPub, _, err := inv.RecipientKey()
		if err != nil {
			t.Fatal(err)
		}
		srvCfg, err := lend.CallerServerTLSConfig(secret.CallerPriv, pPub, t0)
		if err != nil {
			t.Fatal(err)
		}

		// Provider clock starts at t0+9s, Grant expires at t0+10s (1s left), AcceptTimeout is 5s.
		var clockMu sync.Mutex
		provNow := t0.Add(9 * time.Second)
		getNow := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return provNow
		}
		advanceNow := func(d time.Duration) {
			clockMu.Lock()
			provNow = provNow.Add(d)
			clockMu.Unlock()
		}

		cPipe, sPipe := bufferedConnPair(t)
		go func() {
			sTLS := tls.Server(sPipe, srvCfg)
			defer func() { _ = sTLS.Close() }()
			if err := sTLS.Handshake(); err != nil {
				return
			}
			if err := writeTestFrame(sTLS, offer.Request); err != nil {
				return
			}
			rawG, err := readTestFrame(sTLS)
			if err != nil {
				return
			}
			var g lend.Grant
			if err := json.Unmarshal(rawG, &g); err != nil {
				return
			}
			// Advance provider clock past Grant.Ticket.ExpiresAtUnix (+2s -> t0+11s > t0+10s),
			// while still inside AcceptTimeout (5s) and offer deadline (5m).
			advanceNow(2 * time.Second)
			_ = writeTestFrame(sTLS, lend.Accept{
				Type:        "accept",
				Version:     lend.ProtocolVersion,
				RID:         secret.RID,
				GrantDigest: g.Ticket.GrantDigest,
			})
		}()

		var rolledBack atomic.Bool
		g, err := lend.RunProviderBootstrap(context.Background(), cPipe, inv, lend.ProviderBootstrapOptions{
			Now:           getNow,
			AcceptTimeout: 5 * time.Second,
		}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
			grant, _, _, berr := lend.BuildSignedGrant(req, lend.GrantSpec{
				Serial:   "SER-S32",
				LeaseID:  "lease-s32",
				Fence:    4,
				Rights:   lend.RightsDebug,
				TTL:      10 * time.Second, // IssuedAt=t0, ExpiresAt=t0+10s (1s left at provNow=t0+9s)
				IssuedAt: t0,
			})
			if berr != nil {
				return lend.ProviderDecision{}, berr
			}
			return lend.ProviderDecision{
				Grant:      grant,
				OnRollback: func() { rolledBack.Store(true) },
			}, nil
		})
		if g != nil || err == nil {
			t.Fatalf("expected expired-at-Accept Grant to fail, got grant=%v err=%v", g, err)
		}
		if envelope.As(err).Code != envelope.CodeLeaseExpired {
			t.Fatalf("expected CodeLeaseExpired, got %v", err)
		}
		if !rolledBack.Load() {
			t.Fatalf("expired-at-Accept Grant MUST invoke OnRollback")
		}
	})

	t.Run("accept_read_deadline_clamped_to_remaining_lease_time", func(t *testing.T) {
		secret, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, t0)
		if err != nil {
			t.Fatal(err)
		}
		inv := secret.Invitation()
		offer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "", lend.CallerOfferOptions{
			Now: func() time.Time { return t0 },
		})
		if err != nil {
			t.Fatal(err)
		}
		pPub, _, err := inv.RecipientKey()
		if err != nil {
			t.Fatal(err)
		}
		srvCfg, err := lend.CallerServerTLSConfig(secret.CallerPriv, pPub, t0)
		if err != nil {
			t.Fatal(err)
		}

		// Provider clock is at t0 + 9.85s; Grant expires at t0 + 10s (150ms left),
		// while AcceptTimeout is 5s. Caller stalls 2500ms -> read must time out ~150ms.
		provNow := t0.Add(9850 * time.Millisecond)
		cPipe, sPipe := bufferedConnPair(t)
		doneSrv := make(chan struct{})
		go func() {
			defer close(doneSrv)
			sTLS := tls.Server(sPipe, srvCfg)
			defer func() { _ = sTLS.Close() }()
			if err := sTLS.Handshake(); err != nil {
				return
			}
			_ = writeTestFrame(sTLS, offer.Request)
			_, _ = readTestFrame(sTLS)
			select {
			case <-time.After(2500 * time.Millisecond):
			case <-t.Context().Done():
			}
		}()

		var rolledBack atomic.Bool
		start := time.Now()
		g, err := lend.RunProviderBootstrap(context.Background(), cPipe, inv, lend.ProviderBootstrapOptions{
			Now:           func() time.Time { return provNow },
			AcceptTimeout: 5 * time.Second,
		}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
			grant, _, _, berr := lend.BuildSignedGrant(req, lend.GrantSpec{
				Serial:   "SER-S32-CLAMP",
				LeaseID:  "lease-s32-clamp",
				Fence:    5,
				Rights:   lend.RightsDebug,
				TTL:      10 * time.Second,
				IssuedAt: t0,
			})
			if berr != nil {
				return lend.ProviderDecision{}, berr
			}
			return lend.ProviderDecision{
				Grant:      grant,
				OnRollback: func() { rolledBack.Store(true) },
			}, nil
		})
		elapsed := time.Since(start)
		if g != nil || err == nil {
			t.Fatalf("expected timeout clamped to lease deadline, got grant=%v err=%v", g, err)
		}
		if envelope.As(err).Code != envelope.CodeLeaseExpired {
			t.Fatalf("expected CodeLeaseExpired on lease-bounded Accept timeout, got %v", err)
		}
		if elapsed > 1200*time.Millisecond {
			t.Fatalf("Accept wait was not bounded by lease deadline (elapsed=%s)", elapsed)
		}
		if !rolledBack.Load() {
			t.Fatalf("lease-deadline timeout MUST invoke OnRollback")
		}
		_ = cPipe.Close()
		_ = sPipe.Close()
		<-doneSrv
	})
}

func TestS3_3_RejectLowOrderX25519KeysBeforePickerAndAccept(t *testing.T) {
	now := time.Now().UTC()
	brokerURL := "https://relay.example.com/slot"
	secret, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	inv := secret.Invitation()
	pPub, pPriv, err := inv.RecipientKey()
	if err != nil {
		t.Fatal(err)
	}
	offer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "", lend.CallerOfferOptions{
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	mustHex := func(s string) []byte {
		b, derr := hex.DecodeString(s)
		if derr != nil || len(b) != 32 {
			t.Fatalf("bad hex key %q", s)
		}
		return b
	}
	lowOrderPoints := []struct {
		name string
		key  []byte
	}{
		{"all_zeros", make([]byte, 32)},
		{"order_4_one", mustHex("0100000000000000000000000000000000000000000000000000000000000000")},
		{"order_8_e0eb", mustHex("e0eb7a7c3b41b8ae1656e3faf19fc46ada098deb9c32b1fd866205165f49b800")},
		{"order_8_5f9c", mustHex("5f9c95bca3508c24b1d0b1559c83ef5b04445cc4581c8e86d8224eddd09f1157")},
		{"order_2_ecff", mustHex("ecffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f")},
		{"p_mod_edff", mustHex("edffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f")},
		{"p_plus_1_eeff", mustHex("eeffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f")},
	}

	srvCfg, err := lend.CallerServerTLSConfig(secret.CallerPriv, pPub, now)
	if err != nil {
		t.Fatal(err)
	}
	cliCfg, err := lend.ProviderClientTLSConfig(pPriv, secret.CallerPub, now)
	if err != nil {
		t.Fatal(err)
	}

	for _, pt := range lowOrderPoints {
		t.Run("bad_Xc_before_picker_"+pt.name, func(t *testing.T) {
			badReq := offer.Request
			badReq.CallerDataPub = append([]byte(nil), pt.key...)
			if err := badReq.ValidateAgainstInvitation(inv, now); err == nil {
				t.Fatalf("Request.ValidateAgainstInvitation accepted unusable X25519 key %s", pt.name)
			}
			if _, _, _, err := lend.BuildSignedGrant(badReq, lend.GrantSpec{
				Serial:   "SER-X25519",
				LeaseID:  "lease-x25519",
				Fence:    1,
				Rights:   lend.RightsDebug,
				TTL:      10 * time.Minute,
				IssuedAt: now,
			}); err == nil {
				t.Fatalf("BuildSignedGrant accepted unusable X25519 Xc %s", pt.name)
			}

			// Also verify over live TLS that RunProviderBootstrap rejects before picker.
			cPipe, sPipe := bufferedConnPair(t)
			go func() {
				sTLS := tls.Server(sPipe, srvCfg)
				defer func() { _ = sTLS.Close() }()
				if herr := sTLS.Handshake(); herr == nil {
					_ = writeTestFrame(sTLS, badReq)
				}
			}()
			var pickerCalled atomic.Bool
			_, err := lend.RunProviderBootstrap(context.Background(), cPipe, inv, lend.ProviderBootstrapOptions{
				Now:              func() time.Time { return now },
				HandshakeTimeout: 2 * time.Second,
			}, func(context.Context, lend.Request) (lend.ProviderDecision, error) {
				pickerCalled.Store(true)
				return lend.ProviderDecision{}, nil
			})
			if err == nil || pickerCalled.Load() {
				t.Fatalf("Provider must refuse low-order Xc (%s) before picker (err=%v picker=%v)", pt.name, err, pickerCalled.Load())
			}
		})

		t.Run("bad_Xh_before_accept_"+pt.name, func(t *testing.T) {
			// Craft a host-signed Grant whose HostEphPubKey is a low-order point
			// and whose GrantDigest matches that low-order HostEphPubKey!
			g, hPriv, _, err := lend.BuildSignedGrant(offer.Request, lend.GrantSpec{
				Serial:   "SER-XH",
				LeaseID:  "lease-xh",
				Fence:    2,
				Rights:   lend.RightsDebug,
				TTL:      10 * time.Minute,
				IssuedAt: now,
			})
			if err != nil {
				t.Fatal(err)
			}
			reqHash, err := lend.CanonicalRequestHash(offer.Request)
			if err != nil {
				t.Fatal(err)
			}
			g.Ticket.HostEphPubKey = append([]byte(nil), pt.key...)
			// Compute a digest if ComputeGrantDigest allows it, or keep old digest;
			// either way VerifyGrant AND ServeBootstrapConn must reject before Accept.
			if digest, derr := lend.ComputeGrantDigest(lend.GrantDigestParams{
				RequestHash:      reqHash,
				RID:              offer.Request.RID,
				BrokerID:         offer.Request.BrokerID,
				CallerPub:        offer.Request.CallerPub,
				RecipientPub:     offer.Request.RecipientPub,
				CallerDataPub:    offer.Request.CallerDataPub,
				HostDataPub:      pt.key,
				HostPubKey:       g.HostPubKey,
				Platform:         g.Ticket.Platform,
				DeviceKind:       g.Ticket.DeviceKind,
				Serial:           g.Ticket.Serial,
				RightsVersion:    g.Ticket.RightsVersion,
				Rights:           lend.Rights(g.Ticket.Rights),
				AllowScreen:      g.Ticket.Capabilities.AllowScreen,
				AllowScreenInput: g.Ticket.Capabilities.AllowScreenInput,
				LeaseID:          g.Ticket.LeaseID,
				Fence:            g.Ticket.Fence,
				ExpiresAtUnix:    g.Ticket.ExpiresAtUnix,
				DataRouteID:      g.DataRouteID,
			}); derr == nil {
				g.Ticket.GrantDigest = digest
			}
			if serr := tunnel.SignTicket(g.Ticket, hPriv); serr != nil {
				t.Fatal(serr)
			}
			if err := lend.VerifyGrant(g, offer.Request, now.Add(time.Second)); err == nil {
				t.Fatalf("VerifyGrant accepted unusable low-order Xh %s", pt.name)
			}

			// Verify over live TLS that Caller refuses without sending Accept.
			cPipe, sPipe := bufferedConnPair(t)
			peerErrCh := make(chan error, 1)
			go func() {
				cTLS := tls.Client(cPipe, cliCfg)
				defer func() { _ = cTLS.Close() }()
				if herr := cTLS.Handshake(); herr != nil {
					peerErrCh <- herr
					return
				}
				if _, rerr := readTestFrame(cTLS); rerr != nil {
					peerErrCh <- rerr
					return
				}
				if werr := writeTestFrame(cTLS, g); werr != nil {
					peerErrCh <- werr
					return
				}
				if raw, rerr := readTestFrame(cTLS); rerr == nil {
					peerErrCh <- errors.New("caller unexpectedly sent Accept for low-order Xh: " + string(raw))
					return
				}
				peerErrCh <- nil
			}()
			gotG, term, serr := offer.ServeBootstrapConn(context.Background(), sPipe)
			if gotG != nil || serr == nil || term || offer.IsConsumed() {
				t.Fatalf("Caller must reject low-order Xh (%s) without consuming rid (g=%v term=%v consumed=%v err=%v)", pt.name, gotG, term, offer.IsConsumed(), serr)
			}
			if perr := <-peerErrCh; perr != nil {
				t.Fatalf("peer check failed for %s: %v", pt.name, perr)
			}
		})
	}
}

func writeRawTestFrame(w io.Writer, raw []byte) error {
	buf := make([]byte, 4+len(raw))
	binary.BigEndian.PutUint32(buf[:4], uint32(len(raw)))
	copy(buf[4:], raw)
	_, err := w.Write(buf)
	return err
}

func TestS3_4_RejectDuplicateJSONKeysAcrossBootstrapMessages(t *testing.T) {
	now := time.Now().UTC()
	brokerURL := "https://relay.example.com/slot"
	secret, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	inv := secret.Invitation()
	pPub, pPriv, err := inv.RecipientKey()
	if err != nil {
		t.Fatal(err)
	}
	offer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "adb devices", lend.CallerOfferOptions{
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	srvCfg, err := lend.CallerServerTLSConfig(secret.CallerPriv, pPub, now)
	if err != nil {
		t.Fatal(err)
	}
	cliCfg, err := lend.ProviderClientTLSConfig(pPriv, secret.CallerPub, now)
	if err != nil {
		t.Fatal(err)
	}

	reqRaw, err := json.Marshal(offer.Request)
	if err != nil {
		t.Fatal(err)
	}
	dupReqExact := bytes.Replace(reqRaw, []byte(`"rights":"debug"`), []byte(`"rights":"info","rights":"debug"`), 1)
	dupReqCase := bytes.Replace(reqRaw, []byte(`"rights":"debug"`), []byte(`"rights":"info","RIGHTS":"debug"`), 1)

	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"request_duplicate_exact_rights", dupReqExact},
		{"request_duplicate_casefolded_rights", dupReqCase},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cPipe, sPipe := bufferedConnPair(t)
			go func() {
				sTLS := tls.Server(sPipe, srvCfg)
				defer func() { _ = sTLS.Close() }()
				if herr := sTLS.Handshake(); herr == nil {
					_ = writeRawTestFrame(sTLS, tc.raw)
				}
			}()
			var pickerCalled atomic.Bool
			_, perr := lend.RunProviderBootstrap(context.Background(), cPipe, inv, lend.ProviderBootstrapOptions{
				Now:              func() time.Time { return now },
				HandshakeTimeout: 2 * time.Second,
			}, func(context.Context, lend.Request) (lend.ProviderDecision, error) {
				pickerCalled.Store(true)
				return lend.ProviderDecision{}, nil
			})
			if perr == nil || pickerCalled.Load() {
				t.Fatalf("Provider must reject %s before picker (err=%v picker=%v)", tc.name, perr, pickerCalled.Load())
			}
		})
	}

	validGrant, _, _, err := lend.BuildSignedGrant(offer.Request, lend.GrantSpec{
		Serial:      "SER-DUP",
		LeaseID:     "lease-dup",
		Fence:       3,
		Rights:      lend.RightsDebug,
		TTL:         10 * time.Minute,
		IssuedAt:    now,
		DeviceProps: map[string]string{"ro.product.model": "Pixel 9"},
	})
	if err != nil {
		t.Fatal(err)
	}
	grantRaw, err := json.Marshal(validGrant)
	if err != nil {
		t.Fatal(err)
	}

	decisionDupCases := []struct {
		name string
		raw  []byte
	}{
		{
			name: "decision_duplicate_type_dispatch",
			raw:  []byte(`{"type":"grant","type":"deny","v":2,"rid":"` + secret.RID + `"}`),
		},
		{
			name: "decision_duplicate_casefolded_type_dispatch",
			raw:  []byte(`{"type":"deny","TYPE":"grant","v":2,"rid":"` + secret.RID + `"}`),
		},
		{
			name: "grant_duplicate_nested_ticket_serial",
			raw:  bytes.Replace(grantRaw, []byte(`"serial":"SER-DUP"`), []byte(`"serial":"EVIL","serial":"SER-DUP"`), 1),
		},
		{
			name: "grant_duplicate_nested_capabilities_allow_forward",
			raw:  bytes.Replace(grantRaw, []byte(`"allow_forward":false`), []byte(`"allow_forward":true,"allow_forward":false`), 1),
		},
		{
			name: "grant_duplicate_nested_device_props",
			raw:  bytes.Replace(grantRaw, []byte(`"ro.product.model":"Pixel 9"`), []byte(`"ro.product.model":"Fake","ro.product.model":"Pixel 9"`), 1),
		},
	}

	for _, tc := range decisionDupCases {
		t.Run(tc.name, func(t *testing.T) {
			cPipe, sPipe := bufferedConnPair(t)
			peerErrCh := make(chan error, 1)
			go func() {
				cTLS := tls.Client(cPipe, cliCfg)
				defer func() { _ = cTLS.Close() }()
				if herr := cTLS.Handshake(); herr != nil {
					peerErrCh <- herr
					return
				}
				if _, rerr := readTestFrame(cTLS); rerr != nil {
					peerErrCh <- rerr
					return
				}
				if werr := writeRawTestFrame(cTLS, tc.raw); werr != nil {
					peerErrCh <- werr
					return
				}
				if raw, rerr := readTestFrame(cTLS); rerr == nil {
					peerErrCh <- errors.New("caller unexpectedly sent Accept on duplicate JSON key: " + string(raw))
					return
				}
				peerErrCh <- nil
			}()
			g, term, serr := offer.ServeBootstrapConn(context.Background(), sPipe)
			if g != nil || serr == nil || term || offer.IsConsumed() {
				t.Fatalf("Caller must reject %s without consuming rid (g=%v term=%v consumed=%v err=%v)", tc.name, g, term, offer.IsConsumed(), serr)
			}
			if perr := <-peerErrCh; perr != nil {
				t.Fatalf("peer check failed for %s: %v", tc.name, perr)
			}
		})
	}

	t.Run("accept_duplicate_grant_digest_rejected_and_rolls_back", func(t *testing.T) {
		cPipe, sPipe := bufferedConnPair(t)
		go func() {
			sTLS := tls.Server(sPipe, srvCfg)
			defer func() { _ = sTLS.Close() }()
			if herr := sTLS.Handshake(); herr != nil {
				return
			}
			_ = writeTestFrame(sTLS, offer.Request)
			rawG, rerr := readTestFrame(sTLS)
			if rerr != nil {
				return
			}
			var g lend.Grant
			_ = json.Unmarshal(rawG, &g)
			accRaw, _ := json.Marshal(lend.Accept{
				Type:        "accept",
				Version:     lend.ProtocolVersion,
				RID:         secret.RID,
				GrantDigest: g.Ticket.GrantDigest,
			})
			b64Digest := base64.StdEncoding.EncodeToString(g.Ticket.GrantDigest)
			dupAcc := bytes.Replace(accRaw,
				[]byte(`"grant_digest":"`+b64Digest+`"`),
				[]byte(`"grant_digest":"AAAA","grant_digest":"`+b64Digest+`"`),
				1,
			)
			_ = writeRawTestFrame(sTLS, dupAcc)
		}()
		var rolledBack atomic.Bool
		g, perr := lend.RunProviderBootstrap(context.Background(), cPipe, inv, lend.ProviderBootstrapOptions{
			Now:           func() time.Time { return now },
			AcceptTimeout: 2 * time.Second,
		}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
			grant, _, _, berr := lend.BuildSignedGrant(req, lend.GrantSpec{
				Serial:   "SER-ACC-DUP",
				LeaseID:  "lease-acc-dup",
				Fence:    7,
				Rights:   lend.RightsDebug,
				TTL:      10 * time.Minute,
				IssuedAt: now,
			})
			if berr != nil {
				return lend.ProviderDecision{}, berr
			}
			return lend.ProviderDecision{
				Grant:      grant,
				OnRollback: func() { rolledBack.Store(true) },
			}, nil
		})
		if g != nil || perr == nil || !rolledBack.Load() {
			t.Fatalf("Provider must reject duplicate-key Accept and roll back (g=%v err=%v rolledBack=%v)", g, perr, rolledBack.Load())
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// wsClientFrameSniffer wraps a client TCP conn and records client->server
// RFC 6455 frame opcodes written after the HTTP 101 upgrade response completes.
type wsClientFrameSniffer struct {
	net.Conn
	mu          sync.Mutex
	upgraded    bool
	respBuf     []byte
	writeBuf    []byte
	opcodes     []byte
	pingCount   int
	appCount    int
	firstBinary bool
}

func (s *wsClientFrameSniffer) Read(p []byte) (int, error) {
	n, err := s.Conn.Read(p)
	if n > 0 {
		s.mu.Lock()
		if !s.upgraded {
			s.respBuf = append(s.respBuf, p[:n]...)
			if bytes.Contains(s.respBuf, []byte("\r\n\r\n")) {
				s.upgraded = true
				s.respBuf = nil
			}
		}
		s.mu.Unlock()
	}
	return n, err
}

func (s *wsClientFrameSniffer) Write(p []byte) (int, error) {
	n, err := s.Conn.Write(p)
	if n > 0 {
		s.mu.Lock()
		if s.upgraded {
			s.writeBuf = append(s.writeBuf, p[:n]...)
			s.parseFramesLocked()
		}
		s.mu.Unlock()
	}
	return n, err
}

func (s *wsClientFrameSniffer) parseFramesLocked() {
	for {
		if len(s.writeBuf) < 2 {
			return
		}
		b0 := s.writeBuf[0]
		b1 := s.writeBuf[1]
		opcode := b0 & 0x0f
		masked := (b1 & 0x80) != 0
		plen := uint64(b1 & 0x7f)
		off := 2
		switch plen {
		case 126:
			if len(s.writeBuf) < off+2 {
				return
			}
			plen = uint64(binary.BigEndian.Uint16(s.writeBuf[off : off+2]))
			off += 2
		case 127:
			if len(s.writeBuf) < off+8 {
				return
			}
			plen = binary.BigEndian.Uint64(s.writeBuf[off : off+8])
			off += 8
		}
		if masked {
			off += 4
		}
		total := uint64(off) + plen
		if uint64(len(s.writeBuf)) < total {
			return
		}
		s.writeBuf = s.writeBuf[total:]
		s.opcodes = append(s.opcodes, opcode)
		switch opcode {
		case 0x9: // RFC 6455 Ping
			s.pingCount++
		case 0x1, 0x2: // Text or Binary application frame
			s.appCount++
			if opcode == 0x2 {
				s.firstBinary = true
			}
		}
	}
}

func (s *wsClientFrameSniffer) counts() (pings, app int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pingCount, s.appCount
}

func TestWaitForGrantReentryRetriesTransientBrokerErrors(t *testing.T) {
	t.Run("attempt0_fails_fast_without_onwaiting", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			status   int
			wantCode envelope.Code
		}{
			{name: "broker_503", status: http.StatusServiceUnavailable, wantCode: envelope.CodeBrokerUnreachable},
			{name: "broker_409", status: http.StatusConflict, wantCode: envelope.CodeLendRouteOccupied},
			{name: "broker_429", status: http.StatusTooManyRequests, wantCode: envelope.CodeBrokerRateLimited},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var dials atomic.Int32
				_, brokerURL := startLoopbackBroker(t, nil, func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if strings.HasSuffix(r.URL.Path, "/v1/lend") && r.URL.Query().Get("role") == "caller" {
							dials.Add(1)
							http.Error(w, "temporary error", tc.status)
							return
						}
						next.ServeHTTP(w, r)
					})
				})
				secret, err := lend.NewCallerSecret(brokerURL, 2*time.Minute, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				var waitingCalls atomic.Int32
				offer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "", lend.CallerOfferOptions{
					OnWaiting:               func() { waitingCalls.Add(1) },
					ReconnectInitialBackoff: 10 * time.Millisecond,
					ReconnectMaxBackoff:     30 * time.Millisecond,
				})
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_, werr := offer.WaitForGrant(ctx, nil)
				if werr == nil || envelope.As(werr).Code != tc.wantCode {
					t.Fatalf("attempt 0 error = %v, want %s", werr, tc.wantCode)
				}
				if waitingCalls.Load() != 0 {
					t.Fatalf("OnWaiting fired %d times on failed attempt 0, want 0", waitingCalls.Load())
				}
				if dials.Load() != 1 {
					t.Fatalf("attempt 0 dialed %d times, want 1 (fail fast)", dials.Load())
				}
			})
		}
	})

	t.Run("reentry_survives_idle_drop_and_transient_handshake_blips", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		dropFirstWait := make(chan struct{})
		var callerDials atomic.Int32
		var dialTimesMu sync.Mutex
		var dialTimes []time.Time

		_, brokerURL := startLoopbackBroker(t, nil, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/v1/lend") && r.URL.Query().Get("role") == "caller" {
					n := callerDials.Add(1)
					dialTimesMu.Lock()
					dialTimes = append(dialTimes, time.Now())
					dialTimesMu.Unlock()
					switch n {
					case 1:
						// Initial attempt connects cleanly so lend_link is emitted,
						// then drops idle while waiting.
						ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
							CompressionMode:    websocket.CompressionDisabled,
							InsecureSkipVerify: true,
						})
						if err != nil {
							return
						}
						defer func() { _ = ws.CloseNow() }()
						select {
						case <-dropFirstWait:
							_ = ws.Close(websocket.StatusGoingAway, "idle edge recycle")
						case <-ctx.Done():
						}
						return
					case 2:
						// Temporary HTTP 200 maintenance/interstitial page during WS upgrade.
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write([]byte("maintenance"))
						return
					case 3:
						http.Error(w, "service unavailable", http.StatusServiceUnavailable)
						return
					case 4:
						http.Error(w, "bad gateway", http.StatusBadGateway)
						return
					case 5:
						// Raw EOF mid-handshake (simulating TCP drop during upgrade).
						if hj, ok := w.(http.Hijacker); ok {
							if c, _, err := hj.Hijack(); err == nil {
								_ = c.Close()
								return
							}
						}
						http.Error(w, "eof fallback", http.StatusBadGateway)
						return
					case 6:
						http.Error(w, "route still releasing", http.StatusConflict)
						return
					default:
						next.ServeHTTP(w, r)
						return
					}
				}
				next.ServeHTTP(w, r)
			})
		})

		secret, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		waitingCh := make(chan struct{}, 8)
		offer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "adb devices", lend.CallerOfferOptions{
			OnWaiting:               func() { waitingCh <- struct{}{} },
			ReconnectInitialBackoff: 15 * time.Millisecond,
			ReconnectMaxBackoff:     60 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}

		type res struct {
			grant *lend.Grant
			err   error
		}
		callerCh := make(chan res, 1)
		go func() {
			g, gerr := offer.WaitForGrant(ctx, nil)
			callerCh <- res{grant: g, err: gerr}
		}()

		// Wait for attempt 0 (lend_link emitted), then drop the idle wait socket.
		select {
		case <-waitingCh:
		case <-ctx.Done():
			t.Fatal("timed out waiting for initial OnWaiting")
		}
		close(dropFirstWait)

		// Wait for re-entry to survive 503, 502, EOF, and 409 and reconnect on attempt 6.
		select {
		case <-waitingCh:
		case cres := <-callerCh:
			t.Fatalf("WaitForGrant aborted during transient re-entry failures: grant=%v err=%v", cres.grant, cres.err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for re-entry OnWaiting after transient failures")
		}

		// Provider connects with the SAME original invitation (same rid) and grants.
		inv := secret.Invitation()
		hostWS, err := lend.DialLendHost(ctx, inv, []string{brokerURL}, time.Now(), nil)
		if err != nil {
			t.Fatalf("DialLendHost after caller reconnect: %v", err)
		}
		hostConn := lend.WSToNetConn(ctx, hostWS)
		_, perr := lend.RunProviderBootstrap(ctx, hostConn, inv, lend.ProviderBootstrapOptions{}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
			g, _, _, berr := lend.BuildSignedGrant(req, lend.GrantSpec{
				Serial:  "SER-RECONN-1",
				LeaseID: "lease-reconn-1",
				Fence:   3,
				Rights:  lend.RightsDebug,
				TTL:     10 * time.Minute,
			})
			if berr != nil {
				return lend.ProviderDecision{}, berr
			}
			return lend.ProviderDecision{Grant: g}, nil
		})
		_ = hostConn.Close()
		_ = hostWS.CloseNow()
		if perr != nil {
			t.Fatalf("RunProviderBootstrap after reconnect: %v", perr)
		}

		cres := <-callerCh
		if cres.err != nil || cres.grant == nil {
			t.Fatalf("WaitForGrant = (%v, %v), want valid grant", cres.grant, cres.err)
		}
		if cres.grant.Ticket.LeaseID != "lease-reconn-1" || !offer.IsConsumed() {
			t.Fatalf("unexpected grant/consumed state: lease=%q consumed=%v", cres.grant.Ticket.LeaseID, offer.IsConsumed())
		}
		if got := callerDials.Load(); got != 7 {
			t.Fatalf("caller dials = %d, want 7", got)
		}
		// Verify bounded backoff ran across the 5 failed re-entry dials (dials 2->7).
		dialTimesMu.Lock()
		retrySpan := dialTimes[6].Sub(dialTimes[1])
		dialTimesMu.Unlock()
		// Expected minimum sum of equal-jitter delays for 15ms, 30ms, 60ms, 60ms, 60ms is >= 112.5ms.
		if retrySpan < 80*time.Millisecond {
			t.Fatalf("re-entry retries ran without backoff: span=%v across 5 failed dials", retrySpan)
		}
	})

	t.Run("repeated_immediate_empty_101_drops_escalate_backoff", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		var callerDials atomic.Int32
		var dialTimesMu sync.Mutex
		var dialTimes []time.Time

		_, brokerURL := startLoopbackBroker(t, nil, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/v1/lend") && r.URL.Query().Get("role") == "caller" {
					n := callerDials.Add(1)
					dialTimesMu.Lock()
					dialTimes = append(dialTimes, time.Now())
					dialTimesMu.Unlock()
					if n <= 5 {
						// Succeed HTTP 101 upgrade, then immediately close with zero
						// TLS bytes to trigger consecutive empty-drop backoff.
						ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
							CompressionMode:    websocket.CompressionDisabled,
							InsecureSkipVerify: true,
						})
						if err != nil {
							return
						}
						_ = ws.Close(websocket.StatusGoingAway, "immediate empty drop")
						_ = ws.CloseNow()
						return
					}
				}
				next.ServeHTTP(w, r)
			})
		})

		secret, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		waitingCh := make(chan struct{}, 16)
		offer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "adb devices", lend.CallerOfferOptions{
			OnWaiting:               func() { waitingCh <- struct{}{} },
			ReconnectInitialBackoff: 30 * time.Millisecond,
			ReconnectMaxBackoff:     120 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}

		type res struct {
			grant *lend.Grant
			err   error
		}
		callerCh := make(chan res, 1)
		go func() {
			g, gerr := offer.WaitForGrant(ctx, nil)
			callerCh <- res{grant: g, err: gerr}
		}()

		// Drain OnWaiting for the 5 dropped 101s plus the 6th stable wait socket.
		for i := 0; i < 6; i++ {
			select {
			case <-waitingCh:
			case cres := <-callerCh:
				t.Fatalf("WaitForGrant exited early during empty 101 drops: %+v", cres)
			case <-ctx.Done():
				t.Fatalf("timed out waiting for attempt %d", i+1)
			}
		}

		inv := secret.Invitation()
		hostWS, err := lend.DialLendHost(ctx, inv, []string{brokerURL}, time.Now(), nil)
		if err != nil {
			t.Fatalf("DialLendHost after empty 101 drops: %v", err)
		}
		hostConn := lend.WSToNetConn(ctx, hostWS)
		_, perr := lend.RunProviderBootstrap(ctx, hostConn, inv, lend.ProviderBootstrapOptions{}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
			g, _, _, berr := lend.BuildSignedGrant(req, lend.GrantSpec{
				Serial:  "SER-EMPTY-DROP",
				LeaseID: "lease-empty-drop",
				Fence:   5,
				Rights:  lend.RightsDebug,
				TTL:     10 * time.Minute,
			})
			if berr != nil {
				return lend.ProviderDecision{}, berr
			}
			return lend.ProviderDecision{Grant: g}, nil
		})
		_ = hostConn.Close()
		_ = hostWS.CloseNow()
		if perr != nil {
			t.Fatalf("RunProviderBootstrap: %v", perr)
		}

		cres := <-callerCh
		if cres.err != nil || cres.grant == nil || cres.grant.Ticket.LeaseID != "lease-empty-drop" {
			t.Fatalf("WaitForGrant = (%+v, %v)", cres.grant, cres.err)
		}
		if got := callerDials.Load(); got != 6 {
			t.Fatalf("caller dials = %d, want 6", got)
		}

		// Drops 2..5 escalate with equal-jittered backoff:
		// drop 2: [15,30]ms, drop 3: [30,60]ms, drop 4: [60,120]ms, drop 5: [60,120]ms
		// -> minimum sum is 165ms, well above unbacked-off 4 * 15ms = 60ms.
		dialTimesMu.Lock()
		escalatedSpan := dialTimes[5].Sub(dialTimes[1])
		lastGap := dialTimes[5].Sub(dialTimes[4])
		dialTimesMu.Unlock()
		if escalatedSpan < 140*time.Millisecond {
			t.Fatalf("repeated empty 101 drops did not escalate backoff: span(drops 2..5)=%v, want >=140ms", escalatedSpan)
		}
		if lastGap < 50*time.Millisecond {
			t.Fatalf("final empty-drop gap = %v, want >=50ms (capped 120ms equal-jitter floor is 60ms)", lastGap)
		}
	})
}

func TestWaitForGrantExpiresOnOfferDeadlineWhileBrokerDown(t *testing.T) {
	t.Run("wall_clock_offer_deadline_while_broker_returns_503", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		var (
			clockMu sync.Mutex
			nowWall = time.Now().UTC().Truncate(time.Second)
		)
		getNow := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return nowWall
		}
		advanceWall := func(d time.Duration) {
			clockMu.Lock()
			nowWall = nowWall.Add(d)
			clockMu.Unlock()
		}

		dropFirst := make(chan struct{})
		retrySeen := make(chan struct{}, 1)
		var dials atomic.Int32
		_, brokerURL := startLoopbackBroker(t, nil, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/v1/lend") && r.URL.Query().Get("role") == "caller" {
					if dials.Add(1) == 1 {
						ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
							CompressionMode:    websocket.CompressionDisabled,
							InsecureSkipVerify: true,
						})
						if err != nil {
							return
						}
						defer func() { _ = ws.CloseNow() }()
						select {
						case <-dropFirst:
							_ = ws.Close(websocket.StatusGoingAway, "drop")
						case <-ctx.Done():
						}
						return
					}
					if dials.Load() >= 3 {
						select {
						case retrySeen <- struct{}{}:
						default:
						}
					}
					http.Error(w, "down", http.StatusServiceUnavailable)
					return
				}
				next.ServeHTTP(w, r)
			})
		})

		secret, err := lend.NewCallerSecret(brokerURL, 2*time.Minute, getNow())
		if err != nil {
			t.Fatal(err)
		}
		waitingCh := make(chan struct{}, 4)
		offer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "", lend.CallerOfferOptions{
			Now:                     getNow,
			OnWaiting:               func() { waitingCh <- struct{}{} },
			ReconnectInitialBackoff: 10 * time.Millisecond,
			ReconnectMaxBackoff:     25 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}

		errCh := make(chan error, 1)
		go func() {
			_, werr := offer.WaitForGrant(ctx, nil)
			errCh <- werr
		}()

		<-waitingCh
		close(dropFirst)
		select {
		case <-retrySeen:
		case err := <-errCh:
			t.Fatalf("WaitForGrant exited before retrying while broker down: %v", err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for re-entry retry attempts")
		}

		// Advance wall clock past invitation expiry while broker remains down.
		advanceWall(3 * time.Minute)
		select {
		case werr := <-errCh:
			if werr == nil || envelope.As(werr).Code != envelope.CodeDeviceCodeExpired {
				t.Fatalf("WaitForGrant after deadline while broker down = %v, want %s", werr, envelope.CodeDeviceCodeExpired)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("WaitForGrant did not terminate promptly after offer deadline while broker stayed down")
		}
		if offer.IsConsumed() {
			t.Fatalf("expired offer must not consume rid")
		}
	})

	t.Run("monotonic_deadline_while_tcp_closed", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		var (
			monoMu sync.Mutex
			mono   time.Duration
		)
		getMono := func() time.Duration {
			monoMu.Lock()
			defer monoMu.Unlock()
			return mono
		}
		advanceMono := func(d time.Duration) {
			monoMu.Lock()
			mono += d
			monoMu.Unlock()
		}

		dropFirst := make(chan struct{})
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
				CompressionMode:    websocket.CompressionDisabled,
				InsecureSkipVerify: true,
			})
			if err != nil {
				return
			}
			defer func() { _ = ws.CloseNow() }()
			select {
			case <-dropFirst:
				_ = ws.Close(websocket.StatusGoingAway, "shutdown")
			case <-ctx.Done():
			}
		}))
		brokerURL := ts.URL + "/slot"

		secret, err := lend.NewCallerSecret(brokerURL, 2*time.Minute, time.Now())
		if err != nil {
			ts.Close()
			t.Fatal(err)
		}
		waitingCh := make(chan struct{}, 2)
		offer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "", lend.CallerOfferOptions{
			NowMono:                 getMono,
			OnWaiting:               func() { waitingCh <- struct{}{} },
			ReconnectInitialBackoff: 10 * time.Millisecond,
			ReconnectMaxBackoff:     25 * time.Millisecond,
		})
		if err != nil {
			ts.Close()
			t.Fatal(err)
		}

		errCh := make(chan error, 1)
		go func() {
			_, werr := offer.WaitForGrant(ctx, nil)
			errCh <- werr
		}()

		<-waitingCh
		close(dropFirst)
		ts.Close() // Completely close broker TCP listener -> ECONNREFUSED on re-entry.

		// Wait briefly so at least one ECONNREFUSED retry happens without aborting.
		select {
		case werr := <-errCh:
			t.Fatalf("WaitForGrant aborted early on TCP ECONNREFUSED before offer expiry: %v", werr)
		case <-time.After(80 * time.Millisecond):
		}

		// Expire on monotonic clock while TCP stays refused.
		advanceMono(3 * time.Minute)
		select {
		case werr := <-errCh:
			if werr == nil || envelope.As(werr).Code != envelope.CodeDeviceCodeExpired {
				t.Fatalf("WaitForGrant after monotonic deadline = %v, want %s", werr, envelope.CodeDeviceCodeExpired)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("WaitForGrant did not terminate after monotonic offer expiry")
		}
	})

	t.Run("parent_ctx_cancel_stops_reentry_retries", func(t *testing.T) {
		parentCtx, parentCancel := context.WithCancel(context.Background())
		defer parentCancel()

		dropFirst := make(chan struct{})
		retrySeen := make(chan struct{}, 1)
		var dials atomic.Int32
		_, brokerURL := startLoopbackBroker(t, nil, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/v1/lend") && r.URL.Query().Get("role") == "caller" {
					if dials.Add(1) == 1 {
						ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
							CompressionMode:    websocket.CompressionDisabled,
							InsecureSkipVerify: true,
						})
						if err != nil {
							return
						}
						defer func() { _ = ws.CloseNow() }()
						select {
						case <-dropFirst:
							_ = ws.Close(websocket.StatusGoingAway, "drop")
						case <-parentCtx.Done():
						}
						return
					}
					select {
					case retrySeen <- struct{}{}:
					default:
					}
					http.Error(w, "down", http.StatusServiceUnavailable)
					return
				}
				next.ServeHTTP(w, r)
			})
		})

		secret, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		waitingCh := make(chan struct{}, 2)
		offer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "", lend.CallerOfferOptions{
			OnWaiting:               func() { waitingCh <- struct{}{} },
			ReconnectInitialBackoff: 50 * time.Millisecond,
			ReconnectMaxBackoff:     500 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}

		errCh := make(chan error, 1)
		go func() {
			_, werr := offer.WaitForGrant(parentCtx, nil)
			errCh <- werr
		}()

		<-waitingCh
		close(dropFirst)
		<-retrySeen
		parentCancel()

		select {
		case werr := <-errCh:
			if !errors.Is(werr, context.Canceled) {
				t.Fatalf("WaitForGrant after parent cancel = %v, want context.Canceled", werr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("WaitForGrant did not exit promptly after parent context cancel")
		}
	})

	t.Run("parent_cancel_concurrent_with_101_suppresses_onwaiting", func(t *testing.T) {
		parentCtx, parentCancel := context.WithCancel(context.Background())
		defer parentCancel()

		_, brokerURL := startLoopbackBroker(t, nil, nil)
		base := http.DefaultTransport
		cancelAfterUpgradeClient := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				resp, err := base.RoundTrip(req)
				if err == nil && resp != nil && resp.StatusCode == http.StatusSwitchingProtocols {
					parentCancel()
				}
				return resp, err
			}),
		}

		secret, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		var waitingCalls atomic.Int32
		offer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "", lend.CallerOfferOptions{
			OnWaiting: func() { waitingCalls.Add(1) },
		})
		if err != nil {
			t.Fatal(err)
		}

		_, werr := offer.WaitForGrant(parentCtx, cancelAfterUpgradeClient)
		if !errors.Is(werr, context.Canceled) {
			t.Fatalf("WaitForGrant after concurrent cancel = %v, want context.Canceled", werr)
		}
		if got := waitingCalls.Load(); got != 0 {
			t.Fatalf("OnWaiting fired %d times after parent cancel concurrent with 101, want 0", got)
		}
	})
}

func TestWaitForGrantIdlePingDetectsDeadSocketAndStopsOnPairing(t *testing.T) {
	t.Run("blackholed_wait_socket_detected_by_ping_and_reconnected_same_rid", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		var callerDials atomic.Int32
		releaseBlackhole := make(chan struct{})
		defer close(releaseBlackhole)

		_, brokerURL := startLoopbackBroker(t, nil, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/v1/lend") && r.URL.Query().Get("role") == "caller" {
					if callerDials.Add(1) == 1 {
						// Accept WebSocket and NEVER read from it: TCP remains open
						// with no FIN/RST, so only RFC 6455 Ping/Pong timeout detects
						// the half-open dead wait socket.
						ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
							CompressionMode:    websocket.CompressionDisabled,
							InsecureSkipVerify: true,
						})
						if err != nil {
							return
						}
						defer func() { _ = ws.CloseNow() }()
						select {
						case <-releaseBlackhole:
						case <-ctx.Done():
						}
						return
					}
				}
				next.ServeHTTP(w, r)
			})
		})

		secret, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		waitingCh := make(chan struct{}, 8)
		offer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "adb devices", lend.CallerOfferOptions{
			OnWaiting:               func() { waitingCh <- struct{}{} },
			WaitPingInterval:        25 * time.Millisecond,
			WaitPingTimeout:         40 * time.Millisecond,
			ReconnectInitialBackoff: 10 * time.Millisecond,
			ReconnectMaxBackoff:     40 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}

		type res struct {
			grant *lend.Grant
			err   error
		}
		callerCh := make(chan res, 1)
		go func() {
			g, gerr := offer.WaitForGrant(ctx, nil)
			callerCh <- res{grant: g, err: gerr}
		}()

		// Attempt 1 connects to the blackholed socket.
		select {
		case <-waitingCh:
		case <-ctx.Done():
			t.Fatal("timed out waiting for initial OnWaiting")
		}

		// Ping timeout must detect the silent dead socket and reconnect on attempt 2.
		select {
		case <-waitingCh:
		case cres := <-callerCh:
			t.Fatalf("WaitForGrant exited instead of reconnecting after ping timeout: %+v", cres)
		case <-time.After(3 * time.Second):
			t.Fatalf("wait-phase ping failed to detect blackholed socket and reconnect (dials=%d)", callerDials.Load())
		}

		// Stay idle across >3 ping intervals on the real loopback broker to prove
		// healthy pings keep the wait socket alive without dropping or triggering
		// no-frames-before-pairing policy violations.
		time.Sleep(110 * time.Millisecond)
		if got := callerDials.Load(); got != 2 {
			t.Fatalf("healthy wait socket reconnected unexpectedly: dials=%d, want 2", got)
		}

		// Now Provider connects with the SAME rid and completes Grant/Accept.
		inv := secret.Invitation()
		hostWS, err := lend.DialLendHost(ctx, inv, []string{brokerURL}, time.Now(), nil)
		if err != nil {
			t.Fatalf("DialLendHost on reconnected rid: %v", err)
		}
		hostConn := lend.WSToNetConn(ctx, hostWS)
		_, perr := lend.RunProviderBootstrap(ctx, hostConn, inv, lend.ProviderBootstrapOptions{}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
			g, _, _, berr := lend.BuildSignedGrant(req, lend.GrantSpec{
				Serial:  "SER-PING-1",
				LeaseID: "lease-ping-1",
				Fence:   9,
				Rights:  lend.RightsDebug,
				TTL:     10 * time.Minute,
			})
			if berr != nil {
				return lend.ProviderDecision{}, berr
			}
			return lend.ProviderDecision{Grant: g}, nil
		})
		_ = hostConn.Close()
		_ = hostWS.CloseNow()
		if perr != nil {
			t.Fatalf("RunProviderBootstrap after ping reconnect: %v", perr)
		}

		cres := <-callerCh
		if cres.err != nil || cres.grant == nil || cres.grant.Ticket.LeaseID != "lease-ping-1" {
			t.Fatalf("WaitForGrant after ping reconnect = (%+v, %v)", cres.grant, cres.err)
		}
		if !offer.IsConsumed() {
			t.Fatal("expected rid consumed after Grant/Accept")
		}
	})

	t.Run("wire_level_zero_app_frames_while_idle_and_pings_stop_on_first_tls_byte", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		_, brokerURL := startLoopbackBroker(t, nil, nil)

		var snifferMu sync.Mutex
		var sniffer *wsClientFrameSniffer
		dialer := &net.Dialer{Timeout: 5 * time.Second}
		sniffClient := &http.Client{
			Transport: &http.Transport{
				DialContext: func(dctx context.Context, network, addr string) (net.Conn, error) {
					c, err := dialer.DialContext(dctx, network, addr)
					if err != nil {
						return nil, err
					}
					s := &wsClientFrameSniffer{Conn: c}
					snifferMu.Lock()
					sniffer = s
					snifferMu.Unlock()
					return s, nil
				},
			},
		}

		secret, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		waitingCh := make(chan struct{}, 2)
		offer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "adb devices", lend.CallerOfferOptions{
			OnWaiting:        func() { waitingCh <- struct{}{} },
			WaitPingInterval: 25 * time.Millisecond,
			WaitPingTimeout:  100 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}

		type res struct {
			grant *lend.Grant
			err   error
		}
		callerCh := make(chan res, 1)
		go func() {
			g, gerr := offer.WaitForGrant(ctx, sniffClient)
			callerCh <- res{grant: g, err: gerr}
		}()

		<-waitingCh

		// Wait until at least 2 RFC 6455 Ping frames have been sent while idle.
		deadline := time.Now().Add(2 * time.Second)
		for {
			snifferMu.Lock()
			s := sniffer
			snifferMu.Unlock()
			if s != nil {
				pings, app := s.counts()
				if app != 0 {
					t.Fatalf("caller sent %d application frame(s) during idle wait; must send RFC 6455 Pings only", app)
				}
				if pings >= 2 {
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("expected >=2 idle RFC 6455 Ping frames before pairing")
			}
			time.Sleep(10 * time.Millisecond)
		}

		// Pair with Provider and pause inside picker for >4 ping intervals to
		// verify the wait-phase ping loop stopped on the first TLS byte.
		inv := secret.Invitation()
		hostWS, err := lend.DialLendHost(ctx, inv, []string{brokerURL}, time.Now(), nil)
		if err != nil {
			t.Fatalf("DialLendHost: %v", err)
		}
		hostConn := lend.WSToNetConn(ctx, hostWS)
		_, perr := lend.RunProviderBootstrap(ctx, hostConn, inv, lend.ProviderBootstrapOptions{}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
			// Allow any single ping already in flight at pairing start to settle,
			// then verify zero additional pings are emitted during >4 intervals.
			time.Sleep(30 * time.Millisecond)
			snifferMu.Lock()
			s := sniffer
			snifferMu.Unlock()
			pingsAfterPair, _ := s.counts()
			time.Sleep(120 * time.Millisecond)
			pingsBeforeGrant, _ := s.counts()
			if pingsBeforeGrant != pingsAfterPair {
				return lend.ProviderDecision{}, envelope.New(envelope.CodeInternal,
					"wait-phase ping loop did not stop after pairing: pings grew from %d to %d", pingsAfterPair, pingsBeforeGrant)
			}
			g, _, _, berr := lend.BuildSignedGrant(req, lend.GrantSpec{
				Serial:  "SER-WIRE-1",
				LeaseID: "lease-wire-1",
				Fence:   4,
				Rights:  lend.RightsDebug,
				TTL:     10 * time.Minute,
			})
			if berr != nil {
				return lend.ProviderDecision{}, berr
			}
			return lend.ProviderDecision{Grant: g}, nil
		})
		_ = hostConn.Close()
		_ = hostWS.CloseNow()
		if perr != nil {
			t.Fatalf("RunProviderBootstrap: %v", perr)
		}

		cres := <-callerCh
		if cres.err != nil || cres.grant == nil || cres.grant.Ticket.LeaseID != "lease-wire-1" {
			t.Fatalf("WaitForGrant = (%+v, %v)", cres.grant, cres.err)
		}
	})

	t.Run("ping_write_stalled_during_pairing_does_not_close_paired_socket", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		var callerDials atomic.Int32
		_, brokerURL := startLoopbackBroker(t, nil, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/v1/lend") && r.URL.Query().Get("role") == "caller" {
					callerDials.Add(1)
				}
				next.ServeHTTP(w, r)
			})
		})

		pingWriteEntered := make(chan struct{})
		releasePingWrite := make(chan struct{})
		clientHelloRead := make(chan struct{})
		var releaseOnce sync.Once
		defer releaseOnce.Do(func() { close(releasePingWrite) })

		dialer := &net.Dialer{Timeout: 5 * time.Second}
		stallClient := &http.Client{
			Transport: &http.Transport{
				DialContext: func(dctx context.Context, network, addr string) (net.Conn, error) {
					c, err := dialer.DialContext(dctx, network, addr)
					if err != nil {
						return nil, err
					}
					return &stallingPingConn{
						Conn:             c,
						ctx:              ctx,
						pingWriteEntered: pingWriteEntered,
						releasePingWrite: releasePingWrite,
						clientHelloRead:  clientHelloRead,
					}, nil
				},
			},
		}

		secret, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		waitingCh := make(chan struct{}, 4)
		offer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "adb devices", lend.CallerOfferOptions{
			OnWaiting:        func() { waitingCh <- struct{}{} },
			WaitPingInterval: 20 * time.Millisecond,
			WaitPingTimeout:  35 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}

		type res struct {
			grant *lend.Grant
			err   error
		}
		callerCh := make(chan res, 1)
		go func() {
			g, gerr := offer.WaitForGrant(ctx, stallClient)
			callerCh <- res{grant: g, err: gerr}
		}()

		<-waitingCh

		// Wait until ws.Ping is actively stalled inside its TCP Write.
		select {
		case <-pingWriteEntered:
		case <-ctx.Done():
			t.Fatal("timed out waiting for wait-phase Ping write to begin")
		}

		// Start a real Provider pairing while Ping's Write is held; Provider's
		// ClientHello reaches Caller and triggers firstReadNotifyConn -> stopPing().
		inv := secret.Invitation()
		providerErrCh := make(chan error, 1)
		go func() {
			hostWS, derr := lend.DialLendHost(ctx, inv, []string{brokerURL}, time.Now(), nil)
			if derr != nil {
				providerErrCh <- derr
				return
			}
			hostConn := lend.WSToNetConn(ctx, hostWS)
			_, perr := lend.RunProviderBootstrap(ctx, hostConn, inv, lend.ProviderBootstrapOptions{}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
				g, _, _, berr := lend.BuildSignedGrant(req, lend.GrantSpec{
					Serial:  "SER-STALL-1",
					LeaseID: "lease-stall-1",
					Fence:   6,
					Rights:  lend.RightsDebug,
					TTL:     10 * time.Minute,
				})
				if berr != nil {
					return lend.ProviderDecision{}, berr
				}
				return lend.ProviderDecision{Grant: g}, nil
			})
			_ = hostConn.Close()
			_ = hostWS.CloseNow()
			providerErrCh <- perr
		}()

		select {
		case <-clientHelloRead:
		case perr := <-providerErrCh:
			t.Fatalf("Provider failed before ClientHello reached Caller: %v", perr)
		case <-ctx.Done():
			t.Fatal("timed out waiting for Provider ClientHello to reach Caller")
		}

		// Hold Ping's Write across >2.5x WaitPingTimeout AFTER ClientHello arrived:
		// the watchdog must NOT close the newly paired socket.
		time.Sleep(100 * time.Millisecond)
		releaseOnce.Do(func() { close(releasePingWrite) })

		if perr := <-providerErrCh; perr != nil {
			t.Fatalf("Provider bootstrap failed when idle Ping write overlapped pairing: %v", perr)
		}
		cres := <-callerCh
		if cres.err != nil || cres.grant == nil || cres.grant.Ticket.LeaseID != "lease-stall-1" {
			t.Fatalf("WaitForGrant = (%+v, %v), want lease-stall-1", cres.grant, cres.err)
		}
		if got := callerDials.Load(); got != 1 {
			t.Fatalf("paired socket should have succeeded without reconnecting: caller dials=%d, want 1", got)
		}
	})
}

// stallingPingConn blocks only the first upgraded client->server RFC 6455 Ping
// Write until releasePingWrite closes, while allowing Reads (such as Provider's
// TLS ClientHello) to proceed and signalling clientHelloRead on the first
// binary frame read after HTTP 101 upgrade.
type stallingPingConn struct {
	net.Conn
	ctx              context.Context
	mu               sync.Mutex
	upgraded         bool
	respBuf          []byte
	pingWriteEntered chan struct{}
	releasePingWrite chan struct{}
	clientHelloRead  chan struct{}
	stallOnce        sync.Once
	helloOnce        sync.Once
}

func (c *stallingPingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.mu.Lock()
		wasUpgraded := c.upgraded
		if !wasUpgraded {
			c.respBuf = append(c.respBuf, p[:n]...)
			if idx := bytes.Index(c.respBuf, []byte("\r\n\r\n")); idx >= 0 {
				c.upgraded = true
				tail := c.respBuf[idx+4:]
				c.respBuf = nil
				if len(tail) > 0 && (tail[0]&0x0f) == 0x2 {
					c.helloOnce.Do(func() { close(c.clientHelloRead) })
				}
			}
		} else if (p[0] & 0x0f) == 0x2 {
			c.helloOnce.Do(func() { close(c.clientHelloRead) })
		}
		c.mu.Unlock()
	}
	return n, err
}

func (c *stallingPingConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	up := c.upgraded
	c.mu.Unlock()
	if up && len(p) > 0 && (p[0]&0x0f) == 0x9 {
		c.stallOnce.Do(func() {
			close(c.pingWriteEntered)
			select {
			case <-c.releasePingWrite:
			case <-c.ctx.Done():
			}
		})
	}
	return c.Conn.Write(p)
}

func TestWaitForGrantZeroRetriesOnTerminalDialErrors(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		location string
		rtErr    error
		wantCode envelope.Code
	}{
		{name: "http_302_redirect", status: http.StatusFound, location: "https://evil.example.invalid/slot", wantCode: envelope.CodeBrokerUnreachable},
		{name: "http_400_invalid_input", status: http.StatusBadRequest, wantCode: envelope.CodeInvalidInput},
		{name: "http_401_unauthorized", status: http.StatusUnauthorized, wantCode: envelope.CodeBrokerUnreachable},
		{name: "http_403_forbidden", status: http.StatusForbidden, wantCode: envelope.CodeBrokerUnreachable},
		{name: "http_404_not_found", status: http.StatusNotFound, wantCode: envelope.CodeNotFound},
		{name: "lease_not_approved", rtErr: envelope.New(envelope.CodeLeaseNotApproved, "denied"), wantCode: envelope.CodeLeaseNotApproved},
		{name: "superseded", rtErr: envelope.New(envelope.CodeSuperseded, "superseded"), wantCode: envelope.CodeSuperseded},
		{name: "invalid_input", rtErr: envelope.New(envelope.CodeInvalidInput, "bad input"), wantCode: envelope.CodeInvalidInput},
		{name: "guard_refused", rtErr: envelope.New(envelope.CodeGuardRefused, "refused"), wantCode: envelope.CodeGuardRefused},
		{name: "capability_unsupported", rtErr: envelope.New(envelope.CodeCapabilityUnsupported, "unsupported"), wantCode: envelope.CodeCapabilityUnsupported},
		{name: "approval_binding_failed", rtErr: envelope.New(envelope.CodeApprovalBindingFailed, "binding failed"), wantCode: envelope.CodeApprovalBindingFailed},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			dropFirst := make(chan struct{})
			var serverDials atomic.Int32
			_, brokerURL := startLoopbackBroker(t, nil, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasSuffix(r.URL.Path, "/v1/lend") && r.URL.Query().Get("role") == "caller" {
						n := serverDials.Add(1)
						if n == 1 {
							ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
								CompressionMode:    websocket.CompressionDisabled,
								InsecureSkipVerify: true,
							})
							if err != nil {
								return
							}
							defer func() { _ = ws.CloseNow() }()
							select {
							case <-dropFirst:
								_ = ws.Close(websocket.StatusGoingAway, "drop")
							case <-ctx.Done():
							}
							return
						}
						if tc.location != "" {
							http.Redirect(w, r, tc.location, tc.status)
							return
						}
						http.Error(w, "terminal error", tc.status)
						return
					}
					next.ServeHTTP(w, r)
				})
			})

			var clientDials atomic.Int32
			var httpClient *http.Client
			if tc.rtErr != nil {
				base := http.DefaultTransport
				httpClient = &http.Client{
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						if clientDials.Add(1) == 1 {
							return base.RoundTrip(req)
						}
						return nil, tc.rtErr
					}),
				}
			}

			secret, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			waitingCh := make(chan struct{}, 2)
			offer, err := lend.NewCallerOffer(secret, lend.RightsDebug, 15*time.Minute, "", lend.CallerOfferOptions{
				OnWaiting:               func() { waitingCh <- struct{}{} },
				ReconnectInitialBackoff: 10 * time.Millisecond,
				ReconnectMaxBackoff:     30 * time.Millisecond,
			})
			if err != nil {
				t.Fatal(err)
			}

			errCh := make(chan error, 1)
			go func() {
				_, werr := offer.WaitForGrant(ctx, httpClient)
				errCh <- werr
			}()

			<-waitingCh
			close(dropFirst)

			select {
			case werr := <-errCh:
				if werr == nil || envelope.As(werr).Code != tc.wantCode {
					t.Fatalf("WaitForGrant terminal re-entry error = %v, want %s", werr, tc.wantCode)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("WaitForGrant hung instead of failing immediately on terminal error")
			}

			gotDials := serverDials.Load()
			if tc.rtErr != nil {
				gotDials = clientDials.Load()
			}
			if gotDials != 2 {
				t.Fatalf("re-entry dial attempts for terminal error %s = %d (1 initial + %d re-entry), want 2 (zero retries)",
					tc.wantCode, gotDials, gotDials-1)
			}
		})
	}
}

// dialFreedRID dials the host side of a rid whose waiter was just accepted or
// whose last pairing just ended. The broker registers a waiter right after its
// upgrade answer and frees a route once the pairing has torn down; it answers
// 409 in between, so that answer is retried for a bounded time. Any other
// answer is final.
func dialFreedRID(ctx context.Context, inv lend.Invitation, brokerURL string) (*websocket.Conn, error) {
	deadline := time.Now().Add(3 * time.Second)
	for {
		ws, err := lend.DialLendHost(ctx, inv, []string{brokerURL}, time.Now(), nil)
		if err == nil || envelope.As(err).Code != envelope.CodeLendRouteOccupied || time.Now().After(deadline) {
			return ws, err
		}
		time.Sleep(10 * time.Millisecond)
	}
}
