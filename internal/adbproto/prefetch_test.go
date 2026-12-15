package adbproto

import (
	"io"
	"net"
	"testing"
	"time"
)

func TestPrefetchGoneOnCloseBeforeReply(t *testing.T) {
	a, b := net.Pipe()
	p := StartPrefetch(a)
	_ = b.Close()
	select {
	case <-p.Gone():
	case <-time.After(2 * time.Second):
		t.Fatal("Gone not closed after the requester closed")
	}
	if _, err := p.Read(make([]byte, 8)); err == nil {
		t.Fatal("Read after a close returned no error")
	}
}

func TestPrefetchKeepsEarlyBytesAndSignalsEnd(t *testing.T) {
	a, b := net.Pipe()
	p := StartPrefetch(a)
	go func() {
		_, _ = b.Write([]byte("early"))
		_, _ = b.Write([]byte("-more"))
		_ = b.Close()
	}()
	got, err := io.ReadAll(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "early-more" {
		t.Fatalf("read %q, want %q", got, "early-more")
	}
	// The stream ended before any reply: the requester left even though it
	// sent early bytes (review S2-3).
	select {
	case <-p.Gone():
	case <-time.After(2 * time.Second):
		t.Fatal("Gone not closed after the requester sent early bytes and closed")
	}
}

// A consumer that stops reading while the read-ahead is full must not leak
// the pump: Stop releases it.
func TestPrefetchStopReleasesFullPump(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	p := StartPrefetch(a)
	go func() {
		chunk := make([]byte, prefetchChunkBytes)
		for {
			if _, err := b.Write(chunk); err != nil {
				return
			}
		}
	}()
	time.Sleep(200 * time.Millisecond) // the pump fills its buffer and waits
	p.Stop()
	_ = a.Close()
	select {
	case <-p.pumpDone:
	case <-time.After(2 * time.Second):
		t.Fatal("pump still running after Stop with a full read-ahead")
	}
}

// After Detach the pump exits once its current read returns, and Read then
// reads the underlying reader directly with no byte lost.
func TestPrefetchDetachHandsOverToDirectReads(t *testing.T) {
	a, b := net.Pipe()
	p := StartPrefetch(a)
	if _, err := b.Write([]byte("one")); err != nil {
		t.Fatal(err)
	}
	p.Detach()
	go func() {
		_, _ = b.Write([]byte("-two"))
		_, _ = b.Write([]byte("-three"))
		_ = b.Close()
	}()
	got, err := io.ReadAll(p)
	if err != nil || string(got) != "one-two-three" {
		t.Fatalf("read %q, %v", got, err)
	}
	select {
	case <-p.pumpDone:
	case <-time.After(2 * time.Second):
		t.Fatal("pump still running after Detach")
	}
}
