// Package sanitize validates every caller-supplied value before any I/O. Each
// argument and flag declares a Kind; a Kind is an allowlist, so a value that
// does not match is refused rather than cleaned.
package sanitize

import (
	"fmt"
	"math"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Kind is the class of an input value.
type Kind string

const (
	// ID names a slot serial, lease id, owner, or role. Refuses path traversal,
	// query/fragment/percent smuggling, whitespace, control, ANSI, bidi, and
	// zero-width characters.
	ID Kind = "id"
	// Path is a filesystem location the caller chose. Spaces and ".." are
	// allowed; control, bidi, zero-width characters, and leading '-' are not.
	Path Kind = "path"
	// PathOrDash accepts either a valid Path or the single token "-" (stderr).
	PathOrDash Kind = "path_or_dash"
	// Name is a command id or schema topic such as "skill.install" or "errors".
	Name Kind = "name"
	// Fields is a comma-separated list of lowercase field names (--fields).
	Fields Kind = "fields"
	// Profile is a lease capability profile: "full" or "h5".
	Profile Kind = "profile"
	// Platform is a target mobile platform: "android" or "ios".
	Platform Kind = "platform"
	// Transport is a lease transport mode: "local", "remote", "auto", "p2p", or "relay".
	Transport Kind = "transport"
	// Packages is a comma-separated list of Android package names (--enrolled-pkg).
	Packages Kind = "packages"
	// SingleLine is descriptive single-line text (e.g. config labels/hints).
	SingleLine Kind = "single_line"
	// URL is an http(s) or ws(s) broker endpoint URL.
	URL Kind = "url"
	// Addr is a host:port TCP bind address (e.g. 127.0.0.1:8080).
	Addr Kind = "addr"
	// Trust is an executor trust mode: "shared_uid", "distinct_uid", or "isolated_network".
	Trust Kind = "trust"
	// Code is an out-of-band device-code verification authenticator (Crockford Base32 + dashes).
	Code Kind = "code"
	// Mux is a tunnel multiplexer mode: "yamux" or "conn-per-stream".
	Mux Kind = "mux"
	// Base64 is a base64-encoded public key.
	Base64 Kind = "base64"
	// IDList is a comma-separated list of 1..32 ID values (e.g. slot serials).
	IDList Kind = "id_list"
)

var descriptions = map[Kind]string{
	ID:         "1..128 characters [A-Za-z0-9._:@+-] starting with [A-Za-z0-9_:@+], no '..', '/', '\\', '?', '#', '%', whitespace, or control chars",
	Path:       "a filesystem path; no control, bidi, or zero-width characters, no leading '-'",
	PathOrDash: "a filesystem path (no leading '-') or '-' for stderr",
	Name:       "a command id or topic: lowercase words joined by '.', e.g. skill.install or errors",
	Fields:     "1 to 32 lowercase field names [a-z][a-z0-9_]* joined by ',', at most 256 bytes",
	Profile:    "a lease profile: 'full' or 'h5'",
	Platform:   "a mobile platform: 'android' or 'ios'",
	Transport:  "a lease transport: 'local', 'remote', 'auto', 'p2p', or 'relay'",
	Packages:   "1 to 16 Android package names [A-Za-z][A-Za-z0-9_]*(\\.[A-Za-z0-9_]+)* joined by ',', at most 512 bytes",
	SingleLine: "single-line UTF-8 text without control, ANSI, bidi, or zero-width characters",
	URL:        "an http(s):// or ws(s):// URL with non-empty host, at most 512 bytes, no whitespace",
	Addr:       "a host:port TCP address with port 0..65535, at most 256 bytes, no whitespace",
	Trust:      "an executor trust mode: 'shared_uid', 'distinct_uid', or 'isolated_network'",
	Code:       "an approval verification code (4..32 Crockford Base32 characters with optional '-')",
	Mux:        "a tunnel multiplexer: 'yamux' or 'conn-per-stream'",
	Base64:     "a base64-encoded key (16..128 characters [A-Za-z0-9+/=])",
	IDList:     "1 to 32 valid ids joined by ',', at most 1024 bytes",
}

// Kinds lists every kind in a stable order.
func Kinds() []Kind {
	return []Kind{ID, Path, PathOrDash, Name, Fields, Profile, Platform, Transport, Packages, SingleLine, URL, Addr, Trust, Code, Mux, Base64, IDList}
}

// Describe says what the kind accepts.
func (k Kind) Describe() string { return descriptions[k] }

var (
	idRe          = regexp.MustCompile(`^[A-Za-z0-9_:@+][A-Za-z0-9._:@+-]*$`)
	nameRe        = regexp.MustCompile(`^[a-z][a-z0-9_-]*(?:\.[a-z][a-z0-9_-]*)*$`)
	fieldsRe      = regexp.MustCompile(`^[a-z][a-z0-9_]*(?:,[a-z][a-z0-9_]*){0,31}$`)
	packagesRe    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*(?:\.[A-Za-z0-9_]+)*(?:,[A-Za-z][A-Za-z0-9_]*(?:\.[A-Za-z0-9_]+)*){0,15}$`)
	codeRe        = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z-]{3,31}$`)
	base64Re      = regexp.MustCompile(`^[A-Za-z0-9+/=]{16,128}$`)
	simpleDurRe   = regexp.MustCompile(`^([0-9]+)([smhSMH]?)$`)
	forbiddenSubs = []string{"..", "/", `\`, "?", "#", "%"}
)

// Check returns why v is refused as kind k, or "" when it is accepted.
func Check(k Kind, v string) string {
	switch k {
	case SingleLine:
		return CheckSingleLine(v, 512)
	case PathOrDash:
		if v == "-" {
			return ""
		}
	}
	if why := universal(v); why != "" {
		return why
	}
	switch k {
	case Path, PathOrDash:
		return ""
	case ID:
		return checkID(v)
	case Name:
		if len(v) > 128 {
			return "is longer than 128 bytes"
		}
		return match(nameRe, v, k)
	case Fields:
		if len(v) > 256 {
			return "is longer than 256 bytes"
		}
		return match(fieldsRe, v, k)
	case Profile:
		if v == "full" || v == "h5" {
			return ""
		}
		return "must be 'full' or 'h5'"
	case Platform:
		if v == "android" || v == "ios" {
			return ""
		}
		return "must be 'android' or 'ios'"
	case Transport:
		switch v {
		case "local", "remote", "auto", "p2p", "relay":
			return ""
		}
		return "must be 'local', 'remote', 'auto', 'p2p', or 'relay'"
	case Packages:
		if len(v) > 512 {
			return "is longer than 512 bytes"
		}
		return match(packagesRe, v, k)
	case URL:
		return checkURL(v)
	case Addr:
		return checkAddr(v)
	case Trust:
		switch v {
		case "shared_uid", "distinct_uid", "isolated_network":
			return ""
		}
		return "must be 'shared_uid', 'distinct_uid', or 'isolated_network'"
	case Code:
		return match(codeRe, v, k)
	case Mux:
		if v == "yamux" || v == "conn-per-stream" {
			return ""
		}
		return "must be 'yamux' or 'conn-per-stream'"
	case Base64:
		return match(base64Re, v, k)
	case IDList:
		return checkIDList(v)
	}
	return "has an undeclared input kind " + string(k)
}

func checkURL(v string) string {
	if len(v) > 512 {
		return "is longer than 512 bytes"
	}
	for _, r := range v {
		if unicode.IsSpace(r) {
			return "contains whitespace"
		}
	}
	u, err := url.Parse(v)
	if err != nil || u.Host == "" {
		return "is not " + descriptions[URL]
	}
	switch u.Scheme {
	case "http", "https", "ws", "wss":
	default:
		return "scheme must be http, https, ws, or wss"
	}
	if u.User != nil {
		return "must not embed userinfo credentials"
	}
	return ""
}

func checkAddr(v string) string {
	if len(v) > 256 {
		return "is longer than 256 bytes"
	}
	for _, r := range v {
		if unicode.IsSpace(r) {
			return "contains whitespace"
		}
	}
	_, portStr, err := net.SplitHostPort(v)
	if err != nil {
		return "is not " + descriptions[Addr]
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p < 0 || p > 65535 {
		return "port must be 0..65535"
	}
	return ""
}

func checkIDList(v string) string {
	if len(v) > 1024 {
		return "is longer than 1024 bytes"
	}
	parts := strings.Split(v, ",")
	if len(parts) == 0 || len(parts) > 32 {
		return "must list 1 to 32 ids"
	}
	for _, part := range parts {
		if why := checkID(part); why != "" {
			return fmt.Sprintf("item %q %s", part, why)
		}
	}
	return ""
}

// CheckSingleLine validates descriptive config text up to maxLen runes/bytes
// without rejecting spaces or leading dashes inside command hints.
func CheckSingleLine(v string, maxLen int) string {
	if len(v) > maxLen {
		return fmt.Sprintf("exceeds %d bytes", maxLen)
	}
	if !utf8.ValidString(v) {
		return "is not valid UTF-8"
	}
	for _, r := range v {
		switch {
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			return "contains a control character"
		case isBidi(r):
			return "contains a Unicode bidi control character"
		case isZeroWidth(r):
			return "contains a zero-width character"
		}
	}
	return ""
}

func checkID(v string) string {
	if len(v) > 128 {
		return "is longer than 128 bytes"
	}
	for _, sub := range forbiddenSubs {
		if strings.Contains(v, sub) {
			return fmt.Sprintf("contains forbidden token %q", sub)
		}
	}
	for _, r := range v {
		if unicode.IsSpace(r) {
			return "contains whitespace"
		}
	}
	return match(idRe, v, ID)
}

// universal refuses what no CLI argument/flag kind accepts: empty values,
// invalid UTF-8, control characters (C0, DEL, C1, which covers ANSI ESC),
// bidi controls, zero-width characters, and a leading '-'.
func universal(v string) string {
	if v == "" {
		return "is empty"
	}
	if !utf8.ValidString(v) {
		return "is not valid UTF-8"
	}
	if strings.HasPrefix(v, "-") {
		return `starts with "-"`
	}
	for _, r := range v {
		switch {
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			return "contains a control character"
		case isBidi(r):
			return "contains a Unicode bidi control character"
		case isZeroWidth(r):
			return "contains a zero-width character"
		}
	}
	return ""
}

func isBidi(r rune) bool {
	return (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069) || r == 0x200E || r == 0x200F || r == 0x061C
}

func isZeroWidth(r rune) bool {
	return (r >= 0x200B && r <= 0x200D) || r == 0x2060 || r == 0xFEFF
}

func match(re *regexp.Regexp, v string, k Kind) string {
	if re.MatchString(v) {
		return ""
	}
	return "is not " + descriptions[k]
}

// Strip removes terminal-steering characters from external program output:
// control characters other than newline and tab (stripping ESC from ANSI
// sequences), DEL, C1, bidi, and zero-width characters.
func Strip(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || isBidi(r) || isZeroWidth(r):
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
}

// SanitizeEnvOwner normalizes an implicit environment identifier (such as
// AM_ME or REX_BLOCK) into a valid ID string, returning "" if nothing usable
// remains.
func SanitizeEnvOwner(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToValidUTF8(raw, "") {
		if isIDRune(r) {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	cleaned := b.String()
	for strings.Contains(cleaned, "..") {
		cleaned = strings.ReplaceAll(cleaned, "..", "_")
	}
	cleaned = strings.TrimLeft(cleaned, "-.")
	if len(cleaned) > 128 {
		cleaned = cleaned[:128]
	}
	if Check(ID, cleaned) != "" {
		return ""
	}
	return cleaned
}

func isIDRune(r rune) bool {
	switch {
	case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		return true
	case r == '.' || r == '_' || r == ':' || r == '@' || r == '+' || r == '-':
		return true
	}
	return false
}

// ParseDuration parses a bounded duration in either adb-slot syntax
// (<int>[s|m|h], bare integer = seconds, case-insensitive) or Go syntax
// (e.g. 500ms, 1m30s). maxDur == 0 means no upper bound.
func ParseDuration(raw string, minDur, maxDur time.Duration) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("duration is empty")
	}
	var d time.Duration
	if m := simpleDurRe.FindStringSubmatch(s); m != nil {
		n, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("duration %q overflows", raw)
		}
		unit := strings.ToLower(m[2])
		var mult time.Duration
		switch unit {
		case "", "s":
			mult = time.Second
		case "m":
			mult = time.Minute
		case "h":
			mult = time.Hour
		}
		if n > math.MaxInt64/int64(mult) {
			return 0, fmt.Errorf("duration %q overflows", raw)
		}
		d = time.Duration(n) * mult
	} else {
		var err error
		d, err = time.ParseDuration(s)
		if err != nil {
			return 0, fmt.Errorf("%q is not a duration such as 3s, 10m, 1h, or 500ms", raw)
		}
	}
	if d < minDur || (maxDur > 0 && d > maxDur) {
		if maxDur > 0 {
			return 0, fmt.Errorf("must be between %s and %s, got %q", minDur, maxDur, raw)
		}
		return 0, fmt.Errorf("must be at least %s, got %q", minDur, raw)
	}
	return d, nil
}

// ShellWord quotes w for a POSIX shell unless it is plainly safe.
func ShellWord(w string) string {
	if w != "" && strings.Trim(w, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_./:@+,=-") == "" {
		return w
	}
	return "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
}

// Command renders words as one shell command line, each word quoted by
// ShellWord: the form of every next_action.
func Command(words ...string) string {
	out := make([]string, len(words))
	for i, w := range words {
		out[i] = ShellWord(w)
	}
	return strings.Join(out, " ")
}
