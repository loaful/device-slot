// Package relayproto defines the shared relay role constants and broker URL
// normalization helpers used by the routing-only broker and click-to-lend
// endpoints.
//
// Security invariants enforced by internal/archtest:
//   - os/exec and process-start APIs are transitively unreachable.
//   - Dial-only: zero TCP, UDP, or HTTP listeners exist in this package.
package relayproto

import (
	"net/url"
	"strings"

	"github.com/loaful/device-slot/internal/envelope"
)

// Peer roles for `/v1/lend` and `/v1/data` rendezvous channels.
const (
	RoleHost   = "host"
	RoleCaller = "caller"
)

// NormalizeWSURL validates brokerURL and converts http(s) to ws(s).
func NormalizeWSURL(brokerURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(brokerURL))
	if err != nil || u.Host == "" {
		return "", envelope.New(envelope.CodeInvalidInput, "invalid broker url %q", brokerURL)
	}
	switch u.Scheme {
	case "http", "ws":
		u.Scheme = "ws"
	case "https", "wss":
		u.Scheme = "wss"
	default:
		return "", envelope.New(envelope.CodeInvalidInput, "broker url %q must use wss, ws, https, or http scheme", brokerURL)
	}
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/"), nil
}

// NormalizeHTTPURL validates brokerURL and converts ws(s) to http(s).
func NormalizeHTTPURL(brokerURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(brokerURL))
	if err != nil || u.Host == "" {
		return "", envelope.New(envelope.CodeInvalidInput, "invalid broker url %q", brokerURL)
	}
	switch u.Scheme {
	case "http", "ws":
		u.Scheme = "http"
	case "https", "wss":
		u.Scheme = "https"
	default:
		return "", envelope.New(envelope.CodeInvalidInput, "broker url %q must use https, http, wss, or ws scheme", brokerURL)
	}
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/"), nil
}
