package adbadapter

import (
	"context"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/envelope"
)

// DevToolsProxy exposes one authorized device WebView or Chrome DevTools
// abstract socket on a caller-side loopback TCP endpoint (spec §5.4).
// No forward is created on the host; every connection opens the plain device
// service over LeaseSession and closes automatically when the lease ends.
type DevToolsProxy struct {
	session adbbridge.LeaseSession
	target  adbbridge.DevToolsTarget
	ln      net.Listener

	ctx       context.Context
	cancel    context.CancelFunc
	mu        sync.Mutex
	closed    bool
	conns     map[net.Conn]struct{}
	closing   chan struct{}
	watchDone chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// StartDevToolsProxy binds 127.0.0.1:<listenPort> (0 for ephemeral) on the
// caller side and proxies each connection to target.Service through session.
func StartDevToolsProxy(session adbbridge.LeaseSession, target adbbridge.DevToolsTarget, listenPort uint16) (*DevToolsProxy, error) {
	if session == nil {
		return nil, envelope.New(envelope.CodeInternal, "devtools proxy requires a LeaseSession")
	}
	if target.Service == "" {
		return nil, envelope.New(envelope.CodeInvalidInput, "devtools proxy requires a target service")
	}
	select {
	case <-session.Done():
		return nil, envelope.New(envelope.CodeLeaseExpired, "lease session is no longer active")
	default:
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", listenPort))
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "listen caller devtools endpoint on 127.0.0.1:%d: %v", listenPort, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &DevToolsProxy{
		session:   session,
		target:    target,
		ln:        ln,
		ctx:       ctx,
		cancel:    cancel,
		conns:     map[net.Conn]struct{}{},
		closing:   make(chan struct{}),
		watchDone: make(chan struct{}),
	}
	go p.watchSession()
	p.wg.Add(1)
	go p.acceptLoop()
	return p, nil
}

// Addr returns the bound caller-side host:port (e.g. "127.0.0.1:54321").
func (p *DevToolsProxy) Addr() string { return p.ln.Addr().String() }

// BaseURL returns "http://<Addr>" suitable for CDP `/json/version` and `/json/list`.
func (p *DevToolsProxy) BaseURL() string { return "http://" + p.ln.Addr().String() }

// Target returns the authorized DevTools target served by this proxy.
func (p *DevToolsProxy) Target() adbbridge.DevToolsTarget { return p.target }

func (p *DevToolsProxy) watchSession() {
	defer close(p.watchDone)
	select {
	case <-p.session.Done():
		p.stopEndpoints()
	case <-p.closing:
	}
}

func (p *DevToolsProxy) stopEndpoints() {
	p.cancel()
	p.mu.Lock()
	p.closed = true
	conns := make([]net.Conn, 0, len(p.conns))
	for c := range p.conns {
		conns = append(conns, c)
	}
	p.conns = map[net.Conn]struct{}{}
	p.mu.Unlock()

	_ = p.ln.Close()
	for _, c := range conns {
		_ = c.SetDeadline(time.Unix(1, 0))
		_ = c.Close()
	}
}

func (p *DevToolsProxy) acceptLoop() {
	defer p.wg.Done()
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			_ = c.Close()
			return
		}
		p.conns[c] = struct{}{}
		p.wg.Add(1)
		p.mu.Unlock()

		go func(clientConn net.Conn) {
			defer func() {
				p.mu.Lock()
				delete(p.conns, clientConn)
				p.mu.Unlock()
				_ = clientConn.Close()
				p.wg.Done()
			}()
			stream, err := p.session.OpenService(p.ctx, p.target.Service)
			if err != nil {
				return
			}
			splice(p.ctx, clientConn, stream)
		}(c)
	}
}

// Close shuts down the caller-side CDP listener and all active CDP connections.
func (p *DevToolsProxy) Close() error {
	p.closeOnce.Do(func() {
		close(p.closing)
		p.stopEndpoints()
		p.wg.Wait()
		<-p.watchDone
	})
	return nil
}
