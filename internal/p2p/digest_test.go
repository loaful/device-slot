package p2p

import (
	"slices"
	"strings"
	"testing"
)

// The lease link reads the digest to tell an added address from a lost one.
func TestAddressDigestKeepsOneTokenPerAddress(t *testing.T) {
	if d := digestAddrs(nil); d != "" {
		t.Fatalf("digest without an address = %q, want empty", d)
	}
	one := digestAddrs([]string{"en0/192.0.2.1/24"})
	two := strings.Split(digestAddrs([]string{"en5/198.51.100.7/24", "en0/192.0.2.1/24"}), ",")
	if len(two) != 2 || !slices.Contains(two, one) {
		t.Fatalf("digests %q and %q: the kept address changed its token", one, two)
	}
	if strings.Contains(one, "192") {
		t.Fatalf("digest %q shows the address", one)
	}
}
