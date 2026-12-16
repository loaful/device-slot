package screen

import (
	"testing"
	"time"
)

// The governor's input arm reads only discrete inputs the Host executed
// (spec §9): MOVE and SCROLL acks are cumulative, interrupted and failed
// inputs were never executed, and each read resets the window.
func TestRemoteProxyInputAcksCountsExecutedDiscreteInputs(t *testing.T) {
	t0 := time.Unix(1000, 0)
	now := t0
	p := &RemoteProxy{waits: map[uint64]proxyWait{}, nowFn: func() time.Time { return now }}
	send := func(key uint64, in InputMessage) {
		p.waits[key] = proxyWait{ch: make(chan AckMessage, 1), at: t0, discrete: discreteInput(&in)}
	}
	send(1, InputMessage{Op: "touch", Action: "down"})
	send(2, InputMessage{Op: "touch", Action: "move"})
	send(3, InputMessage{Op: "key"})
	send(4, InputMessage{Op: "text"})
	send(5, InputMessage{Op: "scroll"})
	send(6, InputMessage{Op: "touch", Action: "up"})
	send(7, InputMessage{Op: "touch", Action: "cancel"})
	now = t0.Add(300 * time.Millisecond)
	for _, id := range []uint64{1, 2, 3, 5} {
		dispatchProxyAck(p, AckMessage{ID: id, OK: true})
	}
	now = t0.Add(500 * time.Millisecond)
	dispatchProxyAck(p, AckMessage{ID: 4, OK: true})
	dispatchProxyAck(p, AckMessage{ID: 6, Interrupted: true})
	dispatchProxyAck(p, AckMessage{ID: 7, Code: "invalid_input"})
	med, n := p.InputAcks()
	if n != 3 || med != 300*time.Millisecond {
		t.Fatalf("InputAcks = %v over %d, want 300ms over 3 (down, key, text)", med, n)
	}
	if _, n := p.InputAcks(); n != 0 {
		t.Fatalf("second read counted %d, want 0", n)
	}
}
