package tsnetdirect

import (
	"testing"

	"tailscale.com/ipn/ipnstate"
)

// TestEvaluatePeerStatusDirectBlocksDERPAndPeerRelay proves S1 at the packet
// gate policy seam: direct UDP (CurAddr != "" && PeerRelay == "" && !tainted)
// is admitted; DERP fallback, DERP taint, PeerRelay (even if CurAddr is also
// populated), and unknown underlay are all vetoed pre-send / pre-delivery.
func TestEvaluatePeerStatusDirectBlocksDERPAndPeerRelay(t *testing.T) {
	cases := []struct {
		name        string
		ps          *ipnstate.PeerStatus
		derpTainted bool
		wantAllow   bool
		wantReason  string
	}{
		{
			name:        "direct_udp_allowed",
			ps:          &ipnstate.PeerStatus{CurAddr: "192.0.2.10:41641", Relay: "sin"},
			derpTainted: false,
			wantAllow:   true,
			wantReason:  "",
		},
		{
			name:        "peer_relay_only_vetoed",
			ps:          &ipnstate.PeerStatus{PeerRelay: "198.51.100.7:40000:vni:42", Relay: "sin"},
			derpTainted: false,
			wantAllow:   false,
			wantReason:  "tailscale_peer_relay_blocked",
		},
		{
			name:        "peer_relay_with_cur_addr_vetoed",
			ps:          &ipnstate.PeerStatus{CurAddr: "192.0.2.10:41641", PeerRelay: "198.51.100.7:40000:vni:42"},
			derpTainted: false,
			wantAllow:   false,
			wantReason:  "tailscale_peer_relay_blocked",
		},
		{
			name:        "derp_fallback_empty_cur_addr_vetoed",
			ps:          &ipnstate.PeerStatus{CurAddr: "", Relay: "sin"},
			derpTainted: false,
			wantAllow:   false,
			wantReason:  "tailscale_relayed_data_blocked",
		},
		{
			name:        "derp_tainted_vetoed_even_with_cur_addr",
			ps:          &ipnstate.PeerStatus{CurAddr: "192.0.2.10:41641", Relay: "sin"},
			derpTainted: true,
			wantAllow:   false,
			wantReason:  "tailscale_derp_data_blocked",
		},
		{
			name:        "unknown_peer_status_vetoed",
			ps:          nil,
			derpTainted: false,
			wantAllow:   false,
			wantReason:  "direct_underlay_unknown",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			allow, reason := evaluatePeerStatusDirect(tc.ps, tc.derpTainted)
			if allow != tc.wantAllow || reason != tc.wantReason {
				t.Fatalf("evaluatePeerStatusDirect() = (%v, %q), want (%v, %q)", allow, reason, tc.wantAllow, tc.wantReason)
			}
		})
	}
}
