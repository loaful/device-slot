package p2p

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/stun/v4"
	"github.com/quic-go/quic-go"

	"github.com/loaful/device-slot/internal/envelope"
	_ "github.com/loaful/device-slot/internal/envscrub"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/tunnel"
)

const (
	laneTagData byte = 0x01
	laneTagCtl  byte = 0x02

	iceMaxBindingRequests  uint16 = 7
	iceCheckInterval              = 50 * time.Millisecond
	iceKeepaliveInterval          = 2 * time.Second
	iceDisconnectedTimeout        = 10 * time.Second
	iceFailedTimeout              = 25 * time.Second
	hostWaveSettleDelay           = 50 * time.Millisecond
	quicMaxIdleBackstop           = 90 * time.Second
)

// Provider implements lend.DirectProvider using pion/ice v4 + quic-go +
// Goal 02's unified tunnel.Session stack (smux v2 + EncryptedConn + ctl lane).
type Provider struct {
	// NetFactory optionally overrides FilteredNet creation for hermetic tests
	// (e.g., loopback or deterministic loss/RTT virtual transport.Net).
	// Production code leaves NetFactory nil.
	NetFactory func(cfg FilteredNetConfig) *FilteredNet
	// AllowLoopbackForTest permits 127.0.0.0/8 candidates in hermetic loopback
	// tests ONLY. Production callers always leave this false.
	AllowLoopbackForTest bool
	// DirectTLSConfigOverride optionally wraps or replaces the QUIC TLS config
	// in negative security tests (e.g. wrong pin). Production leaves this nil.
	DirectTLSConfigOverride func(role string, base *tls.Config) *tls.Config
	// OnFilteredNetCreated is an optional test observer hook invoked strictly
	// after the Pre-Grant gate passes and FilteredNet is constructed.
	OnFilteredNetCreated func(role string, fn *FilteredNet)
}

var _ lend.DirectProvider = (*Provider)(nil)

// NewProvider returns the production direct ICE/QUIC provider.
func NewProvider() *Provider {
	return &Provider{}
}

func (pr *Provider) buildFilteredNet(role string, stunHost string, stunPort int) *FilteredNet {
	cfg := FilteredNetConfig{
		AllowLoopback: pr.AllowLoopbackForTest,
		STUNHost:      stunHost,
		STUNPort:      stunPort,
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

// newGrantedICEAgent is the SINGLE constructor in internal/p2p for ICE agents
// and lease UDP sockets (spec §3). It requires a valid, unforgeable post-Accept
// lend.GrantedPath token whose EffectiveTransport != relay.
func (pr *Provider) newGrantedICEAgent(
	token lend.GrantedPath,
	wantRole string,
	stunURI string,
	stunGatherTimeout time.Duration,
) (*ice.Agent, *FilteredNet, bool, error) {
	if !token.Valid() {
		return nil, nil, false, envelope.New(envelope.CodeApprovalBindingFailed, "direct ICE requires a valid post-Accept GrantedPath token")
	}
	if token.Role() != wantRole {
		return nil, nil, false, envelope.New(envelope.CodeApprovalBindingFailed, "GrantedPath role %q does not match %q", token.Role(), wantRole)
	}
	if token.EffectiveTransport() == lend.TransportRelay {
		return nil, nil, false, envelope.New(envelope.CodeGuardRefused, "forced relay forbids constructing direct ICE")
	}

	var (
		stunHost    string
		stunPort    int
		stunURLs    []*stun.URI
		stunEnabled bool
	)
	if token.EffectiveSTUN() && stunURI != "" {
		h, port, err := lend.ParseSTUNHostPort(stunURI)
		if err != nil {
			return nil, nil, false, err
		}
		parsed, err := stun.ParseURI(fmt.Sprintf("stun:%s:%d", h, port))
		if err != nil {
			return nil, nil, false, envelope.New(envelope.CodeInvalidInput, "invalid local STUN URI")
		}
		stunHost = h
		stunPort = port
		stunURLs = []*stun.URI{parsed}
		stunEnabled = true
	}

	fnet := pr.buildFilteredNet(wantRole, stunHost, stunPort)

	candTypes := []ice.CandidateType{ice.CandidateTypeHost}
	if stunEnabled {
		candTypes = append(candTypes, ice.CandidateTypeServerReflexive)
	}
	if stunGatherTimeout <= 0 {
		stunGatherTimeout = lend.DefaultSTUNGatherTimeout
	}
	maxBind := iceMaxBindingRequests
	checkInt := iceCheckInterval
	keepalive := iceKeepaliveInterval
	discTO := iceDisconnectedTimeout
	failTO := iceFailedTimeout
	stunTO := stunGatherTimeout

	allowLB := pr.AllowLoopbackForTest
	agent, err := ice.NewAgent(&ice.AgentConfig{
		Urls:                stunURLs,
		MulticastDNSMode:    ice.MulticastDNSModeDisabled,
		NetworkTypes:        []ice.NetworkType{ice.NetworkTypeUDP4},
		CandidateTypes:      candTypes,
		LoggerFactory:       noopLoggerFactory{},
		Net:                 fnet,
		MaxBindingRequests:  &maxBind,
		CheckInterval:       &checkInt,
		KeepaliveInterval:   &keepalive,
		DisconnectedTimeout: &discTO,
		FailedTimeout:       &failTO,
		STUNGatherTimeout:   &stunTO,
		IncludeLoopback:     allowLB,
		// Non-nil InterfaceFilter + IPFilter guarantees pion/ice v4 takes the
		// per-address `<ip>:0` branch during srflx gathering rather than wildcard
		// 0.0.0.0:0 (spec §2 E1.5, gather.go:892-901,999-1019).
		InterfaceFilter: func(string) bool { return true },
		IPFilter: func(ip net.IP) bool {
			return isAllowedLocalIPv4(ip, allowLB)
		},
		RemoteIPFilter: RemoteIPFilter(allowLB),
	})
	if err != nil {
		fnet.CloseAll()
		return nil, nil, false, envelope.New(envelope.CodeInternal, "create ICE agent: %v", err)
	}
	return agent, fnet, stunEnabled, nil
}

// EstablishCaller runs the Caller (ICE controlling, QUIC client) direct path
// attempt under ctx and p.DirectTimeout.
func (pr *Provider) EstablishCaller(ctx context.Context, p lend.DirectAttemptParams) (*lend.DirectResult, error) {
	if p.Signaling == nil || p.Ticket == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "direct caller requires signaling channel and ticket")
	}
	if p.CheckDeadline != nil {
		if err := p.CheckDeadline(); err != nil {
			return nil, err
		}
	}
	start := time.Now()

	budget := p.DirectTimeout
	if budget <= 0 {
		budget = lend.DefaultDirectTimeout
	}
	attemptCtx, cancelAttempt := context.WithTimeout(ctx, budget)
	defer cancelAttempt()

	agent, fnet, stunEnabled, err := pr.newGrantedICEAgent(p.Token, "caller", p.STUNURI, p.STUNGatherTimeout)
	if err != nil {
		return nil, err
	}
	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			_ = agent.Close()
			fnet.CloseAll()
		}
	}()

	// Read Host's signaling waves in background while Caller gathers & dials.
	remoteCandCh := make(chan lend.PathCandidates, 4)
	sigErrCh := make(chan error, 1)
	sigReadCtx, cancelSigRead := context.WithCancel(attemptCtx)
	defer cancelSigRead()
	go func() {
		defer close(remoteCandCh)
		for {
			msg, rerr := p.Signaling.ReadMessage(sigReadCtx)
			if rerr != nil {
				select {
				case sigErrCh <- rerr:
				default:
				}
				return
			}
			if msg.Candidates != nil {
				select {
				case remoteCandCh <- *msg.Candidates:
				case <-sigReadCtx.Done():
					return
				}
				if msg.Candidates.Complete {
					return
				}
			}
		}
	}()

	iceConn, pathKind, pktConn, err := pr.runICENegotiation(attemptCtx, ctx, agent, fnet, stunEnabled, true, p, remoteCandCh, sigErrCh)
	cancelSigRead()
	if err != nil {
		return nil, err
	}

	nowFn := p.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	tlsCfg, err := lend.DirectClientTLSConfig(p.CallerPriv, p.ExpectedHostPub, nowFn())
	if err != nil {
		_ = pktConn.Close()
		return nil, err
	}
	if pr.DirectTLSConfigOverride != nil {
		tlsCfg = pr.DirectTLSConfigOverride("caller", tlsCfg)
	}

	qTr := &quic.Transport{Conn: pktConn}
	quicCfg := buildQUICConfig(attemptCtx)
	qConn, err := qTr.Dial(attemptCtx, pktConn.remoteAddr, tlsCfg, quicCfg)
	if err != nil {
		_ = qTr.Close()
		_ = pktConn.Close()
		return nil, classifyQUICError(ctx, attemptCtx, p.CheckDeadline, "direct QUIC dial", err)
	}
	pktConn.onAbort = func() {
		_ = qConn.CloseWithError(0x1, "ice pair changed")
		_ = qTr.Close()
	}

	// Open 2 native QUIC streams: direct-data + direct-ctl bound to path epoch.
	epoch := p.Epoch
	if epoch == 0 {
		epoch = 1
	}
	dataEnc, ctlEnc, err := handshakeCallerQUICLanes(attemptCtx, qConn, p, epoch, nowFn())
	if err != nil {
		_ = qConn.CloseWithError(0x1, "lane handshake failed")
		_ = qTr.Close()
		_ = pktConn.Close()
		return nil, classifyLaneHandshakeError(ctx, attemptCtx, p.CheckDeadline, err)
	}

	var closeOnce sync.Once
	carrierClose := func() error {
		closeOnce.Do(func() {
			// Give any final ctl stream write (e.g. terminal_ack + FIN) a brief
			// window to reach the peer before QUIC CONNECTION_CLOSE discards
			// unacknowledged stream frames; returns immediately once peer closes.
			select {
			case <-qConn.Context().Done():
			case <-time.After(100 * time.Millisecond):
			}
			_ = qConn.CloseWithError(0, "session closed")
			_ = qTr.Close()
			_ = pktConn.Close()
			_ = iceConn.Close()
			_ = agent.Close()
			fnet.CloseAll()
		})
		return nil
	}

	sess, err := tunnel.NewSession(&tunnel.LanePair{
		Data:          dataEnc,
		Ctl:           ctlEnc,
		DataMux:       newQUICDataMux(qConn, dataEnc, true, p.Watchdog.DataAckTimeout),
		Path:          pathKind,
		SetupDuration: time.Since(start),
		IsClient:      true,
		OnClose:       carrierClose,
	}, tunnel.SessionConfig{
		SMux: tunnel.SMuxConfig{
			MaxFrameSize:         tunnel.DefaultMaxFrameSize,
			MaxStreamBuffer:      tunnel.DefaultDirectStreamBuffer,
			MaxConcurrentStreams: tunnel.DefaultDirectMaxConcurrentStreams,
		},
		Watchdog: p.Watchdog,
		Now:      p.Now,
		NowMono:  p.NowMono,
	})
	if err != nil {
		_ = carrierClose()
		return nil, err
	}

	cleanupOnErr = false
	return &lend.DirectResult{Session: sess}, nil
}

// EstablishHost runs the Provider (ICE controlled, QUIC server) direct path
// attempt. Incoming PathCandidates waves are fed via remoteCandCh; cancelling
// ctx (e.g. on path_choose{relay} or /v1/lend loss) tears down ICE/QUIC cleanly.
func (pr *Provider) EstablishHost(ctx context.Context, p lend.DirectAttemptParams, remoteCandCh <-chan lend.PathCandidates) (*lend.DirectResult, error) {
	if p.Signaling == nil || p.Ticket == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "direct host requires signaling channel and ticket")
	}
	if p.CheckDeadline != nil {
		if err := p.CheckDeadline(); err != nil {
			return nil, err
		}
	}
	start := time.Now()

	agent, fnet, stunEnabled, err := pr.newGrantedICEAgent(p.Token, "host", p.STUNURI, p.STUNGatherTimeout)
	if err != nil {
		return nil, err
	}
	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			_ = agent.Close()
			fnet.CloseAll()
		}
	}()

	iceConn, pathKind, pktConn, err := pr.runICENegotiation(ctx, ctx, agent, fnet, stunEnabled, false, p, remoteCandCh, nil)
	if err != nil {
		return nil, err
	}

	nowFn := p.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	tlsCfg, err := lend.DirectServerTLSConfig(p.HostPriv, p.ExpectedCallerPub, nowFn())
	if err != nil {
		_ = pktConn.Close()
		return nil, err
	}
	if pr.DirectTLSConfigOverride != nil {
		tlsCfg = pr.DirectTLSConfigOverride("host", tlsCfg)
	}

	qTr := &quic.Transport{Conn: pktConn}
	quicCfg := buildQUICConfig(ctx)
	ln, err := qTr.Listen(tlsCfg, quicCfg)
	if err != nil {
		_ = qTr.Close()
		_ = pktConn.Close()
		return nil, envelope.New(envelope.CodeInternal, "listen direct QUIC: %v", err)
	}
	qConn, err := ln.Accept(ctx)
	_ = ln.Close()
	if err != nil {
		_ = qTr.Close()
		_ = pktConn.Close()
		return nil, classifyQUICError(ctx, ctx, p.CheckDeadline, "direct QUIC accept", err)
	}
	pktConn.onAbort = func() {
		_ = qConn.CloseWithError(0x1, "ice pair changed")
		_ = qTr.Close()
	}

	epoch := p.Epoch
	if epoch == 0 {
		epoch = 1
	}
	dataEnc, ctlEnc, err := handshakeHostQUICLanes(ctx, qConn, p, epoch)
	if err != nil {
		_ = qConn.CloseWithError(0x1, "lane handshake failed")
		_ = qTr.Close()
		_ = pktConn.Close()
		return nil, classifyLaneHandshakeError(ctx, ctx, p.CheckDeadline, err)
	}

	var closeOnce sync.Once
	carrierClose := func() error {
		closeOnce.Do(func() {
			// Give any final ctl stream write (e.g. terminal_ack + FIN) a brief
			// window to reach the peer before QUIC CONNECTION_CLOSE discards
			// unacknowledged stream frames; returns immediately once peer closes.
			select {
			case <-qConn.Context().Done():
			case <-time.After(100 * time.Millisecond):
			}
			_ = qConn.CloseWithError(0, "session closed")
			_ = qTr.Close()
			_ = pktConn.Close()
			_ = iceConn.Close()
			_ = agent.Close()
			fnet.CloseAll()
		})
		return nil
	}

	sess, err := tunnel.NewSession(&tunnel.LanePair{
		Data:          dataEnc,
		Ctl:           ctlEnc,
		DataMux:       newQUICDataMux(qConn, dataEnc, false, p.Watchdog.DataAckTimeout),
		Path:          pathKind,
		SetupDuration: time.Since(start),
		IsClient:      false,
		OnClose:       carrierClose,
	}, tunnel.SessionConfig{
		SMux: tunnel.SMuxConfig{
			MaxFrameSize:         tunnel.DefaultMaxFrameSize,
			MaxStreamBuffer:      tunnel.DefaultDirectStreamBuffer,
			MaxConcurrentStreams: tunnel.DefaultDirectMaxConcurrentStreams,
		},
		Watchdog: p.Watchdog,
		Now:      p.Now,
		NowMono:  p.NowMono,
		OnCommit: p.OnCommit,
	})
	if err != nil {
		_ = carrierClose()
		return nil, err
	}

	cleanupOnErr = false
	return &lend.DirectResult{Session: sess}, nil
}

func (pr *Provider) runICENegotiation(
	attemptCtx context.Context,
	parentCtx context.Context,
	agent *ice.Agent,
	fnet *FilteredNet,
	stunEnabled bool,
	isCaller bool,
	p lend.DirectAttemptParams,
	remoteCandCh <-chan lend.PathCandidates,
	sigErrCh <-chan error,
) (*ice.Conn, tunnel.PathKind, *icePacketConn, error) {
	expectedHostCount, err := fnet.EligibleLocalIPCount()
	if err != nil {
		return nil, "", nil, &lend.DirectFallbackError{Reason: tunnel.FallbackNoCandidates, Err: err}
	}
	if expectedHostCount == 0 {
		return nil, "", nil, &lend.DirectFallbackError{Reason: tunnel.FallbackNoCandidates, Err: errors.New("no eligible local IPv4 interfaces")}
	}

	ufrag, pwd, err := agent.GetLocalUserCredentials()
	if err != nil {
		return nil, "", nil, envelope.New(envelope.CodeInternal, "read ICE credentials: %v", err)
	}

	// Two-wave bounded local gathering (spec §3):
	// Wave 1: host candidates sent immediately.
	// Wave 2 (when stunEnabled): <=1 srflx candidate within 1 s cap + complete=true.
	// Total <= MaxCandidatesPerSide (8).
	var (
		gatherMu     sync.Mutex
		hostCands    []string
		hostSeen     = map[string]bool{}
		srflxCand    string
		gatherDoneCh = make(chan struct{})
		gatherDone   bool
		hostReadyCh  = make(chan struct{})
		hostReady    bool
		srflxReadyCh = make(chan struct{})
		srflxReady   bool
	)
	maxHost := lend.MaxCandidatesPerSide
	if stunEnabled {
		maxHost = lend.MaxCandidatesPerSide - 1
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
		switch c.Type() {
		case ice.CandidateTypeHost:
			if len(hostCands) >= maxHost {
				return
			}
			key := fmt.Sprintf("host:%s:%d", c.Address(), c.Port())
			if hostSeen[key] {
				return
			}
			hostSeen[key] = true
			hostCands = append(hostCands, c.Marshal())
			if len(hostCands) >= expectedHostCount || len(hostCands) >= maxHost {
				if !hostReady {
					hostReady = true
					close(hostReadyCh)
				}
			}
		case ice.CandidateTypeServerReflexive:
			if !stunEnabled || srflxCand != "" {
				return
			}
			key := fmt.Sprintf("host:%s:%d", c.Address(), c.Port())
			if hostSeen[key] {
				return
			}
			srflxCand = c.Marshal()
			if !srflxReady {
				srflxReady = true
				close(srflxReadyCh)
			}
		}
	}); err != nil {
		return nil, "", nil, envelope.New(envelope.CodeInternal, "register ICE OnCandidate: %v", err)
	}

	if err := agent.GatherCandidates(); err != nil {
		return nil, "", nil, &lend.DirectFallbackError{Reason: tunnel.FallbackUDPBlocked, Err: err}
	}

	// Send Wave 1 immediately once host candidates settle, then Wave 2 (if STUN).
	sendErrCh := make(chan error, 1)
	go func() {
		settle := time.NewTimer(hostWaveSettleDelay)
		select {
		case <-hostReadyCh:
			settle.Stop()
		case <-gatherDoneCh:
			settle.Stop()
		case <-settle.C:
		case <-attemptCtx.Done():
			settle.Stop()
			return
		}

		gatherMu.Lock()
		wave1 := append([]string(nil), hostCands...)
		gatherMu.Unlock()

		if err := p.Signaling.SendCandidates(attemptCtx, lend.PathCandidates{
			Attempt:    1,
			Ufrag:      ufrag,
			Pwd:        pwd,
			Candidates: wave1,
			Complete:   !stunEnabled,
		}); err != nil {
			sendErrCh <- err
			return
		}
		if !stunEnabled {
			return
		}

		stunCap := p.STUNGatherTimeout
		if stunCap <= 0 {
			stunCap = lend.DefaultSTUNGatherTimeout
		}
		stunTimer := time.NewTimer(stunCap)
		select {
		case <-srflxReadyCh:
			stunTimer.Stop()
		case <-gatherDoneCh:
			stunTimer.Stop()
		case <-stunTimer.C:
		case <-attemptCtx.Done():
			stunTimer.Stop()
			return
		}

		gatherMu.Lock()
		var wave2 []string
		if srflxCand != "" && len(wave1) < lend.MaxCandidatesPerSide {
			wave2 = []string{srflxCand}
		}
		gatherMu.Unlock()

		if err := p.Signaling.SendCandidates(attemptCtx, lend.PathCandidates{
			Attempt:    1,
			Ufrag:      ufrag,
			Pwd:        pwd,
			Candidates: wave2,
			Complete:   true,
		}); err != nil {
			sendErrCh <- err
		}
	}()

	// Receive Wave 1 from peer to get remote (ufrag, pwd) and initial candidates.
	// Enforce spec §3 caps: <=2 waves, attempt==1, constant (ufrag, pwd),
	// <=MaxCandidatesPerSide (8) tuples, <=MaxCandidatePairs (64) pairs, and
	// wave 2 containing at most 1 srflx candidate (G3-A3, G3-A10).
	var (
		remoteUfrag string
		remotePwd   string
		remoteSeen  = map[string]bool{}
		remoteCount int
		remoteDone  bool
		waveNum     int
	)
	localSlots := expectedHostCount
	if stunEnabled && localSlots < lend.MaxCandidatesPerSide {
		localSlots++
	}
	if localSlots < 1 {
		localSlots = 1
	}
	maxRemoteForPairs := lend.MaxCandidatePairs / localSlots
	if maxRemoteForPairs > lend.MaxCandidatesPerSide {
		maxRemoteForPairs = lend.MaxCandidatesPerSide
	}
	addWave := func(w lend.PathCandidates) {
		waveNum++
		if waveNum > 2 || w.Attempt != 1 {
			return
		}
		if waveNum == 2 && (w.Ufrag != remoteUfrag || w.Pwd != remotePwd) {
			return
		}
		wave2Added := 0
		for _, raw := range w.Candidates {
			if remoteCount >= maxRemoteForPairs {
				break
			}
			cand, key, verr := ValidateRemoteCandidate(raw, pr.AllowLoopbackForTest)
			if verr != nil {
				continue
			}
			if waveNum == 2 {
				if cand.Type() != ice.CandidateTypeServerReflexive || wave2Added >= 1 {
					continue
				}
			}
			if remoteSeen[key] {
				continue
			}
			if aerr := agent.AddRemoteCandidate(cand); aerr != nil {
				continue
			}
			remoteSeen[key] = true
			remoteCount++
			if waveNum == 2 {
				wave2Added++
			}
		}
		if w.Complete || waveNum >= 2 {
			remoteDone = true
		}
	}

	select {
	case w, ok := <-remoteCandCh:
		if !ok {
			if sigErrCh != nil {
				select {
				case serr := <-sigErrCh:
					if serr != nil {
						return nil, "", nil, serr
					}
				default:
				}
			}
			return nil, "", nil, envelope.New(envelope.CodeBrokerUnreachable, "signaling closed before receiving remote candidates")
		}
		remoteUfrag = w.Ufrag
		remotePwd = w.Pwd
		addWave(w)
	case serr := <-sendErrCh:
		return nil, "", nil, serr
	case <-attemptCtx.Done():
		if p.CheckDeadline != nil {
			if derr := p.CheckDeadline(); derr != nil {
				return nil, "", nil, derr
			}
		}
		if parentCtx.Err() != nil {
			return nil, "", nil, parentCtx.Err()
		}
		return nil, "", nil, &lend.DirectFallbackError{Reason: tunnel.FallbackICETimeout, Err: attemptCtx.Err()}
	}

	// If peer sent complete=true with zero valid candidates, fail fast.
	if remoteDone && remoteCount == 0 {
		return nil, "", nil, &lend.DirectFallbackError{Reason: tunnel.FallbackNoCandidates, Err: errors.New("peer advertised zero valid candidates")}
	}

	// Continue ingesting Wave 2 (if any) concurrently with ICE Dial/Accept.
	var wave2WG sync.WaitGroup
	noRemoteCandsCh := make(chan struct{}, 1)
	if !remoteDone {
		wave2WG.Add(1)
		go func() {
			defer wave2WG.Done()
			for {
				select {
				case w, ok := <-remoteCandCh:
					if !ok {
						return
					}
					addWave(w)
					if w.Complete {
						if remoteCount == 0 {
							select {
							case noRemoteCandsCh <- struct{}{}:
							default:
							}
						}
						return
					}
				case <-attemptCtx.Done():
					return
				}
			}
		}()
	}

	// Watch for zero remote candidates after Wave 2 completes.
	dialCtx, cancelDial := context.WithCancel(attemptCtx)
	defer cancelDial()
	go func() {
		select {
		case <-noRemoteCandsCh:
			cancelDial()
		case <-dialCtx.Done():
		}
	}()

	var iceConn *ice.Conn
	if isCaller {
		iceConn, err = agent.Dial(dialCtx, remoteUfrag, remotePwd)
	} else {
		iceConn, err = agent.Accept(dialCtx, remoteUfrag, remotePwd)
	}
	cancelDial()
	wave2WG.Wait()
	if err != nil {
		if p.CheckDeadline != nil {
			if derr := p.CheckDeadline(); derr != nil {
				return nil, "", nil, derr
			}
		}
		if parentCtx.Err() != nil {
			return nil, "", nil, parentCtx.Err()
		}
		select {
		case <-noRemoteCandsCh:
			return nil, "", nil, &lend.DirectFallbackError{Reason: tunnel.FallbackNoCandidates, Err: err}
		default:
		}
		return nil, "", nil, &lend.DirectFallbackError{Reason: tunnel.FallbackICETimeout, Err: err}
	}

	pair, err := agent.GetSelectedCandidatePair()
	if err != nil || pair == nil || pair.Local == nil || pair.Remote == nil {
		_ = iceConn.Close()
		return nil, "", nil, &lend.DirectFallbackError{Reason: tunnel.FallbackICETimeout, Err: errors.New("no selected ICE candidate pair")}
	}

	localAddr := &net.UDPAddr{IP: net.ParseIP(pair.Local.Address()), Port: pair.Local.Port()}
	remoteAddr := &net.UDPAddr{IP: net.ParseIP(pair.Remote.Address()), Port: pair.Remote.Port()}
	if localAddr.IP == nil || remoteAddr.IP == nil {
		_ = iceConn.Close()
		return nil, "", nil, &lend.DirectFallbackError{Reason: tunnel.FallbackICETimeout, Err: errors.New("selected ICE pair has non-literal address")}
	}
	// Validate selected remote endpoint (including inbound prflx learned during
	// connectivity checks) against the remote IP and port policy (G3-A3).
	if _, verr := ValidateRemoteEndpoint(pair.Remote.Address(), pair.Remote.Port(), pr.AllowLoopbackForTest); verr != nil {
		_ = iceConn.Close()
		return nil, "", nil, envelope.New(envelope.CodeGuardRefused, "selected remote ICE endpoint disallowed by policy")
	}

	// Locate and synchronously pin the real local UDPConn bound by FilteredNet
	// (including NAT-mapped srflx pairs whose RelatedAddress() pion/ice masks to
	// 0.0.0.0:9) so SetReadBuffer/SetWriteBuffer and pair pinning always succeed
	// (spec §2, G3-A4).
	pinLocalAt := localAddr
	if rel := pair.Local.RelatedAddress(); rel != nil && rel.Address != "" && rel.Port > 0 {
		if relIP := net.ParseIP(rel.Address); relIP != nil && !relIP.IsUnspecified() {
			pinLocalAt = &net.UDPAddr{IP: relIP, Port: rel.Port}
		}
	}
	pinnedInner, ok := fnet.PinSelectedPair(pinLocalAt, remoteAddr)
	if !ok {
		_ = iceConn.Close()
		return nil, "", nil, envelope.New(envelope.CodeInternal, "unable to pin local UDP socket for selected ICE pair")
	}
	var bufTarget udpBufferSetter
	if bs, ok := pinnedInner.(udpBufferSetter); ok {
		bufTarget = bs
	}

	pktConn, err := newICEPacketConn(iceConn, localAddr, remoteAddr, bufTarget, nil)
	if err != nil {
		_ = iceConn.Close()
		return nil, "", nil, err
	}

	// Abort immediately if pion/ice ever switches the selected pair (spec §2).
	pinnedLocal := pair.Local.String()
	pinnedRemote := pair.Remote.String()
	_ = agent.OnSelectedCandidatePairChange(func(local, remote ice.Candidate) {
		if local == nil || remote == nil {
			pktConn.Abort()
			return
		}
		if local.String() != pinnedLocal || remote.String() != pinnedRemote {
			pktConn.Abort()
		}
	})

	// Path classification (spec §4 rule 8):
	// direct_lan iff BOTH endpoints are host AND remote IP is inside the
	// selected local non-point-to-point interface's on-link IPv4 prefix.
	pathKind := tunnel.PathDirectP2P
	if pair.Local.Type() == ice.CandidateTypeHost &&
		pair.Remote.Type() == ice.CandidateTypeHost &&
		fnet.IsOnLink(pair.Local.Address(), pair.Remote.Address()) {
		pathKind = tunnel.PathDirectLAN
	}

	return iceConn, pathKind, pktConn, nil
}

func buildQUICConfig(ctx context.Context) *quic.Config {
	hsTimeout := lend.DefaultDirectTimeout
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl); rem > 0 && rem < hsTimeout {
			hsTimeout = rem
		}
	}
	const (
		initStreamWin = 256 * 1024
		maxStreamWin  = 1 * 1024 * 1024
		// Guarantee positive connection-level flow-control headroom for
		// direct-ctl and direct-data even if all MaxConcurrentStreams (32)
		// admitted ADB substreams have paused readers at full stream window
		// (spec §§5.2, 5.4, G3-A2).
		initConnWin = uint64(tunnel.DefaultDirectMaxConcurrentStreams)*initStreamWin + 1024*1024
		maxConnWin  = uint64(tunnel.DefaultDirectMaxConcurrentStreams)*maxStreamWin + 2*1024*1024
	)
	return &quic.Config{
		HandshakeIdleTimeout:           hsTimeout,
		MaxIdleTimeout:                 quicMaxIdleBackstop,
		KeepAlivePeriod:                0, // independent ctl watchdog owns liveness (spec §5.4)
		MaxIncomingStreams:             64,
		MaxIncomingUniStreams:          -1,
		Allow0RTT:                      false,
		EnableDatagrams:                false,
		InitialStreamReceiveWindow:     initStreamWin,
		MaxStreamReceiveWindow:         maxStreamWin,
		InitialConnectionReceiveWindow: initConnWin,
		MaxConnectionReceiveWindow:     maxConnWin,
	}
}

func handshakeCallerQUICLanes(
	ctx context.Context,
	qConn *quic.Conn,
	p lend.DirectAttemptParams,
	epoch uint64,
	now time.Time,
) (*tunnel.EncryptedConn, *tunnel.EncryptedConn, error) {
	dataChannel := fmt.Sprintf("direct-data/%d", epoch)
	ctlChannel := fmt.Sprintf("direct-ctl/%d", epoch)

	dataAuth := tunnel.CallerAuth{
		ExpectedHostPub:    p.ExpectedHostPub,
		DisklessX25519Priv: p.CallerDataPriv,
		CheckDeadline:      p.CheckDeadline,
	}
	ctlAuth := dataAuth
	if p.CtlCheckDeadline != nil {
		ctlAuth.CheckDeadline = p.CtlCheckDeadline
	}

	laneCtx, cancelLanes := context.WithCancel(ctx)
	defer cancelLanes()

	type res struct {
		enc *tunnel.EncryptedConn
		err error
	}
	dataCh := make(chan res, 1)
	ctlCh := make(chan res, 1)

	openLane := func(tag byte, chName string, streamID uint32, auth tunnel.CallerAuth, out chan<- res) {
		st, err := qConn.OpenStreamSync(laneCtx)
		if err != nil {
			cancelLanes()
			out <- res{err: err}
			return
		}
		if dl, ok := laneCtx.Deadline(); ok {
			_ = st.SetWriteDeadline(dl)
		}
		if _, err := st.Write([]byte{tag}); err != nil {
			_ = st.Close()
			cancelLanes()
			out <- res{err: err}
			return
		}
		_ = st.SetWriteDeadline(time.Time{})
		enc, err := tunnel.HandshakeCallerConn(laneCtx, newQUICStreamConn(st, qConn), p.Ticket, auth, chName, streamID, now)
		if err != nil {
			_ = st.Close()
			cancelLanes()
			out <- res{err: err}
			return
		}
		out <- res{enc: enc}
	}

	go openLane(laneTagData, dataChannel, 0, dataAuth, dataCh)
	go openLane(laneTagCtl, ctlChannel, 1, ctlAuth, ctlCh)

	dRes := <-dataCh
	cRes := <-ctlCh
	if dRes.err != nil || cRes.err != nil {
		if dRes.enc != nil {
			_ = dRes.enc.Close()
		}
		if cRes.enc != nil {
			_ = cRes.enc.Close()
		}
		if dRes.err != nil {
			return nil, nil, dRes.err
		}
		return nil, nil, cRes.err
	}
	return dRes.enc, cRes.enc, nil
}

func handshakeHostQUICLanes(
	ctx context.Context,
	qConn *quic.Conn,
	p lend.DirectAttemptParams,
	epoch uint64,
) (*tunnel.EncryptedConn, *tunnel.EncryptedConn, error) {
	dataChannel := fmt.Sprintf("direct-data/%d", epoch)
	ctlChannel := fmt.Sprintf("direct-ctl/%d", epoch)

	dataAuth := tunnel.HostAuth{
		Ticket:        p.Ticket,
		HostPriv:      p.HostPriv,
		HostEphPriv:   p.HostEphPriv,
		CheckFence:    p.CheckFence,
		CheckDeadline: p.CheckDeadline,
	}
	ctlAuth := dataAuth
	if p.CtlCheckFence != nil {
		ctlAuth.CheckFence = p.CtlCheckFence
	}
	if p.CtlCheckDeadline != nil {
		ctlAuth.CheckDeadline = p.CtlCheckDeadline
	}

	laneCtx, cancelLanes := context.WithCancel(ctx)
	defer cancelLanes()

	var (
		dataSt *quic.Stream
		ctlSt  *quic.Stream
	)
	for dataSt == nil || ctlSt == nil {
		st, err := qConn.AcceptStream(laneCtx)
		if err != nil {
			if dataSt != nil {
				_ = dataSt.Close()
			}
			if ctlSt != nil {
				_ = ctlSt.Close()
			}
			return nil, nil, err
		}
		if dl, ok := laneCtx.Deadline(); ok {
			_ = st.SetReadDeadline(dl)
		}
		var tag [1]byte
		if _, err := io.ReadFull(st, tag[:]); err != nil {
			_ = st.Close()
			if dataSt != nil {
				_ = dataSt.Close()
			}
			if ctlSt != nil {
				_ = ctlSt.Close()
			}
			return nil, nil, err
		}
		_ = st.SetReadDeadline(time.Time{})
		switch tag[0] {
		case laneTagData:
			if dataSt != nil {
				_ = st.Close()
				_ = dataSt.Close()
				if ctlSt != nil {
					_ = ctlSt.Close()
				}
				return nil, nil, envelope.New(envelope.CodeApprovalBindingFailed, "duplicate direct-data QUIC stream")
			}
			dataSt = st
		case laneTagCtl:
			if ctlSt != nil {
				_ = st.Close()
				_ = ctlSt.Close()
				if dataSt != nil {
					_ = dataSt.Close()
				}
				return nil, nil, envelope.New(envelope.CodeApprovalBindingFailed, "duplicate direct-ctl QUIC stream")
			}
			ctlSt = st
		default:
			_ = st.Close()
			if dataSt != nil {
				_ = dataSt.Close()
			}
			if ctlSt != nil {
				_ = ctlSt.Close()
			}
			return nil, nil, envelope.New(envelope.CodeApprovalBindingFailed, "unknown direct QUIC lane tag 0x%02x", tag[0])
		}
	}

	type res struct {
		enc *tunnel.EncryptedConn
		err error
	}
	dataCh := make(chan res, 1)
	ctlCh := make(chan res, 1)

	go func() {
		enc, err := tunnel.HandshakeHostConn(laneCtx, newQUICStreamConn(dataSt, qConn), dataAuth, dataChannel, 0)
		if err != nil {
			_ = dataSt.Close()
			cancelLanes()
			dataCh <- res{err: err}
			return
		}
		dataCh <- res{enc: enc}
	}()
	go func() {
		enc, err := tunnel.HandshakeHostConn(laneCtx, newQUICStreamConn(ctlSt, qConn), ctlAuth, ctlChannel, 1)
		if err != nil {
			_ = ctlSt.Close()
			cancelLanes()
			ctlCh <- res{err: err}
			return
		}
		ctlCh <- res{enc: enc}
	}()

	dRes := <-dataCh
	cRes := <-ctlCh
	if dRes.err != nil || cRes.err != nil {
		if dRes.enc != nil {
			_ = dRes.enc.Close()
		}
		if cRes.enc != nil {
			_ = cRes.enc.Close()
		}
		if dRes.err != nil {
			return nil, nil, dRes.err
		}
		return nil, nil, cRes.err
	}
	return dRes.enc, cRes.enc, nil
}

// isSecurityOrPolicyCode reports whether code must NEVER fall back to relay
// (spec §4 rule 4: pin, binding, fence, deadline, policy failures fail closed).
func isSecurityOrPolicyCode(code envelope.Code) bool {
	switch code {
	case envelope.CodeApprovalBindingFailed,
		envelope.CodeTicketInvalid,
		envelope.CodeFenceMismatch,
		envelope.CodeLeaseExpired,
		envelope.CodeCapabilityUnsupported,
		envelope.CodeGuardRefused,
		envelope.CodePreempted,
		envelope.CodeSuperseded:
		return true
	default:
		return false
	}
}

func classifyQUICError(parentCtx, attemptCtx context.Context, checkDeadline tunnel.DeadlineCheck, phase string, err error) error {
	if checkDeadline != nil {
		if derr := checkDeadline(); derr != nil {
			return derr
		}
	}
	var envErr *envelope.Error
	if errors.As(err, &envErr) {
		if isSecurityOrPolicyCode(envErr.Code) {
			return envErr
		}
	}
	// RFC 9001 CRYPTO_ERROR (0x0100..0x01ff) carries TLS alerts (bad certificate,
	// no application protocol, handshake failure from peer pin check, etc.).
	// Pin/ALPN/TLS verification failures MUST NEVER fall back to relay (spec §4 rule 4).
	var qErr *quic.TransportError
	if errors.As(err, &qErr) && qErr.ErrorCode >= 0x0100 && qErr.ErrorCode <= 0x01ff {
		return envelope.New(envelope.CodeApprovalBindingFailed, "%s rejected by TLS pin or ALPN policy", phase)
	}
	var alertErr tls.AlertError
	if errors.As(err, &alertErr) {
		return envelope.New(envelope.CodeApprovalBindingFailed, "%s rejected by TLS alert", phase)
	}
	if parentCtx.Err() != nil {
		return parentCtx.Err()
	}
	return &lend.DirectFallbackError{Reason: tunnel.FallbackQUICTimeout, Err: err}
}

func classifyLaneHandshakeError(parentCtx, attemptCtx context.Context, checkDeadline tunnel.DeadlineCheck, err error) error {
	if checkDeadline != nil {
		if derr := checkDeadline(); derr != nil {
			return derr
		}
	}
	var envErr *envelope.Error
	if errors.As(err, &envErr) && isSecurityOrPolicyCode(envErr.Code) {
		return envErr
	}
	if parentCtx.Err() != nil {
		return parentCtx.Err()
	}
	return &lend.DirectFallbackError{Reason: tunnel.FallbackQUICTimeout, Err: err}
}
