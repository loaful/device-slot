// Package route chooses, below QUIC, which network route carries the packets
// of one lease: a direct UDP path, a UDP path through the owner's TURN server,
// or sockets into the lease's room at the broker, one for each class of traffic
// that the lease has used. The QUIC sessions
// above never learn which one serves; they are only told that the path
// changed. Every route object is disposable: losing all of them costs time
// and nothing else.
//
// The package holds no sockets, no QUIC and no lease state. A Selector is a
// state machine over an injected clock, so whole leases run in simulated time.
package route

import "time"

// Class is the kind of traffic of a packet: one QUIC connection each.
type Class uint8

const (
	// Interactive carries control, input, shells and short calls.
	Interactive Class = iota
	// Picture carries the screen.
	Picture
	// Bulk carries transfers.
	Bulk

	// Classes counts the classes, and so the most sockets of a side in a room.
	Classes = 3
)

func (c Class) String() string {
	switch c {
	case Interactive:
		return "interactive"
	case Picture:
		return "picture"
	case Bulk:
		return "bulk"
	}
	return "unknown"
}

// Kind is a kind of route, in order of preference.
type Kind uint8

const (
	Direct Kind = iota
	TURN
	Relay
	// None is the kind of a lease without a route.
	None

	udpKinds = 2
)

func (k Kind) String() string {
	switch k {
	case Direct:
		return "direct"
	case TURN:
		return "turn"
	case Relay:
		return "relay"
	}
	return "none"
}

// slot names one socket of a side: a UDP route, or one lane of the room.
type slot uint8

const (
	slotRelay slot = udpKinds
	slots          = udpKinds + Classes
)

func laneSlot(c Class) slot { return slotRelay + slot(c) }

func (s slot) relay() bool { return s >= slotRelay }

// Link is one open socket. The selector never waits for it under its lock.
type Link interface {
	// Send writes one frame. A UDP link never blocks for long; a room socket
	// blocks while its peer is behind, until Close.
	Send(frame []byte) error
	// Close returns at once and ends a blocked Send.
	Close() error
}

// Way is one way a UDP link may reach the peer: a socket of this side and an
// address of the peer. The Selector only compares ways; nil is the settled one.
type Way interface {
	// Known says that the peer's address came from the peer itself, through its
	// candidates or an earlier way. Of any other, only a frame says that the peer
	// is there, and a frame can be copied.
	Known() bool
}

// UDPLink is a UDP route. It has one settled way, which Send uses, or none
// after this side's addresses changed: then Send drops what it is given.
type UDPLink interface {
	Link
	// Ask writes a ping on the settled way or, without one, on every way to an
	// address of the peer that this side knows.
	Ask(frame []byte) error
	// Answer writes one ping on w, settled or not.
	Answer(w Way, frame []byte) error
	// Settle makes w the way of Send, unless the link has given w up meanwhile,
	// and Seek leaves it with none. A link that can only ever have one way, over
	// a TURN allocation, keeps it.
	Settle(w Way) bool
	Seek()
}

// Mode restricts the routes of a lease.
type Mode uint8

const (
	// Auto uses every route.
	Auto Mode = iota
	// DirectOnly carries lease packets on the direct route alone. While that is
	// silent the interactive room socket carries sealed signals, never packets.
	DirectOnly
	// RelayOnly knows no UDP route.
	RelayOnly
)

// The rule of when a side asks, what counts as an answer, and what as silence.
const (
	pingAsked     = 50 * time.Millisecond  // between pings on UDP while asking or asked
	pingAskedRoom = 250 * time.Millisecond // the same in the room, since anything was sent
	pingIdle      = time.Second            // between pings of a serving route otherwise

	answerFor     = 500 * time.Millisecond // how long hearing an ask makes a frame an answer
	answerForRoom = time.Second

	silenceUDP    = 300 * time.Millisecond
	silenceRoom   = 600 * time.Millisecond  // at least; or one and a half round trips
	lapse         = 100 * time.Millisecond  // a side that did not run for longer was not listening
	flowGrace     = 5 * time.Second         // how long the peer's data in the room excuses its missing answer
	idleSilence   = 1300 * time.Millisecond // unheard for this long, an idle side asks
	guessRTT      = time.Second             // before a round trip was measured in the room
	askNew        = 15 * time.Second        // how long a side asks on a route that is new or better
	askAgain      = 15 * time.Second        // then once every so often
	askBurst      = time.Second             // for this long
	cleanFor      = time.Second             // a better route serves after answering this long
	lossLeave     = 25                      // percent lost that makes a live route suspect
	lossReturn    = 5                       // percent lost below which it may serve again
	redialAfter   = 250 * time.Millisecond  // after a failed dial
	pictureHold   = 800 * time.Millisecond  // how long a picture too big for the room waits: a stall of 650 ms is up to 790 ms of silence here, a ping before and after it and a round trip
	bothWaysFor   = 15 * time.Second        // how long interactive packets also go on the left route
	outageCounted = 2 * time.Second         // a silence this long is an outage, not a stall
	unansweredFor = 60 * time.Millisecond   // and 1.5 round trips: a connection heard nothing, acknowledgements wait 25 ms at most
	answersNow    = 75 * time.Millisecond   // since its last answer: an asked route works at this moment
	noAck         = 300                     // bytes: a longer packet is no mere acknowledgement, so one is owed for it
	nudges        = 3                       // resets for that, until the connection hears something
	seekFast      = time.Second             // how long a side that moved asks at the full rate
	pingSeek      = 200 * time.Millisecond  // between pings on every way after that
	answerApart   = 100 * time.Millisecond  // between two answers on a way that is not settled
)

const (
	maxWays    = 8               // ways not settled that a side answers on
	maxAnswers = 16              // and the answers it remembers for each
	lostFor    = 2 * time.Second // without an answer, a route that does not serve is looked for anew
	echoFor    = time.Minute     // after which a ping of the peer is echoed no more
)

// Windows of QUIC in the room, whose TCP already does congestion control.
var roomWindow = [Classes]int64{Interactive: 192 << 10, Picture: 192 << 10, Bulk: 4 << 20}
