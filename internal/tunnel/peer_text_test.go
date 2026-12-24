package tunnel

import (
	"strings"
	"testing"
)

// What a peer wrote into a ticket or an attribution is not repeated in an error.
func TestPeerTextIsNotRepeated(t *testing.T) {
	const sentinel = "PEER-ERR-SENTINEL-TUNNEL-6c1b90"
	if terr := validateTicketFields(&Ticket{LeaseID: "bad " + sentinel}); terr == nil || strings.Contains(terr.Error(), sentinel) {
		t.Fatalf("validateTicketFields leaked sentinel or returned nil: %v", terr)
	}
	badAttr := PathAttribution{
		SelectedPair:   SelectedPairAttribution{LocalType: CandidateType(sentinel), RemoteType: CandidateTypeHost, Family: AddrFamilyIPv4},
		FallbackReason: FallbackReason(sentinel),
	}
	if aerr := badAttr.Validate(); aerr == nil || strings.Contains(aerr.Error(), sentinel) {
		t.Fatalf("PathAttribution.Validate leaked sentinel or returned nil: %v", aerr)
	}
}
