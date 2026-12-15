package tunnel

import (
	"encoding/binary"
	"io"

	"github.com/loaful/device-slot/internal/envelope"
)

// StreamKind is the typed class of one logical stream (v0.9.0 spec §4).
type StreamKind uint8

const (
	StreamData         StreamKind = 1
	StreamScreenVideo  StreamKind = 2
	StreamScreenInput  StreamKind = 3
	StreamCtlExpedited StreamKind = 4
)

// StreamDir is the direction a stream was opened in.
type StreamDir uint8

const (
	DirCallerToHost StreamDir = 1
	DirHostToCaller StreamDir = 2
)

// StreamHeader opens every logical stream on either carrier, inside its
// encryption: the epoch it belongs to, a per-opener id, the capability it
// asks for, its kind, and its direction. The acceptor routes on it and
// refuses any capability the ticket does not grant before a driver sees a
// byte (default-deny).
type StreamHeader struct {
	Epoch  uint64
	OpenID uint64
	Cap    CapID
	Kind   StreamKind
	Dir    StreamDir
}

const (
	streamHeaderMagic0  = 'd'
	streamHeaderMagic1  = 's'
	streamHeaderVersion = 1
	maxStreamHeaderCap  = 32
)

func (h StreamHeader) validate() error {
	if !ValidCapID(h.Cap) {
		return envelope.New(envelope.CodeGuardRefused, "stream names an unknown capability")
	}
	switch h.Kind {
	case StreamData, StreamScreenVideo, StreamScreenInput, StreamCtlExpedited:
	default:
		return envelope.New(envelope.CodeGuardRefused, "stream names an unknown kind")
	}
	if h.Dir != DirCallerToHost && h.Dir != DirHostToCaller {
		return envelope.New(envelope.CodeGuardRefused, "stream names an unknown direction")
	}
	if h.Epoch == 0 {
		return envelope.New(envelope.CodeGuardRefused, "stream names no epoch")
	}
	return nil
}

// AppendStreamHeader appends the canonical encoding of h.
func AppendStreamHeader(b []byte, h StreamHeader) ([]byte, error) {
	if err := h.validate(); err != nil {
		return nil, err
	}
	b = append(b, streamHeaderMagic0, streamHeaderMagic1, streamHeaderVersion, byte(h.Kind), byte(h.Dir), byte(len(h.Cap)))
	b = append(b, h.Cap...)
	b = binary.BigEndian.AppendUint64(b, h.Epoch)
	b = binary.BigEndian.AppendUint64(b, h.OpenID)
	return b, nil
}

// WriteStreamHeader writes h as the first bytes of a stream.
func WriteStreamHeader(w io.Writer, h StreamHeader) error {
	b, err := AppendStreamHeader(nil, h)
	if err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}

// ReadStreamHeader reads and validates the header that opens a stream.
func ReadStreamHeader(r io.Reader) (StreamHeader, error) {
	var fixed [6]byte
	if _, err := io.ReadFull(r, fixed[:]); err != nil {
		return StreamHeader{}, err
	}
	if fixed[0] != streamHeaderMagic0 || fixed[1] != streamHeaderMagic1 || fixed[2] != streamHeaderVersion {
		return StreamHeader{}, envelope.New(envelope.CodeGuardRefused, "stream does not open with a v1 stream header")
	}
	n := int(fixed[5])
	if n == 0 || n > maxStreamHeaderCap {
		return StreamHeader{}, envelope.New(envelope.CodeGuardRefused, "stream header capability length %d out of range", n)
	}
	rest := make([]byte, n+16)
	if _, err := io.ReadFull(r, rest); err != nil {
		return StreamHeader{}, err
	}
	h := StreamHeader{
		Kind:   StreamKind(fixed[3]),
		Dir:    StreamDir(fixed[4]),
		Cap:    CapID(rest[:n]),
		Epoch:  binary.BigEndian.Uint64(rest[n:]),
		OpenID: binary.BigEndian.Uint64(rest[n+8:]),
	}
	if err := h.validate(); err != nil {
		return StreamHeader{}, err
	}
	return h, nil
}
