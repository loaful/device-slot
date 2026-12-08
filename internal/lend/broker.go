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
	"net/http"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/relayproto"
)

// NormalizeBrokerURL validates raw under CheckShareBrokerURL and returns the
// exact canonical origin + prefix carried in the v2 invitation's `b` field.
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
// http.Client when base is nil) whose CheckRedirect always fails closed so
// HTTP and WebSocket redirects are never followed.
func NoRedirectHTTPClient(base *http.Client) *http.Client {
	var c http.Client
	if base != nil {
		c = *base
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error {
		return envelope.New(envelope.CodeBrokerUnreachable, "broker HTTP/WebSocket redirects are disabled")
	}
	return &c
}
