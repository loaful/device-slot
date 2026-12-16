package session

import "testing"

// The Host floor guard (docs/models/v090-epoch.md, EpochRegistry). Commits
// lost twice in a row leave the floor two behind the Caller's base; the next
// Commit must still be accepted, and a late or replayed one never is.
func TestGuardCommitFolded(t *testing.T) {
	l := &Link{floor: 1}
	steps := []struct {
		base, epoch uint64
		ok          bool
		why         string
	}{
		{3, 4, true, "two lost Commits (e2, e3): the floor trails base by 2"},
		{2, 3, false, "a late Commit of a burned epoch"},
		{3, 4, false, "a replay of the accepted epoch"},
		{4, 6, false, "epoch must be base+1"},
		{4, 5, true, "the next recovery"},
	}
	for _, s := range steps {
		err := l.guardCommit("relay", s.base, s.epoch)
		if (err == nil) != s.ok {
			t.Fatalf("%s: guardCommit(base %d, epoch %d) err=%v, want ok=%t", s.why, s.base, s.epoch, err, s.ok)
		}
	}
	if l.floor != 5 {
		t.Fatalf("floor = %d, want 5", l.floor)
	}
}
