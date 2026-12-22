package p2p

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/loaful/device-slot/internal/tunnel"
)

// The lease link finds a carrier's own address in the digest by its token;
// the rest of the entry changes with the interface and the prefix.
func TestAddressTokenNamesTheIPFirst(t *testing.T) {
	a := addrToken("en0", "192.0.2.1/24")
	if ip, _, _ := strings.Cut(a, "."); ip != tunnel.AddressToken(netip.MustParseAddr("192.0.2.1")) {
		t.Fatalf("entry %q does not start with the token of its IP", a)
	}
	if a == addrToken("en5", "192.0.2.1/24") || a == addrToken("en0", "192.0.2.2/24") {
		t.Fatal("two different addresses share one entry")
	}
	if strings.Contains(a, "192") && strings.Contains(a, "0.2") {
		t.Fatalf("entry %q shows the address", a)
	}
	if addrToken("en0", "bad") != "" {
		t.Fatal("an unreadable address made an entry")
	}
}
