package route

import (
	"testing"
	"time"
)

// Once the access has ended, what waits for the picture and the bulk socket
// is gone, a sender that waits for room leaves, and nothing more goes in.
func TestEndDataDropsWhatWaits(t *testing.T) {
	_, host := testKeys(t)
	dials := map[Class]uint64{}
	s := New(Config{Mode: RelayOnly, Keys: host, Now: func() time.Duration { return time.Second },
		Dial: func(c Class, n uint64) Dialing { dials[c] = n; return Dialing{Cancel: func() {}} }})
	s.UseRoom()
	s.Open(1)
	s.Tick()
	for c := range Classes {
		if !s.RoomOpened(Class(c), dials[Class(c)], newPipe()) {
			t.Fatalf("no socket for class %d", c)
		}
		s.via[c] = int(laneSlot(Class(c)))
	}
	pkt := make([]byte, 1200)
	for s.lanes[Bulk].bytes < queueLimit {
		if err := s.Send(Bulk, pkt); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = s.Send(Picture, pkt), s.Send(Interactive, pkt)
	waiting := make(chan error, 1)
	go func() { waiting <- s.Send(Bulk, pkt) }()
	time.Sleep(20 * time.Millisecond)
	s.EndData()
	select {
	case <-waiting:
	case <-time.After(time.Second):
		t.Fatal("a sender still waits")
	}
	_ = s.Send(Picture, pkt)
	if p, b, i := len(s.lanes[Picture].queue), len(s.lanes[Bulk].queue), len(s.lanes[Interactive].queue); p != 0 || b != 0 || i != 1 {
		t.Fatalf("queued after the end: picture %d, bulk %d, interactive %d", p, b, i)
	}
}
