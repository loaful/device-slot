package cli

import (
	"maps"
	"net/http"
	"sync"

	"github.com/loaful/device-slot/internal/leaseconn"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/relayproto"
	"github.com/loaful/device-slot/internal/roomroute"
	"github.com/loaful/device-slot/internal/route"
	"github.com/loaful/device-slot/internal/tunnel"
)

// roomTransport makes the room connections of every lease of this process.
var roomTransport = relayproto.NewRoomTransport(nil, nil)

// leaseHook, when set, sees and edits the transport of every lease before it
// starts (tests).
var leaseHook func(*leaseconn.Config)

// openLease makes the transport of one lease, on either side: QUIC over the
// UDP routes its rounds find and the lease's room at the broker.
func openLease(cfg lend.LeaseConfig) (lend.Lease, error) { return openLeaseOver(cfg, roomTransport) }

// roomAhead is one connection for each of the room's sockets and one for a
// request that has to be made again.
const roomAhead = int(route.Classes) + 1

// openRelay is the lend.RelayOpener of this process: the lease's room sockets
// go out on connections that are made at once.
func openRelay(broker string) (lend.LeaseOpener, func()) {
	tr, drop := relayproto.ConnectAhead(roomTransport, broker, roomAhead)
	return func(cfg lend.LeaseConfig) (lend.Lease, error) { return openLeaseOver(cfg, tr) }, drop
}

// relayOpener is openRelay, or for a process that was given its own way to
// the broker (tests) that alone.
func (s cliServices) relayOpener() lend.RelayOpener {
	if s.brokerHTTPClient != nil {
		return func(string) (lend.LeaseOpener, func()) { return openLease, func() {} }
	}
	return openRelay
}

func openLeaseOver(cfg lend.LeaseConfig, tr http.RoundTripper) (lend.Lease, error) {
	if cfg.HTTPClient != nil && cfg.HTTPClient.Transport != nil {
		tr = cfg.HTTPClient.Transport
	}
	room, err := roomroute.New(cfg.Broker, tr, cfg.Secret, cfg.Caller)
	if err != nil {
		return nil, err
	}
	lc := leaseconn.Config{LeaseConfig: cfg, Room: room}
	if leaseHook != nil {
		leaseHook(&lc)
	}
	c, err := leaseconn.New(lc)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// borrowPathEvent is one chosen change of the route on stderr (zero-secret:
// path classes and closed enums only).
type borrowPathEvent struct {
	Event   string `json:"event"` // "borrow_path"
	LeaseID string `json:"lease_id"`
	Action  string `json:"action"` // "switched"
	Switch  string `json:"switch"` // upgrade, or severe: too much was lost
	Path    string `json:"path"`   // the path switched to
}

const (
	switchUpgrade = "upgrade"
	switchSevere  = "severe"
)

// borrowGovernorSummary counts the lease's chosen changes on borrow_ended.
type borrowGovernorSummary struct {
	Switched map[string]int `json:"switched,omitempty"`
}

// pathReporter turns the lease's link into borrow_path events, one for each
// change made by choice. An outage is none: its count is link.reconnects.
type pathReporter struct {
	leaseID string
	emit    func(any)
	links   chan lend.LinkStatus

	mu       sync.Mutex
	over     bool
	last     lend.LinkStatus
	switched map[string]int
}

func newPathReporter() *pathReporter {
	return &pathReporter{links: make(chan lend.LinkStatus, 64), switched: map[string]int{}}
}

// onLink serves lend.NegotiateParams.OnLink. It never waits for stderr: the
// counts are totals, so a later status makes up for one that found no room.
func (r *pathReporter) onLink(s lend.LinkStatus) {
	select {
	case r.links <- s:
	default:
	}
}

// run reports from the lease's start on path until done.
func (r *pathReporter) run(leaseID, path string, emit func(any), done <-chan struct{}) {
	r.leaseID, r.emit, r.last.Path = leaseID, emit, path
	for {
		select {
		case s := <-r.links:
			r.report(s)
		case <-done:
			return
		}
	}
}

// pathRank orders the paths, the best first.
var pathRank = map[string]int{
	string(tunnel.PathDirectLAN): 0, string(tunnel.PathDirectP2P): 0, string(tunnel.PathTurnUDP): 1, string(tunnel.PathRelay): 2,
}

func (r *pathReporter) report(s lend.LinkStatus) {
	r.mu.Lock()
	defer r.mu.Unlock()
	before := r.last
	r.last = s
	if r.over || s.Switches <= before.Switches {
		return
	}
	kind := switchSevere
	if pathRank[s.Path] < pathRank[before.Path] {
		kind = switchUpgrade
	}
	r.switched[kind]++
	r.emit(borrowPathEvent{Event: "borrow_path", LeaseID: r.leaseID, Action: "switched", Switch: kind, Path: s.Path})
}

// summary ends the reports. It is nil when nothing was switched.
func (r *pathReporter) summary() *borrowGovernorSummary {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.over = true
	if len(r.switched) == 0 {
		return nil
	}
	return &borrowGovernorSummary{Switched: maps.Clone(r.switched)}
}
