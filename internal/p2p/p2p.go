package p2p

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/stun/v4"

	"github.com/loaful/device-slot/internal/envelope"
	_ "github.com/loaful/device-slot/internal/envscrub"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/tunnel"
)

const (
	iceMaxBindingRequests     uint16 = 7
	iceCheckInterval                 = 200 * time.Millisecond
	iceLastAnswer                    = 300 * time.Millisecond // to the last check of a pair
	iceKeepaliveInterval             = 2 * time.Second
	iceRelayAcceptanceMinWait        = 2 * time.Second // S2 = Single-pass (pion default)
	hostWaveSettleDelay              = 50 * time.Millisecond
	sendCandidatesWriteCap           = 3 * time.Second
)

// Provider implements lend.DirectProvider with pion/ice v4: it finds UDP
// routes and pins each to its sockets. What the routes carry is not its
// business.
type Provider struct {
	// NetFactory optionally overrides FilteredNet creation for hermetic tests
	// (e.g., loopback or deterministic loss/RTT virtual transport.Net).
	// Production code leaves NetFactory nil.
	NetFactory func(cfg FilteredNetConfig) *FilteredNet
	// AllowLoopbackForTest permits 127.0.0.0/8 candidates in hermetic loopback
	// tests ONLY. Production callers always leave this false.
	AllowLoopbackForTest bool
	// ICECheckIntervalOverride is a test-only override of the time between
	// checks. Production leaves it zero.
	ICECheckIntervalOverride time.Duration
	// OnFilteredNetCreated is an optional test observer hook invoked strictly
	// after the Pre-Grant gate passes and FilteredNet is constructed.
	OnFilteredNetCreated func(role string, fn *FilteredNet)
	// OnICEAgentCreated is an optional test observer invoked after the ICE
	// agent is created behind the Pre-Grant gate.
	OnICEAgentCreated func(role string, agent *ice.Agent)
	// OnPairSelected is an optional test observer invoked immediately after ICE
	// selects a pair, pins the local socket, and registers the pair-change
	// callback.
	OnPairSelected func(role string, agent *ice.Agent, pair *ice.CandidatePair)
	// OnSelectedPairChangeObserved is an optional test observer invoked inside
	// the production OnSelectedCandidatePairChange callback with whether the
	// callback aborted the connection.
	OnSelectedPairChangeObserved func(role string, local, remote ice.Candidate, aborted bool)
	// OnAttemptMetrics is an optional observer invoked at the end of a direct
	// attempt with zero-secret phase timings, candidate counts, and failure kind.
	OnAttemptMetrics func(role string, m DirectAttemptMetrics)
}

var _ lend.DirectProvider = (*Provider)(nil)

// NewProvider returns the production provider.
func NewProvider() *Provider {
	return &Provider{}
}

func (pr *Provider) checkInterval() time.Duration {
	if pr.ICECheckIntervalOverride > 0 {
		return pr.ICECheckIntervalOverride
	}
	return iceCheckInterval
}

func (pr *Provider) buildFilteredNet(ctx context.Context, role string, stunHost string, stunPort int, stunTimeout time.Duration, turnHost string, turnPort int) *FilteredNet {
	cfg := FilteredNetConfig{
		Context:           ctx,
		AllowLoopback:     pr.AllowLoopbackForTest,
		STUNHost:          stunHost,
		STUNPort:          stunPort,
		STUNGatherTimeout: stunTimeout,
		TURNHost:          turnHost,
		TURNPort:          turnPort,
	}
	var fn *FilteredNet
	if pr.NetFactory != nil {
		fn = pr.NetFactory(cfg)
	} else {
		fn = NewFilteredNet(cfg)
	}
	if pr.OnFilteredNetCreated != nil {
		pr.OnFilteredNetCreated(role, fn)
	}
	return fn
}

// LocalInterfaces returns a digest of the eligible local addresses a
// direct candidate would gather from (FilteredNet's selection), "" when
// there is none. The lease's transport compares it with the last one to
// notice a new address. Post-Grant only and never
// under forced relay; it opens no socket, and only the digest leaves.
func (pr *Provider) LocalInterfaces(token lend.GrantedPath) (string, error) {
	if !token.Valid() {
		return "", envelope.New(envelope.CodeApprovalBindingFailed, "interface enumeration requires a valid post-Accept GrantedPath token")
	}
	if token.EffectiveTransport() == lend.TransportRelay {
		return "", envelope.New(envelope.CodeGuardRefused, "forced relay forbids interface enumeration")
	}
	cfg := FilteredNetConfig{Context: context.Background(), AllowLoopback: pr.AllowLoopbackForTest}
	var fn *FilteredNet
	if pr.NetFactory != nil {
		fn = pr.NetFactory(cfg)
	} else {
		fn = NewFilteredNet(cfg)
	}
	defer fn.CloseAll()
	ifs, err := fn.Interfaces()
	if err != nil {
		return "", err
	}
	var addrs []string
	for _, ifc := range ifs {
		as, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range as {
			if t := addrToken(ifc.Name, a.String()); t != "" {
				addrs = append(addrs, t)
			}
		}
	}
	slices.Sort(addrs)
	return strings.Join(addrs, ","), nil
}

// addrToken is the digest entry of one address, with the interface and the
// prefix it is on.
func addrToken(ifname, cidr string) string {
	p, err := netip.ParsePrefix(cidr)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256([]byte(ifname + "/" + p.String()))
	return hex.EncodeToString(sum[:8])
}

// newGrantedICEAgent is the SINGLE constructor in internal/p2p for ICE agents
// and lease UDP sockets (spec §3). It requires a valid, unforgeable post-Accept
// lend.GrantedPath token whose EffectiveTransport != relay.
func (pr *Provider) newGrantedICEAgent(
	ctx context.Context,
	token lend.GrantedPath,
	wantRole string,
	stunURI string,
	stunGatherTimeout time.Duration,
	turnURI string,
	turnCred lend.TURNCredentialProvider,
	ticketExpiresAtUnix int64,
	nowFn func() time.Time,
	class lend.PathClass,
) (*ice.Agent, *FilteredNet, bool, bool, error) {
	if !token.Valid() {
		return nil, nil, false, false, envelope.New(envelope.CodeApprovalBindingFailed, "direct ICE requires a valid post-Accept GrantedPath token")
	}
	if token.Role() != wantRole {
		return nil, nil, false, false, envelope.New(envelope.CodeApprovalBindingFailed, "GrantedPath role %q does not match %q", token.Role(), wantRole)
	}
	if token.EffectiveTransport() == lend.TransportRelay {
		return nil, nil, false, false, envelope.New(envelope.CodeGuardRefused, "forced relay forbids constructing direct ICE")
	}

	var (
		stunHost    string
		stunPort    int
		turnHost    string
		turnPort    int
		iceURLs     []*stun.URI
		stunEnabled bool
		turnEnabled bool
	)
	if token.EffectiveSTUN() && stunURI != "" {
		h, port, err := lend.ParseSTUNHostPort(stunURI)
		if err != nil {
			return nil, nil, false, false, err
		}
		parsed, err := stun.ParseURI(fmt.Sprintf("stun:%s:%d", h, port))
		if err != nil {
			return nil, nil, false, false, envelope.New(envelope.CodeInvalidInput, "invalid local STUN URI")
		}
		stunHost = h
		stunPort = port
		iceURLs = append(iceURLs, parsed)
		stunEnabled = true
	}
	// Owner-only TURN/UDP relay gathering (spec §1 D4, S1=A, S2=Single-pass):
	// strictly gated to host role + effective auto transport + configured TURN
	// URI and credential provider. Forced direct and Caller never invoke
	// turnCred or allocate TURN.
	if wantRole == "host" && token.EffectiveTransport() == lend.TransportAuto && turnURI != "" && turnCred != nil && class != lend.ClassDirect {
		h, port, err := lend.ParseTURNHostPort(turnURI)
		if err != nil {
			return nil, nil, false, false, err
		}
		now := time.Now()
		if nowFn != nil {
			now = nowFn()
		}
		credTTL := lend.ComputeTURNCredentialTTL(ticketExpiresAtUnix, now)
		cred, err := turnCred(now, credTTL)
		if err != nil {
			return nil, nil, false, false, err
		}
		if cred.Username == "" || cred.Password == "" {
			return nil, nil, false, false, envelope.New(envelope.CodeInvalidInput, "derived TURN credential missing username or password")
		}
		turnHost = h
		turnPort = port
		iceURLs = append(iceURLs, &stun.URI{
			Scheme:   stun.SchemeTypeTURN,
			Host:     h,
			Port:     port,
			Proto:    stun.ProtoTypeUDP,
			Username: cred.Username,
			Password: cred.Password,
		})
		turnEnabled = true
	}

	if wantRole == "host" && class == lend.ClassTURN && !turnEnabled {
		// Before any socket: this owner has no TURN server.
		return nil, nil, false, false, &lend.DirectFallbackError{Reason: tunnel.FallbackTURNUnreachable,
			Err: envelope.New(envelope.CodeSlotOffline, "no owner TURN/UDP for a TURN candidate")}
	}
	if stunGatherTimeout <= 0 {
		stunGatherTimeout = lend.DefaultSTUNGatherTimeout
	}
	fnet := pr.buildFilteredNet(ctx, wantRole, stunHost, stunPort, stunGatherTimeout, turnHost, turnPort)

	candTypes := []ice.CandidateType{ice.CandidateTypeHost}
	if stunEnabled {
		candTypes = append(candTypes, ice.CandidateTypeServerReflexive)
	}
	if turnEnabled {
		candTypes = append(candTypes, ice.CandidateTypeRelay)
	}
	if wantRole == "host" && class == lend.ClassTURN {
		// A TURN candidate: the owner offers only its relay, so every pair
		// runs through TURN (no host or srflx check can win).
		candTypes = []ice.CandidateType{ice.CandidateTypeRelay}
	}
	relayMinWait := iceRelayAcceptanceMinWait
	if class == lend.ClassTURN {
		relayMinWait = 0 // every pair runs through the relay: nothing better to wait for
	}

	allowLB := pr.AllowLoopbackForTest
	opts := []ice.AgentOption{
		ice.WithMulticastDNSMode(ice.MulticastDNSModeDisabled),
		ice.WithNetworkTypes([]ice.NetworkType{ice.NetworkTypeUDP4, ice.NetworkTypeUDP6}),
		ice.WithCandidateTypes(candTypes),
		ice.WithLoggerFactory(noopLoggerFactory{}),
		ice.WithNet(fnet),
		ice.WithMaxBindingRequests(iceMaxBindingRequests),
		ice.WithCheckInterval(pr.checkInterval()),
		ice.WithKeepaliveInterval(iceKeepaliveInterval),
		// The route selector judges a silent path and may want the same
		// sockets again when it comes back; ICE never gives them up.
		ice.WithDisconnectedTimeout(0),
		ice.WithFailedTimeout(0),
		ice.WithSTUNGatherTimeout(stunGatherTimeout),
		ice.WithRelayAcceptanceMinWait(relayMinWait),
		// Non-nil InterfaceFilter + IPFilter guarantees pion/ice v4 takes the
		// per-address `<ip>:0` branch during srflx and relay gathering rather
		// than wildcard 0.0.0.0:0 / [::]:0 (spec §2 E1.5, D3, D4).
		ice.WithInterfaceFilter(func(string) bool { return true }),
		ice.WithIPFilter(func(ip net.IP) bool {
			return isAllowedLocalIP(ip, allowLB)
		}),
		ice.WithRemoteIPFilter(RemoteIPFilter(allowLB)),
		// Reveal real local socket addresses in Candidate.RelatedAddress() for
		// exact socket pinning; marshalOutboundCandidate masks raddr/rport to
		// 0.0.0.0:9 on the wire (spec D1.2, D4).
		ice.WithRevealRelatedAddresses(),
	}
	if turnEnabled {
		// Restrict TURN client-to-server transport strictly to UDP4 (spec D4).
		opts = append(opts, ice.WithTURNTransportProtocols([]ice.NetworkType{ice.NetworkTypeUDP4}))
	}
	if len(iceURLs) > 0 {
		opts = append(opts, ice.WithUrls(iceURLs))
	}
	if allowLB {
		opts = append(opts, ice.WithIncludeLoopback())
	}

	agent, err := ice.NewAgentWithOptions(opts...)
	if err != nil {
		fnet.CloseAll()
		return nil, nil, false, false, envelope.New(envelope.CodeInternal, "create ICE agent: %v", err)
	}
	if pr.OnICEAgentCreated != nil {
		pr.OnICEAgentCreated(wantRole, agent)
	}
	return agent, fnet, stunEnabled, turnEnabled, nil
}

// iceNegotiationResult bundles the selected ICE connection, pinned packet
// adapter, classified path and wave-2 cleanup handle. It is returned upon ICE
// pair selection without waiting for wave 2 (spec D1.3), unless only that wave
// can tell the kind of the pair.
type iceNegotiationResult struct {
	pathKind  tunnel.PathKind
	pktConn   *icePacketConn
	sock      *pinnedUDPConn          // of the pair, nil when it goes through this side's TURN client
	named     func() []netip.AddrPort // the peer's own addresses, once its waves are over
	stopWaves func()
}

// runICENegotiation returns, beside an error that only says that no pair
// answered, a result without a connection: what the two sides told each other.
func (pr *Provider) runICENegotiation(
	iceCtx context.Context,
	parentCtx context.Context,
	agent *ice.Agent,
	fnet *FilteredNet,
	stunEnabled bool,
	turnEnabled bool,
	isCaller bool,
	p lend.RoundParams,
	rec *attemptRecorder,
) (*iceNegotiationResult, error) {
	expectedIPv4Host, expectedIPv6Host, err := fnet.EligibleLocalIPCounts()
	if err != nil {
		return nil, rec.fallbackError(FailureNoCandidates, err)
	}
	expectedHostCount := expectedIPv4Host + expectedIPv6Host
	if expectedHostCount == 0 {
		return nil, rec.fallbackError(FailureNoCandidates, errors.New("no eligible local IPv4/IPv6 interfaces"))
	}

	ufrag, pwd, err := agent.GetLocalUserCredentials()
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "read ICE credentials: %v", err)
	}

	// Two-wave bounded local gathering (spec §3, D1.5, D3, D4):
	// Wave 1: IPv4 + global-unicast IPv6 host candidates (plus any already-ready
	// owner TURN relay candidate) sent immediately.
	// Wave 2 (when STUN and/or owner TURN still pending): <=2 distinct-egress
	// IPv4 srflx + <=1 owner IPv4 relay within STUNGatherTimeout + complete=true
	// (zero v6 STUN/srflx/relay). Total <= MaxCandidatesPerSide (8).
	var (
		gatherMu        sync.Mutex
		hostCands       []string
		hostCandObjs    []ice.Candidate
		hostSeen        = map[string]bool{}
		v6HostCount     int
		srflxCands      []string
		srflxCandObjs   []ice.Candidate
		srflxSeenEgress = map[string]bool{}
		relayCands      []string
		relayCandObjs   []ice.Candidate
		relaySeen       = map[string]bool{}
		gatherDoneCh    = make(chan struct{})
		gatherDone      bool
		hostReadyCh     = make(chan struct{})
		hostReady       bool
		srflxFirstCh    = make(chan struct{})
		srflxFirst      bool
		srflxFullCh     = make(chan struct{})
		srflxFull       bool
		relayFirstCh    = make(chan struct{})
		relayFirst      bool
	)
	effectiveSTUN := stunEnabled && expectedIPv4Host > 0
	effectiveTURN := turnEnabled && expectedIPv4Host > 0
	maxSrflx := 0
	if effectiveSTUN {
		maxSrflx = min(expectedIPv4Host, maxIPv4SrflxSlots)
	}
	maxRelay := 0
	if effectiveTURN {
		maxRelay = maxIPv4RelaySlots
	}
	maxHost := lend.MaxCandidatesPerSide - maxSrflx - maxRelay
	if maxHost < 1 {
		maxHost = 1
	}

	if err := agent.OnCandidate(func(c ice.Candidate) {
		gatherMu.Lock()
		defer gatherMu.Unlock()
		if c == nil {
			if !hostReady {
				hostReady = true
				close(hostReadyCh)
			}
			if !gatherDone {
				gatherDone = true
				close(gatherDoneCh)
			}
			return
		}
		rec.recordCollected(c)
		switch c.Type() {
		case ice.CandidateTypeHost:
			if len(hostCands) >= maxHost {
				return
			}
			ap, okAP := candidateAddrPort(c)
			if !okAP {
				return
			}
			if ap.Addr().Is6() {
				if !isAllowedGlobalIPv6Addr(ap.Addr()) || v6HostCount >= maxIPv6HostSlots {
					return
				}
			}
			key := fmt.Sprintf("host:%s", ap.String())
			if hostSeen[key] {
				return
			}
			wire, merr := marshalOutboundCandidate(c)
			if merr != nil {
				return
			}
			hostSeen[key] = true
			hostCands = append(hostCands, wire)
			hostCandObjs = append(hostCandObjs, c)
			if ap.Addr().Is6() {
				v6HostCount++
			}
			if len(hostCands) >= expectedHostCount || len(hostCands) >= maxHost {
				if !hostReady {
					hostReady = true
					close(hostReadyCh)
				}
			}
		case ice.CandidateTypeServerReflexive:
			if !effectiveSTUN || len(srflxCands) >= maxSrflx {
				return
			}
			ap, okAP := candidateAddrPort(c)
			if !okAP || !ap.Addr().Is4() {
				return
			}
			hostKey := fmt.Sprintf("host:%s", ap.String())
			if hostSeen[hostKey] {
				return
			}
			egressKey := ap.Addr().String()
			if srflxSeenEgress[egressKey] {
				return
			}
			wire, merr := marshalOutboundCandidate(c)
			if merr != nil {
				return
			}
			srflxSeenEgress[egressKey] = true
			srflxCands = append(srflxCands, wire)
			srflxCandObjs = append(srflxCandObjs, c)
			if !srflxFirst {
				srflxFirst = true
				close(srflxFirstCh)
			}
			if len(srflxCands) >= maxSrflx && !srflxFull {
				srflxFull = true
				close(srflxFullCh)
			}
		case ice.CandidateTypeRelay:
			if !effectiveTURN || len(relayCands) >= maxRelay {
				return
			}
			ap, okAP := candidateAddrPort(c)
			if !okAP || !ap.Addr().Is4() || !IsPublicRoutableIPv4(ap.Addr()) {
				return
			}
			key := fmt.Sprintf("relay:%s", ap.String())
			if relaySeen[key] {
				return
			}
			wire, merr := marshalOutboundCandidate(c)
			if merr != nil {
				return
			}
			relaySeen[key] = true
			relayCands = append(relayCands, wire)
			relayCandObjs = append(relayCandObjs, c)
			if !relayFirst {
				relayFirst = true
				close(relayFirstCh)
			}
		}
	}); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "register ICE OnCandidate: %v", err)
	}

	// Compute local candidate slots and enforce the shared remote-endpoint
	// budget (signaled + inbound STUN prflx) BEFORE GatherCandidates so pairs
	// stay strictly <= MaxCandidatePairs (64) even under >8 prflx senders.
	localSlots := expectedHostCount + maxSrflx + maxRelay
	if localSlots > lend.MaxCandidatesPerSide {
		localSlots = lend.MaxCandidatesPerSide
	}
	if localSlots < 1 {
		localSlots = 1
	}
	maxRemoteForPairs := lend.MaxCandidatePairs / localSlots
	if maxRemoteForPairs > lend.MaxCandidatesPerSide {
		maxRemoteForPairs = lend.MaxCandidatesPerSide
	}
	fnet.SetMaxRemoteEndpoints(maxRemoteForPairs)
	// Reserve Wave 2 IPv4 srflx/relay slots until the peer signals Complete so
	// early inbound IPv6 prflx or Wave 1 IPv6 hosts cannot displace Wave 2 IPv4.
	allowRemoteRelay := isCaller && p.Token.EffectiveTransport() == lend.TransportAuto && p.Class != lend.ClassDirect
	onlyRemoteRelay := isCaller && allowRemoteRelay && p.Class == lend.ClassTURN
	remoteWave2Reserve := maxIPv4SrflxSlots
	if allowRemoteRelay {
		remoteWave2Reserve += maxIPv4RelaySlots
	}
	fnet.SetRemoteIPv4SrflxReserve(remoteWave2Reserve)

	if err := agent.GatherCandidates(); err != nil {
		return nil, rec.fallbackError(FailureUDPBlocked, err)
	}

	waveCtx, cancelWaves := context.WithCancel(parentCtx)
	var (
		sendWG        sync.WaitGroup
		wave2WG       sync.WaitGroup
		stopWavesOnce sync.Once
	)
	stopWaves := func() {
		stopWavesOnce.Do(func() {
			cancelWaves()
			fnet.CancelDNS()
			sendWG.Wait()
			wave2WG.Wait()
		})
	}
	cleanupWavesOnErr := true
	defer func() {
		if cleanupWavesOnErr {
			stopWaves()
		}
	}()

	// Bound each SendCandidates write to min(remaining(parentCtx), 3 s) so a
	// stalled WebSocket write cannot stall stopWaves() for the full 35 s
	// PostAcceptCap (G2S3-F4). Calling cancelW AFTER SendCandidates returns
	// never triggers SetWriteDeadline on a healthy live WebSocket.
	sendCandidatesBounded := func(msg lend.PathCandidates) error {
		wCtx, cancelW := context.WithTimeout(parentCtx, sendCandidatesWriteCap)
		defer cancelW()
		return p.Send(wCtx, msg)
	}

	// Send Wave 1 immediately once host candidates settle, then Wave 2 (if STUN).
	// Notice: SendCandidates uses sigCtx (the outer /v1/lend lifetime context,
	// after checking waveCtx.Err()) so local waveCtx or directCtx cancellation
	// never triggers SetWriteDeadline on a live WebSocket connection.
	sendErrCh := make(chan error, 1)
	ownWavesOver := make(chan struct{})
	sendWG.Add(1)
	go func() {
		defer sendWG.Done()
		defer close(ownWavesOver)
		settle := time.NewTimer(hostWaveSettleDelay)
		if !effectiveSTUN && !effectiveTURN {
			// Nothing slower than a host candidate is gathered, so the end of
			// the gathering tells, and no host is left out of the only wave.
			settle.Stop()
		}
		select {
		case <-hostReadyCh:
			settle.Stop()
		case <-gatherDoneCh:
			settle.Stop()
		case <-settle.C:
		case <-waveCtx.Done():
			settle.Stop()
			return
		}
		rec.markGather()
		if waveCtx.Err() != nil {
			return
		}

		gatherMu.Lock()
		wave1 := append([]string(nil), hostCands...)
		wave1Objs := append([]ice.Candidate(nil), hostCandObjs...)
		relaySentInWave1 := false
		if effectiveTURN && len(relayCands) > 0 {
			for i := 0; i < len(relayCands) && len(wave1) < lend.MaxCandidatesPerSide; i++ {
				wave1 = append(wave1, relayCands[i])
				wave1Objs = append(wave1Objs, relayCandObjs[i])
				relaySentInWave1 = true
			}
		}
		gatherMu.Unlock()

		needWave2 := effectiveSTUN || (effectiveTURN && !relaySentInWave1)
		if err := sendCandidatesBounded(lend.PathCandidates{
			Attempt:    1,
			Ufrag:      ufrag,
			Pwd:        pwd,
			Candidates: wave1,
			Complete:   !needWave2,
		}); err != nil {
			select {
			case sendErrCh <- err:
			default:
			}
			return
		}
		for _, c := range wave1Objs {
			rec.recordSent(c)
			if c.Type() == ice.CandidateTypeRelay {
				if ap, okAP := candidateAddrPort(c); okAP {
					fnet.MarkRelayAllocSignaled(ap)
				}
			}
		}
		if !needWave2 {
			return
		}

		stunCap := p.STUNGatherTimeout
		if stunCap <= 0 {
			stunCap = lend.DefaultSTUNGatherTimeout
		}
		stunTimer := time.NewTimer(stunCap)
		waitSRFLX := effectiveSTUN
		waitRelay := effectiveTURN && !relaySentInWave1
		var srflxWaitCh <-chan struct{}
		if waitSRFLX {
			if expectedIPv4Host <= 1 || maxSrflx <= 1 {
				srflxWaitCh = srflxFirstCh
			} else {
				srflxWaitCh = srflxFullCh
			}
		}
		var relayWaitCh <-chan struct{}
		if waitRelay {
			relayWaitCh = relayFirstCh
		}
		for waitSRFLX || waitRelay {
			select {
			case <-srflxWaitCh:
				waitSRFLX = false
				srflxWaitCh = nil
			case <-relayWaitCh:
				waitRelay = false
				relayWaitCh = nil
			case <-gatherDoneCh:
				waitSRFLX = false
				waitRelay = false
			case <-stunTimer.C:
				waitSRFLX = false
				waitRelay = false
			case <-waveCtx.Done():
				stunTimer.Stop()
				return
			}
		}
		stunTimer.Stop()
		if waveCtx.Err() != nil {
			return
		}

		gatherMu.Lock()
		remSlots := lend.MaxCandidatesPerSide - len(wave1)
		if remSlots < 0 {
			remSlots = 0
		}
		var wave2 []string
		var wave2Objs []ice.Candidate
		// Always preserve the reserved slot for owner relay candidates before
		// filling remaining Wave 2 slots with srflx candidates (spec D4).
		var w2Relay []string
		var w2RelayObjs []ice.Candidate
		if effectiveTURN && !relaySentInWave1 {
			for i := 0; i < len(relayCands) && i < maxRelay && len(w2Relay) < remSlots; i++ {
				w2Relay = append(w2Relay, relayCands[i])
				w2RelayObjs = append(w2RelayObjs, relayCandObjs[i])
			}
		}
		srflxSlots := remSlots - len(w2Relay)
		for i := 0; i < len(srflxCands) && i < srflxSlots; i++ {
			wave2 = append(wave2, srflxCands[i])
			wave2Objs = append(wave2Objs, srflxCandObjs[i])
		}
		wave2 = append(wave2, w2Relay...)
		wave2Objs = append(wave2Objs, w2RelayObjs...)
		gatherMu.Unlock()

		if err := sendCandidatesBounded(lend.PathCandidates{
			Attempt:    1,
			Ufrag:      ufrag,
			Pwd:        pwd,
			Candidates: wave2,
			Complete:   true,
		}); err != nil {
			select {
			case sendErrCh <- err:
			default:
			}
			return
		}
		for _, c := range wave2Objs {
			rec.recordSent(c)
		}
		// Mark ONLY allocations actually flushed in Wave 2 (never when w2RelayObjs
		// is empty or for unadvertised/late allocations, G4S1-F4).
		for _, c := range w2RelayObjs {
			if ap, okAP := candidateAddrPort(c); okAP {
				fnet.MarkRelayAllocSignaled(ap)
			}
		}
	}()

	var (
		sigFatal       atomic.Pointer[error]
		sigFatalNotify = make(chan struct{})
		sigFatalOnce   sync.Once
	)
	isFatalSigErr := func(serr error) bool {
		return serr != nil && parentCtx.Err() == nil && !errors.Is(serr, context.Canceled)
	}
	recordSigFatal := func(serr error) {
		if serr == nil {
			return
		}
		if sigFatal.CompareAndSwap(nil, &serr) {
			sigFatalOnce.Do(func() { close(sigFatalNotify) })
		}
	}
	checkSignalingErr := func() error {
		if sp := sigFatal.Load(); sp != nil && *sp != nil {
			return *sp
		}
		select {
		case serr := <-sendErrCh:
			if isFatalSigErr(serr) {
				recordSigFatal(serr)
				return serr
			}
		default:
		}
		return nil
	}
	// returnFallback joins wave goroutines BEFORE snapshotting attribution so
	// late recordSent/recordAccepted updates and sendErrCh/sigFatal errors are
	// never missed (G2S3-F3, G2S3-F7).
	returnFallback := func(kind DirectFailureKind, ferr error) (*iceNegotiationResult, error) {
		stopWaves()
		if serr := checkSignalingErr(); serr != nil {
			return nil, serr
		}
		return nil, rec.fallbackError(kind, ferr)
	}

	// Receive Wave 1 from peer to get remote (ufrag, pwd) and initial candidates.
	// Enforce spec §3 & D1.5 caps: <=2 waves, attempt==1, constant (ufrag, pwd),
	// <=MaxCandidatesPerSide (8) tuples, <=MaxCandidatePairs (64) pairs (shared
	// with inbound STUN prflx), and wave 2 containing <=2 srflx candidates.
	var (
		remoteUfrag          string
		remotePwd            string
		remoteSeen           = map[string]bool{}
		remoteCount          int
		remoteV6HostCount    int
		remoteDone           bool
		waveNum              int
		remoteRelayMu        sync.Mutex
		signaledRemoteRelays = map[netip.AddrPort]struct{}{}
		named                []netip.AddrPort // of the peer's other candidates
	)
	addWave := func(w lend.PathCandidates) {
		waveNum++
		if waveNum == 1 {
			rec.markFirstRemoteWave()
		}
		if waveNum > 2 || w.Attempt != 1 {
			return
		}
		if waveNum == 2 && (w.Ufrag != remoteUfrag || w.Pwd != remotePwd) {
			recordSigFatal(envelope.New(envelope.CodeApprovalBindingFailed, "wave 2 ICE credentials mismatch"))
			return
		}
		if w.Complete || waveNum >= 2 {
			fnet.SetRemoteIPv4SrflxReserve(0)
		}
		type validatedRemote struct {
			cand ice.Candidate
			key  string
			ap   netip.AddrPort
		}
		var v4List, v6List []validatedRemote
		for _, raw := range w.Candidates {
			cand, key, verr := ValidateRemoteCandidateWithOptions(raw, pr.AllowLoopbackForTest, allowRemoteRelay)
			if verr != nil {
				continue
			}
			if onlyRemoteRelay && cand.Type() != ice.CandidateTypeRelay {
				continue // a TURN candidate pairs only through the owner's relay
			}
			if waveNum == 2 {
				if cand.Type() != ice.CandidateTypeServerReflexive && (!allowRemoteRelay || cand.Type() != ice.CandidateTypeRelay) {
					continue
				}
			}
			ap, okAP := candidateAddrPort(cand)
			if !okAP {
				continue
			}
			item := validatedRemote{cand: cand, key: key, ap: ap}
			if cand.NetworkType() == ice.NetworkTypeUDP6 {
				v6List = append(v6List, item)
			} else {
				v4List = append(v4List, item)
			}
		}

		// Admit IPv4 candidates BEFORE IPv6 candidates so IPv6 never displaces
		// Wave 1 IPv4 hosts or Wave 2 IPv4 srflx/relay (spec D3, D4).
		wave2SrflxAdded := 0
		wave2RelayAdded := 0
		admitList := func(items []validatedRemote) {
			for _, item := range items {
				if waveNum == 2 {
					switch item.cand.Type() {
					case ice.CandidateTypeServerReflexive:
						if wave2SrflxAdded >= maxIPv4SrflxSlots {
							continue
						}
					case ice.CandidateTypeRelay:
						if !allowRemoteRelay || wave2RelayAdded >= maxIPv4RelaySlots {
							continue
						}
					default:
						continue
					}
				}
				if item.cand.NetworkType() == ice.NetworkTypeUDP6 {
					if item.cand.Type() != ice.CandidateTypeHost || remoteV6HostCount >= maxIPv6HostSlots {
						continue
					}
				}
				if remoteSeen[item.key] {
					continue
				}
				if !fnet.AdmitRemoteEndpoint(item.ap) {
					continue
				}
				if aerr := agent.AddRemoteCandidate(item.cand); aerr != nil {
					continue
				}
				remoteSeen[item.key] = true
				remoteCount++
				if item.cand.NetworkType() == ice.NetworkTypeUDP6 {
					remoteV6HostCount++
				}
				remoteRelayMu.Lock()
				if item.cand.Type() == ice.CandidateTypeRelay {
					signaledRemoteRelays[item.ap] = struct{}{}
				} else {
					named = append(named, item.ap)
				}
				remoteRelayMu.Unlock()
				rec.recordAccepted(item.cand)
				if waveNum == 2 {
					if item.cand.Type() == ice.CandidateTypeRelay {
						wave2RelayAdded++
					} else {
						wave2SrflxAdded++
					}
				}
			}
		}
		admitList(v4List)
		admitList(v6List)
		if w.Complete || waveNum >= 2 {
			remoteDone = true
		}
	}

	select {
	case w, ok := <-p.Remote:
		if !ok {
			stopWaves()
			return nil, envelope.New(envelope.CodeBrokerUnreachable, "signaling closed before receiving remote candidates")
		}
		remoteUfrag = w.Ufrag
		remotePwd = w.Pwd
		addWave(w)
	case serr := <-sendErrCh:
		stopWaves()
		return nil, serr
	case <-iceCtx.Done():
		if p.CheckDeadline != nil {
			if derr := p.CheckDeadline(); derr != nil {
				stopWaves()
				return nil, derr
			}
		}
		if parentCtx.Err() != nil {
			stopWaves()
			gatherMu.Lock()
			relayGathered := len(relayCands)
			gatherMu.Unlock()
			if effectiveTURN && relayGathered == 0 && (fnet.TURNDNSFailed() > 0 || fnet.TURNAllocRequests() > 0) {
				rec.setFailure(FailureTURNUnreachable)
			}
			return nil, parentCtx.Err()
		}
		return returnFallback(FailureICETimeout, iceCtx.Err())
	}

	// If peer sent complete=true with zero valid candidates, fail fast.
	if remoteDone && remoteCount == 0 {
		return returnFallback(FailureNoCandidates, errors.New("peer advertised zero valid candidates"))
	}

	// Continue ingesting Wave 2 (if any) concurrently with ICE Dial/Accept
	// (spec D1.3).
	// Broadcast via close(noRemoteCandsCh) so BOTH the dial watcher and the
	// post-Dial classifier observe zero remote candidates (G2S3-F6).
	noRemoteCandsCh := make(chan struct{})
	var noRemoteCandsOnce sync.Once
	remoteWavesOver := make(chan struct{})
	if remoteDone {
		close(remoteWavesOver)
	} else {
		wave2WG.Add(1)
		go func() {
			defer wave2WG.Done()
			defer close(remoteWavesOver)
			for {
				select {
				case w, ok := <-p.Remote:
					if !ok {
						return
					}
					addWave(w)
					if w.Complete || waveNum >= 2 {
						if remoteCount == 0 {
							noRemoteCandsOnce.Do(func() { close(noRemoteCandsCh) })
						}
						return
					}
				case <-waveCtx.Done():
					return
				}
			}
		}()
	}

	// Watch for zero remote candidates after Wave 2 completes OR post-Wave-1
	// signaling/binding failure (which must abort instead of falling back as
	// ice_timeout). Also abort TURN peer ops on ICE timeout/cancel so a stalled
	// CreatePermission never blocks Dial/Accept teardown for 25 s (G4S1-F3).
	dialCtx, cancelDial := context.WithCancel(iceCtx)
	defer cancelDial()
	dialDone := make(chan struct{})
	go func() {
		select {
		case <-dialDone:
			return
		case <-noRemoteCandsCh:
			fnet.AbortTURNPeerOps()
			cancelDial()
		case <-sigFatalNotify:
			fnet.AbortTURNPeerOps()
			cancelDial()
		case serr := <-sendErrCh:
			if isFatalSigErr(serr) {
				recordSigFatal(serr)
				fnet.AbortTURNPeerOps()
				cancelDial()
			}
		case <-iceCtx.Done():
			select {
			case <-dialDone: // the pair was found first; it keeps its relay
				return
			default:
			}
			fnet.AbortTURNPeerOps()
			cancelDial()
		}
	}()

	// Every pair is known once both sides' waves are over, and its checks are used
	// up soon after. The rest of the round would be spent in silence, while the
	// route it leaves can go on asking. Pairs over TURN begin when the server
	// lets them, so a round with TURN has all its time.
	sendWG.Add(1)
	go func() {
		defer sendWG.Done()
		<-ownWavesOver
		select {
		case <-remoteWavesOver:
		case <-dialCtx.Done():
			return
		}
		remoteRelayMu.Lock()
		turn := effectiveTURN || len(signaledRemoteRelays) > 0
		remoteRelayMu.Unlock()
		if turn {
			return
		}
		spent := time.NewTimer(time.Duration(iceMaxBindingRequests+1)*pr.checkInterval() + iceLastAnswer)
		defer spent.Stop()
		select {
		case <-spent.C:
			cancelDial()
		case <-dialCtx.Done():
		}
	}()

	peerNamed := func() []netip.AddrPort {
		remoteRelayMu.Lock()
		defer remoteRelayMu.Unlock()
		return slices.Clone(named)
	}
	unreached := &iceNegotiationResult{named: peerNamed}

	var iceConn *ice.Conn
	if isCaller {
		iceConn, err = agent.Dial(dialCtx, remoteUfrag, remotePwd)
	} else {
		iceConn, err = agent.Accept(dialCtx, remoteUfrag, remotePwd)
	}
	close(dialDone)
	cancelDial()
	if err != nil {
		fnet.AbortTURNPeerOps()
		stopWaves()
		if p.CheckDeadline != nil {
			if derr := p.CheckDeadline(); derr != nil {
				return nil, derr
			}
		}
		gatherMu.Lock()
		srflxGathered := len(srflxCands)
		relayGathered := len(relayCands)
		gatherMu.Unlock()
		if parentCtx.Err() != nil {
			if effectiveTURN && relayGathered == 0 && (fnet.TURNDNSFailed() > 0 || fnet.TURNAllocRequests() > 0) {
				rec.setFailure(FailureTURNUnreachable)
			}
			return unreached, parentCtx.Err()
		}
		if serr := checkSignalingErr(); serr != nil {
			return nil, serr
		}
		select {
		case <-noRemoteCandsCh:
			return nil, rec.fallbackError(FailureNoCandidates, err)
		default:
		}
		if effectiveTURN && relayGathered == 0 && (fnet.TURNDNSFailed() > 0 || fnet.TURNAllocRequests() > 0) {
			return unreached, rec.fallbackError(FailureTURNUnreachable, err)
		}
		if stunEnabled && srflxGathered == 0 && (fnet.STUNDNSRefused() > 0 || fnet.STUNRequestsSent() > 0) {
			return unreached, rec.fallbackError(FailureSTUNUnreachable, err)
		}
		return unreached, rec.fallbackError(FailureICETimeout, err)
	}

	pair, err := agent.GetSelectedCandidatePair()
	if err != nil || pair == nil || pair.Local == nil || pair.Remote == nil {
		_ = iceConn.Close()
		return returnFallback(FailureICETimeout, errors.New("no selected ICE candidate pair"))
	}
	rec.markICESelected(pair.Local, pair.Remote)

	remoteAP, ok := candidateAddrPort(pair.Remote)
	if !ok {
		_ = iceConn.Close()
		return returnFallback(FailureICETimeout, errors.New("selected remote ICE pair has non-literal address"))
	}
	// Validate selected remote endpoint (including inbound prflx learned during
	// connectivity checks) against the remote IP and port policy (G3-A3).
	if _, verr := ValidateRemoteEndpoint(remoteAP.Addr().String(), int(remoteAP.Port()), pr.AllowLoopbackForTest); verr != nil {
		_ = iceConn.Close()
		return nil, envelope.New(envelope.CodeGuardRefused, "selected remote ICE endpoint disallowed by policy")
	}

	remoteAddr := &net.UDPAddr{IP: net.IP(remoteAP.Addr().AsSlice()), Port: int(remoteAP.Port())}
	role := "host"
	if isCaller {
		role = "caller"
	}

	var (
		localAddr *net.UDPAddr
		bufTarget udpBufferSetter
		sock      *pinnedUDPConn
		keepPair  func(local, remote ice.Candidate) bool
	)

	if pair.Local.Type() == ice.CandidateTypeRelay {
		// Owner-only TURN/UDP relay selected (spec §1 D4):
		// 1. Refuse any private or CGNAT (100.64.0.0/10) remote peer (BOUNDARY #4).
		if !IsPublicRoutableIPv4(remoteAP.Addr()) {
			_ = iceConn.Close()
			return nil, envelope.New(envelope.CodeGuardRefused, "selected TURN relay pair with private or CGNAT remote peer disallowed")
		}
		// 2. Pin the inner relayed peer separately from the outer TURN socket so
		//    TURN Refresh/Data/Deallocate continue uninterrupted while no
		//    route frame can leak onto direct sockets.
		localAllocAP, okAlloc := candidateAddrPort(pair.Local)
		if !okAlloc || !localAllocAP.Addr().Is4() {
			_ = iceConn.Close()
			stopWaves()
			return nil, envelope.New(envelope.CodeInternal, "selected local TURN relay candidate missing allocation address")
		}
		pinnedOuter, okPin := fnet.PinSelectedRelayPair(localAllocAP, remoteAP)
		if !okPin {
			_ = iceConn.Close()
			return nil, envelope.New(envelope.CodeInternal, "unable to pin TURN relay peer for selected ICE pair")
		}
		if bs, okBS := pinnedOuter.(udpBufferSetter); okBS {
			bufTarget = bs
		}
		localAddr = &net.UDPAddr{IP: net.IP(localAllocAP.Addr().AsSlice()), Port: int(localAllocAP.Port())}
		localRelAP, hasLocalRel := candidateLocalSocketAddrPort(pair.Local)
		keepPair = func(local, remote ice.Candidate) bool {
			return samePinnedRelayEndpoint(localAllocAP, localRelAP, hasLocalRel, remoteAP, local, remote)
		}
	} else {
		localSockAP, okLoc := candidateLocalSocketAddrPort(pair.Local)
		if !okLoc {
			_ = iceConn.Close()
			stopWaves()
			return nil, envelope.New(envelope.CodeInternal, "selected local ICE candidate missing real local socket address")
		}
		localAddr = &net.UDPAddr{IP: net.IP(localSockAP.Addr().AsSlice()), Port: int(localSockAP.Port())}

		// Pin the exact local UDP socket bound by FilteredNet via its revealed
		// socket address (eliminating the sawPeer heuristic race, spec D1.2).
		pinnedConn := fnet.lookupPinnedConn(localSockAP)
		pinnedInner, okPin := fnet.PinSelectedPair(localAddr, remoteAddr)
		if !okPin || pinnedConn == nil {
			_ = iceConn.Close()
			return nil, envelope.New(envelope.CodeInternal, "unable to pin local UDP socket for selected ICE pair")
		}
		if bs, okBS := pinnedInner.(udpBufferSetter); okBS {
			bufTarget = bs
		}
		sock = pinnedConn
		keepPair = func(local, remote ice.Candidate) bool {
			return samePinnedEndpoint(fnet, localSockAP, pinnedConn, remoteAP, local, remote)
		}
	}

	pktConn, err := newICEPacketConn(iceConn, localAddr, remoteAddr, bufTarget)
	if err != nil {
		_ = iceConn.Close()
		return nil, err
	}

	// Pin by real local socket/allocation identity + canonical remote AddrPort
	// (spec D1.2, D4). Metadata-only updates (prflx -> srflx at the exact same
	// ip:port) keep the pin; any real local or remote endpoint change aborts
	// immediately.
	_ = agent.OnSelectedCandidatePairChange(func(local, remote ice.Candidate) {
		keep := keepPair(local, remote)
		if !keep {
			pktConn.Abort()
		}
		if pr.OnSelectedPairChangeObserved != nil {
			pr.OnSelectedPairChangeObserved(role, local, remote, !keep)
		}
	})
	// Re-verify selected pair AFTER registering OnSelectedCandidatePairChange
	// to close any TOCTOU drift window between GetSelectedCandidatePair and
	// callback registration (spec D1.2).
	if curPair, cerr := agent.GetSelectedCandidatePair(); cerr != nil || curPair == nil ||
		!keepPair(curPair.Local, curPair.Remote) {
		pktConn.Abort()
		return returnFallback(FailureICEPairAborted, errPairAborted)
	}

	if pr.OnPairSelected != nil {
		pr.OnPairSelected(role, agent, pair)
	}

	// Path classification (spec §4 rule 8, D3, D4):
	//   - turn_udp iff selected pair actually uses a relay candidate (Local or Remote)
	//   - direct_lan iff BOTH endpoints are host AND remote IP is inside the
	//     selected local non-point-to-point interface's on-link prefix
	//   - direct_p2p otherwise
	classifyPair := func(lp, rp ice.Candidate) tunnel.PathKind {
		if lp != nil && lp.Type() == ice.CandidateTypeRelay {
			return tunnel.PathTurnUDP
		}
		if rp != nil && rp.Type() == ice.CandidateTypeRelay {
			return tunnel.PathTurnUDP
		}
		if allowRemoteRelay {
			remoteRelayMu.Lock()
			_, matchedRelay := signaledRemoteRelays[remoteAP]
			remoteRelayMu.Unlock()
			if matchedRelay {
				return tunnel.PathTurnUDP
			}
		}
		if lp != nil && rp != nil &&
			lp.Type() == ice.CandidateTypeHost &&
			rp.Type() == ice.CandidateTypeHost &&
			fnet.IsOnLink(lp.Address(), rp.Address()) {
			return tunnel.PathDirectLAN
		}
		return tunnel.PathDirectP2P
	}
	// A peer known only from its own check may be the owner's relay address,
	// which a wave still under way names. The lease can use the route only when
	// both sides call it by one kind, so wait for that wave while the round
	// lasts.
	if allowRemoteRelay && pair.Remote.Type() == ice.CandidateTypePeerReflexive {
		select {
		case <-remoteWavesOver:
		case <-iceCtx.Done():
		}
	}
	pathKind := classifyPair(pair.Local, pair.Remote)
	if pathKind == tunnel.PathTurnUDP && p.Token.EffectiveTransport() == lend.TransportDirect {
		pktConn.Abort()
		return nil, envelope.New(envelope.CodeGuardRefused, "TURN relay path disallowed under forced direct transport")
	}

	cleanupWavesOnErr = false
	return &iceNegotiationResult{
		pathKind:  pathKind,
		pktConn:   pktConn,
		sock:      sock,
		named:     peerNamed,
		stopWaves: stopWaves,
	}, nil
}

// samePinnedRelayEndpoint reports whether (local, remote) refers to the exact
// same local TURN allocation endpoint (and its related mapped address) and
// canonical remote AddrPort as the pinned relay pair (v0.7.0 spec §1 D4).
// Metadata-only remote updates (such as prflx -> srflx at the same ip:port)
// return true; any change to the local allocation or remote endpoint returns
// false.
func samePinnedRelayEndpoint(
	pinnedAllocAP netip.AddrPort,
	pinnedRelAP netip.AddrPort,
	hasPinnedRel bool,
	pinnedRemoteAP netip.AddrPort,
	local, remote ice.Candidate,
) bool {
	if local == nil || remote == nil || local.Type() != ice.CandidateTypeRelay {
		return false
	}
	newAllocAP, okL := candidateAddrPort(local)
	newRemoteAP, okR := candidateAddrPort(remote)
	if !okL || !okR {
		return false
	}
	if hasPinnedRel {
		newRelAP, okRel := candidateLocalSocketAddrPort(local)
		if !okRel || newRelAP != pinnedRelAP {
			return false
		}
	}
	return newAllocAP == pinnedAllocAP && newRemoteAP == pinnedRemoteAP
}

// samePinnedEndpoint reports whether (local, remote) refers to the exact same
// real local UDP socket and canonical remote AddrPort as the pinned pair.
// Metadata-only updates (such as prflx -> srflx at the same ip:port) return
// true; any change to the local socket or remote endpoint returns false.
func samePinnedEndpoint(
	fnet *FilteredNet,
	pinnedLocalAP netip.AddrPort,
	pinnedConn *pinnedUDPConn,
	pinnedRemoteAP netip.AddrPort,
	local, remote ice.Candidate,
) bool {
	if fnet == nil || pinnedConn == nil || local == nil || remote == nil {
		return false
	}
	newLocalAP, okL := candidateLocalSocketAddrPort(local)
	newRemoteAP, okR := candidateAddrPort(remote)
	if !okL || !okR {
		return false
	}
	return newLocalAP == pinnedLocalAP &&
		fnet.lookupPinnedConn(newLocalAP) == pinnedConn &&
		newRemoteAP == pinnedRemoteAP
}
