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
	"context"
	"io"
	"sync"
	"time"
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
