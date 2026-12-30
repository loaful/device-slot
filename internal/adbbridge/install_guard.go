package adbbridge

import (
	"bytes"
	"encoding/binary"
	"io"

	"github.com/loaful/device-slot/internal/adbproto"
)

const (
	shellV2IDStdout = 1
	shellV2IDStderr = 2
	shellV2IDExit   = 3
	shellV2MaxID    = 5
	// shellV2MaxPacketLen bounds framed packet size so malformed non-v2 streams
	// fall back cleanly to raw passthrough instead of buffering unboundedly.
	shellV2MaxPacketLen = 4 * 1024 * 1024
)

var installRestrictedNeedle = []byte(adbproto.InstallUserRestrictedToken)

// installGuardStream wraps a host-side package-install device stream so that
// when the device emits INSTALL_FAILED_USER_RESTRICTED, a clear non-retryable
// diagnostic hint is appended before EOF (or as a properly framed shell_v2
// stderr packet immediately before kIdExit). All writes, closes, and
// half-closes delegate directly to inner, which remains registered in
// HostBridge.streams for immediate Phase-1 barrier revocation.
type installGuardStream struct {
	inner       io.ReadWriteCloser
	framedV2    bool
	passthrough bool

	tail     []byte
	detected bool
	injected bool

	// shell_v2 parser state
	hdrBuf   [5]byte
	hdrHave  int
	frameID  byte
	frameRem uint32
	pending  []byte
	eofSeen  bool
	eofErr   error
}

func wrapInstallGuardStream(inner io.ReadWriteCloser, framedV2 bool) io.ReadWriteCloser {
	return &installGuardStream{
		inner:    inner,
		framedV2: framedV2,
	}
}

func (s *installGuardStream) Write(p []byte) (int, error) { return s.inner.Write(p) }
func (s *installGuardStream) Close() error                { return s.inner.Close() }

// CloseWrite preserves client -> device half-close for piped abb_exec APK uploads.
func (s *installGuardStream) CloseWrite() error {
	if cw, ok := s.inner.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return s.inner.Close()
}

func (s *installGuardStream) scanChunk(chunk []byte) {
	if s.detected || len(chunk) == 0 {
		return
	}
	overlap := len(installRestrictedNeedle) - 1
	if len(s.tail) > 0 {
		window := make([]byte, 0, len(s.tail)+len(chunk))
		window = append(window, s.tail...)
		window = append(window, chunk...)
		if bytes.Contains(window, installRestrictedNeedle) {
			s.detected = true
			s.tail = nil
			return
		}
		if len(window) > overlap {
			s.tail = append(s.tail[:0], window[len(window)-overlap:]...)
		} else {
			s.tail = append(s.tail[:0], window...)
		}
		return
	}
	if bytes.Contains(chunk, installRestrictedNeedle) {
		s.detected = true
		return
	}
	if len(chunk) > overlap {
		s.tail = append(s.tail[:0], chunk[len(chunk)-overlap:]...)
	} else {
		s.tail = append(s.tail[:0], chunk...)
	}
}

func (s *installGuardStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(s.pending) > 0 {
		n := copy(p, s.pending)
		s.pending = s.pending[n:]
		return n, nil
	}
	if s.eofSeen {
		return 0, s.eofErr
	}
	if !s.framedV2 || s.passthrough {
		return s.readRaw(p)
	}
	return s.readFramedV2(p)
}

func (s *installGuardStream) readRaw(p []byte) (int, error) {
	n, err := s.inner.Read(p)
	if n > 0 {
		s.scanChunk(p[:n])
		if err == io.EOF {
			s.eofSeen = true
			s.eofErr = io.EOF
			if s.detected && !s.injected {
				s.injected = true
				s.pending = append(s.pending[:0], "\n"+adbproto.InstallUserRestrictedHint+"\n"...)
			}
			return n, nil
		}
		return n, err
	}
	if err == io.EOF && s.detected && !s.injected {
		s.injected = true
		s.eofSeen = true
		s.eofErr = io.EOF
		hint := []byte("\n" + adbproto.InstallUserRestrictedHint + "\n")
		copied := copy(p, hint)
		if copied < len(hint) {
			s.pending = append(s.pending[:0], hint[copied:]...)
		}
		return copied, nil
	}
	return 0, err
}

func (s *installGuardStream) readFramedV2(p []byte) (int, error) {
	var scratch [4096]byte
	for len(s.pending) == 0 {
		readBuf := scratch[:]
		if len(p) > len(readBuf) {
			readBuf = make([]byte, min(len(p), 32*1024))
		}
		n, err := s.inner.Read(readBuf)
		if n > 0 {
			s.consumeFramedV2(readBuf[:n])
		}
		if err != nil {
			if err == io.EOF {
				if s.hdrHave > 0 {
					s.pending = append(s.pending, s.hdrBuf[:s.hdrHave]...)
					s.hdrHave = 0
				}
				if s.detected && !s.injected {
					s.injected = true
					if s.passthrough {
						s.pending = append(s.pending, "\n"+adbproto.InstallUserRestrictedHint+"\n"...)
					} else {
						s.appendV2StderrHint()
					}
				}
			}
			s.eofSeen = true
			s.eofErr = err
			break
		}
	}
	if len(s.pending) > 0 {
		n := copy(p, s.pending)
		s.pending = s.pending[n:]
		return n, nil
	}
	return 0, s.eofErr
}

func (s *installGuardStream) consumeFramedV2(chunk []byte) {
	for len(chunk) > 0 {
		if s.passthrough {
			s.scanChunk(chunk)
			s.pending = append(s.pending, chunk...)
			return
		}
		if s.frameRem > 0 {
			take := min(len(chunk), int(s.frameRem))
			payload := chunk[:take]
			if s.frameID == shellV2IDStdout || s.frameID == shellV2IDStderr {
				s.scanChunk(payload)
			}
			s.pending = append(s.pending, payload...)
			s.frameRem -= uint32(take)
			chunk = chunk[take:]
			continue
		}
		need := 5 - s.hdrHave
		take := min(len(chunk), need)
		copy(s.hdrBuf[s.hdrHave:], chunk[:take])
		s.hdrHave += take
		chunk = chunk[take:]
		if s.hdrHave < 5 {
			return
		}
		id := s.hdrBuf[0]
		length := binary.LittleEndian.Uint32(s.hdrBuf[1:5])
		s.hdrHave = 0
		if id > shellV2MaxID || length > shellV2MaxPacketLen {
			s.passthrough = true
			s.scanChunk(s.hdrBuf[:])
			s.pending = append(s.pending, s.hdrBuf[:]...)
			continue
		}
		if id == shellV2IDExit && s.detected && !s.injected {
			s.injected = true
			s.appendV2StderrHint()
		}
		s.pending = append(s.pending, s.hdrBuf[:]...)
		s.frameID = id
		s.frameRem = length
	}
}

func (s *installGuardStream) appendV2StderrHint() {
	msg := []byte("\n" + adbproto.InstallUserRestrictedHint + "\n")
	var hdr [5]byte
	hdr[0] = shellV2IDStderr
	binary.LittleEndian.PutUint32(hdr[1:5], uint32(len(msg)))
	s.pending = append(s.pending, hdr[:]...)
	s.pending = append(s.pending, msg...)
}
