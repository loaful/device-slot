package screen

import (
	"context"
	"net"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

// LocalLanes serves a HostScreen inside this process: the RemoteScreenSession of
// a screen.sock whose device is on this Mac. A viewer sees what it would see of
// a lease on the local network.
type LocalLanes struct {
	h      *HostScreen
	rights Rights
	link   *pipeLink // of every lane: a viewer takes the picture of the lease from one
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	once   sync.Once
	done   chan struct{}
}

// NewLocalLanes returns the lanes of h, which end with Close or with the screen.
func NewLocalLanes(h *HostScreen, rights Rights) *LocalLanes {
	ctx, cancel := context.WithCancel(context.Background())
	return &LocalLanes{h: h, rights: rights, link: &pipeLink{groups: make(chan tunnel.Group)}, ctx: ctx, cancel: cancel, done: make(chan struct{})}
}

// OpenScreen opens a lane, which h serves from then on.
func (l *LocalLanes) OpenScreen(_ context.Context, asked tunnel.ScreenOpenRequest) (*tunnel.ScreenLane, error) {
	if l.ctx.Err() != nil {
		return nil, envelope.New(envelope.CodePreempted, "screen session closed")
	}
	near, far := net.Pipe()
	host := &tunnel.ScreenLane{Control: pipeStream{near}, Link: l.link, Rights: string(l.rights), Asked: asked}
	l.wg.Go(func() {
		_ = l.h.Serve(l.ctx, host)
		_ = host.Close()
		// The screen of a local lease ends once: no viewer brings it back.
		l.once.Do(func() { close(l.done) })
	})
	return &tunnel.ScreenLane{Control: pipeStream{far}, Link: l.link, Rights: string(l.rights), Asked: asked}, nil
}

// Done is closed when the screen has ended.
func (l *LocalLanes) Done() <-chan struct{} { return l.done }

// Close ends the lanes and returns when nothing serves them any more.
func (l *LocalLanes) Close() {
	l.cancel()
	l.wg.Wait()
	l.once.Do(func() { close(l.done) })
}

type pipeStream struct{ net.Conn }

func (p pipeStream) CloseWrite() error { return p.Close() }

type pipeGroup struct{ net.Conn }

func (g pipeGroup) Finish() error { return g.Close() }
func (g pipeGroup) Cancel()       { _ = g.Close() }

// pipeLink is a link in memory: a group is read as it is written.
type pipeLink struct{ groups chan tunnel.Group }

func (l *pipeLink) OpenGroup(ctx context.Context) (tunnel.Group, error) {
	w, r := net.Pipe()
	select {
	case l.groups <- pipeGroup{r}:
		return pipeGroup{w}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *pipeLink) AcceptGroup(ctx context.Context) (tunnel.Group, error) {
	select {
	case g := <-l.groups:
		return g, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (*pipeLink) Path() tunnel.PathKind { return tunnel.PathDirectLAN }
func (*pipeLink) RTT() time.Duration    { return 0 }
func (*pipeLink) HoldPicture(func())    {}
func (*pipeLink) Busy() func()          { return func() {} }
