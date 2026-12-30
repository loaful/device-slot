package adbadapter

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/store"
)

// h5WebViewAuthTimeout bounds H5 WebView PID authorization queries so even an
// unresponsive upstream device fails closed with exact service_not_allowed well
// inside spec §5.1's 1-second refusal budget.
const h5WebViewAuthTimeout = 500 * time.Millisecond

// Config configures one caller-side scoped ADB adapter.
type Config struct {
	Session  adbbridge.LeaseSession
	Policy   adbproto.Policy
	StateDir string
	// BeforeLockDir optionally runs after adb.sock is bound (0600) and strictly
	// before leaseDir is locked to 0500, allowing sibling per-lease sockets such
	// as screen.sock to share the same 0500 directory (v0.5.0 spec §3.1).
	BeforeLockDir func(leaseDir string) error
	// OnInstallUserRestricted optionally runs when a package-install stream
	// emits INSTALL_FAILED_USER_RESTRICTED, letting the CLI emit a structured
	// non-retryable device_prompt_required diagnostic event.
	OnInstallUserRestricted func(service string)
}

// Server serves the ADB smart-socket protocol over a private per-lease AF_UNIX
// socket inside a 0500 tool-owned lease directory (spec §5, §5.1–§5.4, §8.2).
type Server struct {
	session                 adbbridge.LeaseSession
	policy                  adbproto.Policy
	stateDir                string
	leaseID                 string
	leaseDir                string
	sockPath                string
	ln                      net.Listener
	srvCtx                  context.Context
	srvCancel               context.CancelFunc
	revoked                 atomic.Bool
	closing                 chan struct{}
	watchDone               chan struct{}
	closeOnce               sync.Once
	onInstallUserRestricted func(service string)

	connMu sync.Mutex
	closed bool
	conns  map[net.Conn]struct{}

	fwdMu    sync.Mutex
	forwards map[uint16]*forwardEntry

	revMu      sync.Mutex
	reverses   map[uint16]*reverseClientEntry
	cleanupErr error

	wg sync.WaitGroup
}

type reverseClientState int

const (
	revClientOpening reverseClientState = iota
	revClientActive
	revClientClosing
)

type forwardEntry struct {
	localPort uint16
	remote    string
	ln        net.Listener
	ctx       context.Context
	cancel    context.CancelFunc

	mu     sync.Mutex
	closed bool
	conns  map[net.Conn]struct{}
}

type reverseClientEntry struct {
	devicePort    uint16
	workspacePort uint16

	// Protected by Server.revMu:
	state     reverseClientState
	openDone  chan struct{}
	openErr   error
	closeDone chan struct{}
	closeErr  error

	ctx        context.Context
	cancel     context.CancelFunc
	openCancel context.CancelFunc

	mu     sync.Mutex
	closed bool
	conns  map[net.Conn]struct{}
}

// Start binds the per-lease AF_UNIX smart socket inside a 0700 tool-owned
// lease directory, sets the socket to 0600, locks the lease directory to 0500
// BEFORE returning, and begins serving stock adb clients (spec §5, H3, E3e).
func Start(cfg Config) (*Server, error) {
	if cfg.Session == nil {
		return nil, envelope.New(envelope.CodeInternal, "adb adapter requires a LeaseSession")
	}
	if cfg.StateDir == "" {
		return nil, envelope.New(envelope.CodeInvalidInput, "adb adapter requires a StateDir")
	}
	meta := cfg.Session.LeaseInfo()
	if meta.Serial == "" || meta.LeaseID == "" {
		return nil, envelope.New(envelope.CodeInvalidInput, "adb adapter requires non-empty lease id and serial")
	}
	if !adbproto.ValidProfile(cfg.Policy.Profile) {
		return nil, envelope.New(envelope.CodeInvalidInput, "adb adapter requires a valid explicit policy profile, got %q", cfg.Policy.Profile)
	}
	if !adbproto.ValidProfile(meta.Profile) {
		return nil, envelope.New(envelope.CodeInvalidInput, "adb adapter requires a valid explicit lease profile, got %q", meta.Profile)
	}
	if meta.Profile != cfg.Policy.Profile {
		return nil, envelope.New(envelope.CodeInvalidInput, "adb adapter policy profile %q does not match lease profile %q", cfg.Policy.Profile, meta.Profile)
	}

	leaseDir := store.LeaseSocketDir(cfg.StateDir, meta.LeaseID)
	sockPath := filepath.Join(leaseDir, "adb.sock")
	if len(sockPath) > adbproto.MaxUnixSocketPathBytes {
		return nil, envelope.New(
			envelope.CodeInvalidInput,
			"adapter unix socket path %q is %d bytes (macOS limit %d); set a shorter DEVICE_SLOT_STATE_DIR",
			sockPath, len(sockPath), adbproto.MaxUnixSocketPathBytes,
		)
	}

	if _, err := store.CreateLeaseSocketDir(cfg.StateDir, meta.LeaseID); err != nil {
		return nil, err
	}
	_ = os.Remove(sockPath)

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		_ = store.RemoveLeaseSocketDir(cfg.StateDir, meta.LeaseID)
		return nil, envelope.New(envelope.CodeInternal, "listen adapter socket %s: %v", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = store.RemoveLeaseSocketDir(cfg.StateDir, meta.LeaseID)
		return nil, envelope.New(envelope.CodeInternal, "chmod adapter socket %s: %v", sockPath, err)
	}
	if cfg.BeforeLockDir != nil {
		if err := cfg.BeforeLockDir(leaseDir); err != nil {
			_ = ln.Close()
			_ = store.RemoveLeaseSocketDir(cfg.StateDir, meta.LeaseID)
			return nil, err
		}
	}
	// Lock the per-lease directory to 0500 BEFORE publishing SocketPath so a
	// hard kill (SIGKILL) turns subsequent adb calls into a fail-closed error
	// rather than autostarting an unscoped adb server (spec §5, H3, E3e).
	if err := os.Chmod(leaseDir, 0o500); err != nil {
		_ = ln.Close()
		_ = store.RemoveLeaseSocketDir(cfg.StateDir, meta.LeaseID)
		return nil, envelope.New(envelope.CodeInternal, "chmod lease socket dir %s to 0500: %v", leaseDir, err)
	}

	srvCtx, srvCancel := context.WithCancel(context.Background())
	s := &Server{
		session:                 cfg.Session,
		policy:                  cfg.Policy,
		stateDir:                cfg.StateDir,
		leaseID:                 meta.LeaseID,
		leaseDir:                leaseDir,
		sockPath:                sockPath,
		ln:                      ln,
		srvCtx:                  srvCtx,
		srvCancel:               srvCancel,
		closing:                 make(chan struct{}),
		watchDone:               make(chan struct{}),
		onInstallUserRestricted: cfg.OnInstallUserRestricted,
		conns:                   map[net.Conn]struct{}{},
		forwards:                map[uint16]*forwardEntry{},
		reverses:                map[uint16]*reverseClientEntry{},
	}
	// On h5 leases without a custom PID authorizer, delegate single-PID
	// authorization directly to LeaseSession.AuthorizeWebViewPID with a strict
	// timeout so refusals stay well inside spec §5.1's 1-second budget (S4).
	if s.policy.Profile == adbproto.ProfileH5 && s.policy.AuthorizeWebViewPID == nil {
		s.policy.AuthorizeWebViewPID = func(ctx context.Context, pid int) (bool, error) {
			authCtx, cancel := context.WithTimeout(ctx, h5WebViewAuthTimeout)
			defer cancel()
			return s.session.AuthorizeWebViewPID(authCtx, pid)
		}
	}

	// Check if session is already revoked at startup.
	select {
	case <-cfg.Session.Done():
		s.revoked.Store(true)
		srvCancel()
	default:
	}

	go s.watchSessionDone()
	s.wg.Add(1)
	go s.acceptLoop()
	return s, nil
}

// SocketPath returns the filesystem path of the bound AF_UNIX smart socket.
func (s *Server) SocketPath() string { return s.sockPath }

// LeaseDir returns the 0500 per-lease directory containing adb.sock.
func (s *Server) LeaseDir() string { return s.leaseDir }

// ADBServerSocketEnv returns the exact ADB_SERVER_SOCKET value for stock adb.
func (s *Server) ADBServerSocketEnv() string { return "localfilesystem:" + s.sockPath }

func (s *Server) watchSessionDone() {
	defer close(s.watchDone)
	select {
	case <-s.session.Done():
		s.revoked.Store(true)
		s.srvCancel()
		s.closeActiveDataPaths()
	case <-s.closing:
	}
}

func (s *Server) isRevoked() bool {
	if s.revoked.Load() {
		return true
	}
	select {
	case <-s.session.Done():
		s.revoked.Store(true)
		return true
	default:
		return false
	}
}

// Close shuts down the adapter listener, cancels all active splices (closing
// both caller and device endpoints promptly), closes forward listeners and
// reverse workspace relays, waits for all handlers to exit, and removes the
// 0500 per-lease directory (spec §8.2).
func (s *Server) Close() error {
	var removeErr error
	s.closeOnce.Do(func() {
		s.connMu.Lock()
		s.closed = true
		s.connMu.Unlock()

		s.srvCancel()
		close(s.closing)
		_ = s.ln.Close()
		s.closeActiveDataPaths()
		s.wg.Wait()
		<-s.watchDone
		removeErr = store.RemoveLeaseSocketDir(s.stateDir, s.leaseID)
	})
	return removeErr
}

func (s *Server) closeActiveDataPaths() {
	s.connMu.Lock()
	conns := make([]net.Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.connMu.Unlock()
	for _, c := range conns {
		forceCloseCloser(c)
	}

	s.fwdMu.Lock()
	fwds := make([]*forwardEntry, 0, len(s.forwards))
	for _, f := range s.forwards {
		fwds = append(fwds, f)
	}
	s.forwards = map[uint16]*forwardEntry{}
	s.fwdMu.Unlock()
	for _, f := range fwds {
		closeForwardEntry(f)
	}

	s.revMu.Lock()
	revs := make([]*reverseClientEntry, 0, len(s.reverses))
	for p, r := range s.reverses {
		revs = append(revs, r)
		if r.state == revClientActive {
			delete(s.reverses, p)
		}
	}
	s.revMu.Unlock()
	for _, r := range revs {
		closeReverseClientEntry(r)
	}
}

func (s *Server) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.connMu.Lock()
		if s.closed {
			s.connMu.Unlock()
			_ = conn.Close()
			return
		}
		s.conns[conn] = struct{}{}
		s.wg.Add(1)
		s.connMu.Unlock()

		go s.handleConn(conn)
	}
}

func (s *Server) connContext() (context.Context, context.CancelFunc) {
	return context.WithCancel(s.srvCtx)
}

func (s *Server) authorizeDeviceService(ctx context.Context, svc string) error {
	authCtx := ctx
	var cancel context.CancelFunc
	if s.policy.Profile == adbproto.ProfileH5 {
		authCtx, cancel = context.WithTimeout(ctx, h5WebViewAuthTimeout)
		defer cancel()
	}
	return s.policy.AuthorizeDeviceService(authCtx, svc)
}

func (s *Server) handleConn(conn net.Conn) {
	defer func() {
		s.connMu.Lock()
		delete(s.conns, conn)
		s.connMu.Unlock()
		_ = conn.Close()
		s.wg.Done()
	}()

	meta := s.session.LeaseInfo()
	tid := meta.TransportID
	if tid == 0 {
		tid = 1
	}
	ctx, cancel := s.connContext()
	defer cancel()

	selected := false
	for {
		req, err := adbproto.ReadMessage(conn)
		if err != nil {
			return
		}

		if !selected {
			// Always answer host:version with 0029 so stock adb does not attempt
			// to kill/autostart a mismatched server (spec §5, H3, E3).
			if req == "host:version" {
				_ = adbproto.WriteOKAYData(conn, adbproto.ProtocolVersion)
				return
			}
			if s.isRevoked() {
				_ = adbproto.WriteFAIL(conn, string(envelope.CodeLeaseExpired)+": lease is no longer active")
				return
			}
			parsed, err := s.policy.ClassifyHostServiceForLease(req, meta.Serial, tid)
			if err != nil {
				if sna, ok := adbproto.IsServiceNotAllowed(err); ok {
					_ = adbproto.WriteServiceNotAllowed(conn, sna)
				} else {
					_ = adbproto.WriteFAIL(conn, err.Error())
				}
				return
			}

			switch parsed.Kind {
			case adbproto.HostDevices:
				_ = adbproto.WriteOKAYData(conn, meta.Serial+"\tdevice\n")
				return
			case adbproto.HostDevicesLong:
				_ = adbproto.WriteOKAYData(conn, formatDeviceLongLine(meta))
				return
			case adbproto.HostTrackDevices:
				s.handleTrackDevices(conn, meta.Serial)
				return
			case adbproto.HostFeatures:
				feats, ferr := s.session.DeviceFeatures(ctx)
				if ferr != nil {
					_ = adbproto.WriteFAIL(conn, ferr.Error())
					return
				}
				_ = adbproto.WriteOKAYData(conn, strings.Join(feats, ","))
				return
			case adbproto.HostGetState:
				if s.policy.Profile == adbproto.ProfileInfo {
					info, ierr := s.session.DeviceInfo(ctx)
					if ierr != nil {
						_ = adbproto.WriteFAIL(conn, ierr.Error())
						return
					}
					state := info.State
					if state == "" {
						state = "unknown"
					}
					_ = adbproto.WriteOKAYData(conn, state)
					return
				}
				_ = adbproto.WriteOKAYData(conn, "device")
				return
			case adbproto.HostGetSerialNo:
				_ = adbproto.WriteOKAYData(conn, meta.Serial)
				return
			case adbproto.HostWaitForAnyDevice:
				_ = adbproto.WriteOKAY(conn)
				_ = adbproto.WriteOKAY(conn)
				return
			case adbproto.HostListForward:
				_ = adbproto.WriteOKAYData(conn, s.formatForwardList(meta.Serial))
				return
			case adbproto.HostForward, adbproto.HostKillForward, adbproto.HostKillForwardAll:
				s.handleForwardCmd(ctx, conn, *parsed.Forward)
				return
			case adbproto.HostTransportSerial:
				if err := adbproto.WriteOKAYTransport(conn, tid); err != nil {
					return
				}
				selected = true
				continue
			case adbproto.HostTransportLegacy:
				if err := adbproto.WriteOKAY(conn); err != nil {
					return
				}
				selected = true
				continue
			default:
				_ = adbproto.WriteServiceNotAllowed(conn, &adbproto.ServiceNotAllowedError{Service: req})
				return
			}
		}

		// Stage 2: device service after transport selection (spec §5.1, H2, X4, A2).
		if s.isRevoked() {
			_ = adbproto.WriteFAIL(conn, string(envelope.CodeLeaseExpired)+": lease is no longer active")
			return
		}

		// Caller-local forward handling (spec §5.2): NEVER sent to HostBridge.
		if strings.HasPrefix(req, "host:forward:") || strings.HasPrefix(req, "host:killforward:") || req == "host:killforward-all" {
			if !s.policy.AllowForward {
				_ = adbproto.WriteServiceNotAllowed(conn, &adbproto.ServiceNotAllowedError{Service: req, Reason: "forward disabled"})
				return
			}
			cmd, err := adbproto.ParseForwardCommand(req)
			if err != nil {
				if sna, ok := adbproto.IsServiceNotAllowed(err); ok {
					_ = adbproto.WriteServiceNotAllowed(conn, sna)
				} else {
					_ = adbproto.WriteFAIL(conn, err.Error())
				}
				return
			}
			s.handleForwardCmd(ctx, conn, cmd)
			return
		}

		// Typed reverse handling (spec §5.3): translated into OpenReverse/CloseReverse RPCs.
		if strings.HasPrefix(req, "reverse:") {
			if !s.policy.AllowReverse {
				_ = adbproto.WriteServiceNotAllowed(conn, &adbproto.ServiceNotAllowedError{Service: req, Reason: "reverse disabled"})
				return
			}
			cmd, err := adbproto.ParseReverseCommand(req)
			if err != nil {
				if sna, ok := adbproto.IsServiceNotAllowed(err); ok {
					_ = adbproto.WriteServiceNotAllowed(conn, sna)
				} else {
					_ = adbproto.WriteFAIL(conn, err.Error())
				}
				return
			}
			s.handleReverseCmd(ctx, conn, cmd, meta.Serial)
			return
		}

		// All remaining Stage 2 services go through the strict allowlist and HostBridge.
		if err := s.authorizeDeviceService(ctx, req); err != nil {
			if sna, ok := adbproto.IsServiceNotAllowed(err); ok {
				_ = adbproto.WriteServiceNotAllowed(conn, sna)
			} else {
				_ = adbproto.WriteFAIL(conn, err.Error())
			}
			return
		}

		// Watch the requester while the open is in flight: if it goes away
		// before OKAY, cancel the open so the service never reaches the
		// device (v0.9.0 spec §11).
		pf := adbproto.StartPrefetch(conn)
		defer pf.Stop()
		openCtx, cancelOpen := context.WithCancel(ctx)
		defer cancelOpen()
		stopWatch := make(chan struct{})
		go func() {
			select {
			case <-pf.Gone():
				cancelOpen()
			case <-stopWatch:
			}
		}()
		stream, err := s.session.OpenService(openCtx, req)
		close(stopWatch)
		if err != nil {
			if sna, ok := adbproto.IsServiceNotAllowed(err); ok {
				_ = adbproto.WriteServiceNotAllowed(conn, sna)
			} else {
				_ = adbproto.WriteFAIL(conn, err.Error())
			}
			return
		}
		select {
		case <-pf.Gone():
			_ = stream.Close()
			return
		default:
		}
		if err := adbproto.WriteOKAY(conn); err != nil {
			_ = stream.Close()
			return
		}
		pf.Detach()
		if s.onInstallUserRestricted != nil && adbproto.IsPackageInstallService(req) {
			stream = newInstallRestrictedObserver(stream, adbproto.IsShellV2FramedService(req), func() {
				s.onInstallUserRestricted(req)
			})
		}
		spliceADBService(ctx, prefetchedConn{Conn: conn, pf: pf}, stream)
		return
	}
}

func (s *Server) handleTrackDevices(conn net.Conn, serial string) {
	if err := adbproto.WriteOKAY(conn); err != nil {
		return
	}
	if err := adbproto.WriteMessage(conn, serial+"\tdevice\n"); err != nil {
		return
	}
	clientClosed := make(chan struct{})
	go func() {
		defer close(clientClosed)
		var b [1]byte
		for {
			if _, err := conn.Read(b[:]); err != nil {
				return
			}
		}
	}()
	select {
	case <-clientClosed:
	case <-s.session.Done():
		_ = adbproto.WriteMessage(conn, "")
		forceCloseCloser(conn)
		<-clientClosed
	case <-s.closing:
		forceCloseCloser(conn)
		<-clientClosed
	}
}

func formatDeviceLongLine(meta adbbridge.LeaseMeta) string {
	var b strings.Builder
	b.WriteString(meta.Serial)
	b.WriteString(" device")
	if len(meta.DeviceProps) > 0 {
		keys := make([]string, 0, len(meta.DeviceProps))
		for k := range meta.DeviceProps {
			if k != "" && k != "transport_id" {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := meta.DeviceProps[k]
			if v != "" {
				fmt.Fprintf(&b, " %s:%s", k, v)
			}
		}
	}
	tid := meta.TransportID
	if tid == 0 {
		tid = 1
	}
	fmt.Fprintf(&b, " transport_id:%d\n", tid)
	return b.String()
}

func (s *Server) formatForwardList(serial string) string {
	s.fwdMu.Lock()
	ports := make([]uint16, 0, len(s.forwards))
	for p := range s.forwards {
		ports = append(ports, p)
	}
	sort.Slice(ports, func(i, j int) bool { return ports[i] < ports[j] })
	var b strings.Builder
	for _, p := range ports {
		f := s.forwards[p]
		fmt.Fprintf(&b, "%s tcp:%d %s\n", serial, f.localPort, f.remote)
	}
	s.fwdMu.Unlock()
	return b.String()
}

func (s *Server) handleForwardCmd(ctx context.Context, conn net.Conn, cmd adbproto.ForwardCommand) {
	switch cmd.Kind {
	case adbproto.ForwardRemoveAll:
		s.fwdMu.Lock()
		all := make([]*forwardEntry, 0, len(s.forwards))
		for _, f := range s.forwards {
			all = append(all, f)
		}
		s.forwards = map[uint16]*forwardEntry{}
		s.fwdMu.Unlock()
		for _, f := range all {
			closeForwardEntry(f)
		}
		_ = adbproto.WriteOKAY(conn)
		_ = adbproto.WriteOKAY(conn)
		return

	case adbproto.ForwardRemove:
		s.fwdMu.Lock()
		f, ok := s.forwards[cmd.LocalPort]
		if ok {
			delete(s.forwards, cmd.LocalPort)
		}
		s.fwdMu.Unlock()
		if !ok {
			_ = adbproto.WriteFAIL(conn, fmt.Sprintf("listener 'tcp:%d' not found", cmd.LocalPort))
			return
		}
		closeForwardEntry(f)
		_ = adbproto.WriteOKAY(conn)
		_ = adbproto.WriteOKAY(conn)
		return

	case adbproto.ForwardAdd:
		// Validate the remote device service BEFORE binding any caller loopback port,
		// using the same bounded H5 authorization timeout (S4).
		if err := s.authorizeDeviceService(ctx, cmd.Remote); err != nil {
			if sna, ok := adbproto.IsServiceNotAllowed(err); ok {
				_ = adbproto.WriteServiceNotAllowed(conn, sna)
			} else {
				_ = adbproto.WriteFAIL(conn, err.Error())
			}
			return
		}

		// Handle rebind/norebind on explicit local port before binding.
		var replaced *forwardEntry
		if cmd.LocalPort != 0 {
			s.fwdMu.Lock()
			if existing, exists := s.forwards[cmd.LocalPort]; exists {
				if cmd.NoRebind {
					s.fwdMu.Unlock()
					_ = adbproto.WriteFAIL(conn, fmt.Sprintf("cannot rebind existing socket tcp:%d", cmd.LocalPort))
					return
				}
				replaced = existing
				delete(s.forwards, cmd.LocalPort)
			}
			s.fwdMu.Unlock()
			if replaced != nil {
				closeForwardEntry(replaced)
			}
		}

		// Bind strictly on caller loopback 127.0.0.1 (never on host, spec §5.2).
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", cmd.LocalPort))
		if err != nil {
			_ = adbproto.WriteFAIL(conn, fmt.Sprintf("bind caller forward tcp:%d: %v", cmd.LocalPort, err))
			return
		}
		assignedPort := uint16(ln.Addr().(*net.TCPAddr).Port)
		entryCtx, entryCancel := context.WithCancel(s.srvCtx)
		entry := &forwardEntry{
			localPort: assignedPort,
			remote:    cmd.Remote,
			ln:        ln,
			ctx:       entryCtx,
			cancel:    entryCancel,
			conns:     map[net.Conn]struct{}{},
		}

		s.fwdMu.Lock()
		if s.isRevoked() || s.isClosed() {
			s.fwdMu.Unlock()
			entryCancel()
			_ = ln.Close()
			_ = adbproto.WriteFAIL(conn, string(envelope.CodeLeaseExpired)+": lease is no longer active")
			return
		}
		s.forwards[assignedPort] = entry
		s.wg.Add(1)
		s.fwdMu.Unlock()

		go s.acceptForwardLoop(entry)

		_ = adbproto.WriteOKAY(conn)
		_ = adbproto.WriteOKAY(conn)
		if cmd.LocalPort == 0 {
			_ = adbproto.WriteMessage(conn, strconv.Itoa(int(assignedPort)))
		}
	}
}

func (s *Server) acceptForwardLoop(entry *forwardEntry) {
	defer s.wg.Done()
	for {
		c, err := entry.ln.Accept()
		if err != nil {
			return
		}
		if s.isRevoked() || s.isClosed() {
			_ = c.Close()
			return
		}
		entry.mu.Lock()
		if entry.closed {
			entry.mu.Unlock()
			_ = c.Close()
			return
		}
		entry.conns[c] = struct{}{}
		s.wg.Add(1)
		entry.mu.Unlock()

		go func(clientConn net.Conn) {
			defer func() {
				entry.mu.Lock()
				delete(entry.conns, clientConn)
				entry.mu.Unlock()
				_ = clientConn.Close()
				s.wg.Done()
			}()
			stream, err := s.session.OpenService(entry.ctx, entry.remote)
			if err != nil {
				return
			}
			splice(entry.ctx, clientConn, stream)
		}(c)
	}
}

func closeForwardEntry(entry *forwardEntry) {
	entry.cancel()
	entry.mu.Lock()
	entry.closed = true
	conns := make([]net.Conn, 0, len(entry.conns))
	for c := range entry.conns {
		conns = append(conns, c)
	}
	entry.conns = map[net.Conn]struct{}{}
	entry.mu.Unlock()

	_ = entry.ln.Close()
	for _, c := range conns {
		forceCloseCloser(c)
	}
}

func (s *Server) recordCleanupErrLocked(err error) {
	if err != nil && envelope.As(err).Code == envelope.CodeCleanupPending && s.cleanupErr == nil {
		s.cleanupErr = err
	}
}

// finishCloseReverse closes local workspace relays for an entry already in
// revClientClosing, invokes HostBridge.CloseReverse to confirm device-side
// removal, publishes closeErr, removes the entry from s.reverses, and closes
// entry.closeDone so every joining remover receives the same host result (S3).
func (s *Server) finishCloseReverse(entry *reverseClientEntry) error {
	closeReverseClientEntry(entry)
	err := s.session.CloseReverse(context.Background(), entry.devicePort)
	s.revMu.Lock()
	entry.closeErr = err
	s.recordCleanupErrLocked(err)
	if s.reverses[entry.devicePort] == entry {
		delete(s.reverses, entry.devicePort)
	}
	s.revMu.Unlock()
	close(entry.closeDone)
	return err
}

func waitReverseEntry(ctx context.Context, done <-chan struct{}, errFn func() error) error {
	select {
	case <-done:
		return errFn()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) handleReverseCmd(ctx context.Context, conn net.Conn, cmd adbproto.ReverseCommand, serial string) {
	switch cmd.Kind {
	case adbproto.ReverseList:
		s.revMu.Lock()
		ports := make([]uint16, 0, len(s.reverses))
		for p, r := range s.reverses {
			if r.state == revClientActive {
				ports = append(ports, p)
			}
		}
		sort.Slice(ports, func(i, j int) bool { return ports[i] < ports[j] })
		var b strings.Builder
		for _, p := range ports {
			r := s.reverses[p]
			fmt.Fprintf(&b, "%s tcp:%d tcp:%d\n", serial, r.devicePort, r.workspacePort)
		}
		s.revMu.Unlock()
		_ = adbproto.WriteOKAYData(conn, b.String())
		return

	case adbproto.ReverseRemove:
		s.revMu.Lock()
		entry, ok := s.reverses[cmd.DevicePort]
		if !ok {
			cleanErr := s.cleanupErr
			s.revMu.Unlock()
			if cleanErr != nil {
				_ = adbproto.WriteFAIL(conn, cleanErr.Error())
				return
			}
			_ = adbproto.WriteFAIL(conn, fmt.Sprintf("reverse listener 'tcp:%d' not found", cmd.DevicePort))
			return
		}
		state := entry.state
		switch state {
		case revClientOpening:
			entry.markClosedForCancel()
		case revClientActive:
			// Hold the port in revClientClosing until HostBridge confirms
			// device removal so concurrent remove/remove-all/add commands
			// observe the unresolved cleanup interval (S3).
			entry.state = revClientClosing
		case revClientClosing:
			// Another remover already owns cleanup; join its result below.
		}
		s.revMu.Unlock()

		var err error
		switch state {
		case revClientOpening:
			closeReverseClientEntry(entry)
			err = waitReverseEntry(ctx, entry.openDone, func() error { return entry.openErr })
		case revClientActive:
			err = s.finishCloseReverse(entry)
		case revClientClosing:
			err = waitReverseEntry(ctx, entry.closeDone, func() error { return entry.closeErr })
		}
		if err != nil {
			_ = adbproto.WriteFAIL(conn, err.Error())
			return
		}
		_ = adbproto.WriteOKAY(conn)
		_ = adbproto.WriteOKAY(conn)
		return

	case adbproto.ReverseRemoveAll:
		s.revMu.Lock()
		var toClose []*reverseClientEntry
		var opening []*reverseClientEntry
		var closing []*reverseClientEntry
		for _, r := range s.reverses {
			switch r.state {
			case revClientOpening:
				// Mark closed + cancel BEFORE releasing s.revMu so ReverseAdd
				// cannot transition to active without rolling back (S3).
				r.markClosedForCancel()
				opening = append(opening, r)
			case revClientActive:
				r.state = revClientClosing
				toClose = append(toClose, r)
			case revClientClosing:
				closing = append(closing, r)
			}
		}
		priorCleanErr := s.cleanupErr
		s.revMu.Unlock()

		for _, r := range toClose {
			closeReverseClientEntry(r)
		}
		for _, r := range opening {
			closeReverseClientEntry(r)
		}

		var (
			errMu    sync.Mutex
			firstErr error
			wg       sync.WaitGroup
		)
		recordErr := func(err error) {
			if err == nil {
				return
			}
			errMu.Lock()
			if firstErr == nil {
				firstErr = err
			}
			errMu.Unlock()
		}

		for _, r := range toClose {
			wg.Add(1)
			go func(entry *reverseClientEntry) {
				defer wg.Done()
				recordErr(s.finishCloseReverse(entry))
			}(r)
		}
		wg.Wait()

		for _, r := range opening {
			recordErr(waitReverseEntry(ctx, r.openDone, func() error { return r.openErr }))
		}
		for _, r := range closing {
			recordErr(waitReverseEntry(ctx, r.closeDone, func() error { return r.closeErr }))
		}

		if firstErr == nil {
			s.revMu.Lock()
			if s.cleanupErr != nil {
				firstErr = s.cleanupErr
			} else if priorCleanErr != nil {
				firstErr = priorCleanErr
			}
			s.revMu.Unlock()
		}
		if firstErr != nil {
			_ = adbproto.WriteFAIL(conn, firstErr.Error())
			return
		}
		_ = adbproto.WriteOKAY(conn)
		_ = adbproto.WriteOKAY(conn)
		return

	case adbproto.ReverseAdd:
		s.revMu.Lock()
		if s.cleanupErr != nil {
			cleanErr := s.cleanupErr
			s.revMu.Unlock()
			_ = adbproto.WriteFAIL(conn, cleanErr.Error())
			return
		}
		if existing, exists := s.reverses[cmd.DevicePort]; exists {
			state := existing.state
			existingPort := existing.workspacePort
			s.revMu.Unlock()
			if state == revClientActive && existingPort == cmd.WorkspacePort {
				// Spec §5.3: repeat of exact (D, W) is idempotent.
				_ = adbproto.WriteOKAY(conn)
				_ = adbproto.WriteOKAY(conn)
				return
			}
			if state == revClientClosing {
				_ = adbproto.WriteFAIL(conn, fmt.Sprintf("busy: reverse port tcp:%d cleanup is in progress", cmd.DevicePort))
				return
			}
			_ = adbproto.WriteFAIL(conn, fmt.Sprintf("conflict: reverse port tcp:%d already mapped to tcp:%d", cmd.DevicePort, existingPort))
			return
		}
		if len(s.reverses) >= adbproto.MaxReverseMappingsPerLease {
			s.revMu.Unlock()
			_ = adbproto.WriteFAIL(conn, fmt.Sprintf("limit exceeded: at most %d reverse mappings per lease", adbproto.MaxReverseMappingsPerLease))
			return
		}
		entryCtx, entryCancel := context.WithCancel(s.srvCtx)
		openCtx, openCancel := context.WithCancel(ctx)
		entry := &reverseClientEntry{
			devicePort:    cmd.DevicePort,
			workspacePort: cmd.WorkspacePort,
			state:         revClientOpening,
			ctx:           entryCtx,
			cancel:        entryCancel,
			openCancel:    openCancel,
			openDone:      make(chan struct{}),
			closeDone:     make(chan struct{}),
			conns:         map[net.Conn]struct{}{},
		}
		s.reverses[cmd.DevicePort] = entry
		s.revMu.Unlock()

		err := s.session.OpenReverse(openCtx, cmd.DevicePort, func(devStream io.ReadWriteCloser) {
			s.relayReverseToWorkspace(entry, devStream)
		})
		openCancel()
		if err != nil {
			closeReverseClientEntry(entry)
			// Propagate cleanup_pending if HostBridge reconciliation could not
			// confirm removal after an ambiguous registration (S3).
			var pubErr error
			if envelope.As(err).Code == envelope.CodeCleanupPending {
				pubErr = err
			}
			s.revMu.Lock()
			entry.openErr = pubErr
			entry.closeErr = pubErr
			s.recordCleanupErrLocked(pubErr)
			if s.reverses[cmd.DevicePort] == entry {
				delete(s.reverses, cmd.DevicePort)
			}
			s.revMu.Unlock()
			close(entry.openDone)
			close(entry.closeDone)
			_ = adbproto.WriteFAIL(conn, err.Error())
			return
		}

		s.revMu.Lock()
		entryClosed := entry.isClosed()
		if s.isRevoked() || s.isClosed() || entryClosed {
			entry.state = revClientClosing
			s.revMu.Unlock()
			closeReverseClientEntry(entry)
			cleanErr := s.session.CloseReverse(context.Background(), cmd.DevicePort)
			s.revMu.Lock()
			entry.openErr = cleanErr
			entry.closeErr = cleanErr
			s.recordCleanupErrLocked(cleanErr)
			if s.reverses[cmd.DevicePort] == entry {
				delete(s.reverses, cmd.DevicePort)
			}
			s.revMu.Unlock()
			close(entry.openDone)
			close(entry.closeDone)
			if cleanErr != nil {
				_ = adbproto.WriteFAIL(conn, cleanErr.Error())
			} else {
				_ = adbproto.WriteFAIL(conn, string(envelope.CodeLeaseExpired)+": lease is no longer active")
			}
			return
		}
		entry.state = revClientActive
		s.revMu.Unlock()
		close(entry.openDone)

		_ = adbproto.WriteOKAY(conn)
		_ = adbproto.WriteOKAY(conn)
	}
}

func (s *Server) relayReverseToWorkspace(entry *reverseClientEntry, devStream io.ReadWriteCloser) {
	s.connMu.Lock()
	if s.closed || s.isRevoked() {
		s.connMu.Unlock()
		_ = devStream.Close()
		return
	}
	s.wg.Add(1)
	s.connMu.Unlock()
	defer s.wg.Done()
	defer devStream.Close()

	// Strictly dial caller loopback 127.0.0.1:<W> (spec §5.3: never a hostname or non-loopback address).
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(entry.workspacePort)))
	var d net.Dialer
	d.Timeout = 5 * time.Second
	wsConn, err := d.DialContext(entry.ctx, "tcp", addr)
	if err != nil {
		return
	}

	entry.mu.Lock()
	if entry.closed || s.isRevoked() || s.isClosed() {
		entry.mu.Unlock()
		_ = wsConn.Close()
		return
	}
	entry.conns[wsConn] = struct{}{}
	entry.mu.Unlock()

	defer func() {
		entry.mu.Lock()
		delete(entry.conns, wsConn)
		entry.mu.Unlock()
		_ = wsConn.Close()
	}()

	splice(entry.ctx, wsConn, devStream)
}

func (e *reverseClientEntry) markClosedForCancel() {
	e.mu.Lock()
	e.closed = true
	e.mu.Unlock()
	if e.openCancel != nil {
		e.openCancel()
	}
}

func (e *reverseClientEntry) isClosed() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.closed
}

func closeReverseClientEntry(entry *reverseClientEntry) {
	entry.cancel()
	if entry.openCancel != nil {
		entry.openCancel()
	}
	entry.mu.Lock()
	entry.closed = true
	conns := make([]net.Conn, 0, len(entry.conns))
	for c := range entry.conns {
		conns = append(conns, c)
	}
	entry.conns = map[net.Conn]struct{}{}
	entry.mu.Unlock()

	for _, c := range conns {
		forceCloseCloser(c)
	}
}

func (s *Server) isClosed() bool {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	return s.closed
}

// prefetchedConn reads through the open's read-ahead.
type prefetchedConn struct {
	net.Conn
	pf *adbproto.Prefetch
}

func (c prefetchedConn) Read(b []byte) (int, error) { return c.pf.Read(b) }

// CloseWrite forwards the half-close spliceADBService relies on.
func (c prefetchedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return c.Conn.Close()
}
