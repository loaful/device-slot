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

type unixConnServer struct {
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

func startUnixConnServer(stateDir, leaseID, explicitPath string) (*unixConnServer, error) {
	sockPath, ownDir, ln, err := bindScreenUnixSocket(stateDir, leaseID, explicitPath)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &unixConnServer{
		stateDir: stateDir,
		leaseID:  leaseID,
		ownDir:   ownDir,
		sockPath: sockPath,
		ln:       ln,
		ctx:      ctx,
		cancel:   cancel,
		conns:    map[net.Conn]struct{}{},
	}, nil
}

// SocketPath returns the bound AF_UNIX `screen.sock` path.
func (u *unixConnServer) SocketPath() string { return u.sockPath }

func stopUnixConnServer(u *unixConnServer) {
	_ = u.ln.Close()
	u.connsMu.Lock()
	for c := range u.conns {
		_ = c.SetDeadline(time.Unix(1, 0))
		_ = c.Close()
	}
	u.connsMu.Unlock()
}

func closeUnixConnServer(u *unixConnServer, beforeStop func()) error {
	u.closeOnce.Do(func() {
		u.cancel()
		if beforeStop != nil {
			beforeStop()
		}
		stopUnixConnServer(u)
		u.wg.Wait()
		removeScreenUnixSocket(u.stateDir, u.leaseID, u.sockPath, u.ownDir)
	})
	return nil
}

func runUnixConnAccept(u *unixConnServer, handle func(net.Conn)) {
	defer u.wg.Done()
	for {
		conn, err := u.ln.Accept()
		if err != nil {
			return
		}
		u.connsMu.Lock()
		if u.ctx.Err() != nil {
			u.connsMu.Unlock()
			_ = conn.Close()
			return
		}
		u.conns[conn] = struct{}{}
		u.connsMu.Unlock()

		u.wg.Add(1)
		go func(nc net.Conn) {
			defer u.wg.Done()
			defer func() {
				u.connsMu.Lock()
				delete(u.conns, nc)
				u.connsMu.Unlock()
				_ = nc.Close()
			}()
			handle(nc)
		}(conn)
	}
}

// SocketServer exposes a Session speaking `device-slot-screen/1` over a 0600
// AF_UNIX `screen.sock` inside the 0500 per-lease directory (v0.5.0 spec §3.1, §3.5).
type SocketServer struct {
	*unixConnServer
	session *Session
}

func bindScreenUnixSocket(stateDir, leaseID, explicitPath string) (sockPath string, ownDir bool, ln net.Listener, err error) {
	var leaseDir string
	if explicitPath != "" {
		sockPath = explicitPath
	} else {
		if stateDir == "" || leaseID == "" {
			return "", false, nil, envelope.New(envelope.CodeInvalidInput, "screen socket requires StateDir and LeaseID")
		}
		leaseDir, err = store.CreateLeaseSocketDir(stateDir, leaseID)
		if err != nil {
			return "", false, nil, err
		}
		ownDir = true
		sockPath = filepath.Join(leaseDir, "screen.sock")
	}
	cleanup := func() {
		if ln != nil {
			_ = ln.Close()
		}
		_ = os.Remove(sockPath)
		if ownDir {
			_ = store.RemoveLeaseSocketDir(stateDir, leaseID)
		}
	}
	if len(sockPath) > adbproto.MaxUnixSocketPathBytes {
		cleanup()
		return "", false, nil, envelope.New(
			envelope.CodeInvalidInput,
			"screen unix socket path %q is %d bytes (macOS limit %d); set a shorter DEVICE_SLOT_STATE_DIR",
			sockPath, len(sockPath), adbproto.MaxUnixSocketPathBytes,
		)
	}
	_ = os.Remove(sockPath)
	// Strictly AF_UNIX — never TCP/UDP/HTTP (archtest enforced).
	ln, err = net.Listen("unix", sockPath)
	if err != nil {
		cleanup()
		return "", false, nil, envelope.New(envelope.CodeInternal, "listen screen socket %s: %v", sockPath, err)
	}
	if err = os.Chmod(sockPath, 0o600); err != nil {
		cleanup()
		return "", false, nil, envelope.New(envelope.CodeInternal, "chmod screen socket %s: %v", sockPath, err)
	}
	if ownDir {
		if err = os.Chmod(leaseDir, 0o500); err != nil {
			cleanup()
			return "", false, nil, envelope.New(envelope.CodeInternal, "chmod lease socket dir %s to 0500: %v", leaseDir, err)
		}
	}
	return sockPath, ownDir, ln, nil
}

func removeScreenUnixSocket(stateDir, leaseID, sockPath string, ownDir bool) {
	if ownDir {
		_ = store.RemoveLeaseSocketDir(stateDir, leaseID)
	} else {
		_ = os.Remove(sockPath)
	}
}

// StartSocketServer binds `screen.sock` (0600) inside the per-lease directory
// (locked to 0500 before returning) and serves `device-slot-screen/1` clients.
func StartSocketServer(cfg SocketServerConfig) (*SocketServer, error) {
	if cfg.Session == nil {
		return nil, envelope.New(envelope.CodeInternal, "screen socket server requires a Session")
	}
	u, err := startUnixConnServer(cfg.StateDir, cfg.LeaseID, cfg.ExplicitSocketPath)
	if err != nil {
		return nil, err
	}
	srv := &SocketServer{unixConnServer: u, session: cfg.Session}
	srv.wg.Add(2)
	go runUnixConnAccept(srv.unixConnServer, func(nc net.Conn) { handleSocketConn(srv, nc) })
	go watchSocketSessionDone(srv)
	return srv, nil
}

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

func watchSocketSessionDone(s *SocketServer) {
	defer s.wg.Done()
	select {
	case <-s.session.Done():
		s.WaitDrain(250 * time.Millisecond)
		stopUnixConnServer(s.unixConnServer)
	case <-s.ctx.Done():
	}
}

// Close stops accepting clients, closes active connections, unlinks
// `screen.sock` (and removes the owned lease socket directory when created by
// StartSocketServer), and joins all handler goroutines.
func (s *SocketServer) Close() error {
	return closeUnixConnServer(s.unixConnServer, nil)
}

func handleSocketConn(s *SocketServer, conn net.Conn) {
	// Peek optional first client control message (e.g. {"op":"shot"} or
	// {"op":"stream"}) within a short window; if client is input-only or
	// immediately starts reading video, default cleanly.
	var (
		writeMu sync.Mutex
		told    uint32 // the epoch of the last hello written
	)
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

	// tell writes h unless this connection knows that geometry already.
	tell := func(h HelloMessage) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		if h.Epoch <= told {
			return nil
		}
		told = h.Epoch
		return WriteJSONRecord(conn, RecordHello, h)
	}

	// Subscribe lazily on "stream" or "shot" control, OR immediately send Hello
	// so passive stream readers and input clients both work without deadlock!
	// Let's handle: send initial Hello immediately, then handle incoming
	// RecordControl ("stream", "shot", "credit", "echo"), RecordInput, and
	// RecordAck (credit) concurrently while streaming when subscribed!
	hello := s.session.Info()
	told = hello.Epoch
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
		shooting  bool // from the request for a shot to its end
	)
	// tellIdle tells a connection that does not watch of a new geometry. One
	// that watches hears of it with the picture, and one whose shot is under way
	// after that: the shot may be of the geometry before.
	tellIdle := func() {
		subMu.Lock()
		later := shooting || activeSub != nil && !activeSub.shotOnly
		h := s.session.Info() // a shot that begins after this is of h, or newer
		subMu.Unlock()
		if !later {
			h.InitialCredits = 0
			_ = tell(h)
		}
	}
	setShooting := func(on bool) {
		subMu.Lock()
		shooting = on
		subMu.Unlock()
	}
	go func() {
		t := time.NewTicker(laneTick)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				tellIdle()
			case <-connCtx.Done():
				return
			}
		}
	}()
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
		}
		if cid != 0 && (sub == nil || sub.id != cid) {
			// Inputs are held under the connection's first client id.
			s.session.ReleaseClientInputs(cid)
		}
	}
	defer stopSub()

	startSub := func(shotOnly, fresh bool) error {
		subMu.Lock()
		prev, prevDone := activeSub, subDone
		live := prev != nil && !prev.shotOnly && !shotOnly
		if live {
			activeSub, subDone = nil, nil
		}
		subMu.Unlock()
		if live {
			// A live re-request (a fresh keyframe after a page overflow or a
			// visibility resume) replaces the video subscription only: the
			// connection keeps its client id and every held input.
			s.session.feed.retire(prev)
			if prevDone != nil {
				<-prevDone
			}
		} else {
			stopSub()
		}
		setShooting(shotOnly) // stopSub has ended the shot before
		var sub *Subscriber
		var err error
		if live {
			// The re-request keeps the frames still in flight charged and
			// waits for a fresh IDR (spec §12), like a remote lane's.
			sub, err = s.session.feed.subscribe(false, fresh, prev)
		} else {
			sub, err = s.session.Subscribe(shotOnly, fresh)
		}
		if err != nil {
			ae := envelope.As(err)
			_ = writeJSON(RecordEnd, EndMessage{Code: ae.Code, Message: ae.Message})
			return err
		}
		done := make(chan struct{})
		subMu.Lock()
		activeSub = sub
		if clientID == 0 {
			clientID = sub.id
		}
		subDone = done
		subMu.Unlock()

		go func() {
			defer close(done)
			if shotOnly {
				defer setShooting(false)
			}
			for {
				ev, ok := sub.NextEvent(connCtx)
				if !ok {
					return
				}
				switch {
				case ev.hello != nil:
					if err := tell(*ev.hello); err != nil {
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
			if ctrl.Op != "echo" && StaleStreamGen(ctrl.StreamGen, s.session.StreamGen()) {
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
			if err := DecodeJSONRecord(rec.Body, &ack); err != nil || StaleStreamGen(ack.StreamGen, s.session.StreamGen()) {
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
			if StaleStreamGen(in.StreamGen, s.session.StreamGen()) {
				_ = writeJSON(RecordAck, AckMessage{ID: in.ID, OK: false, Interrupted: true, StreamGen: in.StreamGen})
				continue
			}
			subMu.Lock()
			cid := clientID
			if cid == 0 {
				// Assign a stable client ID for input-only connections so
				// pressed pointers/keys are still tracked and released on disconnect.
				cid = s.session.feed.newID()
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
				if ack.Code == envelope.CodeSuperseded {
					tellIdle() // what the next try needs comes before the refusal
				}
				if err := writeJSON(RecordAck, ack); err != nil {
					_ = conn.Close()
				}
			}(ackCh)

		default:
			_ = writeJSON(RecordAck, AckMessage{OK: false, Code: envelope.CodeServiceNotAllowed, Message: "unsupported record type"})
		}
	}
}
