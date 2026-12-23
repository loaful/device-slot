package leaseconn

import (
	"errors"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/loaful/device-slot/internal/route"
)

// QUIC throws away what comes while 256 packets wait for it. A room brings
// more than that at once after a stall, and none of it may be lost.
func TestPacketConnWaitsForQUIC(t *testing.T) {
	const size, sent = 100, 1000
	start := func() (*packetConn, *atomic.Uint64, *atomic.Int64, chan error) {
		p := newPacketConn(route.Bulk, nil)
		var took atomic.Uint64 // bytes QUIC has looked at
		var got atomic.Int64   // packets it was given
		taken := took.Load
		p.taken.Store(&taken)
		for range sent {
			p.deliver(make([]byte, size), true)
		}
		ended := make(chan error, 1)
		go func() {
			b := make([]byte, 1500)
			for {
				if _, _, err := p.ReadFrom(b); err != nil {
					ended <- err
					return
				}
				got.Add(1)
			}
		}()
		return p, &took, &got, ended
	}

	t.Run("a slow connection loses nothing", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p, took, got, ended := start()
			for got.Load() < sent {
				time.Sleep(10 * time.Millisecond)
				if behind := got.Load() - int64(took.Load()/size); behind > quicQueue {
					t.Fatalf("QUIC was given %d packets it has not looked at, want at most %d", behind, quicQueue)
				} else if behind == 0 {
					t.Fatalf("nothing more came after %d packets", got.Load())
				}
				took.Add(32 * size) // its rounds are of 32 packets
			}
			_ = p.Close()
			<-ended
		})
	})
	t.Run("a packet it never counts stops nothing", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p, _, got, ended := start()
			time.Sleep(quicStuck / 2)
			if n := got.Load(); n != quicQueue {
				t.Fatalf("%d packets were given, want %d", n, quicQueue)
			}
			time.Sleep(10 * quicStuck)
			if n := got.Load(); n != sent {
				t.Fatalf("%d of %d packets were given", n, sent)
			}
			_ = p.Close()
			<-ended
		})
	})
	t.Run("the wait ends with the connection and its deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p, _, _, ended := start()
			time.Sleep(quicStuck / 4)
			_ = p.SetReadDeadline(time.Now())
			time.Sleep(quicTick)
			select {
			case err := <-ended:
				if !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("ReadFrom ended with %v", err)
				}
			default:
				t.Fatal("ReadFrom outlived its deadline")
			}
			p, _, _, ended = start()
			time.Sleep(quicStuck / 4)
			_ = p.Close()
			time.Sleep(quicTick)
			select {
			case err := <-ended:
				if !errors.Is(err, net.ErrClosed) {
					t.Fatalf("ReadFrom ended with %v", err)
				}
			default:
				t.Fatal("ReadFrom outlived the connection")
			}
		})
	})
}
