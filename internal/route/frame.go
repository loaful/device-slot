package route

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"hash"
	"sync"
)

// A frame starts with a header:
//
//	0      10ttccah  type, class, "I ask", "I have heard you ask"
//	1..8   counter of the socket's frames in this direction
//	9..24  HMAC-SHA256 over the slot, the header and the body
//
// The first byte stays in 0x80..0xbf, clear of STUN and TURN ChannelData
// (RFC 7983). Nothing acts on an unauthenticated byte. That holds for the
// packets of a data frame, too: QUIC cannot tell a forged one before its
// handshake ends, and a route that spoils packets must not count as one that
// works. A signal is sealed with AES-256-GCM besides. A room message holds
// several packets, each behind its length.
const (
	frameBase byte = 0x80
	frameMask byte = 0xc0

	typeData   byte = 0
	typePing   byte = 1
	typeSignal byte = 2

	flagAsk   byte = 2
	flagHeard byte = 1

	counterEnd  = 9
	headerBytes = counterEnd + 16
	pingBytes   = 38

	// MaxPacket bounds one QUIC packet; Overhead is what a UDP route adds.
	MaxPacket = 1452
	Overhead  = headerBytes
	// maxMessage bounds one room message.
	maxMessage = 32 << 10
	// MaxSignal bounds one signal, which must fit a UDP frame.
	MaxSignal = 1100
)

const lossUnknown = 255

var errFrame = errors.New("route: bad frame")

// Keys authenticate the frames of one lease, one key per direction and use.
type Keys struct {
	sendMAC, recvMAC   *macPool
	sendSeal, recvSeal cipher.AEAD
}

// DeriveKeys derives both sides' keys from the lease secret both ends hold.
func DeriveKeys(secret []byte, caller bool) (*Keys, error) {
	if len(secret) < 32 {
		return nil, errors.New("route: lease secret too short")
	}
	key := func(use string) []byte {
		k, err := hkdf.Expand(sha256.New, secret, "device-slot route "+use, 32)
		if err != nil {
			panic(err) // fixed, valid length
		}
		return k
	}
	seal := func(use string) cipher.AEAD {
		b, err := aes.NewCipher(key(use))
		if err != nil {
			panic(err)
		}
		a, err := cipher.NewGCM(b)
		if err != nil {
			panic(err)
		}
		return a
	}
	out, in := "host", "caller"
	if caller {
		out, in = in, out
	}
	return &Keys{
		sendMAC: newMACPool(key("mac " + out)), recvMAC: newMACPool(key("mac " + in)),
		sendSeal: seal("signal " + out), recvSeal: seal("signal " + in),
	}, nil
}

type macPool struct{ p sync.Pool }

func newMACPool(key []byte) *macPool {
	return &macPool{sync.Pool{New: func() any { return hmac.New(sha256.New, key) }}}
}

func (m *macPool) sum(out *[sha256.Size]byte, s slot, head, body []byte) {
	h := m.p.Get().(hash.Hash)
	h.Reset()
	h.Write([]byte{byte(s)})
	h.Write(head)
	h.Write(body)
	h.Sum(out[:0])
	m.p.Put(h)
}

type header struct {
	typ        byte
	class      Class
	ask, heard bool
	counter    uint64
}

// putHeader writes h for slot s into b[:headerBytes]. The rest of b is the
// frame's body.
func (k *Keys) putHeader(b []byte, s slot, h header) {
	b[0] = frameBase | h.typ<<4 | byte(h.class)<<2
	if h.ask {
		b[0] |= flagAsk
	}
	if h.heard {
		b[0] |= flagHeard
	}
	binary.BigEndian.PutUint64(b[1:], h.counter)
	var sum [sha256.Size]byte
	k.sendMAC.sum(&sum, s, b[:counterEnd], b[headerBytes:])
	copy(b[counterEnd:headerBytes], sum[:])
}

// open authenticates a frame that arrived on slot s and returns its header
// and body. The interactive socket of the room also carries the packets of
// another class, until that has a socket of its own.
func (k *Keys) open(s slot, b []byte) (header, []byte, error) {
	if len(b) < headerBytes || b[0]&frameMask != frameBase {
		return header{}, nil, errFrame
	}
	h := header{typ: b[0] >> 4 & 3, class: Class(b[0] >> 2 & 3), ask: b[0]&flagAsk != 0, heard: b[0]&flagHeard != 0, counter: binary.BigEndian.Uint64(b[1:])}
	body := b[headerBytes:]
	if h.class >= Classes || h.typ > typeSignal || s.relay() && laneSlot(h.class) != s && (s != slotRelay || h.typ != typeData) {
		return header{}, nil, errFrame
	}
	var sum [sha256.Size]byte
	k.recvMAC.sum(&sum, s, b[:counterEnd], body)
	if !hmac.Equal(sum[:headerBytes-counterEnd], b[counterEnd:headerBytes]) {
		return header{}, nil, errFrame
	}
	return h, body, nil
}

// nonce never repeats under one key: a slot's counter only grows.
func nonce(s slot, counter uint64) []byte {
	n := make([]byte, 12)
	n[0] = byte(s)
	binary.BigEndian.PutUint64(n[4:], counter)
	return n
}

func (k *Keys) sealSignal(s slot, counter uint64, msg []byte) []byte {
	return k.sendSeal.Seal(nil, nonce(s, counter), msg, nil)
}

func (k *Keys) openSignal(s slot, counter uint64, body []byte) ([]byte, error) {
	return k.recvSeal.Open(nil, nonce(s, counter), body, nil)
}

// ageSuspect is above every limit.
const ageSuspect = 60000

// ping is what a side says about itself, on whichever socket carries it.
type ping struct {
	n       uint32          // number of this statement, over all sockets
	seq     uint32          // the Caller's choice counter, or the newest the Host took
	serving Kind            // what the sender uses; from the Caller, its choice
	loss    [udpKinds]uint8 // percent the sender misses, or lossUnknown
	// ages is how long the sender has gone without an answer it asked for, or
	// ageSuspect when that is too long for it, and joins how often it came in
	// anew, on every socket.
	ages  [slots]uint16 // milliseconds
	joins [slots]uint8
	// sent and echo measure the round trip of the socket that carries this
	// ping, in microseconds of the clock of whoever wrote them; hold is how
	// long the sender kept the echoed ping.
	sent, echo, hold uint32
}

func (p *ping) append(b []byte) []byte {
	b = binary.BigEndian.AppendUint32(b, p.n)
	b = binary.BigEndian.AppendUint32(b, p.seq)
	b = append(b, byte(p.serving))
	b = append(b, p.loss[:]...)
	for _, a := range p.ages {
		b = binary.BigEndian.AppendUint16(b, a)
	}
	b = append(b, p.joins[:]...)
	b = binary.BigEndian.AppendUint32(b, p.sent)
	b = binary.BigEndian.AppendUint32(b, p.echo)
	return binary.BigEndian.AppendUint32(b, p.hold)
}

func parsePing(b []byte) (p ping, err error) {
	if len(b) != pingBytes {
		return p, errFrame
	}
	u32 := func() uint32 { v := binary.BigEndian.Uint32(b); b = b[4:]; return v }
	p.n, p.seq = u32(), u32()
	p.serving = Kind(b[0])
	if p.serving > None {
		return p, errFrame
	}
	b = b[1:]
	b = b[copy(p.loss[:], b):]
	for i := range p.ages {
		p.ages[i] = binary.BigEndian.Uint16(b)
		b = b[2:]
	}
	b = b[copy(p.joins[:], b):]
	p.sent, p.echo, p.hold = u32(), u32(), u32()
	return p, nil
}

// packets calls each with every packet of a data frame's body.
func packets(s slot, body []byte, each func([]byte)) error {
	if !s.relay() {
		if len(body) > 0 {
			each(body)
		}
		return nil
	}
	for len(body) > 0 {
		if len(body) < 2 {
			return errFrame
		}
		n := int(binary.BigEndian.Uint16(body))
		if n == 0 || len(body) < 2+n {
			return errFrame
		}
		each(body[2 : 2+n])
		body = body[2+n:]
	}
	return nil
}
