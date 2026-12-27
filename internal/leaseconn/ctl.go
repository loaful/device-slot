package leaseconn

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"sync"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/route"
	"github.com/loaful/device-slot/internal/tunnel"
)

// The control stream is the first stream the Caller opens on the interactive
// connection. Its first record in each direction commits the lease: Hello and
// HelloAck carry a MAC under a key exported from that connection's TLS
// session, over the ticket and the fence. The picture and the bulk connection
// are made later, when something needs them. In their TLS handshakes each side's
// certificate carries a MAC under another key from the same session (proof). So
// the three belong to one lease and one pair of processes, and none can be
// spliced from another.
const (
	exporterLabel      = "EXPORTER-device-slot-lease"
	exporterLabelLanes = "EXPORTER-device-slot-lease-lanes"
	helloDomain        = "device-slot-lease-hello/2"
	proofDomain        = "device-slot-lease-lane/1"
	helloMax           = 256
	ctlMax             = 16 << 10

	msgAlive          = "alive"
	msgOwnerRevoked   = tunnel.CtlTypeOwnerRevoked
	msgCallerReleased = tunnel.CtlTypeCallerReleased
	msgTerminalAck    = tunnel.CtlTypeTerminalAck
	msgAttribution    = tunnel.CtlTypeAttribution
	msgBootPhase      = tunnel.CtlTypeBootPhase
)

func bindingFailed(what string) error {
	return envelope.New(envelope.CodeApprovalBindingFailed, "lease confirmation rejected: %s", what)
}

// leaseMAC is a MAC over the ticket and the fence, under a key that the
// interactive connection's TLS session exports for label. The caller adds what
// it is for.
func (c *Conn) leaseMAC(label, domain string) (hash.Hash, error) {
	digest := tunnel.TicketDigest(c.cfg.Ticket)
	cs := c.lanes[route.Interactive].conn.Load().ConnectionState().TLS
	if cs.DidResume {
		return nil, bindingFailed("resumed session")
	}
	key, err := cs.ExportKeyingMaterial(label, digest[:], 32)
	if err != nil {
		return nil, bindingFailed("no exporter")
	}
	m := hmac.New(sha256.New, key)
	m.Write([]byte(domain))
	m.Write(digest[:])
	m.Write(binary.BigEndian.AppendUint64(nil, c.cfg.Ticket.Fence))
	return m, nil
}

// helloMAC is the confirmation of role for path.
func (c *Conn) helloMAC(role byte, path tunnel.PathKind) ([]byte, error) {
	m, err := c.leaseMAC(exporterLabel, helloDomain)
	if err != nil {
		return nil, err
	}
	m.Write([]byte{role, byte(len(path))})
	m.Write([]byte(path))
	return m.Sum(nil), nil
}

// proof is what the certificates of the connection of k carry.
func (c *Conn) proof(k route.Class) (lend.ConnProof, error) {
	of := func(role byte) ([]byte, error) {
		m, err := c.leaseMAC(exporterLabelLanes, proofDomain)
		if err != nil {
			return nil, err
		}
		m.Write([]byte{role, byte(k)})
		return m.Sum(nil), nil
	}
	caller, err := of(helloCaller)
	if err != nil {
		return lend.ConnProof{}, err
	}
	host, err := of(helloHost)
	if err != nil {
		return lend.ConnProof{}, err
	}
	if c.cfg.Caller {
		return lend.ConnProof{Own: caller, Peer: host}, nil
	}
	return lend.ConnProof{Own: host, Peer: caller}, nil
}

// hello is [role][path length][path][MAC].
func (c *Conn) hello(role byte, path tunnel.PathKind) ([]byte, error) {
	mac, err := c.helloMAC(role, path)
	if err != nil {
		return nil, err
	}
	b := append([]byte{role, byte(len(path))}, path...)
	return append(b, mac...), nil
}

func (c *Conn) checkHello(raw []byte, role byte) (tunnel.PathKind, error) {
	if len(raw) < 2 || raw[0] != role || len(raw) != 2+int(raw[1])+sha256.Size {
		return "", bindingFailed("malformed")
	}
	path := tunnel.PathKind(raw[2 : 2+int(raw[1])])
	if !path.Valid() || !c.allowed(path) {
		return "", bindingFailed("path")
	}
	mac, err := c.helloMAC(role, path)
	if err != nil {
		return "", err
	}
	if !hmac.Equal(mac, raw[2+len(path):]) {
		return "", bindingFailed("MAC")
	}
	return path, nil
}

// allowed reports whether the lease may be carried by path at all.
func (c *Conn) allowed(path tunnel.PathKind) bool {
	switch c.cfg.Transport {
	case lend.TransportRelay:
		return path == tunnel.PathRelay
	case lend.TransportDirect:
		return path == tunnel.PathDirectLAN || path == tunnel.PathDirectP2P
	}
	return true
}

// The roles of a confirmation.
const (
	helloCaller byte = 'c'
	helloHost   byte = 'h'
	helloDone   byte = 'd' // the Caller took the Host's
)

// commit runs the exchange that makes the connection a lease: the
// Caller's Hello, the Host's HelloAck, and the Caller's word that it took it.
// The last is what the Host waits for, so it has no lease that the Caller
// refused; the Caller waits for nothing more.
func (c *Conn) commit(ctx context.Context) error {
	q := c.lanes[route.Interactive].conn.Load()
	var (
		st  *quic.Stream
		err error
	)
	if c.cfg.Caller {
		st, err = q.OpenStreamSync(ctx)
	} else {
		st, err = q.AcceptStream(ctx)
	}
	if err != nil {
		return publicError(err)
	}
	cut := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(cut)
		_ = st.SetDeadline(time.Unix(1, 0))
	})
	// A cancel that comes with the last word leaves a lease whose control stream
	// still has to say why it ends.
	settle := sync.OnceFunc(func() {
		if !stop() {
			<-cut
			_ = st.SetDeadline(time.Time{})
		}
	})
	defer settle()
	cfg := c.guardConfig()
	cfg.HostPayload = false
	cfg.CheckFence, cfg.CheckDeadline = c.cfg.CheckCtlFence, c.cfg.CheckCtlDeadline
	c.ctl = tunnel.NewFramedLane(tunnel.NewFenceGuard(&stream{Stream: st, n: &c.bytes}, cfg))
	send := func(role byte, path tunnel.PathKind) error {
		b, err := c.hello(role, path)
		if err != nil {
			return err
		}
		return c.ctl.WriteRecord(b)
	}
	receive := func(role byte) (tunnel.PathKind, error) {
		b, err := c.ctl.ReadRecord(helloMax)
		if err != nil {
			return "", err
		}
		return c.checkHello(b, role)
	}
	if c.cfg.Caller {
		// Beside a Grant the connection may be made before there is a route.
		if _, err := c.await(ctx, onRoute); err != nil {
			return publicError(err)
		}
		path := c.Path()
		if err := send(helloCaller, path); err != nil {
			return err
		}
		confirmed, err := receive(helloHost)
		if err != nil {
			return err
		}
		if confirmed != path {
			return bindingFailed("path")
		}
		if err := c.permitted(); err != nil {
			return err
		}
		return send(helloDone, path)
	}
	path, err := receive(helloCaller)
	if err != nil {
		return err
	}
	if err := c.permitted(); err != nil {
		return err
	}
	// The Host has its own name for the route that serves: Path.
	if _, err := c.await(ctx, func(st status) bool { return st.Met }); err != nil {
		return err
	}
	c.mu.Lock()
	c.timing.Answered = true // before the Caller can know
	c.mu.Unlock()
	c.want(route.Picture) // the Caller may come with them right behind its last word
	c.want(route.Bulk)
	if err := send(helloHost, path); err != nil {
		return err
	}
	if _, err = receive(helloDone); err == nil {
		err = c.permitted() // the wait may have been long
	}
	if err != nil {
		settle()
		why := err
		if ctx.Err() != nil {
			why = context.Cause(ctx)
		}
		c.takeBack(st, why)
	}
	return err
}

// takeBack tells the Caller why the Host makes no lease after it has answered:
// the Caller may hold the lease from the answer on. Only a stop and the lease's
// own end have a reason to tell; after anything else the transport has failed.
func (c *Conn) takeBack(st *quic.Stream, why error) {
	var cause tunnel.CloseCause
	switch envelope.As(why).Code {
	case envelope.CodePreempted:
		cause = tunnel.CauseOwnerRevoked
	case envelope.CodeLeaseExpired:
		cause = tunnel.CauseExpired
	default:
		return
	}
	_ = st.SetDeadline(time.Now().Add(takeBackWait))
	if c.sendCtl(message{Type: msgOwnerRevoked, LeaseID: c.cfg.Ticket.LeaseID, Fence: c.cfg.Ticket.Fence, Cause: cause}) != nil {
		return
	}
	for { // its last word of the commit may come first
		raw, err := c.ctl.ReadRecord(ctlMax)
		if err != nil {
			return
		}
		if m, err := decodeCtl(raw); err == nil && m.Type == msgTerminalAck && c.names(m) {
			return
		}
	}
}

// message is one record of the control stream after the commit. The peer is
// authenticated; the checks keep its mistakes out of events and history.
type message struct {
	Type        string                  `json:"type"`
	LeaseID     string                  `json:"lease_id,omitempty"`
	Fence       uint64                  `json:"fence,omitempty"`
	Cause       tunnel.CloseCause       `json:"cause,omitempty"`
	Attribution *tunnel.PathAttribution `json:"attribution,omitempty"`
	BootPhase   string                  `json:"boot_phase,omitempty"`
}

func (c *Conn) sendCtl(m message) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return c.ctl.WriteRecord(b)
}

func decodeCtl(raw []byte) (m message, err error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil || dec.More() {
		return m, envelope.New(envelope.CodeTicketInvalid, "malformed control message")
	}
	ok := true
	switch m.Type {
	case msgAlive:
	case msgOwnerRevoked, msgCallerReleased, msgTerminalAck:
		ok = m.LeaseID != "" && m.Fence != 0 && (m.Cause == "" || m.Cause.Valid())
	case msgAttribution:
		ok = m.Attribution != nil && m.Attribution.Validate() == nil
	case msgBootPhase:
		ok = tunnel.ValidBootPhase(m.BootPhase)
	default:
		ok = false
	}
	if !ok {
		return m, envelope.New(envelope.CodeTicketInvalid, "malformed control message")
	}
	return m, nil
}

func (c *Conn) ctlLoop() {
	for {
		raw, err := c.ctl.ReadRecord(ctlMax)
		if err != nil {
			c.connEnded(err)
			return
		}
		m, err := decodeCtl(raw)
		if err != nil {
			c.end(tunnel.CauseTransportError)
			return
		}
		switch m.Type {
		case msgOwnerRevoked, msgCallerReleased:
			// Each side ends the lease only in its own way.
			if (m.Type == msgOwnerRevoked) == c.cfg.Caller {
				c.terminal(m)
			}
		case msgTerminalAck:
			if c.names(m) {
				select {
				case c.termAck <- m.Cause:
				default:
				}
			}
		case msgAttribution:
			a := m.Attribution.Sanitized()
			c.reportMu.Lock()
			c.peerAttribution = &a
			fn := c.onPeerAttribution
			c.reportMu.Unlock()
			if fn != nil {
				fn(a)
			}
		case msgBootPhase:
			if c.cfg.OnBootPhase != nil {
				c.cfg.OnBootPhase(m.BootPhase)
			}
		}
	}
}

func (c *Conn) names(m message) bool {
	return m.LeaseID == c.cfg.Ticket.LeaseID && m.Fence == c.cfg.Ticket.Fence
}

// terminal takes the peer's word that the lease is over, once.
func (c *Conn) terminal(m message) {
	if !c.names(m) {
		return
	}
	cause := m.Cause
	if cause == "" {
		cause = tunnel.CloseCause(m.Type)
	}
	n := tunnel.TerminalNotice{Op: m.Type, LeaseID: m.LeaseID, Fence: m.Fence, Cause: cause}
	c.handlerMu.Lock()
	first := c.notice == nil
	if first {
		c.notice = &n
	}
	hook, handler := c.terminalSync, c.onTerminal
	c.handlerMu.Unlock()
	c.RecordCause(cause, tunnel.PhaseActive)
	// Admission closes before the peer learns that its word arrived.
	if hook != nil {
		hook(n)
	}
	_ = c.sendCtl(message{Type: msgTerminalAck, LeaseID: m.LeaseID, Fence: m.Fence, Cause: cause})
	if first && handler != nil {
		go handler(n)
	}
	if m.Type == msgOwnerRevoked {
		_ = c.CloseDataLane()
		c.finish()
	}
}

// SendTerminal tells the peer that this side ends the lease, and waits for
// its confirmation until ctx ends.
func (c *Conn) SendTerminal(ctx context.Context, op string, cause tunnel.CloseCause) error {
	if op != msgOwnerRevoked && op != msgCallerReleased {
		return envelope.New(envelope.CodeInvalidInput, "invalid terminal op %q", op)
	}
	if !cause.Valid() {
		cause = tunnel.CloseCause(op)
	}
	c.RecordCause(cause, tunnel.PhaseTeardown)
	if err := c.say(ctx, message{Type: op, LeaseID: c.cfg.Ticket.LeaseID, Fence: c.cfg.Ticket.Fence, Cause: cause}); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	for {
		select {
		case ack := <-c.termAck:
			if ack == "" || ack == cause {
				return nil
			}
		case <-ctx.Done():
			return ctx.Err()
		case <-c.done:
			select {
			case <-c.termAck:
				return nil
			default:
				return io.EOF
			}
		}
	}
}
