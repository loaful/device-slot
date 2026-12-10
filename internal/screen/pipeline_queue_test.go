package screen

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"
)

func qMove(id uint64, ptr int64, epoch uint32) proxyItem {
	return proxyItem{kind: proxyItemInput, origID: id, in: InputMessage{ID: id, Epoch: epoch, Op: "touch", Action: "move", PointerID: ptr}}
}

func qTouch(id uint64, action string, ptr int64) proxyItem {
	return proxyItem{kind: proxyItemInput, origID: id, in: InputMessage{ID: id, Epoch: 1, Op: "touch", Action: action, PointerID: ptr}}
}

type qOut struct {
	id        uint64
	coalesced bool
}

// drainQueue pops everything currently queued, as the busy sender would once
// it returns from a slow lane write.
func drainQueue(t *testing.T, q *proxyInputQueue) []qOut {
	t.Helper()
	q.close()
	var out []qOut
	for {
		it, ok := q.pop(context.Background())
		if !ok {
			return out
		}
		out = append(out, qOut{id: it.origID, coalesced: it.kind == proxyItemCoalesced})
	}
}

func TestProxyInputQueueCoalescesPendingMoves(t *testing.T) {
	cases := []struct {
		name  string
		items []proxyItem
		want  []qOut
	}{
		{
			name:  "consecutive moves keep only the newest",
			items: []proxyItem{qTouch(1, "down", 1), qMove(2, 1, 1), qMove(3, 1, 1), qMove(4, 1, 1), qTouch(5, "up", 1)},
			want:  []qOut{{1, false}, {2, true}, {3, true}, {4, false}, {5, false}},
		},
		{
			name:  "reliable up between moves blocks coalescing",
			items: []proxyItem{qMove(1, 1, 1), qTouch(2, "up", 1), qMove(3, 1, 1)},
			want:  []qOut{{1, false}, {2, false}, {3, false}},
		},
		{
			name:  "scroll and key are reliable barriers",
			items: []proxyItem{qMove(1, 1, 1), {kind: proxyItemInput, origID: 2, in: InputMessage{Op: "scroll", Epoch: 1}}, qMove(3, 1, 1), {kind: proxyItemInput, origID: 4, in: InputMessage{Op: "key", Action: "down", Epoch: 1}}, qMove(5, 1, 1)},
			want:  []qOut{{1, false}, {2, false}, {3, false}, {4, false}, {5, false}},
		},
		{
			name:  "echo is a barrier",
			items: []proxyItem{qMove(1, 1, 1), {kind: proxyItemEcho, origID: 99}, qMove(2, 1, 1)},
			want:  []qOut{{1, false}, {99, false}, {2, false}},
		},
		{
			name:  "different pointer or epoch never merges",
			items: []proxyItem{qMove(1, 1, 1), qMove(2, 2, 1), qMove(3, 2, 2), qMove(4, 2, 2)},
			want:  []qOut{{1, false}, {2, false}, {3, true}, {4, false}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := newProxyInputQueue()
			for _, it := range tc.items {
				if err := q.push(context.Background(), it); err != nil {
					t.Fatal(err)
				}
			}
			got := drainQueue(t, q)
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("item %d = %+v, want %+v (all: %v)", i, got[i], tc.want[i], got)
				}
			}
		})
	}
}

func TestProxyInputQueueBackpressureAndAbort(t *testing.T) {
	q := newProxyInputQueue()
	for i := 0; i < proxyPendingCap; i++ {
		if err := q.push(context.Background(), qTouch(uint64(i+1), "down", int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := q.push(ctx, qTouch(9999, "down", 0)); err == nil {
		t.Fatal("push into a full queue must block until ctx ends")
	}

	unblocked := make(chan error, 1)
	go func() { unblocked <- q.push(context.Background(), qTouch(10000, "down", 0)) }()
	if _, ok := q.pop(context.Background()); !ok {
		t.Fatal("pop on full queue failed")
	}
	select {
	case err := <-unblocked:
		if err != nil {
			t.Fatalf("push after pop freed space: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked push did not resume after pop freed space")
	}

	q.abort()
	if _, ok := q.pop(context.Background()); ok {
		t.Fatal("abort must discard queued items")
	}
	if err := q.push(context.Background(), qTouch(1, "down", 0)); err == nil {
		t.Fatal("push after abort must fail")
	}
}

// Acks reach the local connection in queue order with local ids restored,
// even when the remote acks resolve out of order; coalesced moves are acked
// as coalesced; echo replies carry the local nonce; input acks never leak
// the wire echo_nonce.
func TestProxyAckResponderDeliversInQueueOrder(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	p := &RemoteProxy{}
	inflight := make(chan proxyInflight, 8)
	var writeMu sync.Mutex
	done := make(chan struct{})
	go func() {
		defer close(done)
		runProxyAckResponder(context.Background(), p, inflight, &writeMu, server, 1)
	}()

	chA := make(chan AckMessage, 1)
	chEcho := make(chan AckMessage, 1)
	chB := make(chan AckMessage, 1)
	inflight <- proxyInflight{origID: 10, ch: chA}
	inflight <- proxyInflight{origID: 11, ack: &AckMessage{OK: true, Coalesced: true}}
	inflight <- proxyInflight{origID: 7, echo: true, ch: chEcho}
	inflight <- proxyInflight{origID: 12, ch: chB}
	close(inflight)

	chB <- AckMessage{ID: 503, OK: true}
	chEcho <- AckMessage{OK: true, EchoNonce: 502}
	chA <- AckMessage{ID: 501, EchoNonce: 501, OK: false, Code: "slot_offline"}

	want := []AckMessage{
		{ID: 10, OK: false, Code: "slot_offline"},
		{ID: 11, OK: true, Coalesced: true},
		{OK: true, EchoNonce: 7},
		{ID: 12, OK: true},
	}
	_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))
	for i, w := range want {
		rec, err := ReadRawRecord(client)
		if err != nil {
			t.Fatalf("read ack %d: %v", i, err)
		}
		var got AckMessage
		if rec.Type != RecordAck || DecodeJSONRecord(rec.Body, &got) != nil {
			t.Fatalf("record %d: type 0x%02x body %s", i, rec.Type, rec.Body)
		}
		if got != w {
			t.Fatalf("ack %d = %+v, want %+v", i, got, w)
		}
	}
	<-done
}
