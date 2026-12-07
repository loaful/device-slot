package provider_test

import (
	"strings"
	"testing"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/provider"
)

const (
	linkReq  = "apr-0123456789ab"
	linkCode = "ABCD-EFGH-JKMN-PQRS"
	linkOK   = "device-slot://approve?v=1&host=mac-mini-01&req=" + linkReq + "&code=" + linkCode
)

func TestApprovalLinkRoundTrip(t *testing.T) {
	got, err := provider.BuildApprovalURL(provider.ApprovalLink{HostID: "mac-mini-01", RequestID: linkReq, Code: "abcdefghjkmnpqrs"})
	if err != nil {
		t.Fatalf("BuildApprovalURL: %v", err)
	}
	if got != linkOK {
		t.Fatalf("BuildApprovalURL = %q, want %q", got, linkOK)
	}
	l, err := provider.ParseApprovalURL(got)
	if err != nil {
		t.Fatalf("ParseApprovalURL(%q): %v", got, err)
	}
	if l.HostID != "mac-mini-01" || l.RequestID != linkReq || l.Code != linkCode {
		t.Fatalf("ParseApprovalURL = %+v", l)
	}

	// Keys in another order, a code without dashes, and a link without a code
	// are all the same link.
	l, err = provider.ParseApprovalURL("device-slot://approve?req=" + linkReq + "&code=abcdefghjkmnpqrs&host=mac-mini-01&v=1")
	if err != nil || l.Code != linkCode || l.RequestID != linkReq {
		t.Fatalf("reordered link = %+v, %v", l, err)
	}
	l, err = provider.ParseApprovalURL("device-slot://approve?v=1&host=mac-mini-01&req=" + linkReq)
	if err != nil || l.Code != "" {
		t.Fatalf("code-less link = %+v, %v", l, err)
	}
	noCode, err := provider.BuildApprovalURL(provider.ApprovalLink{HostID: "mac-mini-01", RequestID: linkReq})
	if err != nil || strings.Contains(noCode, "code=") {
		t.Fatalf("code-less build = %q, %v", noCode, err)
	}

	// Every host id a provider can serve under (sanitize.ID, with ':', '@',
	// and '+') gets a link, read back literally.
	for _, host := range []string{"mac:cli@01", "build+mac", "_host.01"} {
		u, err := provider.BuildApprovalURL(provider.ApprovalLink{HostID: host, RequestID: linkReq, Code: linkCode})
		if err != nil {
			t.Fatalf("BuildApprovalURL(host %q): %v", host, err)
		}
		if l, err := provider.ParseApprovalURL(u); err != nil || l.HostID != host {
			t.Fatalf("ParseApprovalURL(%q) = %+v, %v", u, l, err)
		}
	}
}

func TestApprovalLinkRefusesSmuggledOrMalformed(t *testing.T) {
	q := "v=1&host=mac-mini-01&req=" + linkReq + "&code=" + linkCode
	cases := map[string]string{
		"empty":                 "",
		"scheme case":           "DEVICE-SLOT://approve?" + q,
		"other scheme":          "https://approve?" + q,
		"no authority slashes":  "device-slot:approve?" + q,
		"userinfo":              "device-slot://owner@approve?" + q,
		"port":                  "device-slot://approve:443?" + q,
		"path":                  "device-slot://approve/?" + q,
		"deeper path":           "device-slot://approve/x?" + q,
		"other authority":       "device-slot://grant?" + q,
		"fragment":              linkOK + "#frag",
		"fragment code":         "device-slot://approve?v=1&host=mac-mini-01&req=" + linkReq + "#code=" + linkCode,
		"empty query":           "device-slot://approve?",
		"duplicate req":         linkOK + "&req=apr-ba9876543210",
		"duplicate host":        "device-slot://approve?v=1&host=evil&host=mac-mini-01&req=" + linkReq,
		"unknown key":           linkOK + "&cmd=rm",
		"case-variant key":      "device-slot://approve?v=1&Host=mac-mini-01&req=" + linkReq,
		"percent-encoded value": "device-slot://approve?v=1&host=mac%2Dmini-01&req=" + linkReq,
		"percent-encoded key":   "device-slot://approve?v=1&h%6Fst=mac-mini-01&req=" + linkReq,
		"plus in req":           "device-slot://approve?v=1&host=mac-mini-01&req=apr+0123456789ab",
		"space in host":         "device-slot://approve?v=1&host=mac mini&req=" + linkReq,
		"slash in host":         "device-slot://approve?v=1&host=mac/mini&req=" + linkReq,
		"semicolon separator":   "device-slot://approve?v=1;host=mac-mini-01&req=" + linkReq,
		"empty item":            "device-slot://approve?v=1&&host=mac-mini-01&req=" + linkReq,
		"item without equals":   "device-slot://approve?v=1&host&req=" + linkReq,
		"empty value":           linkOK[:strings.Index(linkOK, "&code=")] + "&code=",
		"version 2":             "device-slot://approve?v=2&host=mac-mini-01&req=" + linkReq,
		"missing version":       "device-slot://approve?host=mac-mini-01&req=" + linkReq,
		"missing host":          "device-slot://approve?v=1&req=" + linkReq,
		"missing req":           "device-slot://approve?v=1&host=mac-mini-01",
		"host dot-dot":          "device-slot://approve?v=1&host=..&req=" + linkReq,
		"host leading dash":     "device-slot://approve?v=1&host=-x&req=" + linkReq,
		"req uppercase hex":     "device-slot://approve?v=1&host=mac-mini-01&req=apr-0123456789AB",
		"req too short":         "device-slot://approve?v=1&host=mac-mini-01&req=apr-0123",
		"req other prefix":      "device-slot://approve?v=1&host=mac-mini-01&req=sl-0123456789ab",
		"code too short":        "device-slot://approve?v=1&host=mac-mini-01&req=" + linkReq + "&code=ABCD",
		"code not crockford":    "device-slot://approve?v=1&host=mac-mini-01&req=" + linkReq + "&code=OOOO-IIII-LLLL-UUUU",
		"leading space":         " " + linkOK,
		"trailing newline":      linkOK + "\n",
		"newline smuggling":     "device-slot://approve?v=1&host=mac-mini-01\n&req=" + linkReq,
		"bidi in value":         "device-slot://approve?v=1&host=mac‮mini&req=" + linkReq,
		"too long":              linkOK + "&" + strings.Repeat("x", 256),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			l, err := provider.ParseApprovalURL(raw)
			if err == nil {
				t.Fatalf("ParseApprovalURL(%q) accepted %+v", raw, l)
			}
			if envelope.As(err).Code != envelope.CodeInvalidInput {
				t.Fatalf("ParseApprovalURL(%q) code = %s, want invalid_input", raw, envelope.As(err).Code)
			}
			if strings.Contains(err.Error(), linkCode) || (len(raw) > 30 && strings.Contains(err.Error(), raw)) {
				t.Fatalf("error quotes the rejected link or its code: %v", err)
			}
		})
	}
}

func TestBuildApprovalURLRefusesUnsafeFields(t *testing.T) {
	for _, l := range []provider.ApprovalLink{
		{HostID: "mac 01", RequestID: linkReq},
		{HostID: "mac%3A01", RequestID: linkReq},
		{HostID: "mac&code=X", RequestID: linkReq},
		{HostID: "", RequestID: linkReq},
		{HostID: "mac-mini-01", RequestID: "apr-zz"},
		{HostID: "mac-mini-01", RequestID: linkReq, Code: "short"},
	} {
		if got, err := provider.BuildApprovalURL(l); err == nil {
			t.Fatalf("BuildApprovalURL(%+v) = %q, want refusal", l, got)
		}
	}
}
