package tunnel

import (
	"io"

	"github.com/loaful/device-slot/internal/envelope"
)

// StreamDir is the direction a stream was opened in.
type StreamDir uint8

const (
	DirCallerToHost StreamDir = 1
	DirHostToCaller StreamDir = 2
)

// StreamHeader opens every stream of a lease but the control stream: the
// capability it asks for, and its direction. The acceptor routes on it and
// refuses a capability the ticket does not grant before a driver sees a byte.
type StreamHeader struct {
	Cap CapID
	Dir StreamDir
}

const (
	streamHeaderMagic0  = 'd'
	streamHeaderMagic1  = 's'
	streamHeaderVersion = 2
	maxStreamHeaderCap  = 32
)

func (h StreamHeader) validate() error {
	if !ValidCapID(h.Cap) {
		return envelope.New(envelope.CodeGuardRefused, "stream names an unknown capability")
	}
	if h.Dir != DirCallerToHost && h.Dir != DirHostToCaller {
		return envelope.New(envelope.CodeGuardRefused, "stream names an unknown direction")
	}
	return nil
}

// AppendStreamHeader appends the encoding of h.
func AppendStreamHeader(b []byte, h StreamHeader) ([]byte, error) {
	if err := h.validate(); err != nil {
		return nil, err
	}
	b = append(b, streamHeaderMagic0, streamHeaderMagic1, streamHeaderVersion, byte(h.Dir), byte(len(h.Cap)))
	return append(b, h.Cap...), nil
}

// ReadStreamHeader reads and validates the header that opens a stream.
func ReadStreamHeader(r io.Reader) (StreamHeader, error) {
	var fixed [5]byte
	if _, err := io.ReadFull(r, fixed[:]); err != nil {
		return StreamHeader{}, err
	}
	if fixed[0] != streamHeaderMagic0 || fixed[1] != streamHeaderMagic1 || fixed[2] != streamHeaderVersion {
		return StreamHeader{}, envelope.New(envelope.CodeGuardRefused, "stream does not open with a v%d stream header", streamHeaderVersion)
	}
	n := int(fixed[4])
	if n == 0 || n > maxStreamHeaderCap {
		return StreamHeader{}, envelope.New(envelope.CodeGuardRefused, "stream header capability length %d out of range", n)
	}
	name := make([]byte, n)
	if _, err := io.ReadFull(r, name); err != nil {
		return StreamHeader{}, err
	}
	h := StreamHeader{Dir: StreamDir(fixed[3]), Cap: CapID(name)}
	return h, h.validate()
}
