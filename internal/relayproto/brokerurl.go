package relayproto

import (
	"net"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
)

var (
	brokerLabelRe  = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	brokerPathRe   = regexp.MustCompile(`^/[A-Za-z0-9._~:+@,;=!$&'()*/-]+$`)
	brokerPortRe   = regexp.MustCompile(`^[1-9][0-9]{0,4}$`)
	whatwgNumLblRe = regexp.MustCompile(`^(?:[0-9]+|0x[0-9a-f]*)$`)
)

// CheckShareBrokerURL refuses a broker URL that must not be shared or stored:
// not http(s)/ws(s), plain http/ws to a non-loopback host, userinfo, a query,
// or a fragment. It checks the raw string before any normalization (the relay
// client keeps userinfo), and its errors never quote the URL, which may carry
// a credential.
//
//go:noinline
func badCheckBrokerURL(why string) error {
	return envelope.New(envelope.CodeInvalidInput, "broker URL %s; it is never printed or stored that way", why)
}

//go:noinline
func badNormBrokerURL(why string) (string, error) {
	return "", envelope.New(envelope.CodeInvalidInput, "broker URL %s", why)
}

func CheckShareBrokerURL(raw string) error {
	bad := badCheckBrokerURL
	if why := sanitize.Check(sanitize.URL, raw); why != "" {
		if strings.Contains(why, "userinfo") {
			return bad("embeds userinfo credentials")
		}
		return bad("is not an http(s):// or ws(s):// URL with a host")
	}
	// '?' and '#' are refused raw so an empty query or fragment cannot slip
	// through; '@' is legal in a path, so userinfo is judged on the parse.
	if strings.ContainsAny(raw, "?#") {
		return bad("carries a query or a fragment")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" {
		return bad("is not an http(s):// or ws(s):// URL with a host")
	}
	if u.User != nil {
		return bad("embeds userinfo credentials")
	}
	if u.Hostname() == "" {
		return bad("is not an http(s):// or ws(s):// URL with a host")
	}
	switch u.Scheme {
	case "https", "wss":
	case "http", "ws":
		if !IsLoopbackHost(u.Hostname()) {
			return bad("must use https or wss for a non-loopback host")
		}
	default:
		return bad("must use https or wss")
	}
	return nil
}

// IsLoopbackHost reports whether host is localhost or a loopback IP address.
func IsLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// NormalizeShareBrokerURL validates raw under CheckShareBrokerURL and returns
// its exact canonical origin + prefix (https for https/wss, http for loopback
// http/ws, lowercased host, default port stripped, clean ASCII path without
// percent-encoding or trailing slash). Errors never quote raw.
func NormalizeShareBrokerURL(raw string) (string, error) {
	bad := badNormBrokerURL
	if err := CheckShareBrokerURL(raw); err != nil {
		return "", err
	}
	if strings.ContainsAny(raw, `%\<>"`) {
		return bad("contains forbidden characters or percent-encoding")
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x21 || raw[i] > 0x7e {
			return bad("contains non-ASCII or control characters")
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || u.Host == "" {
		return bad("is not a valid broker origin and prefix")
	}
	var scheme string
	switch u.Scheme {
	case "https", "wss":
		scheme = "https"
	case "http", "ws":
		scheme = "http"
	default:
		return bad("must use https, wss, http, or ws")
	}
	if strings.HasSuffix(u.Host, ":") {
		return bad("has an empty port")
	}
	port := u.Port()
	if port != "" {
		if !brokerPortRe.MatchString(port) {
			return bad("has an invalid port")
		}
		pnum, perr := strconv.Atoi(port)
		if perr != nil || pnum < 1 || pnum > 65535 {
			return bad("has an out-of-range port")
		}
		if (scheme == "https" && pnum == 443) || (scheme == "http" && pnum == 80) {
			port = ""
		}
	}

	rawHost := strings.ToLower(u.Hostname())
	var authority string
	if strings.HasPrefix(u.Host, "[") {
		ip := net.ParseIP(rawHost)
		if ip == nil || ip.To4() != nil {
			return bad("has an invalid IPv6 host")
		}
		canonIP := ip.String()
		if scheme == "http" && !ip.IsLoopback() {
			return bad("must use https or wss for a non-loopback host")
		}
		if port != "" {
			authority = "[" + canonIP + "]:" + port
		} else {
			authority = "[" + canonIP + "]"
		}
	} else {
		if err := validateCanonicalHost(rawHost); err != nil {
			return "", err
		}
		if scheme == "http" && !IsLoopbackHost(rawHost) {
			return bad("must use https or wss for a non-loopback host")
		}
		if port != "" {
			authority = rawHost + ":" + port
		} else {
			authority = rawHost
		}
	}

	p := u.EscapedPath()
	if p != u.Path {
		return bad("path requires escaping and is not in canonical form")
	}
	if strings.Contains(p, "//") {
		return bad("path must not contain repeated slashes")
	}
	if p == "/" {
		p = ""
	} else if p != "" {
		p = strings.TrimSuffix(p, "/")
		if !brokerPathRe.MatchString(p) || path.Clean(p) != p {
			return bad("path is not in clean canonical form")
		}
	}

	out := scheme + "://" + authority + p
	if len(out) > 512 {
		return bad("exceeds 512 bytes")
	}
	return out, nil
}

func validateCanonicalHost(host string) error {
	if host == "" || len(host) > 253 {
		return envelope.New(envelope.CodeInvalidInput, "broker URL has an invalid host")
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.To4() == nil || ip.String() != host {
			return envelope.New(envelope.CodeInvalidInput, "broker URL has a non-canonical IP host")
		}
		return nil
	}
	labels := strings.Split(host, ".")
	for _, lbl := range labels {
		if !brokerLabelRe.MatchString(lbl) {
			return envelope.New(envelope.CodeInvalidInput, "broker URL has an invalid hostname")
		}
	}
	// Reject any non-canonical host whose final label matches WHATWG URL's
	// "ends in a number" IPv4 rule (decimal digits or 0x hex), such as
	// 0xc0000201, 0177.0.0.1, 127.1, 2130706433, or foo.0x1, so browsers
	// always resolve the exact same origin string as native Go.
	if whatwgNumLblRe.MatchString(labels[len(labels)-1]) {
		return envelope.New(envelope.CodeInvalidInput, "broker URL has a non-canonical or ambiguous numeric host")
	}
	return nil
}
