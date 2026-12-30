package adbbridge

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
)

type chunkedMockStream struct {
	chunks      [][]byte
	idx         int
	eofWithLast bool
	closedWrite bool
	closed      bool
	written     bytes.Buffer
}

func (m *chunkedMockStream) Read(p []byte) (int, error) {
	if m.idx >= len(m.chunks) {
		return 0, io.EOF
	}
	cur := m.chunks[m.idx]
	n := copy(p, cur)
	if n < len(cur) {
		m.chunks[m.idx] = cur[n:]
		return n, nil
	}
	m.idx++
	if m.eofWithLast && m.idx >= len(m.chunks) {
		return n, io.EOF
	}
	return n, nil
}

func (m *chunkedMockStream) Write(p []byte) (int, error) { return m.written.Write(p) }
func (m *chunkedMockStream) Close() error                { m.closed = true; return nil }
func (m *chunkedMockStream) CloseWrite() error           { m.closedWrite = true; return nil }

func makeShellV2Frame(id byte, payload []byte) []byte {
	out := make([]byte, 5+len(payload))
	out[0] = id
	binary.LittleEndian.PutUint32(out[1:5], uint32(len(payload)))
	copy(out[5:], payload)
	return out
}

type parsedV2Frame struct {
	id      byte
	payload []byte
}

func parseAllShellV2Frames(t *testing.T, raw []byte) []parsedV2Frame {
	t.Helper()
	var frames []parsedV2Frame
	for len(raw) > 0 {
		if len(raw) < 5 {
			t.Fatalf("truncated shell_v2 frame header: %d trailing bytes", len(raw))
		}
		id := raw[0]
		ln := binary.LittleEndian.Uint32(raw[1:5])
		raw = raw[5:]
		if uint32(len(raw)) < ln {
			t.Fatalf("truncated shell_v2 payload: want %d got %d", ln, len(raw))
		}
		frames = append(frames, parsedV2Frame{id: id, payload: append([]byte(nil), raw[:ln]...)})
		raw = raw[ln:]
	}
	return frames
}

func splitIntoByteChunks(b []byte) [][]byte {
	chunks := make([][]byte, 0, len(b))
	for i := range b {
		chunks = append(chunks, []byte{b[i]})
	}
	return chunks
}

func TestInstallGuardStreamRaw(t *testing.T) {
	t.Run("detects across 1-byte chunks and injects hint before EOF", func(t *testing.T) {
		msg := "Failure [INSTALL_FAILED_USER_RESTRICTED: Install canceled by user]\n"
		mock := &chunkedMockStream{chunks: splitIntoByteChunks([]byte(msg))}
		s := wrapInstallGuardStream(mock, false)

		var out bytes.Buffer
		buf := make([]byte, 3)
		for {
			n, err := s.Read(buf)
			if n > 0 {
				out.Write(buf[:n])
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("unexpected read err: %v", err)
			}
		}
		got := out.String()
		if !strings.HasPrefix(got, msg) {
			t.Fatalf("original output mutated: %q", got)
		}
		if !strings.Contains(got, adbproto.InstallUserRestrictedHint) {
			t.Fatalf("expected non-retryable hint in output, got %q", got)
		}
		if err := s.(interface{ CloseWrite() error }).CloseWrite(); err != nil || !mock.closedWrite {
			t.Fatalf("expected CloseWrite delegation")
		}
	})

	t.Run("handles n>0 with io.EOF on final read", func(t *testing.T) {
		msg := "Failure [INSTALL_FAILED_USER_RESTRICTED]\n"
		mock := &chunkedMockStream{chunks: [][]byte{[]byte(msg)}, eofWithLast: true}
		s := wrapInstallGuardStream(mock, false)
		got, err := io.ReadAll(s)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if !strings.Contains(string(got), adbproto.InstallUserRestrictedHint) {
			t.Fatalf("expected hint when inner returns (n, io.EOF), got %q", string(got))
		}
	})

	t.Run("normal install output untouched", func(t *testing.T) {
		msg := "Success\n"
		mock := &chunkedMockStream{chunks: [][]byte{[]byte(msg)}}
		s := wrapInstallGuardStream(mock, false)
		got, err := io.ReadAll(s)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if string(got) != msg {
			t.Fatalf("got %q, want %q", string(got), msg)
		}
	})
}

func TestInstallGuardStreamShellV2(t *testing.T) {
	t.Run("injects stderr frame before kIdExit across split frames and 1-byte reads", func(t *testing.T) {
		var wire bytes.Buffer
		// Split the token across TWO separate shell_v2 stdout frames.
		wire.Write(makeShellV2Frame(shellV2IDStdout, []byte("Failure [INSTALL_FAILED_USER_")))
		wire.Write(makeShellV2Frame(shellV2IDStdout, []byte("RESTRICTED: Install canceled]\n")))
		wire.Write(makeShellV2Frame(shellV2IDExit, []byte{1}))

		mock := &chunkedMockStream{chunks: splitIntoByteChunks(wire.Bytes())}
		s := wrapInstallGuardStream(mock, true)
		var out bytes.Buffer
		buf := make([]byte, 7)
		for {
			n, err := s.Read(buf)
			if n > 0 {
				out.Write(buf[:n])
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
		}

		frames := parseAllShellV2Frames(t, out.Bytes())
		if len(frames) != 4 {
			t.Fatalf("got %d frames, want 4 (2 stdout + injected stderr + exit): %+v", len(frames), frames)
		}
		if frames[2].id != shellV2IDStderr || !strings.Contains(string(frames[2].payload), adbproto.InstallUserRestrictedHint) {
			t.Fatalf("frame[2] should be injected stderr hint, got id=%d payload=%q", frames[2].id, string(frames[2].payload))
		}
		if frames[3].id != shellV2IDExit || len(frames[3].payload) != 1 || frames[3].payload[0] != 1 {
			t.Fatalf("frame[3] should preserve exit code 1, got id=%d payload=%v", frames[3].id, frames[3].payload)
		}
	})

	t.Run("normal v2 install untouched", func(t *testing.T) {
		var wire bytes.Buffer
		wire.Write(makeShellV2Frame(shellV2IDStdout, []byte("Success\n")))
		wire.Write(makeShellV2Frame(shellV2IDExit, []byte{0}))
		mock := &chunkedMockStream{chunks: [][]byte{wire.Bytes()}}
		s := wrapInstallGuardStream(mock, true)
		got, err := io.ReadAll(s)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if !bytes.Equal(got, wire.Bytes()) {
			t.Fatalf("normal v2 stream was modified")
		}
	})

	t.Run("malformed non-v2 header falls back cleanly to raw passthrough", func(t *testing.T) {
		rawMsg := "Failure [INSTALL_FAILED_USER_RESTRICTED]\n"
		// Starts with ASCII 'F' (0x46 > shellV2MaxID) -> passthrough.
		mock := &chunkedMockStream{chunks: [][]byte{[]byte(rawMsg)}}
		s := wrapInstallGuardStream(mock, true)
		got, err := io.ReadAll(s)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if !strings.HasPrefix(string(got), rawMsg) || !strings.Contains(string(got), adbproto.InstallUserRestrictedHint) {
			t.Fatalf("passthrough fallback failed: %q", string(got))
		}
	})
}

func TestHostBridgeInstallGuardAndOpenHostShellIsolation(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				req1, err := adbproto.ReadMessage(conn)
				if err != nil || !strings.HasPrefix(req1, "host:tport:serial:") {
					return
				}
				_ = adbproto.WriteOKAYTransport(conn, 9)
				req2, err := adbproto.ReadMessage(conn)
				if err != nil {
					return
				}
				_ = adbproto.WriteOKAY(conn)
				_, _ = conn.Write([]byte("Failure [INSTALL_FAILED_USER_RESTRICTED: blocked]\n"))
				_ = req2
			}(c)
		}
	}()

	now := time.Now()
	b, err := New(Config{
		Meta: LeaseMeta{
			LeaseID:   "sl-inst-1",
			Serial:    "SER-INST-1",
			Fence:     1,
			Profile:   adbproto.ProfileFull,
			ExpiresAt: now.Add(5 * time.Minute),
		},
		Policy: adbproto.Policy{
			Profile:                   adbproto.ProfileFull,
			DenyUnboundedLogcat:       true,
			InspectInstallRestriction: true,
		},
		DialUpstream: func(ctx context.Context) (net.Conn, error) {
			return net.Dial("tcp", ln.Addr().String())
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Revoke(envelope.CodePreempted)

	// Caller-facing package install gets wrapped with the hint.
	st, err := b.OpenService(context.Background(), "abb_exec:package\x00install\x00-S\x0010")
	if err != nil {
		t.Fatalf("OpenService install: %v", err)
	}
	got, err := io.ReadAll(st)
	_ = st.Close()
	if err != nil {
		t.Fatalf("ReadAll install: %v", err)
	}
	if !strings.Contains(string(got), adbproto.InstallUserRestrictedHint) {
		t.Fatalf("expected hint on caller-facing install stream, got %q", string(got))
	}

	// Host-internal shell stream must NOT be wrapped even if command looks like pm install.
	hst, err := b.OpenHostShell(context.Background(), "pm install /tmp/internal.apk")
	if err != nil {
		t.Fatalf("OpenHostShell: %v", err)
	}
	hgot, err := io.ReadAll(hst)
	_ = hst.Close()
	if err != nil {
		t.Fatalf("ReadAll host shell: %v", err)
	}
	if strings.Contains(string(hgot), adbproto.InstallUserRestrictedHint) {
		t.Fatalf("OpenHostShell must not inject caller install hint, got %q", string(hgot))
	}
}
