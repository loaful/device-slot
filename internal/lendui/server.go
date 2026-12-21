// Package lendui serves the ephemeral loopback lend page for macOS click-to-lend
// (v0.3.0 spec §§6, 7, 8). It is imported exclusively by internal/cli (enforced
// by internal/archtest), binds only literal tcp4 127.0.0.1:0 while its worker
// lives, never exposes an ADB proxy, never sets cookies or CORS headers,
// enforces exact Host on every request, exchanges a single-use 256-bit #boot=
// fragment for a session token kept in tab-scoped sessionStorage for same-tab
// reload recovery and required on every state read and POST-only JSON mutation
// (exact Origin + Sec-Fetch-Site: same-origin), and invalidates every token
// when closed.
package lendui

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/sanitize"
)

//go:embed assets/index.html
var embeddedIndexHTML []byte

//go:embed assets/app.js
var embeddedAppJS []byte

//go:embed assets/app.css
var embeddedAppCSS []byte

//go:embed assets/tokens.css
var embeddedTokensCSS []byte

const (
	PhaseConnecting = "connecting"
	PhasePending    = "pending"
	PhaseGranting   = "granting"
	PhaseActive     = "active"
	PhaseEnded      = "ended"

	KeepAwakeOff         = "off"
	KeepAwakeStarting    = "starting"
	KeepAwakeActive      = "active"
	KeepAwakeEnded       = "ended"
	KeepAwakeUnavailable = "unavailable"

	HeaderSessionToken = "X-Device-Slot-Token"

	cspHeaderValue = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"

	maxJSONBodyBytes  = 4096
	maxPendingBoots   = 16
	maxActiveSessions = 32
	longPollMaxWait   = 5 * time.Second
	tokenRandomBytes  = 32 // 256-bit random tokens

	// DefaultUnattendedPickerTimeout is the v0.7.0 spec D5.4 / S3 proposed
	// pre-Grant unattended-picker auto-cancel timeout:
	// 60 s worst-case background-tab timer throttle + 5 s longPollMaxWait + 10 s margin.
	// S3 is an explicit timeout policy (NOT a tab-closed proof); adjust this
	// constant or set DefaultUnattendedPickerPolicy().Enabled = false to switch
	// or disable the policy in one place.
	DefaultUnattendedPickerTimeout = 75 * time.Second
)

// UnattendedPickerPolicy configures the explicit pre-Grant unattended-picker
// auto-cancel policy (v0.7.0 spec D5.4 / S3). Before Grant (during
// PhaseConnecting or PhasePending), if no authenticated GET /api/state poll is
// active or arrives for Timeout, the server ends the pre-Grant wait as a silent
// Cancel so the invitation rid stays unconsumed and re-enterable. Once Grant is
// submitted (PhaseGranting or PhaseActive), this timer is stopped permanently
// and closing the tab never interrupts an active lend.
type UnattendedPickerPolicy struct {
	Enabled bool
	Timeout time.Duration
}

// DefaultUnattendedPickerPolicy returns the default v0.7.0 spec S3 policy.
func DefaultUnattendedPickerPolicy() UnattendedPickerPolicy {
	return UnattendedPickerPolicy{
		Enabled: true,
		Timeout: DefaultUnattendedPickerTimeout,
	}
}

// Config configures one ephemeral loopback lend UI server.
type Config struct {
	// InitialPhase optionally starts the server in PhaseConnecting (read-only,
	// zero device list, zero caller strings, 409 Conflict on grant/deny/refresh)
	// until SetPending is called after TLS 1.3 key pinning and Request verification.
	// Empty defaults to PhasePending.
	InitialPhase     string
	Prompt           lend.ConsentPrompt
	KeepAwakeDefault bool
	RefreshDevices   func(ctx context.Context) ([]lend.DeviceOption, error)
	// OnCancel is optionally invoked when the owner cancels during
	// PhaseConnecting so the worker aborts broker dial/bootstrap cleanly
	// without consuming rid.
	OnCancel func()
	OnStop   func(ctx context.Context) error
	Now      func() time.Time
	// UnattendedPicker optionally overrides DefaultUnattendedPickerPolicy()
	// (v0.7.0 spec D5.4 / S3). When nil, DefaultUnattendedPickerPolicy() applies.
	// Passing &UnattendedPickerPolicy{Enabled: false} disables auto-cancel.
	UnattendedPicker *UnattendedPickerPolicy
	// LongPollMaxWait optionally overrides longPollMaxWait (5 s) in tests.
	LongPollMaxWait time.Duration
}

// Decision is the device owner's explicit decision submitted via the lend page.
type Decision struct {
	Selection lend.ConsentSelection
	KeepAwake bool
}

// DeviceView is one host device entry rendered by the picker across all four
// device kinds (v1.0.0 spec §9.3).
type DeviceView struct {
	Platform       string `json:"platform,omitempty"`
	Kind           string `json:"kind,omitempty"`
	Serial         string `json:"serial"`
	State          string `json:"state"`
	Model          string `json:"model,omitempty"`
	OSVersion      string `json:"os_version,omitempty"`
	WDAEligibility string `json:"wda_eligibility,omitempty"`
	RequiresBoot   bool   `json:"requires_boot,omitempty"`
	DisplayName    string `json:"display_name"`
	TransportID    uint64 `json:"transport_id,omitempty"`
	SelectionToken string `json:"selection_token"`
	Busy           bool   `json:"busy,omitempty"`
	BusyReason     string `json:"busy_reason,omitempty"`
	Ready          bool   `json:"ready"`
}

func deviceSelectionToken(d lend.DeviceOption) string {
	h := sha256.New()
	_, _ = io.WriteString(h, "device-slot-lendui-select-v2\x00")
	_, _ = io.WriteString(h, d.Serial)
	_, _ = io.WriteString(h, "\x00")
	_, _ = io.WriteString(h, strconv.FormatUint(d.EffectiveTransportID(), 10))
	_, _ = io.WriteString(h, "\x00")
	_, _ = io.WriteString(h, d.EffectivePlatform())
	_, _ = io.WriteString(h, "\x00")
	_, _ = io.WriteString(h, d.EffectiveDeviceKind())
	_, _ = io.WriteString(h, "\x00")
	_, _ = io.WriteString(h, string(d.WDAEligibility))
	_, _ = io.WriteString(h, "\x00")
	_, _ = io.WriteString(h, d.DeviceSet)
	_, _ = io.WriteString(h, "\x00")
	_, _ = io.WriteString(h, d.CoreDeviceID)
	_, _ = io.WriteString(h, "\x00")
	_, _ = io.WriteString(h, d.DisplayName())
	_, _ = io.WriteString(h, "\x00")
	_, _ = io.WriteString(h, d.State)
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:16])
}

// ActiveView describes the currently active lend shown after Grant.
type ActiveView struct {
	LeaseID          string                `json:"lease_id"`
	Platform         string                `json:"platform,omitempty"`
	DeviceKind       string                `json:"device_kind,omitempty"`
	Serial           string                `json:"serial"`
	Model            string                `json:"model,omitempty"`
	Fence            uint64                `json:"fence"`
	Rights           lend.Rights           `json:"rights"`
	Path             string                `json:"path,omitempty"`
	FallbackReason   string                `json:"fallback_reason,omitempty"`
	OwnerAttribution *lend.PathAttribution `json:"owner_attribution,omitempty"`
	// Link is the live zero-secret link telemetry (path, epoch, RTT,
	// reconnects), refreshed by RefreshLink.
	Link *lend.LinkStatus `json:"link,omitempty"`
	// WDAStatus is the closed post-Commit WDA verification status
	// ("ready" | "runner_failed" | "not_loopback" | "udid_mismatch" | "port_in_use").
	// Empty before post-Commit verification settles; never "ready" before verification.
	WDAStatus   string `json:"wda_status,omitempty"`
	StartedAt   string `json:"started_at"`
	ExpiresAt   string `json:"expires_at"`
	ExpiresUnix int64  `json:"expires_unix"`
	TTLSec      int    `json:"ttl_sec"`
}

// StateSnapshot is the JSON payload returned by GET /api/state and POST mutations.
type StateSnapshot struct {
	Version           uint64                `json:"version"`
	Phase             string                `json:"phase"`
	NowUnix           int64                 `json:"now_unix"`
	CallerLabel       string                `json:"caller_label"`
	CallerFingerprint string                `json:"caller_fingerprint"`
	Broker            string                `json:"broker"`
	RequestedRights   lend.Rights           `json:"requested_rights"`
	PlatformFilter    lend.PlatformFilter   `json:"platform_filter,omitempty"`
	KindFilter        lend.KindFilter       `json:"kind_filter,omitempty"`
	RequireScreen     bool                  `json:"require_screen,omitempty"`
	RequestedTTLSec   int                   `json:"requested_ttl_sec"`
	MaxGrantTTLSec    int                   `json:"max_grant_ttl_sec"`
	EffectiveTTLSec   int                   `json:"effective_ttl_sec"`
	AdvisoryCommand   string                `json:"advisory_command,omitempty"`
	OfferExpiresAt    string                `json:"offer_expires_at"`
	OfferExpiresUnix  int64                 `json:"offer_expires_unix"`
	KeepAwakeDefault  bool                  `json:"keep_awake_default"`
	KeepAwakeActive   bool                  `json:"keep_awake_active"`
	KeepAwakeStatus   string                `json:"keep_awake_status,omitempty"`
	Devices           []DeviceView          `json:"devices"`
	DiscoveryError    string                `json:"discovery_error,omitempty"`
	Active            *ActiveView           `json:"active,omitempty"`
	TerminalCause     string                `json:"terminal_cause,omitempty"`
	TerminalDetail    string                `json:"terminal_detail,omitempty"`
	CloseReport       *lend.CloseReport     `json:"close_report,omitempty"`
	OwnerAttribution  *lend.PathAttribution `json:"owner_attribution,omitempty"`
	CallerAttribution *lend.PathAttribution `json:"caller_attribution,omitempty"`
	EndedAt           string                `json:"ended_at,omitempty"`
}

type bootEntry struct {
	token     string
	createdAt time.Time
}

type sessionEntry struct {
	token     string
	createdAt time.Time
}

// Server serves the ephemeral loopback lend page for one lend worker.
type Server struct {
	ln           net.Listener
	httpSrv      *http.Server
	host         string // literal "127.0.0.1:<port>"
	origin       string // literal "http://127.0.0.1:<port>"
	nowFn        func() time.Time
	refresh      func(ctx context.Context) ([]lend.DeviceOption, error)
	longPollWait time.Duration

	indexHTML []byte
	appJS     []byte
	appCSS    []byte
	tokensCSS []byte

	mu               sync.Mutex
	closed           bool
	closedCh         chan struct{}
	notifyCh         chan struct{}
	version          uint64
	phase            string
	prompt           lend.ConsentPrompt
	devices          []lend.DeviceOption
	discoveryErr     string
	keepAwakeDefault bool
	keepAwakeActive  bool
	keepAwakeStatus  string
	active           *ActiveView
	linkFn           func() lend.LinkStatus
	terminalCause    string
	terminalDetail   string
	closeReport      *lend.CloseReport
	endedAt          string
	onCancel         func()
	onStop           func(ctx context.Context) error
	unattendedPolicy UnattendedPickerPolicy
	activeStatePolls int
	lastPollAt       time.Time
	idleTimer        *time.Timer
	idleTimerGen     uint64

	pendingBoots    []bootEntry
	sessions        []sessionEntry
	endedObserved   bool
	endedObservedCh chan struct{}
	endedObsOnce    sync.Once

	decisionCh chan Decision
	serveDone  chan struct{}
}

// Start binds literal tcp4 127.0.0.1:0 and starts serving the lend page.
func Start(cfg Config) (*Server, error) {
	initPhase := cfg.InitialPhase
	if initPhase == "" {
		initPhase = PhasePending
	}
	if initPhase != PhasePending && initPhase != PhaseConnecting {
		return nil, envelope.New(envelope.CodeInvalidInput, "invalid lendui initial phase %q", initPhase)
	}

	// Literal tcp4 127.0.0.1:0 only (enforced by internal/archtest).
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "bind loopback lendui listener: %v", err)
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || tcpAddr.Port <= 0 {
		_ = ln.Close()
		return nil, envelope.New(envelope.CodeInternal, "unexpected loopback listener address %v", ln.Addr())
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	pollWait := cfg.LongPollMaxWait
	if pollWait <= 0 {
		pollWait = longPollMaxWait
	}
	unattendedPolicy := DefaultUnattendedPickerPolicy()
	if cfg.UnattendedPicker != nil {
		unattendedPolicy = *cfg.UnattendedPicker
	}
	var (
		initPrompt       lend.ConsentPrompt
		initDevices      []lend.DeviceOption
		initDiscoveryErr string
	)
	if initPhase == PhasePending {
		initPrompt = cfg.Prompt
		initDevices = append([]lend.DeviceOption(nil), cfg.Prompt.Devices...)
		initDiscoveryErr = cfg.Prompt.DiscoveryErr
	}

	host := fmt.Sprintf("127.0.0.1:%d", tcpAddr.Port)
	s := &Server{
		ln:               ln,
		host:             host,
		origin:           "http://" + host,
		nowFn:            nowFn,
		refresh:          cfg.RefreshDevices,
		longPollWait:     pollWait,
		indexHTML:        embeddedIndexHTML,
		appJS:            embeddedAppJS,
		appCSS:           embeddedAppCSS,
		tokensCSS:        embeddedTokensCSS,
		closedCh:         make(chan struct{}),
		notifyCh:         make(chan struct{}),
		version:          1,
		phase:            initPhase,
		prompt:           initPrompt,
		devices:          initDevices,
		discoveryErr:     initDiscoveryErr,
		keepAwakeDefault: cfg.KeepAwakeDefault,
		keepAwakeStatus:  KeepAwakeOff,
		onCancel:         cfg.OnCancel,
		onStop:           cfg.OnStop,
		unattendedPolicy: unattendedPolicy,
		lastPollAt:       time.Now(),
		endedObservedCh:  make(chan struct{}),
		decisionCh:       make(chan Decision, 1),
		serveDone:        make(chan struct{}),
	}
	s.mu.Lock()
	s.armIdleTimerLocked()
	s.mu.Unlock()
	s.httpSrv = &http.Server{
		Handler:           http.HandlerFunc(s.serveHTTP),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
	go func() {
		defer close(s.serveDone)
		_ = s.httpSrv.Serve(ln)
	}()
	return s, nil
}

// Host returns the exact bound host:port ("127.0.0.1:<port>").
func (s *Server) Host() string { return s.host }

// Origin returns the exact bound origin ("http://127.0.0.1:<port>").
func (s *Server) Origin() string { return s.origin }

// SetStopHandler installs or updates the revocation handler invoked by POST /api/stop.
func (s *Server) SetStopHandler(fn func(ctx context.Context) error) {
	s.mu.Lock()
	s.onStop = fn
	s.mu.Unlock()
}

// MintLaunchURL mints a fresh single-use 256-bit #boot= URL strictly in memory.
func (s *Server) MintLaunchURL() (string, error) {
	tok, err := randomToken256()
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", envelope.New(envelope.CodeLeaseExpired, "lend page listener is closed")
	}
	if len(s.pendingBoots) >= maxPendingBoots {
		s.pendingBoots = append(s.pendingBoots[1:], bootEntry{token: tok, createdAt: s.nowFn().UTC()})
	} else {
		s.pendingBoots = append(s.pendingBoots, bootEntry{token: tok, createdAt: s.nowFn().UTC()})
	}
	return fmt.Sprintf("http://%s/#boot=%s", s.host, tok), nil
}

// SetPending transitions the server from PhaseConnecting to PhasePending with
// the verified ConsentPrompt and initial device list strictly AFTER TLS 1.3
// key pinning and Request verification succeed. Returns false if the server
// was already cancelled, ended, or closed.
func (s *Server) SetPending(prompt lend.ConsentPrompt) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.phase != PhaseConnecting {
		return false
	}
	s.prompt = prompt
	s.devices = append([]lend.DeviceOption(nil), prompt.Devices...)
	s.discoveryErr = prompt.DiscoveryErr
	s.phase = PhasePending
	s.broadcastLocked()
	return true
}

// WaitDecision waits for the owner's explicit decision on the lend page, or
// returns ctx.Err() if ctx is cancelled or the server closes first. Closing
// or reloading the browser tab never sends anything to WaitDecision.
func (s *Server) WaitDecision(ctx context.Context) (Decision, error) {
	select {
	case dec := <-s.decisionCh:
		return dec, nil
	case <-ctx.Done():
		return Decision{}, ctx.Err()
	case <-s.closedCh:
		return Decision{}, context.Canceled
	}
}

// SetActive transitions the page to the active countdown + Stop state.
// SetActive transitions the page to the live active-lend view with the
// current truthful keep-awake status (e.g. KeepAwakeOff, KeepAwakeStarting,
// or KeepAwakeActive).
func (s *Server) SetActive(info lend.ActiveLendInfo, keepAwakeStatus string) {
	if keepAwakeStatus == "" {
		keepAwakeStatus = KeepAwakeOff
	}
	keepAwakeActive := keepAwakeStatus == KeepAwakeActive
	s.mu.Lock()
	if !s.closed && s.phase != PhaseEnded {
		ttlSec := int(info.ExpiresAt.Sub(info.StartedAt) / time.Second)
		if ttlSec < 0 {
			ttlSec = 0
		}
		var (
			fbReason  string
			ownerAttr *lend.PathAttribution
		)
		if info.FallbackReason.Valid() {
			fbReason = string(info.FallbackReason)
		}
		if info.OwnerAttribution != nil {
			cp := info.OwnerAttribution.Sanitized()
			ownerAttr = &cp
			if fbReason == "" && cp.FallbackReason != "" {
				fbReason = string(cp.FallbackReason)
			}
		}
		s.phase = PhaseActive
		s.stopIdleTimerLocked()
		s.keepAwakeActive = keepAwakeActive
		s.keepAwakeStatus = keepAwakeStatus
		s.active = &ActiveView{
			LeaseID:          info.LeaseID,
			Platform:         info.Platform,
			DeviceKind:       info.DeviceKind,
			Serial:           info.Serial,
			Model:            info.Model,
			Fence:            info.Fence,
			Rights:           info.Rights,
			Path:             info.Path,
			FallbackReason:   fbReason,
			OwnerAttribution: ownerAttr,
			StartedAt:        info.StartedAt.UTC().Format(time.RFC3339),
			ExpiresAt:        info.ExpiresAt.UTC().Format(time.RFC3339),
			ExpiresUnix:      info.ExpiresAt.UTC().Unix(),
			TTLSec:           ttlSec,
		}
		if info.WDAStatus != nil {
			if ws := info.WDAStatus(); lend.ValidWDAStatus(ws) {
				s.active.WDAStatus = ws
			}
		}
		s.linkFn = info.Link
		if info.Link != nil {
			ls := info.Link().Sanitized()
			s.active.Link = &ls
		}
		s.broadcastLocked()
	}
	s.mu.Unlock()
}

// RefreshLink re-reads the active lend's link telemetry and wakes the
// page's state readers when it changed. It reports false once the page is
// no longer active (closed, ended, or no link to read): the caller's
// refresh loop then stops.
func (s *Server) RefreshLink() bool {
	s.mu.Lock()
	fn, active := s.linkFn, !s.closed && s.phase == PhaseActive && s.active != nil
	s.mu.Unlock()
	if !active || fn == nil {
		return false
	}
	ls := fn().Sanitized() // outside s.mu: it reads the lease's link
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.phase != PhaseActive || s.active == nil {
		return false
	}
	if s.active.Link == nil || *s.active.Link != ls {
		s.active.Link = &ls
		s.broadcastLocked()
	}
	return true
}

// SetWDAStatus publishes a closed-enum post-Commit WDA verification status
// ("ready" | "runner_failed" | "not_loopback" | "udid_mismatch" | "port_in_use")
// onto the live lend view (v1.0.0 spec §7). Invalid values are ignored.
func (s *Server) SetWDAStatus(status string) {
	if !lend.ValidWDAStatus(status) {
		return
	}
	s.mu.Lock()
	if !s.closed && s.phase == PhaseActive && s.active != nil {
		if s.active.WDAStatus != status {
			s.active.WDAStatus = status
			s.broadcastLocked()
		}
	}
	s.mu.Unlock()
}

// SetKeepAwakeState updates the truthful runtime state of the worker's
// bounded keep-awake assertion while the lend is active (S5).
func (s *Server) SetKeepAwakeState(active bool, status string) {
	if status == "" {
		if active {
			status = KeepAwakeActive
		} else {
			status = KeepAwakeOff
		}
	}
	s.mu.Lock()
	if !s.closed && s.phase != PhaseEnded {
		if s.keepAwakeActive != active || s.keepAwakeStatus != status {
			s.keepAwakeActive = active
			s.keepAwakeStatus = status
			s.broadcastLocked()
		}
	}
	s.mu.Unlock()
}

// SetEnded transitions the page to the final ended state (e.g. caller_released,
// owner_revoked, expired, liveness_lost, broker_closed, transport_error,
// offer_expired) and wakes any waiting long-poll state readers.
func (s *Server) SetEnded(cause, detail string, endedAt time.Time) {
	s.SetEndedWithReport(cause, detail, endedAt, nil)
}

func (s *Server) finalizeActiveLinkLocked() {
	if s.active != nil && s.active.Link != nil {
		// The lend is over: the last telemetry is final, never live.
		ended := s.active.Link.Ended()
		s.active.Link = &ended
	}
}

// SetEndedWithReport transitions the page to the final ended state and records
// the zero-secret CloseReport (spec §5.6) when available. If the page already
// transitioned to PhaseEnded without a CloseReport (for example via POST /api/stop
// before worker teardown completed), the first non-nil report is attached once
// without overwriting the recorded terminal cause or detail.
func (s *Server) SetEndedWithReport(cause, detail string, endedAt time.Time, report *lend.CloseReport) {
	s.mu.Lock()
	if !s.closed {
		if s.phase != PhaseEnded {
			s.phase = PhaseEnded
			s.stopIdleTimerLocked()
			s.terminalCause = cause
			s.terminalDetail = strings.TrimSpace(sanitize.Strip(detail))
			if report != nil {
				cp := report.Sanitized()
				s.closeReport = &cp
			}
			if endedAt.IsZero() {
				endedAt = s.nowFn().UTC()
			}
			s.endedAt = endedAt.UTC().Format(time.RFC3339)
			s.keepAwakeActive = false
			if s.keepAwakeStatus == KeepAwakeActive || s.keepAwakeStatus == KeepAwakeStarting {
				s.keepAwakeStatus = KeepAwakeEnded
			}
			s.finalizeActiveLinkLocked()
			s.broadcastLocked()
		} else if report != nil && s.closeReport == nil {
			cp := report.Sanitized()
			s.closeReport = &cp
			s.finalizeActiveLinkLocked()
			s.broadcastLocked()
		}
	}
	s.mu.Unlock()
}

// WaitEndedDelivered waits up to grace for an active browser session (or an
// opening browser tab with a minted #boot= token) to observe the ended state
// (e.g. "Caller released" or a pre-picker connection failure) before closing
// the listener. When no session or pending boot exists, or ended was already
// observed, it returns at once.
func (s *Server) WaitEndedDelivered(ctx context.Context, grace time.Duration) {
	if grace <= 0 {
		return
	}
	s.mu.Lock()
	needWait := !s.closed && !s.endedObserved && (len(s.sessions) > 0 || len(s.pendingBoots) > 0) && s.phase == PhaseEnded
	s.mu.Unlock()
	if !needWait {
		return
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-s.endedObservedCh:
	case <-s.closedCh:
	case <-ctx.Done():
	case <-timer.C:
	}
}

// Close closes the loopback HTTP listener, invalidates all boot and session
// tokens immediately, and waits for the serve loop to finish.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		<-s.serveDone
		return nil
	}
	s.closed = true
	s.stopIdleTimerLocked()
	s.pendingBoots = nil
	s.sessions = nil
	close(s.closedCh)
	close(s.notifyCh)
	s.mu.Unlock()

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	err := s.httpSrv.Shutdown(shutCtx)
	shutCancel()
	if err != nil {
		err = s.httpSrv.Close()
	}
	<-s.serveDone
	return err
}

func (s *Server) isPreGrantPhaseLocked() bool {
	return s.phase == PhaseConnecting || s.phase == PhasePending
}

func (s *Server) stopIdleTimerLocked() {
	s.idleTimerGen++
	if s.idleTimer != nil {
		s.idleTimer.Stop()
		s.idleTimer = nil
	}
}

func (s *Server) armIdleTimerLocked() {
	s.stopIdleTimerLocked()
	if !s.unattendedPolicy.Enabled || s.unattendedPolicy.Timeout <= 0 {
		return
	}
	if s.closed || !s.isPreGrantPhaseLocked() || s.activeStatePolls > 0 {
		return
	}
	remaining := s.unattendedPolicy.Timeout
	if !s.lastPollAt.IsZero() {
		elapsed := time.Since(s.lastPollAt)
		if elapsed >= remaining {
			remaining = 0
		} else {
			remaining -= elapsed
		}
	}
	gen := s.idleTimerGen
	s.idleTimer = time.AfterFunc(remaining, func() {
		s.onUnattendedTimeout(gen)
	})
}

func (s *Server) beginStatePoll() {
	s.mu.Lock()
	s.activeStatePolls++
	s.lastPollAt = time.Now()
	s.stopIdleTimerLocked()
	s.mu.Unlock()
}

func (s *Server) endStatePoll() {
	s.mu.Lock()
	if s.activeStatePolls > 0 {
		s.activeStatePolls--
	}
	if s.activeStatePolls == 0 {
		s.armIdleTimerLocked()
	}
	s.mu.Unlock()
}

func (s *Server) onUnattendedTimeout(gen uint64) {
	s.mu.Lock()
	if s.closed || gen != s.idleTimerGen || !s.isPreGrantPhaseLocked() || s.activeStatePolls > 0 {
		s.mu.Unlock()
		return
	}
	s.idleTimer = nil
	wasConnecting := s.phase == PhaseConnecting
	onCancel := s.onCancel
	s.phase = PhaseEnded
	s.terminalCause = "cancelled"
	s.terminalDetail = "unattended pre-grant picker timed out"
	s.endedAt = s.nowFn().UTC().Format(time.RFC3339)
	s.broadcastLocked()
	s.mu.Unlock()

	s.markEndedObserved()
	if wasConnecting && onCancel != nil {
		onCancel()
	}
	select {
	case s.decisionCh <- Decision{Selection: lend.ConsentSelection{Action: lend.ActionCancel}}:
	default:
	}
}

func (s *Server) markEndedObserved() {
	s.mu.Lock()
	s.endedObserved = true
	s.mu.Unlock()
	s.endedObsOnce.Do(func() {
		close(s.endedObservedCh)
	})
}

//go:noinline
func (s *Server) broadcastLocked() {
	s.version++
	close(s.notifyCh)
	s.notifyCh = make(chan struct{})
}

func (s *Server) effectiveTTLLocked() time.Duration {
	eff := min(s.prompt.RequestedTTL, s.prompt.MaxGrantTTL)
	if eff <= 0 {
		eff = s.prompt.MaxGrantTTL
	}
	if eff > lend.MaxLeaseTTL {
		eff = lend.MaxLeaseTTL
	}
	return eff
}

// deviceSelectableLocked reports whether d can be granted for the current
// prompt: ineligible iOS devices are disabled whenever the request requires a
// live screen (require_screen=true or view/interact rights; v1.0.0 spec §7).
func (s *Server) deviceSelectableLocked(d lend.DeviceOption) bool {
	return d.ReadyForRequest(s.prompt.RequestedRights, s.prompt.RequireScreen)
}

func (s *Server) snapshotLocked() StateSnapshot {
	now := s.nowFn().UTC()
	if s.phase == PhaseConnecting {
		// Strictly read-only pre-auth state: zero device list, zero caller strings.
		return StateSnapshot{
			Version:          s.version,
			Phase:            PhaseConnecting,
			NowUnix:          now.Unix(),
			KeepAwakeDefault: s.keepAwakeDefault,
			KeepAwakeStatus:  KeepAwakeOff,
			Devices:          []DeviceView{},
		}
	}
	devs := make([]DeviceView, 0, len(s.devices))
	for _, d := range s.devices {
		devs = append(devs, DeviceView{
			Platform:       d.EffectivePlatform(),
			Kind:           d.EffectiveDeviceKind(),
			Serial:         d.Serial,
			State:          d.State,
			Model:          d.Model,
			OSVersion:      d.OSVersion,
			WDAEligibility: string(d.WDAEligibility),
			RequiresBoot:   d.RequiresBoot,
			DisplayName:    d.DisplayName(),
			TransportID:    d.EffectiveTransportID(),
			SelectionToken: deviceSelectionToken(d),
			Busy:           d.Busy,
			BusyReason:     sanitize.Strip(d.BusyReason),
			Ready:          s.deviceSelectableLocked(d),
		})
	}
	var actCopy *ActiveView
	if s.active != nil {
		c := *s.active
		if c.OwnerAttribution != nil {
			cp := c.OwnerAttribution.Sanitized()
			c.OwnerAttribution = &cp
		}
		if c.Link != nil {
			ls := c.Link.Sanitized()
			c.Link = &ls
		}
		actCopy = &c
	}
	var (
		offerExpAt   string
		offerExpUnix int64
	)
	if !s.prompt.OfferExpiresAt.IsZero() {
		offerExpAt = s.prompt.OfferExpiresAt.UTC().Format(time.RFC3339)
		offerExpUnix = s.prompt.OfferExpiresAt.UTC().Unix()
	}
	var (
		repCopy    *lend.CloseReport
		ownerAttr  *lend.PathAttribution
		callerAttr *lend.PathAttribution
	)
	if s.closeReport != nil {
		cp := s.closeReport.Sanitized()
		repCopy = &cp
		if cp.Attribution != nil {
			oa := cp.Attribution.Sanitized()
			ownerAttr = &oa
		}
		if cp.PeerAttribution != nil {
			ca := cp.PeerAttribution.Sanitized()
			callerAttr = &ca
		}
	}
	return StateSnapshot{
		Version:           s.version,
		Phase:             s.phase,
		NowUnix:           now.Unix(),
		CallerLabel:       s.prompt.CallerLabel,
		CallerFingerprint: s.prompt.CallerFingerprint,
		Broker:            s.prompt.Broker,
		RequestedRights:   s.prompt.RequestedRights,
		PlatformFilter:    s.prompt.PlatformFilter,
		KindFilter:        s.prompt.KindFilter,
		RequireScreen:     s.prompt.RequireScreen,
		RequestedTTLSec:   int(s.prompt.RequestedTTL / time.Second),
		MaxGrantTTLSec:    int(s.prompt.MaxGrantTTL / time.Second),
		EffectiveTTLSec:   int(s.effectiveTTLLocked() / time.Second),
		AdvisoryCommand:   s.prompt.AdvisoryCommand,
		OfferExpiresAt:    offerExpAt,
		OfferExpiresUnix:  offerExpUnix,
		KeepAwakeDefault:  s.keepAwakeDefault,
		KeepAwakeActive:   s.keepAwakeActive,
		KeepAwakeStatus:   s.keepAwakeStatus,
		Devices:           devs,
		DiscoveryError:    sanitize.Strip(s.discoveryErr),
		Active:            actCopy,
		TerminalCause:     s.terminalCause,
		TerminalDetail:    s.terminalDetail,
		CloseReport:       repCopy,
		OwnerAttribution:  ownerAttr,
		CallerAttribution: callerAttr,
		EndedAt:           s.endedAt,
	}
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	applySecurityHeaders(w)

	// Exact Host match on every request (blocks DNS rebinding; no hostname
	// aliases and no proxy-header trust).
	if r.Host != s.host {
		writeJSONError(w, http.StatusForbidden, "forbidden host")
		return
	}
	if r.Method == http.MethodOptions {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	switch r.URL.Path {
	case "/":
		s.serveStatic(w, r, "text/html; charset=utf-8", s.indexHTML)
	case "/app.js":
		s.serveStatic(w, r, "application/javascript; charset=utf-8", s.appJS)
	case "/app.css":
		s.serveStatic(w, r, "text/css; charset=utf-8", s.appCSS)
	case "/tokens.css":
		s.serveStatic(w, r, "text/css; charset=utf-8", s.tokensCSS)
	case "/api/session":
		s.handleSession(w, r)
	case "/api/state":
		s.handleState(w, r)
	case "/api/refresh":
		s.handleRefresh(w, r)
	case "/api/grant":
		s.handleGrant(w, r)
	case "/api/deny":
		s.handleDeny(w, r)
	case "/api/cancel":
		s.handleCancel(w, r)
	case "/api/stop":
		s.handleStop(w, r)
	default:
		writeJSONError(w, http.StatusNotFound, "not found")
	}
}

func applySecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", cspHeaderValue)
	h.Set("Cache-Control", "no-store")
	h.Set("Pragma", "no-cache")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
}

func (s *Server) serveStatic(w http.ResponseWriter, r *http.Request, contentType string, body []byte) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(body)
	}
}

func (s *Server) requireMutationHeaders(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeJSONError(w, http.StatusMethodNotAllowed, "POST required")
		return false
	}
	if r.Header.Get("Origin") != s.origin {
		writeJSONError(w, http.StatusForbidden, "origin mismatch")
		return false
	}
	if r.Header.Get("Sec-Fetch-Site") != "same-origin" {
		writeJSONError(w, http.StatusForbidden, "same-origin fetch required")
		return false
	}
	ct := r.Header.Get("Content-Type")
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil || mt != "application/json" {
		writeJSONError(w, http.StatusUnsupportedMediaType, "application/json required")
		return false
	}
	return true
}

func (s *Server) validSessionLocked(tok string) bool {
	if s.closed || tok == "" {
		return false
	}
	matched := false
	tb := []byte(tok)
	for _, entry := range s.sessions {
		if subtle.ConstantTimeCompare([]byte(entry.token), tb) == 1 {
			matched = true
		}
	}
	return matched
}

func (s *Server) requireAuth(w http.ResponseWriter, r *http.Request) bool {
	tok := r.Header.Get(HeaderSessionToken)
	s.mu.Lock()
	ok := s.validSessionLocked(tok)
	s.mu.Unlock()
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return false
	}
	return true
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	if !s.requireMutationHeaders(w, r) {
		return
	}
	var req struct {
		Boot string `json:"boot"`
	}
	if err := decodeStrictBody(r.Body, &req); err != nil || req.Boot == "" {
		writeJSONError(w, http.StatusBadRequest, "invalid boot exchange request")
		return
	}
	sessionTok, err := randomToken256()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "token generation failed")
		return
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		writeJSONError(w, http.StatusUnauthorized, "session closed")
		return
	}
	matchIdx := -1
	reqBytes := []byte(req.Boot)
	for i, entry := range s.pendingBoots {
		if subtle.ConstantTimeCompare([]byte(entry.token), reqBytes) == 1 {
			matchIdx = i
		}
	}
	if matchIdx < 0 {
		s.mu.Unlock()
		writeJSONError(w, http.StatusUnauthorized, "invalid or already used boot token")
		return
	}
	// Single-use: consume the boot token immediately.
	s.pendingBoots = append(s.pendingBoots[:matchIdx], s.pendingBoots[matchIdx+1:]...)
	if len(s.sessions) >= maxActiveSessions {
		s.sessions = append(s.sessions[1:], sessionEntry{token: sessionTok, createdAt: s.nowFn().UTC()})
	} else {
		s.sessions = append(s.sessions, sessionEntry{token: sessionTok, createdAt: s.nowFn().UTC()})
	}
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]string{"token": sessionTok})
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeJSONError(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" && origin != s.origin {
		writeJSONError(w, http.StatusForbidden, "origin mismatch")
		return
	}
	if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" && sfs != "same-origin" {
		writeJSONError(w, http.StatusForbidden, "same-origin fetch required")
		return
	}
	if !s.requireAuth(w, r) {
		return
	}

	var waitVer uint64
	if rawQ := r.URL.Query(); len(rawQ) > 0 {
		for k := range rawQ {
			if k != "wait_version" {
				writeJSONError(w, http.StatusBadRequest, "unsupported query parameter")
				return
			}
		}
		v, err := strconv.ParseUint(rawQ.Get("wait_version"), 10, 64)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid wait_version")
			return
		}
		waitVer = v
	}

	s.beginStatePoll()
	defer s.endStatePoll()

	s.mu.Lock()
	if waitVer > 0 && s.version <= waitVer && s.phase != PhaseEnded && !s.closed {
		ch := s.notifyCh
		s.mu.Unlock()
		timer := time.NewTimer(s.longPollWait)
		select {
		case <-ch:
			timer.Stop()
		case <-s.closedCh:
			timer.Stop()
		case <-r.Context().Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		s.mu.Lock()
		if !s.validSessionLocked(r.Header.Get(HeaderSessionToken)) {
			s.mu.Unlock()
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
	}
	snap := s.snapshotLocked()
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, snap)
	if snap.Phase == PhaseEnded {
		s.markEndedObserved()
	}
}

func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	if !s.requireMutationHeaders(w, r) || !s.requireAuth(w, r) {
		return
	}
	var empty struct{}
	if err := decodeStrictBody(r.Body, &empty); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	s.mu.Lock()
	if s.phase != PhasePending {
		snap := s.snapshotLocked()
		s.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"error": "request is no longer pending", "state": snap})
		return
	}
	refreshFn := s.refresh
	s.mu.Unlock()

	var (
		devs []lend.DeviceOption
		derr error
	)
	if refreshFn != nil {
		devs, derr = refreshFn(r.Context())
	}

	s.mu.Lock()
	if s.phase == PhasePending && refreshFn != nil {
		if derr != nil {
			s.discoveryErr = derr.Error()
			// Fail closed: clear previously cached ready rows so stale selection
			// tokens cannot grant while discovery or pool state is unavailable.
			s.devices = nil
		} else {
			s.discoveryErr = ""
			s.devices = append([]lend.DeviceOption(nil), devs...)
		}
		s.broadcastLocked()
	}
	snap := s.snapshotLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleGrant(w http.ResponseWriter, r *http.Request) {
	if !s.requireMutationHeaders(w, r) || !s.requireAuth(w, r) {
		return
	}
	var req struct {
		Serial         string      `json:"serial"`
		SelectionToken string      `json:"selection_token"`
		Rights         lend.Rights `json:"rights"`
		TTLSec         int         `json:"ttl_sec"`
		KeepAwake      bool        `json:"keep_awake"`
	}
	if err := decodeStrictBody(r.Body, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid grant request")
		return
	}

	s.mu.Lock()
	if s.phase != PhasePending {
		s.mu.Unlock()
		writeJSONError(w, http.StatusConflict, "request is no longer pending")
		return
	}
	if s.discoveryErr != "" {
		snap := s.snapshotLocked()
		s.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "device discovery or pool state failed; click Check Again before granting",
			"state": snap,
		})
		return
	}
	if req.Serial == "" || sanitize.Check(sanitize.ID, req.Serial) != "" {
		s.mu.Unlock()
		writeJSONError(w, http.StatusBadRequest, "invalid device serial")
		return
	}
	if req.SelectionToken == "" {
		s.mu.Unlock()
		writeJSONError(w, http.StatusBadRequest, "selection_token is required to bind consent to the displayed device generation")
		return
	}
	if !req.Rights.Valid() {
		s.mu.Unlock()
		writeJSONError(w, http.StatusBadRequest, "explicit rights (info, view, interact, or debug) required")
		return
	}
	if !req.Rights.IsSubsetOf(s.prompt.RequestedRights) {
		s.mu.Unlock()
		writeJSONError(w, http.StatusBadRequest, "granted rights exceed requested rights")
		return
	}
	if req.TTLSec < 0 {
		s.mu.Unlock()
		writeJSONError(w, http.StatusBadRequest, "granted ttl out of bounds")
		return
	}
	ttl := s.effectiveTTLLocked()
	if req.TTLSec > 0 {
		ttl = time.Duration(req.TTLSec) * time.Second
	}
	if ttl < lend.MinLeaseTTL || ttl > s.prompt.MaxGrantTTL || ttl > lend.MaxLeaseTTL {
		s.mu.Unlock()
		writeJSONError(w, http.StatusBadRequest, "granted ttl out of bounds")
		return
	}
	var (
		readyMatch     bool
		identityChange bool
		matched        lend.DeviceOption
	)
	for _, d := range s.devices {
		if d.Serial != req.Serial {
			continue
		}
		if !s.deviceSelectableLocked(d) {
			break
		}
		curTok := deviceSelectionToken(d)
		if subtle.ConstantTimeCompare([]byte(curTok), []byte(req.SelectionToken)) != 1 {
			identityChange = true
			break
		}
		readyMatch = true
		matched = d
		break
	}
	if identityChange {
		snap := s.snapshotLocked()
		s.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "selected device changed since it was displayed; review the updated device and confirm again",
			"state": snap,
		})
		return
	}
	if !readyMatch {
		s.mu.Unlock()
		writeJSONError(w, http.StatusConflict, "selected device is not ready; click Check Again")
		return
	}

	s.phase = PhaseGranting
	s.stopIdleTimerLocked()
	s.broadcastLocked()
	snap := s.snapshotLocked()
	s.mu.Unlock()

	dec := Decision{
		Selection: lend.ConsentSelection{
			Action:         lend.ActionGrant,
			Serial:         req.Serial,
			Platform:       matched.EffectivePlatform(),
			DeviceKind:     matched.EffectiveDeviceKind(),
			TransportID:    matched.EffectiveTransportID(),
			DeviceSet:      matched.DeviceSet,
			CoreDeviceID:   matched.CoreDeviceID,
			WDAEligibility: matched.WDAEligibility,
			Rights:         req.Rights,
			TTL:            ttl,
		},
		KeepAwake: req.KeepAwake,
	}
	select {
	case s.decisionCh <- dec:
	default:
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleDeny(w http.ResponseWriter, r *http.Request) {
	if !s.requireMutationHeaders(w, r) || !s.requireAuth(w, r) {
		return
	}
	var empty struct{}
	if err := decodeStrictBody(r.Body, &empty); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid deny request")
		return
	}
	s.mu.Lock()
	if s.phase != PhasePending {
		s.mu.Unlock()
		writeJSONError(w, http.StatusConflict, "request is no longer pending")
		return
	}
	noMatch := len(s.devices) == 0 && s.discoveryErr == ""
	s.phase = PhaseEnded
	s.stopIdleTimerLocked()
	s.terminalCause = "denied"
	s.terminalDetail = "denied by device owner"
	s.endedAt = s.nowFn().UTC().Format(time.RFC3339)
	s.broadcastLocked()
	snap := s.snapshotLocked()
	s.mu.Unlock()

	sel := lend.ConsentSelection{Action: lend.ActionDeny}
	if noMatch {
		sel.DenyCode = envelope.CodeNotFound
		sel.Reason = lend.DenyReasonNoMatchingDevice
	}
	select {
	case s.decisionCh <- Decision{Selection: sel}:
	default:
	}
	writeJSON(w, http.StatusOK, snap)
	s.markEndedObserved()
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	if !s.requireMutationHeaders(w, r) || !s.requireAuth(w, r) {
		return
	}
	var empty struct{}
	if err := decodeStrictBody(r.Body, &empty); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid cancel request")
		return
	}
	s.mu.Lock()
	if s.phase != PhasePending && s.phase != PhaseConnecting {
		s.mu.Unlock()
		writeJSONError(w, http.StatusConflict, "request is no longer pending")
		return
	}
	wasConnecting := s.phase == PhaseConnecting
	onCancel := s.onCancel
	s.phase = PhaseEnded
	s.stopIdleTimerLocked()
	s.terminalCause = "cancelled"
	s.terminalDetail = "cancelled by device owner"
	s.endedAt = s.nowFn().UTC().Format(time.RFC3339)
	s.broadcastLocked()
	snap := s.snapshotLocked()
	s.mu.Unlock()

	if wasConnecting && onCancel != nil {
		onCancel()
	}
	select {
	case s.decisionCh <- Decision{Selection: lend.ConsentSelection{Action: lend.ActionCancel}}:
	default:
	}
	writeJSON(w, http.StatusOK, snap)
	s.markEndedObserved()
}

func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	if !s.requireMutationHeaders(w, r) || !s.requireAuth(w, r) {
		return
	}
	var empty struct{}
	if err := decodeStrictBody(r.Body, &empty); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid stop request")
		return
	}

	s.mu.Lock()
	if s.phase == PhaseEnded {
		snap := s.snapshotLocked()
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, snap)
		s.markEndedObserved()
		return
	}
	if s.phase == PhasePending {
		// Pre-admission Stop (e.g., owner clicked Stop while a Grant request
		// was still in flight): serialize under the same phase lock as Grant
		// so at most one terminal action is ever delivered per offer and any
		// late Grant arriving afterwards is rejected with 409 Conflict.
		s.phase = PhaseEnded
		s.stopIdleTimerLocked()
		s.terminalCause = "cancelled"
		s.terminalDetail = "stopped before grant admission"
		s.endedAt = s.nowFn().UTC().Format(time.RFC3339)
		s.broadcastLocked()
		snap := s.snapshotLocked()
		s.mu.Unlock()

		select {
		case s.decisionCh <- Decision{Selection: lend.ConsentSelection{Action: lend.ActionCancel}}:
		default:
		}
		writeJSON(w, http.StatusOK, snap)
		s.markEndedObserved()
		return
	}
	if s.phase != PhaseActive && s.phase != PhaseGranting {
		s.mu.Unlock()
		writeJSONError(w, http.StatusConflict, "no active lend to stop")
		return
	}
	onStop := s.onStop
	s.mu.Unlock()

	if onStop != nil {
		if err := onStop(r.Context()); err != nil {
			writeJSONError(w, http.StatusInternalServerError, sanitize.Strip(envelope.As(err).Message))
			return
		}
	}

	s.mu.Lock()
	if s.phase != PhaseEnded {
		s.phase = PhaseEnded
		s.stopIdleTimerLocked()
		s.terminalCause = lend.CauseOwnerRevoked
		s.terminalDetail = "stopped from lend page"
		s.endedAt = s.nowFn().UTC().Format(time.RFC3339)
		s.keepAwakeActive = false
		if s.keepAwakeStatus == KeepAwakeActive || s.keepAwakeStatus == KeepAwakeStarting {
			s.keepAwakeStatus = KeepAwakeEnded
		}
		s.finalizeActiveLinkLocked()
		s.broadcastLocked()
	}
	snap := s.snapshotLocked()
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, snap)
	s.markEndedObserved()
}

func decodeStrictBody(r io.Reader, dst any) error {
	if r == nil {
		return errors.New("missing body")
	}
	raw, err := io.ReadAll(io.LimitReader(r, maxJSONBodyBytes+1))
	if err != nil {
		return err
	}
	if len(raw) == 0 || len(raw) > maxJSONBodyBytes {
		return errors.New("body size out of bounds")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing data")
	}
	return nil
}

func randomToken256() (string, error) {
	var buf [tokenRandomBytes]byte
	if _, err := io.ReadFull(rand.Reader, buf[:]); err != nil {
		return "", envelope.New(envelope.CodeInternal, "generate lendui token: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(true)
	_ = enc.Encode(v)
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
}

//go:noinline
func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
