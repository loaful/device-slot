package cli

import (
	"context"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/screen"
)

// labSinks is what the Host did to the phone on behalf of the Caller. During
// an Owner Stop the phone is slow: a write takes a while after its first byte,
// so that one that the Stop does not wait for ends after it, and what the phone
// sent before the click reaches the Host only once the Stop was answered.
type labSinks struct {
	addr string

	mu        sync.Mutex
	events    []labSinkEvent
	stopping  bool
	stopped   chan struct{}
	holdDials chan struct{} // a dial waits for it
	dialing   chan struct{} // a dial waits
}

type labSinkEvent struct {
	service    string
	begin, end time.Duration
	open       bool // the service was asked for
}

func (l *labSinks) dial(ctx context.Context) (net.Conn, error) {
	l.mu.Lock()
	hold := l.holdDials
	l.mu.Unlock()
	if hold != nil {
		select {
		case l.dialing <- struct{}{}:
		default:
		}
		select {
		case <-hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp4", l.addr)
	if err != nil {
		return nil, err
	}
	return &labSinkConn{Conn: c, log: l, closed: make(chan struct{})}, nil
}

// hold makes the Host's next dials to the phone wait until release.
func (l *labSinks) hold() (waiting <-chan struct{}, release func()) {
	hold := make(chan struct{})
	l.mu.Lock()
	defer l.mu.Unlock()
	l.holdDials, l.dialing = hold, make(chan struct{}, 1)
	return l.dialing, func() {
		l.mu.Lock()
		l.holdDials = nil
		l.mu.Unlock()
		close(hold)
	}
}

func (l *labSinks) beginStop() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stopping, l.stopped = true, make(chan struct{})
}

func (l *labSinks) endStop() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stopping = false
	close(l.stopped)
}

// stop is the running Owner Stop, nil without one.
func (l *labSinks) stop() <-chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.stopping {
		return nil
	}
	return l.stopped
}

func (l *labSinks) add(service string, begin time.Duration, open bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, labSinkEvent{service, begin, labNow(), open})
}

// after counts what was done to the phone after t, and before it.
func (l *labSinks) around(t time.Duration) (before, after int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range l.events {
		if e.end > t {
			after++
		} else {
			before++
		}
	}
	return before, after
}

func (l *labSinks) opened(service string) (n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range l.events {
		if e.open && strings.HasPrefix(e.service, service) {
			n++
		}
	}
	return n
}

// labSinkConn is one connection of the Host to the phone. It is logged from
// the moment a service of the Caller was asked for on it; what the Host does
// for itself (starting and cleaning up the screen server) is not.
type labSinkConn struct {
	net.Conn
	log *labSinks

	mu      sync.Mutex
	pend    []byte
	known   bool
	service string // "" for the Host's own

	once   sync.Once
	closed chan struct{}
}

func (c *labSinkConn) Write(p []byte) (int, error) {
	begin, open := labNow(), false
	c.mu.Lock()
	if !c.known {
		c.pend = append(c.pend, p...)
		for len(c.pend) >= 4 {
			n, err := strconv.ParseUint(string(c.pend[:4]), 16, 16)
			if err != nil || len(c.pend) < 4+int(n) {
				break
			}
			req := string(c.pend[4 : 4+n])
			c.pend = c.pend[4+n:]
			if !strings.HasPrefix(req, "host:") && !strings.HasPrefix(req, "host-serial:") {
				c.known = true
				if strings.HasPrefix(req, "shell:lab") || req == "sync:" || strings.HasPrefix(req, "localabstract:scrcpy_") {
					c.service, open = req, true
				}
				break
			}
		}
	}
	service := c.service
	c.mu.Unlock()
	// A fresh keyframe is the Host's own wish.
	if len(p) == 1 && p[0] == screen.ScrcpyTypeResetVideo {
		service = ""
	}
	n, err := 0, error(nil)
	if service != "" && !open && len(p) > 1 && c.log.stop() != nil {
		if n, err = c.Conn.Write(p[:1]); err == nil {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if err == nil {
		var rest int
		rest, err = c.Conn.Write(p[n:])
		n += rest
	}
	if service != "" && n > 0 {
		c.log.add(service, begin, open)
	}
	return n, err
}

func (c *labSinkConn) Read(p []byte) (int, error) {
	begin := labNow()
	n, err := c.Conn.Read(p)
	c.mu.Lock()
	service := c.service
	c.mu.Unlock()
	if service == "" || n == 0 {
		return n, err
	}
	if stopped := c.log.stop(); stopped != nil && service == labLogService {
		select {
		case <-stopped:
		case <-c.closed:
			return 0, net.ErrClosed
		}
	}
	c.log.add(service, begin, false)
	return n, err
}

func (c *labSinkConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func (c *labSinkConn) CloseWrite() error { return c.Conn.(*net.TCPConn).CloseWrite() }
