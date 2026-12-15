package adbproto

import "io"

// prefetchChunks bounds the read-ahead: at most this many reads (of up to
// prefetchChunkBytes each) are buffered before the reader waits for the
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
// bounded (prefetchChunks x prefetchChunkBytes); a requester that sent more
// than that before OKAY is observed again only as the consumer reads.
//
// Bytes read ahead are never lost: Read returns them in order, then the
// error the stream ended with.
type Prefetch struct {
	chunks chan []byte
	gone   chan struct{}
	endErr error // written before chunks and gone close

	cur []byte
}

// StartPrefetch starts the read-ahead on r. r must not be read by anyone
// else from now on except through the returned Prefetch.
func StartPrefetch(r io.Reader) *Prefetch {
	p := &Prefetch{chunks: make(chan []byte, prefetchChunks), gone: make(chan struct{})}
	go func() {
		for {
			buf := make([]byte, prefetchChunkBytes)
			n, err := r.Read(buf)
			if n > 0 {
				p.chunks <- buf[:n]
			}
			if err != nil {
				p.endErr = err
				close(p.gone)
				close(p.chunks)
				return
			}
		}
	}()
	return p
}

// Gone is closed once the requester's stream ended (EOF or error).
func (p *Prefetch) Gone() <-chan struct{} { return p.gone }

// Read returns the read-ahead bytes in order, then the error the stream
// ended with.
func (p *Prefetch) Read(b []byte) (int, error) {
	for len(p.cur) == 0 {
		c, ok := <-p.chunks
		if !ok {
			return 0, p.endErr
		}
		p.cur = c
	}
	n := copy(b, p.cur)
	p.cur = p.cur[n:]
	return n, nil
}
