package ioscap

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/route"
	"github.com/loaful/device-slot/internal/tunnel"
)

type pipeStream struct {
	net.Conn
}

func (p pipeStream) CloseWrite() error {
	return p.Conn.Close()
}

// pipeLink is a lease without a picture: what a session here never calls stays
// nil.
type pipeLink struct {
	tunnel.LeaseLink
	openCh   chan tunnel.Stream
	acceptCh chan tunnel.Stream
	done     chan struct{}
	once     sync.Once
}

func newPipeLinkPair() (*pipeLink, *pipeLink) {
	cToH := make(chan tunnel.Stream, 8)
	hToC := make(chan tunnel.Stream, 8)
	client := &pipeLink{openCh: cToH, acceptCh: hToC, done: make(chan struct{})}
	host := &pipeLink{openCh: hToC, acceptCh: cToH, done: make(chan struct{})}
	return client, host
}

func (p *pipeLink) OpenStream(ctx context.Context, _ route.Class) (tunnel.Stream, error) {
	c1, c2 := net.Pipe()
	select {
	case p.openCh <- pipeStream{Conn: c2}:
		return pipeStream{Conn: c1}, nil
	case <-p.done:
		_ = c1.Close()
		_ = c2.Close()
		return nil, io.EOF
	case <-ctx.Done():
		_ = c1.Close()
		_ = c2.Close()
		return nil, ctx.Err()
	}
}

func (p *pipeLink) AcceptStream(ctx context.Context) (tunnel.Stream, error) {
	select {
	case st := <-p.acceptCh:
		return st, nil
	case <-p.done:
		return nil, io.EOF
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *pipeLink) Close() error {
	p.once.Do(func() { close(p.done) })
	return nil
}

func (p *pipeLink) Done() <-chan struct{}                           { return p.done }
func (p *pipeLink) CloseDataLane() error                            { return p.Close() }
func (p *pipeLink) OnTerminal(func(tunnel.TerminalNotice))          {}
func (p *pipeLink) SetTerminalSyncHook(func(tunnel.TerminalNotice)) {}
func (p *pipeLink) SetScreenStats(func() tunnel.ScreenStats)        {}
func (p *pipeLink) Prepare(route.Class)                             {}

type countingDiscard struct {
	n atomic.Int64
}

func (c *countingDiscard) Write(p []byte) (int, error) {
	c.n.Add(int64(len(p)))
	return len(p), nil
}

// writeRawChunks streams totalBytes in 128 KiB chunks (max allowed by
// chunkedReader) followed by a zero-length EOF sentinel and OK trailer.
func writeRawChunks(w io.Writer, totalBytes int64) error {
	const chunkSize = 4 * StreamChunkBytes
	payload := make([]byte, chunkSize)
	var hdr [4]byte
	rem := totalBytes
	for rem > 0 {
		n := int64(chunkSize)
		if rem < n {
			n = rem
		}
		binary.BigEndian.PutUint32(hdr[:], uint32(n))
		if _, err := w.Write(hdr[:]); err != nil {
			return err
		}
		if _, err := w.Write(payload[:n]); err != nil {
			return err
		}
		rem -= n
	}
	binary.BigEndian.PutUint32(hdr[:], 0)
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	return writeJSONFrame(w, Response{OK: true, Bytes: totalBytes})
}

func TestDownloadLimitForOp(t *testing.T) {
	if got := downloadLimitForOp(OpScreenshot); got != MaxScreenshotBytes {
		t.Fatalf("downloadLimitForOp(OpScreenshot) = %d, want %d", got, MaxScreenshotBytes)
	}
	if got := downloadLimitForOp(OpLogs); got != MaxLogsBytes {
		t.Fatalf("downloadLimitForOp(OpLogs) = %d, want %d", got, MaxLogsBytes)
	}
	if got := downloadLimitForOp(OpPull); got != MaxPullFileBytes {
		t.Fatalf("downloadLimitForOp(OpPull) = %d, want %d", got, MaxPullFileBytes)
	}
	if got := downloadLimitForOp(OpLaunch); got != 0 {
		t.Fatalf("downloadLimitForOp(OpLaunch) = %d, want 0", got)
	}
}

func TestRemoteSessionEnforcesDownloadCaps(t *testing.T) {
	cases := []struct {
		name      string
		streamCap int64
		sendBytes int64
		invoke    func(ctx context.Context, rs *RemoteSession, dst *countingDiscard) error
	}{
		{
			name:      "screenshot_rejects_over_cap",
			streamCap: MaxScreenshotBytes,
			sendBytes: MaxScreenshotBytes + 1,
			invoke: func(ctx context.Context, rs *RemoteSession, _ *countingDiscard) error {
				_, err := rs.Screenshot(ctx)
				return err
			},
		},
		{
			name:      "logs_rejects_over_cap",
			streamCap: MaxLogsBytes,
			sendBytes: MaxLogsBytes + 1,
			invoke: func(ctx context.Context, rs *RemoteSession, dst *countingDiscard) error {
				return rs.Logs(ctx, Request{BundleID: "com.example.app"}, dst)
			},
		},
		{
			name:      "pull_rejects_over_cap",
			streamCap: MaxPullFileBytes,
			sendBytes: MaxPullFileBytes + 1,
			invoke: func(ctx context.Context, rs *RemoteSession, dst *countingDiscard) error {
				_, err := rs.Pull(ctx, "com.example.app", "Documents/big.bin", dst)
				return err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clientLink, hostLink := newPipeLinkPair()
			defer clientLink.Close()
			defer hostLink.Close()

			rs := NewRemoteSession(nil, clientLink, RemoteSessionOptions{})
			defer rs.Close()

			peerDone := make(chan struct{})
			go func() {
				defer close(peerDone)
				st, err := hostLink.AcceptStream(context.Background())
				if err != nil {
					return
				}
				defer st.Close()
				if _, err := tunnel.ReadStreamHeader(st); err != nil {
					return
				}
				var req Request
				if err := readJSONFrame(st, &req); err != nil {
					return
				}
				if err := writeJSONFrame(st, Response{OK: true, Streaming: true}); err != nil {
					return
				}
				_ = writeRawChunks(st, tc.sendBytes)
			}()

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			var dst countingDiscard
			err := tc.invoke(ctx, rs, &dst)
			if err == nil {
				t.Fatalf("%s unexpectedly succeeded after receiving %d bytes (cap %d)", tc.name, tc.sendBytes, tc.streamCap)
			}
			if envelope.As(err).Code != envelope.CodeInvalidInput {
				t.Fatalf("%s code = %s, want invalid_input (%v)", tc.name, envelope.As(err).Code, err)
			}
			if dst.n.Load() > tc.streamCap {
				t.Fatalf("%s delivered %d bytes past cap %d", tc.name, dst.n.Load(), tc.streamCap)
			}
			_ = hostLink.Close()
			<-peerDone
		})
	}
}

func TestLocalClientEnforcesDownloadCaps(t *testing.T) {
	startRogueServer := func(t *testing.T, sendBytes int64) (string, func()) {
		t.Helper()
		dir, err := os.MkdirTemp("/tmp", "ds-ioscap-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		sockPath := filepath.Join(dir, "ios.sock")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			var req Request
			if err := readJSONFrame(conn, &req); err != nil {
				return
			}
			if err := writeJSONFrame(conn, Response{OK: true, Streaming: true}); err != nil {
				return
			}
			_ = writeRawChunks(conn, sendBytes)
		}()
		return sockPath, func() {
			_ = ln.Close()
			wg.Wait()
		}
	}

	t.Run("screenshot_rejects_over_cap", func(t *testing.T) {
		sockPath, stop := startRogueServer(t, MaxScreenshotBytes+1)
		defer stop()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, err := NewLocalClient(sockPath).Screenshot(ctx)
		if err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
			t.Fatalf("LocalClient.Screenshot = %v, want invalid_input", err)
		}
	})

	t.Run("logs_rejects_over_cap", func(t *testing.T) {
		sockPath, stop := startRogueServer(t, MaxLogsBytes+1)
		defer stop()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		var dst countingDiscard
		err := NewLocalClient(sockPath).Logs(ctx, Request{BundleID: "com.example.app"}, &dst)
		if err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
			t.Fatalf("LocalClient.Logs = %v, want invalid_input", err)
		}
		if dst.n.Load() > MaxLogsBytes {
			t.Fatalf("LocalClient.Logs delivered %d bytes past cap %d", dst.n.Load(), MaxLogsBytes)
		}
	})

	t.Run("logs_exact_cap_boundary_succeeds", func(t *testing.T) {
		sockPath, stop := startRogueServer(t, MaxLogsBytes)
		defer stop()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		var dst countingDiscard
		if err := NewLocalClient(sockPath).Logs(ctx, Request{BundleID: "com.example.app"}, &dst); err != nil {
			t.Fatalf("LocalClient.Logs at exact cap failed: %v", err)
		}
		if dst.n.Load() != MaxLogsBytes {
			t.Fatalf("LocalClient.Logs wrote %d bytes, want %d", dst.n.Load(), MaxLogsBytes)
		}
	})

	t.Run("pull_rejects_over_cap", func(t *testing.T) {
		sockPath, stop := startRogueServer(t, MaxPullFileBytes+1)
		defer stop()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		var dst countingDiscard
		_, err := NewLocalClient(sockPath).Pull(ctx, "com.example.app", "Documents/big.bin", &dst)
		if err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
			t.Fatalf("LocalClient.Pull = %v, want invalid_input", err)
		}
		if dst.n.Load() > MaxPullFileBytes {
			t.Fatalf("LocalClient.Pull delivered %d bytes past cap %d", dst.n.Load(), MaxPullFileBytes)
		}
	})
}

type fakeBoundsBackend struct {
	done           chan struct{}
	screenshotFn   func() ([]byte, error)
	pullFn         func(out io.Writer) (int64, error)
	stagingDirPath string
}

func (f *fakeBoundsBackend) LeaseID() string       { return "lease-bounds" }
func (f *fakeBoundsBackend) Fence() uint64         { return 1 }
func (f *fakeBoundsBackend) CheckActive() error    { return nil }
func (f *fakeBoundsBackend) Done() <-chan struct{} { return f.done }
func (f *fakeBoundsBackend) StagingDir() string    { return f.stagingDirPath }
func (f *fakeBoundsBackend) Info(context.Context) (DeviceInfo, error) {
	return DeviceInfo{Platform: "ios", DeviceKind: "simulator"}, nil
}
func (f *fakeBoundsBackend) Apps(context.Context) ([]AppInfo, error) { return nil, nil }
func (f *fakeBoundsBackend) Install(context.Context, string) error   { return nil }
func (f *fakeBoundsBackend) Uninstall(context.Context, string) error { return nil }
func (f *fakeBoundsBackend) Launch(context.Context, Request, io.Writer) (int, error) {
	return 1, nil
}
func (f *fakeBoundsBackend) Terminate(context.Context, string) error        { return nil }
func (f *fakeBoundsBackend) Logs(context.Context, Request, io.Writer) error { return nil }
func (f *fakeBoundsBackend) Screenshot(context.Context) ([]byte, error) {
	if f.screenshotFn != nil {
		return f.screenshotFn()
	}
	return []byte("png"), nil
}
func (f *fakeBoundsBackend) Pull(_ context.Context, _, _ string, out io.Writer) (int64, error) {
	if f.pullFn != nil {
		return f.pullFn(out)
	}
	return 0, nil
}
func (f *fakeBoundsBackend) Push(context.Context, string, string, io.Reader, int64) (int64, error) {
	return 0, nil
}

// The Host's screen is asked for exactly what the Caller asked, the relay's
// picture too.
func TestOpenScreenCarriesWhatIsAsked(t *testing.T) {
	clientLink, hostLink := newPipeLinkPair()
	defer clientLink.Close()
	defer hostLink.Close()
	got := make(chan tunnel.ScreenOpenRequest, 1)
	hs := ServeHostSession(&fakeBoundsBackend{done: make(chan struct{}), stagingDirPath: t.TempDir()}, hostLink, HostSessionOptions{
		Granted: func(tunnel.CapID) bool { return true }, AllowScreen: true, ScreenRights: "view",
		ScreenHandler: func(_ context.Context, lane *tunnel.ScreenLane) error { got <- lane.Asked; return nil },
	})
	defer hs.Close()
	rs := NewRemoteSession(nil, clientLink, RemoteSessionOptions{})
	defer rs.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	want := tunnel.ScreenOpenRequest{MaxSize: 1, MaxFPS: 2, VideoBitRate: 3, RelayMaxFPS: 4, RelayVideoBitRate: 5}
	lane, err := rs.OpenScreen(ctx, want)
	if err != nil {
		t.Fatal(err)
	}
	defer lane.Close()
	if asked := <-got; asked != want {
		t.Errorf("the Host was asked for %+v, want %+v", asked, want)
	}
}

func TestHostSessionEnforcesScreenshotAndPullCaps(t *testing.T) {
	newPair := func(t *testing.T, be *fakeBoundsBackend) (*HostSession, *RemoteSession, func()) {
		t.Helper()
		clientLink, hostLink := newPipeLinkPair()
		hs := ServeHostSession(be, hostLink, HostSessionOptions{
			Granted: func(tunnel.CapID) bool { return true },
		})
		rs := NewRemoteSession(nil, clientLink, RemoteSessionOptions{})
		return hs, rs, func() {
			_ = rs.Close()
			_ = hs.Close()
			_ = clientLink.Close()
			_ = hostLink.Close()
		}
	}

	t.Run("host_rejects_oversized_screenshot_before_streaming", func(t *testing.T) {
		be := &fakeBoundsBackend{
			done:           make(chan struct{}),
			stagingDirPath: t.TempDir(),
			screenshotFn: func() ([]byte, error) {
				return make([]byte, MaxScreenshotBytes+1), nil
			},
		}
		_, rs, cleanup := newPair(t, be)
		defer cleanup()

		// Use raw RoundTrip with countingDiscard to confirm host rejects BEFORE
		// streaming any chunks on the wire.
		var dst countingDiscard
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, err := rs.RoundTrip(ctx, Request{Op: OpScreenshot}, nil, 0, &dst)
		if err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
			t.Fatalf("Host OpScreenshot over cap = %v, want invalid_input", err)
		}
		if dst.n.Load() != 0 {
			t.Fatalf("Host streamed %d bytes for oversized screenshot before rejecting", dst.n.Load())
		}
	})

	t.Run("host_caps_oversized_pull_even_if_backend_ignores_write_error", func(t *testing.T) {
		var backendWriteErr atomic.Bool
		be := &fakeBoundsBackend{
			done:           make(chan struct{}),
			stagingDirPath: t.TempDir(),
			pullFn: func(out io.Writer) (int64, error) {
				chunk := make([]byte, 1<<20) // 1 MiB
				var total int64
				for i := 0; i < 257; i++ { // 257 MiB > MaxPullFileBytes (256 MiB)
					n, err := out.Write(chunk)
					total += int64(n)
					if err != nil {
						backendWriteErr.Store(true)
						// Deliberately return nil to verify HostSession still fails closed!
						return total, nil
					}
				}
				return total, nil
			},
		}
		_, rs, cleanup := newPair(t, be)
		defer cleanup()

		var dst countingDiscard
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, err := rs.Pull(ctx, "com.example.app", "Documents/huge.bin", &dst)
		if err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
			t.Fatalf("Host OpPull over cap = %v, want invalid_input", err)
		}
		if !backendWriteErr.Load() {
			t.Fatalf("expected Host limitedWriter to return cap error to Backend.Pull")
		}
		if dst.n.Load() > MaxPullFileBytes {
			t.Fatalf("Host delivered %d bytes past MaxPullFileBytes (%d)", dst.n.Load(), MaxPullFileBytes)
		}
	})

	t.Run("host_allows_valid_pull_within_cap", func(t *testing.T) {
		be := &fakeBoundsBackend{
			done:           make(chan struct{}),
			stagingDirPath: t.TempDir(),
			pullFn: func(out io.Writer) (int64, error) {
				n, err := out.Write([]byte("hello-pull"))
				return int64(n), err
			},
		}
		_, rs, cleanup := newPair(t, be)
		defer cleanup()

		var buf bytes.Buffer
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		n, err := rs.Pull(ctx, "com.example.app", "Documents/ok.txt", &buf)
		if err != nil {
			t.Fatalf("Host OpPull valid failed: %v", err)
		}
		if n != 10 || buf.String() != "hello-pull" {
			t.Fatalf("Host OpPull valid = (%d, %q), want (10, hello-pull)", n, buf.String())
		}
	})
}

// refusingStream is a stream whose Host answered and closed after the header
// and took of the request only the first few writes.
type refusingStream struct {
	tunnel.Stream
	answer bytes.Buffer
	takes  int
}

func (s *refusingStream) Read(p []byte) (int, error)  { return s.answer.Read(p) }
func (s *refusingStream) SetDeadline(time.Time) error { return nil }
func (s *refusingStream) Close() error                { return nil }
func (s *refusingStream) Write(p []byte) (int, error) {
	if s.takes == 0 {
		return 0, errors.New("stream canceled by remote")
	}
	s.takes--
	return len(p), nil
}

type refusingLink struct {
	tunnel.LeaseLink
	st *refusingStream
}

func (l refusingLink) OpenStream(context.Context, route.Class) (tunnel.Stream, error) {
	return l.st, nil
}

// A Host refuses as soon as it knows enough, which may be before it has the
// request or while an upload is on its way: the Caller hears why, not that a
// stream was canceled.
func TestARefusalBeforeTheEndOfTheRequestIsHeard(t *testing.T) {
	const streamHeader, frame = 1, 2 // writes
	for name, c := range map[string]struct {
		takes  int
		upload io.Reader
	}{
		"before the request": {takes: streamHeader},
		"inside the request": {takes: streamHeader + 1},
		"during the upload":  {takes: streamHeader + frame + 1, upload: bytes.NewReader(make([]byte, 3*StreamChunkBytes))},
	} {
		t.Run(name, func(t *testing.T) {
			st := &refusingStream{takes: c.takes}
			if err := writeJSONFrame(&st.answer, encodeErrorResponse(envelope.New(envelope.CodeGuardRefused, "not granted"))); err != nil {
				t.Fatal(err)
			}
			r := &RemoteSession{session: refusingLink{st: st}, ctx: t.Context()}
			_, err := r.RoundTrip(t.Context(), Request{Op: OpInstall}, c.upload, 0, nil)
			if envelope.As(err).Code != envelope.CodeGuardRefused {
				t.Fatalf("err = %v, want the Host's guard_refused", err)
			}
		})
	}

	// Without a refusal the failed write is what there is to say: a request that
	// did not arrive whole was not carried out, whatever else the Host answers.
	for name, answer := range map[string]*Response{"no answer": nil, "a yes": {OK: true}} {
		st := &refusingStream{takes: streamHeader}
		if answer != nil {
			if err := writeJSONFrame(&st.answer, *answer); err != nil {
				t.Fatal(err)
			}
		}
		r := &RemoteSession{session: refusingLink{st: st}, ctx: t.Context()}
		if _, err := r.RoundTrip(t.Context(), Request{Op: OpUninstall}, nil, 0, nil); err == nil || err.Error() != "stream canceled by remote" {
			t.Fatalf("%s: err = %v, want the failed write", name, err)
		}
	}
	// An upload that fails at its source waits for no answer.
	st := &refusingStream{takes: 100}
	_ = writeJSONFrame(&st.answer, encodeErrorResponse(envelope.New(envelope.CodeGuardRefused, "not granted")))
	r := &RemoteSession{session: refusingLink{st: st}, ctx: t.Context()}
	broken := errors.New("the file is gone")
	if _, err := r.RoundTrip(t.Context(), Request{Op: OpInstall}, iotest.ErrReader(broken), 0, nil); !errors.Is(err, broken) {
		t.Fatalf("err = %v, want the failure of the source", err)
	}
}
