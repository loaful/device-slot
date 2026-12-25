package route

import (
	"testing"
	"time"
)

// The Caller's acknowledgements of the picture share messages; the first one
// after a pause, everything longer, what the Host sends, and everything before
// the lease has begun wait for nothing.
func TestPictureAcknowledgementsShareMessages(t *testing.T) {
	caller, host := testKeys(t)
	for _, isCaller := range []bool{true, false} {
		now, keys := time.Second, host
		if isCaller {
			keys = caller
		}
		s := New(Config{Caller: isCaller, Mode: RelayOnly, Keys: keys, Now: func() time.Duration { return now }, Dial: func(Class, uint64) Dialing { return Dialing{Cancel: func() {}} }})
		defer s.Close()
		everyClass(s)
		s.Tick()
		if !s.RoomOpened(Interactive, s.lanes[Interactive].dial, &countingLink{}) || !s.RoomOpened(Picture, s.lanes[Picture].dial, &countingLink{}) {
			t.Fatal("the sockets were not taken")
		}
		const ping = headerBytes + pingBytes
		// next is the data message that leaves now, pings aside.
		next := func() []byte {
			s.mu.Lock()
			defer s.mu.Unlock()
			for {
				b := s.message(Picture, now)
				if b == nil || len(b) != ping {
					return b
				}
			}
		}
		send := func(n int) {
			if err := s.Send(Picture, make([]byte, n)); err != nil {
				t.Fatal(err)
			}
		}
		for next() != nil {
		}
		now += time.Second
		for next() != nil {
		}
		for range 2 {
			send(40)
			if next() == nil {
				t.Fatalf("caller %t: a packet of the start of the lease waited", isCaller)
			}
		}
		made(s)
		now += time.Second
		for next() != nil {
		}
		send(40)
		if next() == nil {
			t.Fatalf("caller %t: the first acknowledgement after a pause waited", isCaller)
		}
		now += ackLinger / 3
		send(40)
		if got := next() != nil; got == isCaller {
			t.Fatalf("caller %t: a second one %v later left at once: %t", isCaller, ackLinger/3, got)
		}
		send(40)
		now += ackLinger
		if b := next(); isCaller && len(b) != headerBytes+2*(2+40) {
			t.Fatalf("a message of %d bytes, want both acknowledgements", len(b))
		}
		send(noAck)
		if next() == nil {
			t.Fatalf("caller %t: a packet that is no acknowledgement waited", isCaller)
		}
	}
}
