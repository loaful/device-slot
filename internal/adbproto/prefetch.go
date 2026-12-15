package adbproto

import "io"

// Prefetch reads ahead the first chunk a requester sends while its service
// open is still in flight, so the open can be abandoned the moment the
// requester goes away (v0.9.0 spec §11: an abandoned open never reaches the
// device). The ADB smart-socket protocol has the client wait for OKAY
// before it sends payload, so a first read that ends with no bytes and an
// error means the requester closed (or half-closed) before the reply: Gone
// fires and the open is cancelled. Bytes read ahead are never lost: Read
// returns them, and then the error the first read ended with, before
// delegating to the underlying reader.
type Prefetch struct {
	r    io.Reader
	res  chan prefetchResult
	gone chan struct{}

	got     bool
	pending []byte
	err     error
}

type prefetchResult struct {
	b   []byte
	err error
}

// StartPrefetch starts the read-ahead on r. r must not be read by anyone
// else from now on except through the returned Prefetch.
func StartPrefetch(r io.Reader) *Prefetch {
	p := &Prefetch{r: r, res: make(chan prefetchResult, 1), gone: make(chan struct{})}
	go func() {
		buf := make([]byte, 32*1024)
		n, err := r.Read(buf)
		if n == 0 && err != nil {
			close(p.gone)
		}
		p.res <- prefetchResult{b: buf[:n], err: err}
	}()
	return p
}

// Gone is closed when the requester's first read ended without any byte.
func (p *Prefetch) Gone() <-chan struct{} { return p.gone }

// Read returns the read-ahead bytes, then the read-ahead error, then reads
// from the underlying reader.
func (p *Prefetch) Read(b []byte) (int, error) {
	if !p.got {
		r := <-p.res
		p.got, p.pending, p.err = true, r.b, r.err
	}
	if len(p.pending) > 0 {
		n := copy(b, p.pending)
		p.pending = p.pending[n:]
		return n, nil
	}
	if p.err != nil {
		err := p.err
		p.err = nil
		return 0, err
	}
	return p.r.Read(b)
}
