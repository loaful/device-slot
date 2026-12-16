package screen

import "testing"

// Relay and TURN carriers share one encoder tier: a capture parked on one is
// compatible with the other, while direct is a different tier (review G2 S1-8).
func TestParkTierKeysOnEncoderTierNotCarrier(t *testing.T) {
	tierFor := func(isRelay, relayCap bool) parkTier {
		enc, err := ResolveEncoderOptions(screenPathClass(isRelay, relayCap), EncoderOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return parkTier{rights: RightsInteract, encoder: enc}
	}
	relay, turn, direct := tierFor(true, true), tierFor(false, true), tierFor(false, false)
	if relay != turn {
		t.Fatalf("relay tier %+v != TURN tier %+v", relay, turn)
	}
	if relay == direct {
		t.Fatalf("relay and direct share a tier %+v", relay)
	}
}
