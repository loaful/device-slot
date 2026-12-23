package leaseconn

import (
	"slices"
	"testing"
	"time"
)

// A round is due once direct has been away for 15 s, whenever that began, and
// then ever more rarely.
func TestWhenAnotherRoundIsDue(t *testing.T) {
	type span struct{ from, to time.Duration } // in which direct does not serve
	for _, tc := range []struct {
		name string
		away []span
		want []time.Duration
	}{
		{"never away", nil, nil},
		{"short stalls, one of them 15 s into the lease", []span{{4 * time.Second, 7 * time.Second}, {14 * time.Second, 17 * time.Second}, {29 * time.Second, 43 * time.Second}}, nil},
		{"away for good", []span{{10 * time.Second, 200 * time.Second}}, []time.Duration{25 * time.Second, 55 * time.Second, 115 * time.Second, 175 * time.Second}},
		{"back in between", []span{{0, 40 * time.Second}, {50 * time.Second, 70 * time.Second}}, []time.Duration{15 * time.Second, 65 * time.Second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var timer roundTimer
			var got []time.Duration
			start := time.Now()
			for at := time.Duration(0); at < 200*time.Second; at += pollEvery {
				away := slices.ContainsFunc(tc.away, func(s span) bool { return at >= s.from && at < s.to })
				if timer.due(start.Add(at), away) {
					got = append(got, at)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("rounds at %v, want %v", got, tc.want)
			}
		})
	}
}
