package relayproto

import (
	"testing"
	"time"
)

// When a request without an answer is made again depends on what the broker
// did about the others.
func TestWhenARequestIsMadeAgain(t *testing.T) {
	type answer struct{ asked, took time.Duration } // asked: before the request
	const ms = time.Millisecond
	for _, tc := range []struct {
		name    string
		answers []answer
		tries   int
		lead    bool
		want    time.Duration
	}{
		{"nothing known, the lead", nil, 1, true, leadAgain},
		{"nothing known, the lead's second", nil, 2, true, leadAgain},
		{"nothing known, the lead has asked enough", nil, leadTries, true, slowAgain},
		{"nothing known, another", nil, 1, false, slowAgain},
		{"a fast broker", []answer{{0, 20 * ms}}, 1, false, overdueAtLeast},
		{"a broker far away", []answer{{0, 400 * ms}}, 1, false, 1200 * ms},
		{"the slowest of the answers counts", []answer{{0, 400 * ms}, {-10 * ms, 20 * ms}}, 1, false, 1200 * ms},
		{"however often it was asked", []answer{{0, 20 * ms}}, 5, false, overdueAtLeast},
		{"a slow broker", []answer{{0, 11 * time.Second}}, 1, true, 33 * time.Second},
		{"an answer from long ago", []answer{{answersFor + time.Second, 20 * ms}}, 1, true, leadAgain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var a Answers
			// The answers are in at the time of the test: the requests are as old
			// as the slowest of them.
			var slowest time.Duration
			for _, x := range tc.answers {
				slowest = max(slowest, x.took)
			}
			now := time.Now()
			for _, x := range tc.answers {
				a.answered(now.Add(-slowest-x.asked), x.took)
			}
			at, _ := a.Again(now.Add(-slowest), tc.tries, tc.lead)
			if got := at.Sub(now.Add(-slowest)); got != tc.want {
				t.Errorf("again after %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAnAnswerIsNewsToWhoeverWaits(t *testing.T) {
	var a Answers
	asked := time.Now()
	_, news := a.Again(asked, 1, false)
	select {
	case <-news:
		t.Fatal("news of nothing")
	default:
	}
	a.Answered(asked)
	select {
	case <-news:
	case <-time.After(time.Second):
		t.Fatal("an answer was no news")
	}
}
