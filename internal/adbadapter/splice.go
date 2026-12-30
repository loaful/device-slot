// Package adbadapter implements the caller-side scoped ADB smart-socket
// adapter, caller-side TCP forward proxy (§5.2), workspace-side reverse relay
// (§5.3), and caller-side DevTools CDP proxy (§5.4).
//
// Security invariants enforced here and verified by internal/archtest:
//   - os/exec and process-start APIs are transitively unreachable.
//   - Binds its ADB smart socket strictly inside a 0700 -> 0500 tool-owned
//     per-lease directory (spec §5, §8.2, H3, E3e) whose full path is checked
//     against the 103-byte macOS AF_UNIX limit (A1).
//   - Never forwards host:forward:*, host:killforward*, host:attach, or raw
//     reverse:* to the host bridge.
package adbadapter

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
)

type closeWriter interface {
	CloseWrite() error
}

type deadliner interface {
	SetDeadline(time.Time) error
}

func forceCloseCloser(c io.Closer) {
	if c == nil {
		return
	}
	if d, ok := c.(deadliner); ok {
		_ = d.SetDeadline(time.Unix(1, 0))
	}
	_ = c.Close()
}

// splice copies bytes symmetrically in both directions between a and b,
// preserving clean half-close (CloseWrite) in BOTH directions so:
//   - client -> device EOF (abb_exec APK upload, piped shell) lets device reply finish;
//   - device -> workspace EOF (reverse client half-close) lets workspace reply finish.
//
// On ctx cancellation (Server.Close, DevToolsProxy.Close, entry removal, or
// Session.Done) or any non-EOF I/O error in either direction, BOTH endpoints
// are force-closed immediately so neither goroutine can stall on an
// unresponsive peer.
func splice(ctx context.Context, a, b io.ReadWriteCloser) {
	stopAbort := context.AfterFunc(ctx, func() {
		forceCloseCloser(a)
		forceCloseCloser(b)
	})
	defer stopAbort()

	var wg sync.WaitGroup
	copyOne := func(dst, src io.ReadWriteCloser) {
		defer wg.Done()
		_, err := io.Copy(dst, src)
		if err != nil {
			forceCloseCloser(dst)
			forceCloseCloser(src)
			return
		}
		if cw, ok := dst.(closeWriter); ok {
			_ = cw.CloseWrite()
		} else {
			forceCloseCloser(dst)
		}
	}

	wg.Add(2)
	go copyOne(b, a)
	go copyOne(a, b)
	wg.Wait()

	_ = a.Close()
	_ = b.Close()
}

// spliceADBService splices an ADB smart-socket client connection (clientConn)
// with a device service stream (deviceStream).
//
// Direction semantics match AOSP adb server (sockets.cpp):
//   - client -> device EOF half-closes deviceStream via CloseWrite so piped
//     shell and abb_exec inputs deliver client EOF while the device finishes
//     sending its reply.
//   - device -> client EOF means the ADB device service has terminated (ADB's
//     transport protocol has no device-to-client half-close). Closing
//     clientConn immediately after flushing all device bytes delivers an
//     unambiguous EOF + POLLHUP to stock adb (avoiding a macOS AF_UNIX
//     shutdown(SHUT_WR) wakeup hang when another goroutine is concurrently
//     reading clientConn) and unblocks the client -> device reader.
func spliceADBService(ctx context.Context, clientConn, deviceStream io.ReadWriteCloser) {
	stopAbort := context.AfterFunc(ctx, func() {
		forceCloseCloser(clientConn)
		forceCloseCloser(deviceStream)
	})
	defer stopAbort()

	var wg sync.WaitGroup
	wg.Add(2)

	// client -> device: preserve half-close (CloseWrite) on clean client EOF.
	go func() {
		defer wg.Done()
		_, err := io.Copy(deviceStream, clientConn)
		if err != nil {
			forceCloseCloser(deviceStream)
			forceCloseCloser(clientConn)
			return
		}
		if cw, ok := deviceStream.(closeWriter); ok {
			_ = cw.CloseWrite()
		} else {
			forceCloseCloser(deviceStream)
		}
	}()

	// device -> client: once deviceStream reaches EOF after flushing every byte
	// into clientConn, close clientConn so stock adb receives immediate EOF/HUP
	// and the client -> device reader unblocks cleanly.
	go func() {
		defer wg.Done()
		_, err := io.Copy(clientConn, deviceStream)
		if err != nil {
			forceCloseCloser(clientConn)
			forceCloseCloser(deviceStream)
			return
		}
		_ = clientConn.Close()
		_ = deviceStream.Close()
	}()

	wg.Wait()
	_ = clientConn.Close()
	_ = deviceStream.Close()
}

var installRestrictedTokenBytes = []byte(adbproto.InstallUserRestrictedToken)

// installRestrictedObserver inspects device -> client output on package-install
// streams and fires onDetect at most once when INSTALL_FAILED_USER_RESTRICTED
// appears, without modifying any wire bytes and while preserving CloseWrite.
type installRestrictedObserver struct {
	inner       io.ReadWriteCloser
	framedV2    bool
	passthrough bool
	onDetect    func()
	once        sync.Once

	tail     []byte
	hdrBuf   [5]byte
	hdrHave  int
	frameID  byte
	frameRem uint32
}

func newInstallRestrictedObserver(inner io.ReadWriteCloser, framedV2 bool, onDetect func()) io.ReadWriteCloser {
	return &installRestrictedObserver{
		inner:    inner,
		framedV2: framedV2,
		onDetect: onDetect,
	}
}

func (o *installRestrictedObserver) Write(p []byte) (int, error) { return o.inner.Write(p) }
func (o *installRestrictedObserver) Close() error                { return o.inner.Close() }

func (o *installRestrictedObserver) CloseWrite() error {
	if cw, ok := o.inner.(closeWriter); ok {
		return cw.CloseWrite()
	}
	return o.inner.Close()
}

func (o *installRestrictedObserver) SetDeadline(t time.Time) error {
	if d, ok := o.inner.(deadliner); ok {
		return d.SetDeadline(t)
	}
	return nil
}

func (o *installRestrictedObserver) Read(p []byte) (int, error) {
	n, err := o.inner.Read(p)
	if n > 0 {
		if o.framedV2 && !o.passthrough {
			o.scanFramedV2(p[:n])
		} else {
			o.scanRaw(p[:n])
		}
	}
	return n, err
}

func (o *installRestrictedObserver) scanRaw(chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	overlap := len(installRestrictedTokenBytes) - 1
	if len(o.tail) > 0 {
		window := make([]byte, 0, len(o.tail)+len(chunk))
		window = append(window, o.tail...)
		window = append(window, chunk...)
		if bytes.Contains(window, installRestrictedTokenBytes) {
			o.tail = nil
			o.once.Do(o.onDetect)
			return
		}
		if len(window) > overlap {
			o.tail = append(o.tail[:0], window[len(window)-overlap:]...)
		} else {
			o.tail = append(o.tail[:0], window...)
		}
		return
	}
	if bytes.Contains(chunk, installRestrictedTokenBytes) {
		o.once.Do(o.onDetect)
		return
	}
	if len(chunk) > overlap {
		o.tail = append(o.tail[:0], chunk[len(chunk)-overlap:]...)
	} else {
		o.tail = append(o.tail[:0], chunk...)
	}
}

func (o *installRestrictedObserver) scanFramedV2(chunk []byte) {
	const (
		idStdout    = 1
		idStderr    = 2
		maxID       = 5
		maxFrameLen = 4 * 1024 * 1024
	)
	for len(chunk) > 0 {
		if o.passthrough {
			o.scanRaw(chunk)
			return
		}
		if o.frameRem > 0 {
			take := min(len(chunk), int(o.frameRem))
			if o.frameID == idStdout || o.frameID == idStderr {
				o.scanRaw(chunk[:take])
			}
			o.frameRem -= uint32(take)
			chunk = chunk[take:]
			continue
		}
		need := 5 - o.hdrHave
		take := min(len(chunk), need)
		copy(o.hdrBuf[o.hdrHave:], chunk[:take])
		o.hdrHave += take
		chunk = chunk[take:]
		if o.hdrHave < 5 {
			return
		}
		id := o.hdrBuf[0]
		length := binary.LittleEndian.Uint32(o.hdrBuf[1:5])
		o.hdrHave = 0
		if id > maxID || length > maxFrameLen {
			o.passthrough = true
			o.scanRaw(o.hdrBuf[:])
			continue
		}
		o.frameID = id
		o.frameRem = length
	}
}
