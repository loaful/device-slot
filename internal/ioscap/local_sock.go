package ioscap

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/store"
)

// LocalServerConfig configures StartLocalServer.
type LocalServerConfig struct {
	Session            *RemoteSession
	StateDir           string
	LeaseID            string
	ExplicitSocketPath string // optional explicit path inside an already-owned lease dir
	// BeforeLockDir optionally creates sibling sockets (e.g. screen.sock) inside
	// the per-lease directory right before locking its permissions to 0500.
	BeforeLockDir func(leaseDir string) error
}

// LocalServer exposes a borrowed iOS lease's cap/info and cap/ios operations
// strictly over an owner-private 0600 AF_UNIX ios.sock inside a 0500 per-lease
// directory, verifying every peer's UID via store.VerifyUnixPeerUID (spec §4.1).
type LocalServer struct {
	sess      *RemoteSession
	leaseDir  string
	sockPath  string
	ownsDir   bool
	ln        net.Listener
	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// StartLocalServer binds 0600 AF_UNIX ios.sock (inside a 0500 per-lease dir
// when ExplicitSocketPath is empty) and serves local `device-slot ios` clients.
func StartLocalServer(cfg LocalServerConfig) (*LocalServer, error) {
	if cfg.Session == nil {
		return nil, envelope.New(envelope.CodeInternal, "ios local server requires a remote session")
	}
	var (
		leaseDir string
		sockPath string
		ownsDir  bool
	)
	if cfg.ExplicitSocketPath != "" {
		sockPath = cfg.ExplicitSocketPath
		leaseDir = filepath.Dir(sockPath)
	} else {
		if cfg.StateDir == "" || cfg.LeaseID == "" {
			return nil, envelope.New(envelope.CodeInternal, "ios local server requires stateDir and leaseID")
		}
		var err error
		leaseDir, err = store.CreateLeaseSocketDir(cfg.StateDir, cfg.LeaseID)
		if err != nil {
			return nil, err
		}
		sockPath = filepath.Join(leaseDir, "ios.sock")
		ownsDir = true
	}

	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		if ownsDir {
			_ = store.RemoveLeaseSocketDir(cfg.StateDir, cfg.LeaseID)
		}
		return nil, envelope.New(envelope.CodeInternal, "listen ios.sock %s: %v", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		if ownsDir {
			_ = store.RemoveLeaseSocketDir(cfg.StateDir, cfg.LeaseID)
		}
		return nil, envelope.New(envelope.CodeInternal, "chmod ios.sock: %v", err)
	}
	if cfg.BeforeLockDir != nil {
		if err := cfg.BeforeLockDir(leaseDir); err != nil {
			_ = ln.Close()
			_ = os.Remove(sockPath)
			if ownsDir {
				_ = store.RemoveLeaseSocketDir(cfg.StateDir, cfg.LeaseID)
			}
			return nil, err
		}
	}
	if ownsDir {
		if err := os.Chmod(leaseDir, 0o500); err != nil {
			_ = ln.Close()
			_ = os.Remove(sockPath)
			_ = store.RemoveLeaseSocketDir(cfg.StateDir, cfg.LeaseID)
			return nil, envelope.New(envelope.CodeInternal, "lock ios lease dir 0500: %v", err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	srv := &LocalServer{
		sess:     cfg.Session,
		leaseDir: leaseDir,
		sockPath: sockPath,
		ownsDir:  ownsDir,
		ln:       ln,
		ctx:      ctx,
		cancel:   cancel,
	}
	srv.wg.Add(1)
	go srv.acceptLoop(cfg.StateDir)
	return srv, nil
}

// SocketPath returns the bound 0600 AF_UNIX ios.sock path.
func (s *LocalServer) SocketPath() string {
	if s == nil {
		return ""
	}
	return s.sockPath
}

// Close closes the AF_UNIX listener, cancels in-flight local requests, joins
// handlers, and removes ios.sock (and its owned 0500 directory).
func (s *LocalServer) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.cancel()
		_ = s.ln.Close()
		s.wg.Wait()
		if s.ownsDir {
			_ = os.Chmod(s.leaseDir, 0o700)
			_ = os.Remove(s.sockPath)
			_ = os.RemoveAll(s.leaseDir)
		} else {
			_ = os.Remove(s.sockPath)
		}
	})
	return nil
}

func (s *LocalServer) acceptLoop(_ string) {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		if err := verifyLocalPeerUID(conn); err != nil {
			_ = conn.Close()
			continue
		}
		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			defer c.Close()
			s.serveConn(c)
		}(conn)
	}
}

func verifyLocalPeerUID(conn net.Conn) error {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return envelope.New(envelope.CodeGuardRefused, "ios.sock requires AF_UNIX connection")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return err
	}
	var peerErr error
	if cerr := raw.Control(func(fd uintptr) {
		peerErr = store.VerifyUnixPeerUID(int(fd))
	}); cerr != nil {
		return cerr
	}
	return peerErr
}

func (s *LocalServer) serveConn(conn net.Conn) {
	connCtx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	stopWatch := context.AfterFunc(s.ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	defer stopWatch()

	var req Request
	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	if err := readJSONFrame(conn, &req); err != nil {
		_ = writeJSONFrame(conn, encodeErrorResponse(err))
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	var (
		uploadSrc io.Reader
		uploadMax int64
	)
	switch req.Op {
	case OpInstall:
		uploadSrc = &chunkedReader{r: conn, maxBytes: MaxInstallArchiveBytes}
		uploadMax = MaxInstallArchiveBytes
	case OpPush:
		uploadSrc = &chunkedReader{r: conn, maxBytes: MaxPushFileBytes}
		uploadMax = MaxPushFileBytes
	}

	wantsStream := req.Op == OpLogs || req.Op == OpScreenshot || req.Op == OpPull || (req.Op == OpLaunch && req.Console)
	if wantsStream {
		var (
			headerSent bool
			cw         *chunkedWriter
		)
		// Forward chunks directly to the local client once the remote stream
		// begins; wait until first chunk or completion so early remote errors
		// return cleanly as a single non-streaming error Response.
		var bridgeErr error
		lw := &lazyStreamWriter{
			ensureHeader: func() error {
				if headerSent {
					return nil
				}
				headerSent = true
				media := ""
				if req.Op == OpScreenshot {
					media = "image/png"
				}
				if err := writeJSONFrame(conn, Response{OK: true, Streaming: true, MediaType: media}); err != nil {
					bridgeErr = err
					return err
				}
				cw = &chunkedWriter{w: conn}
				return nil
			},
			writeChunk: func(p []byte) (int, error) {
				return cw.Write(p)
			},
		}
		resp, err := s.sess.RoundTrip(connCtx, req, uploadSrc, uploadMax, lw)
		if bridgeErr != nil {
			return
		}
		if !headerSent {
			if err != nil {
				_ = writeJSONFrame(conn, encodeErrorResponse(err))
				return
			}
			// Zero-byte stream succeeded cleanly: emit streaming header + EOF + trailer.
			if err := writeJSONFrame(conn, Response{OK: true, Streaming: true, MediaType: resp.MediaType}); err != nil {
				return
			}
			cw = &chunkedWriter{w: conn}
		}
		_ = cw.WriteEOF()
		if err != nil {
			_ = writeJSONFrame(conn, encodeErrorResponse(err))
			return
		}
		_ = writeJSONFrame(conn, resp)
		return
	}

	resp, err := s.sess.RoundTrip(connCtx, req, uploadSrc, uploadMax, nil)
	if err != nil {
		if cr, ok := uploadSrc.(*chunkedReader); ok {
			drainChunkedReader(cr)
		}
		_ = writeJSONFrame(conn, encodeErrorResponse(err))
		return
	}
	_ = writeJSONFrame(conn, resp)
}

type lazyStreamWriter struct {
	ensureHeader func() error
	writeChunk   func([]byte) (int, error)
}

func (l *lazyStreamWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if err := l.ensureHeader(); err != nil {
		return 0, err
	}
	return l.writeChunk(p)
}

// LocalClient speaks strictly to a borrowed iOS lease's 0600 AF_UNIX ios.sock
// (used by `device-slot ios <verb>`).
type LocalClient struct {
	sockPath string
}

// NewLocalClient returns a client targeting sockPath.
func NewLocalClient(sockPath string) *LocalClient {
	return &LocalClient{sockPath: sockPath}
}

func (c *LocalClient) roundTrip(ctx context.Context, req Request, uploadSrc io.Reader, uploadMax int64, downloadDst io.Writer) (Response, error) {
	if c == nil || c.sockPath == "" {
		return Response{}, envelope.New(envelope.CodeInvalidInput, "ios socket path is required (set DEVICE_SLOT_IOS_SOCKET or pass --socket)")
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", c.sockPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Response{}, envelope.New(envelope.CodeNotFound, "ios socket %s does not exist (lease may have ended)", c.sockPath)
		}
		return Response{}, envelope.New(envelope.CodeInternal, "dial ios.sock %s: %v", c.sockPath, err)
	}
	defer conn.Close()
	stopWatch := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	defer stopWatch()

	if err := writeJSONFrame(conn, req); err != nil {
		return Response{}, err
	}
	if uploadSrc != nil {
		if _, err := writeChunkedStream(conn, uploadSrc, uploadMax); err != nil {
			return Response{}, err
		}
	}
	var resp Response
	if err := readJSONFrame(conn, &resp); err != nil {
		return Response{}, err
	}
	if !resp.OK {
		return resp, decodeErrorResponse(resp)
	}
	if resp.Streaming {
		dst := downloadDst
		if dst == nil {
			dst = io.Discard
		}
		cr := &chunkedReader{r: conn, maxBytes: downloadLimitForOp(req.Op)}
		if _, err := io.Copy(dst, cr); err != nil {
			return Response{}, err
		}
		var trailer Response
		if err := readJSONFrame(conn, &trailer); err != nil {
			return Response{}, err
		}
		if !trailer.OK {
			return trailer, decodeErrorResponse(trailer)
		}
		if trailer.MediaType == "" {
			trailer.MediaType = resp.MediaType
		}
		return trailer, nil
	}
	return resp, nil
}

// Info queries `ios info` over ios.sock.
func (c *LocalClient) Info(ctx context.Context) (DeviceInfo, error) {
	resp, err := c.roundTrip(ctx, Request{Op: OpInfo}, nil, 0, nil)
	if err != nil {
		return DeviceInfo{}, err
	}
	if resp.Info == nil {
		return DeviceInfo{}, envelope.New(envelope.CodeInternal, "empty device info response")
	}
	return *resp.Info, nil
}

// Apps queries `ios apps` over ios.sock.
func (c *LocalClient) Apps(ctx context.Context) ([]AppInfo, error) {
	resp, err := c.roundTrip(ctx, Request{Op: OpApps}, nil, 0, nil)
	if err != nil {
		return nil, err
	}
	return resp.Apps, nil
}

// Install streams an archive (.app tar/tar.gz or .ipa) over ios.sock.
func (c *LocalClient) Install(ctx context.Context, format string, src io.Reader) error {
	_, err := c.roundTrip(ctx, Request{Op: OpInstall, ArchiveFormat: format}, src, MaxInstallArchiveBytes, nil)
	return err
}

// Uninstall uninstalls bundleID over ios.sock.
func (c *LocalClient) Uninstall(ctx context.Context, bundleID string) error {
	_, err := c.roundTrip(ctx, Request{Op: OpUninstall, BundleID: bundleID}, nil, 0, nil)
	return err
}

// Launch launches bundleID over ios.sock, streaming console output when req.Console is true.
func (c *LocalClient) Launch(ctx context.Context, req Request, consoleOut io.Writer) (int, error) {
	req.Op = OpLaunch
	resp, err := c.roundTrip(ctx, req, nil, 0, consoleOut)
	if err != nil {
		return 0, err
	}
	return resp.PID, nil
}

// Terminate terminates bundleID over ios.sock.
func (c *LocalClient) Terminate(ctx context.Context, bundleID string) error {
	_, err := c.roundTrip(ctx, Request{Op: OpTerminate, BundleID: bundleID}, nil, 0, nil)
	return err
}

// Logs streams simulator NDJSON logs for bundleID over ios.sock.
func (c *LocalClient) Logs(ctx context.Context, req Request, out io.Writer) error {
	req.Op = OpLogs
	_, err := c.roundTrip(ctx, req, nil, 0, out)
	return err
}

// Screenshot captures a PNG screenshot over ios.sock.
func (c *LocalClient) Screenshot(ctx context.Context) ([]byte, error) {
	var buf bytes.Buffer
	_, err := c.roundTrip(ctx, Request{Op: OpScreenshot}, nil, 0, &buf)
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Pull downloads one container file over ios.sock to out.
func (c *LocalClient) Pull(ctx context.Context, bundleID, relPath string, out io.Writer) (int64, error) {
	resp, err := c.roundTrip(ctx, Request{Op: OpPull, BundleID: bundleID, Path: relPath}, nil, 0, out)
	if err != nil {
		return 0, err
	}
	return resp.Bytes, nil
}

// Push uploads one container file over ios.sock from src.
func (c *LocalClient) Push(ctx context.Context, bundleID, relPath string, src io.Reader) (int64, error) {
	resp, err := c.roundTrip(ctx, Request{Op: OpPush, BundleID: bundleID, Path: relPath}, src, MaxPushFileBytes, nil)
	if err != nil {
		return 0, err
	}
	return resp.Bytes, nil
}
