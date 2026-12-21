// Package lend implements the device-slot v2 click-to-lend invitation codec,
// exact broker addressing, and mutually pinned TLS 1.3 bootstrap protocol
// (spec §3, §4, §11).
//
// Security invariants enforced here and verified by internal/archtest:
//   - os/exec and process-start APIs are transitively unreachable.
//   - Dial-only: zero TCP, UDP, or HTTP listeners exist in this package.
//   - Invitation secrets (I, Csk, Xc) stay strictly in caller/provider memory
//     and are never written to disk, logged, quoted in errors, or sent to any
//     broker API.
//   - Unknown brokers are refused before any DNS lookup or network dial, and
//     HTTP/WebSocket redirects are disabled.
package lend

import (
	"crypto/tls"
	"errors"
	"net/http"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/relayproto"
)

const brokerTLSSessionCacheCapacity = 64

// sharedBrokerTransport caches outer broker TLS session tickets across
// /v1/lend and /v1/data WebSocket dials when callers omit a custom transport.
// Inner mutually pinned bootstrap TLS never uses this HTTP transport and
// continues to forbid session resumption.
var sharedBrokerTransport = newSharedBrokerTransport()

func newSharedBrokerTransport() *http.Transport {
	var tr *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
		tr = dt.Clone()
	} else {
		tr = &http.Transport{}
	}
	if tr.TLSClientConfig == nil {
		tr.TLSClientConfig = &tls.Config{}
	}
	if tr.TLSClientConfig.MinVersion < tls.VersionTLS12 {
		tr.TLSClientConfig.MinVersion = tls.VersionTLS12
	}
	tr.TLSClientConfig.ClientSessionCache = tls.NewLRUClientSessionCache(brokerTLSSessionCacheCapacity)
	return tr
}

// errRedirectsDisabled marks the intentional no-redirect refusal so re-entry
// logic recognizes it as permanent while callers still observe the public
// CodeBrokerUnreachable envelope.
var errRedirectsDisabled = errors.New("broker HTTP/WebSocket redirects are disabled")

type redirectRefusedError struct {
	env *envelope.Error
}

func (e redirectRefusedError) Error() string   { return e.env.Error() }
func (e redirectRefusedError) Unwrap() []error { return []error{e.env, errRedirectsDisabled} }

// NormalizeBrokerURL validates raw under CheckShareBrokerURL and returns the
// exact canonical origin + prefix carried in the v2 invitation's `b` field.
//
//go:noinline
func NormalizeBrokerURL(raw string) (string, error) {
	return relayproto.NormalizeShareBrokerURL(raw)
}

// MatchConfiguredBroker accepts invBroker only when it is already in canonical
// form and exactly equals a normalized broker in configured. On refusal, zero
// DNS or network activity occurs, and the error never quotes invBroker.
func MatchConfiguredBroker(invBroker string, configured []string) (string, error) {
	canon, err := NormalizeBrokerURL(invBroker)
	if err != nil || canon != invBroker {
		return "", envelope.New(envelope.CodeInvalidInput, "invitation broker URL is not in canonical form")
	}
	for _, entry := range configured {
		entryCanon, err := NormalizeBrokerURL(entry)
		if err != nil {
			continue
		}
		if entryCanon == canon {
			return canon, nil
		}
	}
	return "", envelope.New(
		envelope.CodeGuardRefused,
		"invitation broker is not configured for lending; refusing with zero network activity",
	).WithHint("configure your team's broker first with lend setup").
		WithNextAction("device-slot lend setup --broker <broker-url>")
}

// NoRedirectHTTPClient returns a shallow copy of base (or a clean default
// http.Client backed by sharedBrokerTransport when base or base.Transport is
// nil) whose CheckRedirect always fails closed so HTTP and WebSocket redirects
// are never followed.
func NoRedirectHTTPClient(base *http.Client) *http.Client {
	var c http.Client
	if base != nil {
		c = *base
	}
	if c.Transport == nil {
		c.Transport = sharedBrokerTransport
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error {
		return redirectRefusedError{
			env: envelope.New(envelope.CodeBrokerUnreachable, "broker HTTP/WebSocket redirects are disabled"),
		}
	}
	return &c
}
