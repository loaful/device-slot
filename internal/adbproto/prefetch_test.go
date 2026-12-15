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
