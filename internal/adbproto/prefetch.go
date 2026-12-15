package adbproto

import (
	"io"
	"sync"
	"sync/atomic"
)

// prefetchChunks bounds the read-ahead: at most this many reads (of up to
// prefetchChunkBytes each) are buffered before the pump waits for the
// consumer.
const (
	prefetchChunks     = 8
	prefetchChunkBytes = 32 * 1024
)

// Prefetch reads a requester's stream ahead while its service open is still
// in flight, so the open can be abandoned the moment the requester goes away
// (v0.9.0 spec §11: an abandoned open never reaches the device).
//
// EOF semantics: the ADB smart-socket protocol has the client wait for OKAY
// before it sends payload or closes its write side, so any end of the
// requester's stream (EOF or error) before the reply means the requester
// left: Gone fires, whether or not it sent early bytes first. A requester
// that half-closes before OKAY is treated as gone (on macOS AF_UNIX a
// shutdown(SHUT_WR) is not distinguishable from a close). The read-ahead is
// bounded (prefetchChunks x prefetchChunkBytes, buffers reused).
//
// Lifecycle: call Detach once the open succeeded (OKAY written): the pump
// finishes its current read and exits, and Read then reads the underlying
// reader directly. Call Stop when the stream's handler returns: a pump
// waiting on the consumer exits at once, and one blocked in a read exits
// when the caller closes the underlying stream.
//
// Bytes read ahead are never lost: Read returns them in order, then the
// error the stream ended with, or (after Detach) the underlying reader.
type Prefetch struct {
	r        io.Reader
	chunks   chan []byte
	free     chan []byte
	gone     chan struct{}
	stop     chan struct{}
	stopOnce sync.Once
	pumpDone chan struct{}
	detached atomic.Bool
	endErr   error // written by the pump before chunks closes

	cur, curBuf []byte
	direct      bool
}

// StartPrefetch starts the read-ahead on r. r must not be read by anyone
// else from now on except through the returned Prefetch.
func StartPrefetch(r io.Reader) *Prefetch {
	p := &Prefetch{
		r:        r,
		chunks:   make(chan []byte, prefetchChunks),
		free:     make(chan []byte, prefetchChunks+1),
		gone:     make(chan struct{}),
		stop:     make(chan struct{}),
		pumpDone: make(chan struct{}),
	}
	go p.pump()
	return p
}

func (p *Prefetch) pump() {
	defer close(p.pumpDone)
	defer close(p.chunks)
	allocated := 0
	for {
		var buf []byte
		select {
		case buf = <-p.free:
		default:
			if allocated <= prefetchChunks {
				buf = make([]byte, prefetchChunkBytes)
				allocated++
				break
			}
			select {
			case buf = <-p.free:
			case <-p.stop:
				p.endErr = io.ErrClosedPipe
				return
			}
		}
		n, err := p.r.Read(buf[:cap(buf)])
		if n > 0 {
			select {
			case p.chunks <- buf[:n]:
			case <-p.stop:
				p.endErr = io.ErrClosedPipe
				return
			}
		} else {
			p.free <- buf
		}
		if err != nil {
			p.endErr = err
			close(p.gone)
			return
		}
		if p.detached.Load() {
			return
		}
	}
}

// Gone is closed once the requester's stream ended (EOF or error) while the
// read-ahead ran.
func (p *Prefetch) Gone() <-chan struct{} { return p.gone }

// Detach ends the read-ahead after its current read; later bytes are read
// from the underlying reader directly.
func (p *Prefetch) Detach() { p.detached.Store(true) }

// Stop releases the pump; see the type's lifecycle notes. Idempotent.
func (p *Prefetch) Stop() { p.stopOnce.Do(func() { close(p.stop) }) }

// Read returns the read-ahead bytes in order, then the error the stream
// ended with or, after Detach, reads from the underlying reader.
func (p *Prefetch) Read(b []byte) (int, error) {
	for len(p.cur) == 0 {
		if p.curBuf != nil {
			select {
			case p.free <- p.curBuf[:cap(p.curBuf)]:
			default:
			}
			p.curBuf = nil
		}
		if p.direct {
			return p.r.Read(b)
		}
		c, ok := <-p.chunks
		if !ok {
			if p.endErr != nil {
				return 0, p.endErr
			}
			p.direct = true
			continue
		}
		p.cur, p.curBuf = c, c
	}
	n := copy(b, p.cur)
	p.cur = p.cur[n:]
	return n, nil
}
