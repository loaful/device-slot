package ioscap

import (
	"bytes"
	"context"
	"io"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
)

// RemoteSessionOptions configures NewRemoteSessionWithOptions.
type RemoteSessionOptions struct {
	OnOwnerRevoked func(tunnel.TerminalNotice)
}

// RemoteSession is the Caller-side cap/ios + cap/info client over a Layer 2
// tunnel.LeaseLink.
type RemoteSession struct {
	ticket  *tunnel.Ticket
	session tunnel.LeaseLink

	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
	done      chan struct{}

	noticeMu sync.Mutex
	notice   tunnel.TerminalNotice
	hasNote  bool
}

// NewRemoteSessionWithOptions attaches Caller-side terminal handlers on link
// and returns a RemoteSession ready to serve cap/info and cap/ios RPCs.
func NewRemoteSessionWithOptions(tk *tunnel.Ticket, link tunnel.LeaseLink, opts RemoteSessionOptions) *RemoteSession {
	ctx, cancel := context.WithCancel(context.Background())
	rs := &RemoteSession{
		ticket:  tk,
		session: link,
		ctx:     ctx,
		cancel:  cancel,
		done:    make(chan struct{}),
	}
	if link != nil {
		link.SetHandlers(
			func(notice tunnel.TerminalNotice) {
				if notice.Op != tunnel.CtlTypeOwnerRevoked {
					return
				}
				if tk != nil && (notice.LeaseID != tk.LeaseID || notice.Fence != tk.Fence) {
					return
				}
				rs.noticeMu.Lock()
				if !rs.hasNote {
					rs.notice = notice
					rs.hasNote = true
				}
				rs.noticeMu.Unlock()
				if opts.OnOwnerRevoked != nil {
					opts.OnOwnerRevoked(notice)
				}
				_ = rs.Close()
			},
			nil,
			nil,
			nil,
		)
		go func() {
			select {
			case <-link.Done():
				_ = rs.Close()
			case <-rs.done:
			}
		}()
	}
	return rs
}

// Done is closed when the remote session ends.
func (r *RemoteSession) Done() <-chan struct{} {
	if r == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return r.done
}

// TerminalNotice reports whether an authenticated owner_revoked notice arrived.
func (r *RemoteSession) TerminalNotice() (tunnel.TerminalNotice, bool) {
	if r == nil {
		return tunnel.TerminalNotice{}, false
	}
	r.noticeMu.Lock()
	defer r.noticeMu.Unlock()
	return r.notice, r.hasNote
}

// Path returns the currently committed data path kind.
func (r *RemoteSession) Path() tunnel.PathKind {
	if r == nil || r.session == nil {
		return ""
	}
	return r.session.Path()
}

// RecordCause records an explicit CloseCause on the underlying link.
func (r *RemoteSession) RecordCause(cause tunnel.CloseCause, phase tunnel.ClosePhase) {
	if r != nil && r.session != nil {
		r.session.RecordCause(cause, phase)
	}
}

// CloseReport returns the zero-secret CloseReport from the underlying link.
func (r *RemoteSession) CloseReport() tunnel.CloseReport {
	if r == nil || r.session == nil {
		return tunnel.CloseReport{Cause: tunnel.CauseTransportError, Phase: tunnel.PhaseTeardown}.Sanitized()
	}
	return r.session.CloseReport()
}

// NotifyCallerReleased sends a generation-bound caller_released terminal notice
// on the independent ctl lane.
func (r *RemoteSession) NotifyCallerReleased(ctx context.Context, _ string) error {
	if r == nil || r.session == nil {
		return nil
	}
	return r.session.SendTerminal(ctx, tunnel.CtlTypeCallerReleased, tunnel.CauseCallerReleased)
}

// Close closes the remote session and its done channel.
func (r *RemoteSession) Close() error {
	if r == nil {
		return nil
	}
	r.closeOnce.Do(func() {
		r.cancel()
		if r.session != nil {
			_ = r.session.Close()
		}
		close(r.done)
	})
	return nil
}

func (r *RemoteSession) capForOp(op string) tunnel.CapID {
	if op == OpInfo {
		if r.ticket != nil && r.ticket.Grants(tunnel.CapInfo) {
			return tunnel.CapInfo
		}
	}
	return tunnel.CapIOS
}

// RoundTrip executes one framed cap/info or cap/ios RPC over the tunnel. If
// uploadSrc is non-nil (install/push), its bytes are streamed as chunks after
// the request header. If the response sets Streaming=true (logs, launch
// --console, screenshot, pull), response chunks are copied to downloadDst and
// the trailing status Response is returned.
func (r *RemoteSession) RoundTrip(ctx context.Context, req Request, uploadSrc io.Reader, uploadMax int64, downloadDst io.Writer) (Response, error) {
	if r == nil || r.session == nil {
		return Response{}, envelope.New(envelope.CodeInternal, "ios remote session is not connected")
	}
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopWatch := context.AfterFunc(r.ctx, cancel)
	defer stopWatch()

	st, err := session.OpenStream(callCtx, r.session, tunnel.DirCallerToHost, r.capForOp(req.Op), tunnel.StreamData)
	if err != nil {
		return Response{}, err
	}
	defer st.Close()

	// Cancel blocked stream reads/writes immediately when callCtx ends.
	stopStream := context.AfterFunc(callCtx, func() {
		_ = st.SetDeadline(time.Now())
	})
	defer stopStream()

	if err := writeJSONFrame(st, req); err != nil {
		return Response{}, err
	}
	if uploadSrc != nil {
		if _, err := writeChunkedStream(st, uploadSrc, uploadMax); err != nil {
			return Response{}, err
		}
	}
	var resp Response
	if err := readJSONFrame(st, &resp); err != nil {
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
		cr := &chunkedReader{r: st}
		if _, err := io.Copy(dst, cr); err != nil {
			return Response{}, err
		}
		var trailer Response
		if err := readJSONFrame(st, &trailer); err != nil {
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

// Info runs `ios info`.
func (r *RemoteSession) Info(ctx context.Context) (DeviceInfo, error) {
	resp, err := r.RoundTrip(ctx, Request{Op: OpInfo}, nil, 0, nil)
	if err != nil {
		return DeviceInfo{}, err
	}
	if resp.Info == nil {
		return DeviceInfo{}, envelope.New(envelope.CodeInternal, "host returned empty iOS device info")
	}
	return *resp.Info, nil
}

// Apps runs `ios apps`.
func (r *RemoteSession) Apps(ctx context.Context) ([]AppInfo, error) {
	resp, err := r.RoundTrip(ctx, Request{Op: OpApps}, nil, 0, nil)
	if err != nil {
		return nil, err
	}
	return resp.Apps, nil
}

// Install streams an install archive (.app tar/tar.gz or .ipa) to the host.
func (r *RemoteSession) Install(ctx context.Context, format string, archive io.Reader) error {
	_, err := r.RoundTrip(ctx, Request{Op: OpInstall, ArchiveFormat: format}, archive, MaxInstallArchiveBytes, nil)
	return err
}

// Uninstall removes bundleID on the host.
func (r *RemoteSession) Uninstall(ctx context.Context, bundleID string) error {
	_, err := r.RoundTrip(ctx, Request{Op: OpUninstall, BundleID: bundleID}, nil, 0, nil)
	return err
}

// Launch starts bundleID on the host, streaming console output when req.Console is true.
func (r *RemoteSession) Launch(ctx context.Context, req Request, consoleOut io.Writer) (int, error) {
	req.Op = OpLaunch
	resp, err := r.RoundTrip(ctx, req, nil, 0, consoleOut)
	if err != nil {
		return 0, err
	}
	return resp.PID, nil
}

// Terminate stops bundleID on the host.
func (r *RemoteSession) Terminate(ctx context.Context, bundleID string) error {
	_, err := r.RoundTrip(ctx, Request{Op: OpTerminate, BundleID: bundleID}, nil, 0, nil)
	return err
}

// Logs streams bounded NDJSON simulator logs for bundleID to out.
func (r *RemoteSession) Logs(ctx context.Context, req Request, out io.Writer) error {
	req.Op = OpLogs
	_, err := r.RoundTrip(ctx, req, nil, 0, out)
	return err
}

// Screenshot captures a PNG screenshot from the host.
func (r *RemoteSession) Screenshot(ctx context.Context) ([]byte, error) {
	var buf bytes.Buffer
	_, err := r.RoundTrip(ctx, Request{Op: OpScreenshot}, nil, 0, &buf)
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Pull streams one file from an app's data container to out.
func (r *RemoteSession) Pull(ctx context.Context, bundleID, relPath string, out io.Writer) (int64, error) {
	resp, err := r.RoundTrip(ctx, Request{Op: OpPull, BundleID: bundleID, Path: relPath}, nil, 0, out)
	if err != nil {
		return 0, err
	}
	return resp.Bytes, nil
}

// Push streams one file from src into an app's data container.
func (r *RemoteSession) Push(ctx context.Context, bundleID, relPath string, src io.Reader) (int64, error) {
	resp, err := r.RoundTrip(ctx, Request{Op: OpPush, BundleID: bundleID, Path: relPath}, src, MaxPushFileBytes, nil)
	if err != nil {
		return 0, err
	}
	return resp.Bytes, nil
}
