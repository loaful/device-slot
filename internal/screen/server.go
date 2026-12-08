package screen

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/store"
)

// SocketServerConfig configures one per-lease `screen.sock` AF_UNIX server.
type SocketServerConfig struct {
	Session  *Session
	StateDir string
	LeaseID  string
	// ExplicitSocketPath optionally overrides <stateDir>/leases/<leaseID>/screen.sock
	// (used when the caller already created the 0500 lease dir or in unit tests).
	ExplicitSocketPath string
}

// SocketServer exposes a Session speaking `device-slot-screen/1` over a 0600
// AF_UNIX `screen.sock` inside the 0500 per-lease directory (v0.5.0 spec §3.1, §3.5).
type SocketServer struct {
	session   *Session
	stateDir  string
	leaseID   string
	ownDir    bool
	sockPath  string
	ln        net.Listener
	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
	connsMu   sync.Mutex
	conns     map[net.Conn]struct{}
	wg        sync.WaitGroup
}

// StartSocketServer binds `screen.sock` (0600) inside the per-lease directory
// (locked to 0500 before returning) and serves `device-slot-screen/1` clients.
func StartSocketServer(cfg SocketServerConfig) (*SocketServer, error) {
	if cfg.Session == nil {
		return nil, envelope.New(envelope.CodeInternal, "screen socket server requires a Session")
	}

	var (
		sockPath string
		leaseDir string
		ownDir   bool
	)
	if cfg.ExplicitSocketPath != "" {
		sockPath = cfg.ExplicitSocketPath
	} else {
		if cfg.StateDir == "" || cfg.LeaseID == "" {
			return nil, envelope.New(envelope.CodeInvalidInput, "screen socket server requires StateDir and LeaseID")
		}
		var err error
		leaseDir, err = store.CreateLeaseSocketDir(cfg.StateDir, cfg.LeaseID)
		if err != nil {
			return nil, err
		}
		ownDir = true
		sockPath = filepath.Join(leaseDir, "screen.sock")
	}

	if len(sockPath) > adbproto.MaxUnixSocketPathBytes {
		if ownDir {
			_ = store.RemoveLeaseSocketDir(cfg.StateDir, cfg.LeaseID)
		}
		return nil, envelope.New(
			envelope.CodeInvalidInput,
			"screen unix socket path %q is %d bytes (macOS limit %d); set a shorter DEVICE_SLOT_STATE_DIR",
			sockPath, len(sockPath), adbproto.MaxUnixSocketPathBytes,
		)
	}

	_ = os.Remove(sockPath)
	// Strictly AF_UNIX — never TCP/UDP/HTTP (archtest enforced).
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		if ownDir {
			_ = store.RemoveLeaseSocketDir(cfg.StateDir, cfg.LeaseID)
		}
		return nil, envelope.New(envelope.CodeInternal, "listen screen socket %s: %v", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		if ownDir {
			_ = store.RemoveLeaseSocketDir(cfg.StateDir, cfg.LeaseID)
		}
		return nil, envelope.New(envelope.CodeInternal, "chmod screen socket %s: %v", sockPath, err)
	}
	if ownDir {
		if err := os.Chmod(leaseDir, 0o500); err != nil {
			_ = ln.Close()
			_ = store.RemoveLeaseSocketDir(cfg.StateDir, cfg.LeaseID)
			return nil, envelope.New(envelope.CodeInternal, "chmod lease socket dir %s to 0500: %v", leaseDir, err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	srv := &SocketServer{
		session:  cfg.Session,
		stateDir: cfg.StateDir,
		leaseID:  cfg.LeaseID,
		ownDir:   ownDir,
		sockPath: sockPath,
		ln:       ln,
		ctx:      ctx,
		cancel:   cancel,
		conns:    map[net.Conn]struct{}{},
	}

	srv.wg.Add(2)
	go srv.acceptLoop()
	go srv.watchSessionDone()
	return srv, nil
}

// SocketPath returns the bound AF_UNIX `screen.sock` path.
func (s *SocketServer) SocketPath() string { return s.sockPath }

// WaitDrain closes the listener and waits up to d for active connections to
// finish flushing RecordEnd frames before Close force-closes remaining sockets.
func (s *SocketServer) WaitDrain(d time.Duration) {
	_ = s.ln.Close()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		s.connsMu.Lock()
		rem := len(s.conns)
		s.connsMu.Unlock()
		if rem == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (s *SocketServer) watchSessionDone() {
	defer s.wg.Done()
	select {
	case <-s.session.Done():
		s.WaitDrain(250 * time.Millisecond)
		s.stopListenerAndConns()
	case <-s.ctx.Done():
	}
}

func (s *SocketServer) stopListenerAndConns() {
	_ = s.ln.Close()
	s.connsMu.Lock()
	for c := range s.conns {
		_ = c.SetDeadline(time.Unix(1, 0))
		_ = c.Close()
	}
	s.connsMu.Unlock()
}

// Close stops accepting clients, closes active connections, unlinks
// `screen.sock` (and removes the owned lease socket directory when created by
// StartSocketServer), and joins all handler goroutines.
func (s *SocketServer) Close() error {
	s.closeOnce.Do(func() {
		s.cancel()
		s.stopListenerAndConns()
		s.wg.Wait()
		if s.ownDir {
			_ = store.RemoveLeaseSocketDir(s.stateDir, s.leaseID)
		} else {
			_ = os.Remove(s.sockPath)
		}
	})
	return nil
}

func (s *SocketServer) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.connsMu.Lock()
		if s.ctx.Err() != nil {
			s.connsMu.Unlock()
			_ = conn.Close()
			return
		}
		s.conns[conn] = struct{}{}
		s.connsMu.Unlock()

		s.wg.Add(1)
		go func(nc net.Conn) {
			defer s.wg.Done()
			defer func() {
				s.connsMu.Lock()
				delete(s.conns, nc)
				s.connsMu.Unlock()
				_ = nc.Close()
			}()
			s.handleConn(nc)
		}(conn)
	}
}

func (s *SocketServer) handleConn(conn net.Conn) {
	// Peek optional first client control message (e.g. {"op":"shot"} or
	// {"op":"stream"}) within a short window; if client is input-only or
	// immediately starts reading video, default cleanly.
	var writeMu sync.Mutex
	writeJSON := func(typ RecordType, v any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return WriteJSONRecord(conn, typ, v)
	}
	writeVideo := func(vf VideoFrame) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return WriteVideoRecord(conn, vf)
	}

	// Subscribe lazily on "stream" or "shot" control, OR immediately send Hello
	// so passive stream readers and input clients both work without deadlock!
	// Let's handle: send initial Hello immediately, then handle incoming
	// RecordControl ("stream", "shot", "credit", "echo"), RecordInput, and
	// RecordAck (credit) concurrently while streaming when subscribed!
	hello := s.session.Info()
	if err := writeJSON(RecordHello, hello); err != nil {
		return
	}

	connCtx, connCancel := context.WithCancel(s.ctx)
	defer connCancel()

	var (
		subMu     sync.Mutex
		activeSub *Subscriber
		subDone   chan struct{}
		clientID  uint64
		lastID    uint64
		inputWG   sync.WaitGroup
	)
	stopSub := func() {
		inputWG.Wait()
		subMu.Lock()
		sub := activeSub
		done := subDone
		cid := clientID
		activeSub = nil
		subDone = nil
		subMu.Unlock()
		if sub != nil {
			s.session.Unsubscribe(sub)
			if done != nil {
				<-done
			}
		} else if cid != 0 {
			s.session.ReleaseClientInputs(cid)
		}
	}
	defer stopSub()

	startSub := func(shotOnly, fresh bool) error {
		stopSub()
		sub, err := s.session.Subscribe(shotOnly, fresh)
		if err != nil {
			ae := envelope.As(err)
			_ = writeJSON(RecordEnd, EndMessage{Code: ae.Code, Message: ae.Message})
			return err
		}
		done := make(chan struct{})
		subMu.Lock()
		activeSub = sub
		clientID = sub.id
		subDone = done
		subMu.Unlock()

		go func() {
			defer close(done)
			skipFirstHello := !shotOnly
			for {
				ev, ok := sub.NextEvent(connCtx)
				if !ok {
					return
				}
				switch {
				case ev.hello != nil:
					if skipFirstHello && ev.hello.Epoch == hello.Epoch {
						skipFirstHello = false
						continue
					}
					skipFirstHello = false
					if err := writeJSON(RecordHello, *ev.hello); err != nil {
						connCancel()
						return
					}
				case ev.video != nil:
					if err := writeVideo(*ev.video); err != nil {
						connCancel()
						return
					}
				case ev.end != nil:
					_ = conn.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
					_ = writeJSON(RecordEnd, *ev.end)
					_ = conn.SetWriteDeadline(time.Time{})
					if shotOnly {
						return
					}
					connCancel()
					_ = conn.Close()
					return
				}
			}
		}()
		return nil
	}

	for {
		rec, err := ReadRawRecord(conn)
		if err != nil {
			return
		}
		switch rec.Type {
		case RecordControl:
			var ctrl ControlMessage
			if err := DecodeJSONRecord(rec.Body, &ctrl); err != nil {
				_ = writeJSON(RecordAck, AckMessage{OK: false, Code: envelope.CodeInvalidInput, Message: "malformed control record"})
				continue
			}
			switch ctrl.Op {
			case "stream":
				if err := startSub(false, ctrl.Fresh); err != nil {
					return
				}
			case "shot":
				if err := startSub(true, ctrl.Fresh); err != nil {
					return
				}
			case "credit":
				subMu.Lock()
				sub := activeSub
				subMu.Unlock()
				if sub != nil {
					if ctrl.RTTMs > 0 {
						sub.UpdateRTT(time.Duration(ctrl.RTTMs) * time.Millisecond)
					}
					if ctrl.Seq > 0 {
						sub.OnCredit(ctrl.Seq)
					}
				}
			case "echo":
				if err := writeJSON(RecordAck, AckMessage{OK: true, EchoNonce: ctrl.Nonce}); err != nil {
					return
				}
			default:
				_ = writeJSON(RecordAck, AckMessage{OK: false, Code: envelope.CodeServiceNotAllowed, Message: "unknown control op " + ctrl.Op})
			}

		case RecordAck:
			var ack AckMessage
			if err := DecodeJSONRecord(rec.Body, &ack); err != nil {
				continue
			}
			subMu.Lock()
			sub := activeSub
			subMu.Unlock()
			if sub != nil && ack.Seq > 0 {
				sub.OnCredit(ack.Seq)
			}

		case RecordInput:
			var in InputMessage
			if err := DecodeJSONRecord(rec.Body, &in); err != nil {
				_ = writeJSON(RecordAck, AckMessage{OK: false, Code: envelope.CodeInvalidInput, Message: "malformed input record: " + err.Error()})
				continue
			}
			subMu.Lock()
			cid := clientID
			if cid == 0 {
				// Assign a stable client ID for input-only connections so
				// pressed pointers/keys are still tracked and released on disconnect.
				s.session.mu.Lock()
				s.session.nextSubID++
				cid = s.session.nextSubID
				s.session.mu.Unlock()
				clientID = cid
			}
			subMu.Unlock()

			// Synchronously validate and enqueue in exact arrival order (preserving
			// strict DOWN/MOVE/UP ordering while letting pipelined MOVEs coalesce),
			// then write the RecordAck asynchronously once written to control socket.
			ackCh, nextID := s.session.SubmitInput(cid, lastID, in)
			lastID = nextID
			inputWG.Add(1)
			go func(ch <-chan AckMessage) {
				defer inputWG.Done()
				ack := <-ch
				if err := writeJSON(RecordAck, ack); err != nil {
					_ = conn.Close()
				}
			}(ackCh)

		default:
			_ = writeJSON(RecordAck, AckMessage{OK: false, Code: envelope.CodeServiceNotAllowed, Message: "unsupported record type"})
		}
	}
}
