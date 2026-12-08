package provider

import (
	"net/url"
	"path"
	"regexp"
	"strings"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/relayproto"
	"github.com/loaful/device-slot/internal/sanitize"
)

// ApprovalURLPrefix is the only accepted start of an approval link: scheme
// device-slot, authority approve, empty path, then the query.
const ApprovalURLPrefix = "device-slot://approve?"

// MaxApprovalURLBytes bounds an approval link (spec §3).
const MaxApprovalURLBytes = 256

// ApprovalLink is what an approval link carries: identifiers and the SAS,
// never any field the owner is asked to judge. Every displayed field comes
// from host.sock `prompt`.
type ApprovalLink struct {
	HostID    string
	RequestID string
	// Code is the SAS in its canonical XXXX-XXXX-XXXX-XXXX form, or empty
	// when the link was shared without it.
	Code string
}

var (
	approvalReqRe = regexp.MustCompile(`^apr-[0-9a-f]{12}$`)
	// linkValueRe is the value alphabet a link may carry: the host id domain
	// (sanitize.ID adds ':', '@', and '+', read literally here) plus nothing
	// else. It leaves out '%', ';', '&', '=', '#', '?', '/', and whitespace,
	// so no value has a percent-encoded or otherwise encoded alternate.
	linkValueRe = regexp.MustCompile(`^[A-Za-z0-9._:@+-]+$`)
)

// BuildApprovalURL renders the canonical approval link. It never encodes a
// value: a field outside its domain is refused.
func BuildApprovalURL(l ApprovalLink) (string, error) {
	if err := checkLinkHost(l.HostID); err != nil {
		return "", err
	}
	if !approvalReqRe.MatchString(l.RequestID) {
		return "", envelope.New(envelope.CodeInvalidInput, "approval link request id must be apr- followed by 12 lowercase hex digits")
	}
	var b strings.Builder
	b.WriteString(ApprovalURLPrefix)
	b.WriteString("v=1&host=")
	b.WriteString(l.HostID)
	b.WriteString("&req=")
	b.WriteString(l.RequestID)
	if l.Code != "" {
		code, err := canonicalLinkCode(l.Code)
		if err != nil {
			return "", err
		}
		b.WriteString("&code=")
		b.WriteString(code)
	}
	if b.Len() > MaxApprovalURLBytes {
		return "", envelope.New(envelope.CodeInvalidInput, "approval link exceeds %d bytes", MaxApprovalURLBytes)
	}
	return b.String(), nil
}

// ApprovalWebPath is the broker's static approval page, under its path
// prefix (internal/broker/openpage.go).
const ApprovalWebPath = "/open"

// BuildApprovalWebURL renders the clickable approval link for chat:
// <broker origin and prefix>/open#<the approval link's query>. The fields ride
// in the fragment, which a browser never sends, so the broker never sees the
// code; the page opens the device-slot://approve link on the owner's Mac. It
// refuses a broker URL that is not share-safe (CheckShareBrokerURL: userinfo,
// a query or fragment, or plain http/ws to a non-loopback host), so the link
// is https except for a loopback development broker.
func BuildApprovalWebURL(brokerURL string, l ApprovalLink) (string, error) {
	if err := CheckShareBrokerURL(brokerURL); err != nil {
		return "", err
	}
	link, err := BuildApprovalURL(l)
	if err != nil {
		return "", err
	}
	base, err := relayproto.NormalizeHTTPURL(brokerURL)
	if err != nil {
		return "", envelope.New(envelope.CodeInvalidInput, "broker URL is not an http(s):// or ws(s):// URL with a host")
	}
	// The page is served only at the broker's clean prefix: a repeated slash
	// or a dot segment (plain or %2E) in the broker path would name a page
	// the broker answers with 404, so such a broker gets no web link.
	if u, perr := url.Parse(base); perr != nil || (u.EscapedPath() != "" && path.Clean(u.EscapedPath()) != u.EscapedPath()) || strings.Contains(strings.ToLower(u.EscapedPath()), "%2e") {
		return "", envelope.New(envelope.CodeInvalidInput, "broker URL path is not in clean form; the approval page needs the broker's exact prefix")
	}
	return base + ApprovalWebPath + "#" + strings.TrimPrefix(link, ApprovalURLPrefix), nil
}

// ParseApprovalURL strictly parses an approval link with zero I/O. It refuses
// before any lookup: a wrong scheme or authority, userinfo, a port, a path, a
// fragment, unknown or repeated keys, percent-encoding or any other character
// outside the link alphabet, and a link longer than MaxApprovalURLBytes.
// Errors never quote the link, so a rejected link stays out of logs.
func ParseApprovalURL(raw string) (ApprovalLink, error) {
	bad := func(why string) (ApprovalLink, error) {
		return ApprovalLink{}, envelope.New(envelope.CodeInvalidInput, "approval link %s", why)
	}
	if len(raw) > MaxApprovalURLBytes {
		return bad("exceeds 256 bytes")
	}
	query, found := strings.CutPrefix(raw, ApprovalURLPrefix)
	if !found {
		return bad("must start with " + ApprovalURLPrefix)
	}
	if query == "" {
		return bad("has an empty query")
	}
	seen := map[string]string{}
	for _, pair := range strings.Split(query, "&") {
		key, val, ok := strings.Cut(pair, "=")
		if !ok {
			return bad("has a query item without '='")
		}
		switch key {
		case "v", "host", "req", "code":
		default:
			return bad("has an unknown or malformed query key")
		}
		if _, dup := seen[key]; dup {
			return bad("repeats the query key " + key)
		}
		if !linkValueRe.MatchString(val) {
			return bad("has a " + key + " value outside [A-Za-z0-9._:@+-]")
		}
		seen[key] = val
	}
	if seen["v"] != "1" {
		return bad("must carry v=1")
	}
	l := ApprovalLink{HostID: seen["host"], RequestID: seen["req"]}
	if l.HostID == "" || l.RequestID == "" {
		return bad("must carry host and req")
	}
	if err := checkLinkHost(l.HostID); err != nil {
		return ApprovalLink{}, err
	}
	if !approvalReqRe.MatchString(l.RequestID) {
		return bad("req must be apr- followed by 12 lowercase hex digits")
	}
	if c, ok := seen["code"]; ok {
		code, err := canonicalLinkCode(c)
		if err != nil {
			return ApprovalLink{}, err
		}
		l.Code = code
	}
	return l, nil
}

// checkLinkHost accepts exactly the provider host id domain (sanitize.ID), so
// every host that can serve has a link. Every character of that domain is
// literal in a query and none needs encoding.
func checkLinkHost(hostID string) error {
	if why := sanitize.Check(sanitize.ID, hostID); why != "" {
		return envelope.New(envelope.CodeInvalidInput, "approval link host %s", why)
	}
	return nil
}

// canonicalLinkCode checks a SAS and returns it as XXXX-XXXX-XXXX-XXXX.
func canonicalLinkCode(raw string) (string, error) {
	if why := sanitize.Check(sanitize.Code, raw); why != "" {
		return "", envelope.New(envelope.CodeInvalidInput, "approval link code %s", why)
	}
	n := NormalizeSAS(raw)
	if len(n) != 16 {
		return "", envelope.New(envelope.CodeInvalidInput, "approval link code must hold 16 Crockford Base32 characters")
	}
	for _, r := range n {
		if !strings.ContainsRune(crockford32, r) {
			return "", envelope.New(envelope.CodeInvalidInput, "approval link code must hold 16 Crockford Base32 characters")
		}
	}
	return n[0:4] + "-" + n[4:8] + "-" + n[8:12] + "-" + n[12:16], nil
}
