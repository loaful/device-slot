package wda

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/usbmux"
)

const (
	defaultHTTPTimeout    = 10 * time.Second
	defaultReleaseTimeout = 2 * time.Second
)

// Endpoint configures how Client dials WDA HTTP and MJPEG ports.
// Either Loopback (simulator) or USBMux (physical device) must be set.
type Endpoint struct {
	// IsSimulator selects loopback TCP client dialing; false selects usbmux.
	IsSimulator bool
	// LoopbackHost defaults to "127.0.0.1" (must be a loopback IP literal).
	LoopbackHost string
	// WDAPort defaults to DefaultSimWDAPort / PhysicalDeviceWDAPort (8100).
	WDAPort int
	// MJPEGPort defaults to DefaultSimMJPEGPort / PhysicalDeviceMJPEGPort (9100).
	MJPEGPort int
	// UDID is required when IsSimulator is false (re-resolved over usbmux per dial).
	UDID string
	// USBMux overrides the default /var/run/usbmuxd client (used in tests).
	USBMux *usbmux.Client
	// RequestTimeout bounds each WDA HTTP call when ctx has no shorter deadline.
	RequestTimeout time.Duration
	// Gate, when non-nil, receives the WDA HTTP + MJPEG connection sink so
	// Owner Stop seals and joins every WDA socket inside the access barrier.
	Gate *session.Gate
	// wrapConn optionally wraps raw dialed connections (used in white-box tests
	// to verify zero post-barrier wire bytes).
	wrapConn func(net.Conn) net.Conn
}

// connRegistry tracks every live WDA socket (HTTP transport + MJPEG reader)
// and every in-flight dial/read/write call so Abort guarantees zero post-barrier
// bytes to or from WDA and returns only once all I/O goroutines have exited.
type connRegistry struct {
	mu      sync.Mutex
	stopped bool
	reason  envelope.Code
	conns   map[*trackedConn]struct{}
	ioWG    sync.WaitGroup
	onAbort func()
}

func newConnRegistry(onAbort func()) *connRegistry {
	return &connRegistry{
		conns:   make(map[*trackedConn]struct{}),
		onAbort: onAbort,
	}
}

func (r *connRegistry) stoppedErrLocked() error {
	code := r.reason
	if code == "" {
		code = envelope.CodePreempted
	}
	return envelope.New(code, "WDA access revoked")
}

func (r *connRegistry) Stopped() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopped
}

func (r *connRegistry) enterIO() error {
	r.mu.Lock()
	if r.stopped {
		err := r.stoppedErrLocked()
		r.mu.Unlock()
		return err
	}
	r.ioWG.Add(1)
	r.mu.Unlock()
	return nil
}

func (r *connRegistry) leaveIO() {
	r.ioWG.Done()
}

func (r *connRegistry) register(raw net.Conn) (*trackedConn, error) {
	tc := &trackedConn{Conn: raw, reg: r}
	r.mu.Lock()
	if r.stopped {
		err := r.stoppedErrLocked()
		r.mu.Unlock()
		_ = raw.Close()
		return nil, err
	}
	r.conns[tc] = struct{}{}
	r.mu.Unlock()
	return tc, nil
}

func (r *connRegistry) unregister(tc *trackedConn) {
	r.mu.Lock()
	delete(r.conns, tc)
	r.mu.Unlock()
}

// Abort seals the registry, cancels context / idle transport sockets, closes
// every tracked connection, and joins every in-flight dial, read, and write
// BEFORE returning (spec §5, matrix row W3).
func (r *connRegistry) Abort(reason envelope.Code) error {
	r.mu.Lock()
	if !r.stopped {
		r.stopped = true
		r.reason = reason
	}
	conns := make([]*trackedConn, 0, len(r.conns))
	for c := range r.conns {
		conns = append(conns, c)
	}
	r.mu.Unlock()

	if r.onAbort != nil {
		r.onAbort()
	}
	for _, c := range conns {
		_ = c.Conn.SetDeadline(time.Unix(1, 0))
		_ = c.Conn.Close()
	}
	r.ioWG.Wait()
	return nil
}

type trackedConn struct {
	net.Conn
	reg       *connRegistry
	closeOnce sync.Once
}

func (c *trackedConn) Read(p []byte) (int, error) {
	if err := c.reg.enterIO(); err != nil {
		return 0, err
	}
	defer c.reg.leaveIO()
	return c.Conn.Read(p)
}

func (c *trackedConn) Write(p []byte) (int, error) {
	if err := c.reg.enterIO(); err != nil {
		return 0, err
	}
	defer c.reg.leaveIO()
	return c.Conn.Write(p)
}

func (c *trackedConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		c.reg.unregister(c)
		err = c.Conn.Close()
	})
	return err
}

// Client speaks ONLY the host-built WDA allowlist over either loopback TCP
// (simulators) or pure-Go usbmux (physical devices).
type Client struct {
	ep        Endpoint
	baseURL   string
	ctx       context.Context
	cancel    context.CancelFunc
	reg       *connRegistry
	transport *http.Transport
	httpCl    *http.Client
	gate      *session.Gate
}

type allowlistRoundTripper struct {
	reg  *connRegistry
	gate *session.Gate
	base http.RoundTripper
}

func (rt *allowlistRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if rt.reg.Stopped() || (rt.gate != nil && rt.gate.Stopped()) {
		return nil, envelope.New(envelope.CodePreempted, "WDA access revoked")
	}
	if err := ValidateOutboundRequest(req); err != nil {
		return nil, err
	}
	return rt.base.RoundTrip(req)
}

// NewClient constructs a validated, Gate-registered WDA Client.
// When ep.Gate is non-nil, the WDA connection sink is registered immediately;
// if the gate is already stopped, NewClient fails closed.
func NewClient(ep Endpoint) (*Client, error) {
	if ep.WDAPort == 0 {
		if ep.IsSimulator {
			ep.WDAPort = DefaultSimWDAPort
		} else {
			ep.WDAPort = PhysicalDeviceWDAPort
		}
	}
	if ep.MJPEGPort == 0 {
		if ep.IsSimulator {
			ep.MJPEGPort = DefaultSimMJPEGPort
		} else {
			ep.MJPEGPort = PhysicalDeviceMJPEGPort
		}
	}
	if ep.WDAPort < 1 || ep.WDAPort > 65535 || ep.MJPEGPort < 1 || ep.MJPEGPort > 65535 {
		return nil, envelope.New(envelope.CodeInvalidInput, "WDA ports must be in 1..65535")
	}
	if ep.IsSimulator {
		if ep.LoopbackHost == "" {
			ep.LoopbackHost = "127.0.0.1"
		}
		addr, err := netip.ParseAddr(ep.LoopbackHost)
		if err != nil || !addr.IsLoopback() {
			return nil, envelope.New(envelope.CodeGuardRefused, "simulator WDA client requires a literal loopback IP address")
		}
		ep.LoopbackHost = addr.String()
	} else {
		if strings.TrimSpace(ep.UDID) == "" {
			return nil, envelope.New(envelope.CodeInvalidInput, "physical WDA client requires device UDID")
		}
		if ep.USBMux == nil {
			ep.USBMux = &usbmux.Client{}
		}
	}
	if ep.RequestTimeout <= 0 {
		ep.RequestTimeout = defaultHTTPTimeout
	}

	ctx, cancel := context.WithCancel(context.Background())
	c := &Client{
		ep:      ep,
		baseURL: "http://127.0.0.1",
		ctx:     ctx,
		cancel:  cancel,
		gate:    ep.Gate,
	}
	if ep.IsSimulator {
		c.baseURL = "http://" + net.JoinHostPort(ep.LoopbackHost, strconv.Itoa(ep.WDAPort))
	}

	var tr *http.Transport
	c.reg = newConnRegistry(func() {
		cancel()
		if tr != nil {
			tr.CloseIdleConnections()
		}
	})
	tr = &http.Transport{
		DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
			return c.dialPort(dctx, ep.WDAPort)
		},
		DisableCompression:    true,
		MaxIdleConns:          4,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       30 * time.Second,
		ResponseHeaderTimeout: ep.RequestTimeout,
		Proxy:                 nil, // never route loopback/usbmux WDA through HTTP_PROXY
	}
	c.transport = tr
	c.httpCl = &http.Client{
		Transport: &allowlistRoundTripper{reg: c.reg, gate: ep.Gate, base: tr},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return envelope.New(envelope.CodeGuardRefused, "WDA redirects are refused")
		},
	}

	if ep.Gate != nil {
		if err := ep.Gate.RegisterSink(session.Sink{
			Name:  "wda-connections",
			Abort: c.Abort,
		}); err != nil {
			_ = c.Abort(envelope.As(err).Code)
			return nil, err
		}
	}
	return c, nil
}

// Abort implements the session.Gate sink barrier: closes every WDA HTTP and
// MJPEG connection, refuses all new dials/reads/writes, and joins every
// in-flight WDA I/O goroutine BEFORE returning. Never sends DELETE /session.
func (c *Client) Abort(reason envelope.Code) error {
	if c == nil {
		return nil
	}
	return c.reg.Abort(reason)
}

// Close closes the client. Only when normalRelease is true AND the client/gate
// has NOT been stopped AND sid is valid does Close attempt a bounded pre-barrier
// DELETE /session/{sid} before closing connections (spec §5).
func (c *Client) Close(normalRelease bool, sid string) error {
	if c == nil {
		return nil
	}
	if normalRelease && sid != "" && !c.reg.Stopped() && (c.gate == nil || !c.gate.Stopped()) {
		delCtx, cancel := context.WithTimeout(context.Background(), defaultReleaseTimeout)
		_ = c.DeleteSession(delCtx, sid)
		cancel()
	}
	return c.Abort(envelope.CodeLeaseExpired)
}

// dialPort opens one Gate-tracked connection to the WDA HTTP or MJPEG port.
func (c *Client) dialPort(ctx context.Context, port int) (net.Conn, error) {
	if c.gate != nil && c.gate.Stopped() {
		return nil, envelope.New(envelope.CodePreempted, "WDA access revoked")
	}
	if err := c.reg.enterIO(); err != nil {
		return nil, err
	}
	defer c.reg.leaveIO()

	dialCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopWatch := context.AfterFunc(c.ctx, cancel)
	defer stopWatch()

	var (
		raw net.Conn
		err error
	)
	if c.ep.IsSimulator {
		var d net.Dialer
		if _, hasDL := dialCtx.Deadline(); !hasDL {
			d.Timeout = 5 * time.Second
		}
		raw, err = d.DialContext(dialCtx, "tcp4", net.JoinHostPort(c.ep.LoopbackHost, strconv.Itoa(port)))
		if err != nil && strings.Contains(c.ep.LoopbackHost, ":") {
			raw, err = d.DialContext(dialCtx, "tcp6", net.JoinHostPort(c.ep.LoopbackHost, strconv.Itoa(port)))
		}
	} else {
		raw, err = c.ep.USBMux.DialUDID(dialCtx, c.ep.UDID, uint16(port))
	}
	if err != nil {
		return nil, err
	}
	if c.ep.wrapConn != nil {
		raw = c.ep.wrapConn(raw)
	}
	return c.reg.register(raw)
}

func (c *Client) doTemplate(ctx context.Context, kind TemplateKind, sid string, body []byte) ([]byte, int, error) {
	if c.reg.Stopped() || (c.gate != nil && c.gate.Stopped()) {
		return nil, 0, envelope.New(envelope.CodePreempted, "WDA access revoked")
	}
	var permit session.Permit
	if c.gate != nil && kind != tmplDeleteSession {
		// Regular WDA calls require an active admission permit (blocked by both
		// SealAdmission and Stop). Host-only DELETE /session runs strictly on
		// normal caller release after SealAdmission and before the barrier,
		// guarded by c.gate.Stopped() and joined inside the barrier via
		// c.reg.enterIO()/Abort.
		p, err := c.gate.Acquire()
		if err != nil {
			return nil, 0, err
		}
		permit = p
		defer permit.Release()
	}
	if err := c.reg.enterIO(); err != nil {
		return nil, 0, err
	}
	defer c.reg.leaveIO()

	reqCtx := ctx
	var cancel context.CancelFunc
	if _, hasDL := ctx.Deadline(); !hasDL {
		reqCtx, cancel = context.WithTimeout(ctx, c.ep.RequestTimeout)
	} else {
		reqCtx, cancel = context.WithCancel(ctx)
	}
	defer cancel()
	stopWatch := context.AfterFunc(c.ctx, cancel)
	defer stopWatch()

	req, err := buildTemplateRequest(reqCtx, c.baseURL, kind, sid, body)
	if err != nil {
		return nil, 0, err
	}
	resp, err := c.httpCl.Do(req)
	if err != nil {
		if c.reg.Stopped() || (c.gate != nil && c.gate.Stopped()) {
			return nil, 0, envelope.New(envelope.CodePreempted, "WDA access revoked")
		}
		return nil, 0, err
	}
	defer resp.Body.Close()

	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBodyBytes+1))
	if rerr != nil {
		return nil, resp.StatusCode, rerr
	}
	if len(raw) > MaxResponseBodyBytes {
		return nil, resp.StatusCode, envelope.New(envelope.CodeInternal, "WDA response exceeds %d byte cap", MaxResponseBodyBytes)
	}
	return raw, resp.StatusCode, nil
}

// --- Allowlisted WDA operations (spec §5) ---

// Status issues GET /status.
func (c *Client) Status(ctx context.Context) (Status, error) {
	raw, code, err := c.doTemplate(ctx, tmplStatus, "", nil)
	if err != nil {
		return Status{}, err
	}
	if code < 200 || code >= 300 {
		return Status{}, fmt.Errorf("WDA GET /status returned HTTP %d", code)
	}
	var env struct {
		Value struct {
			Ready bool   `json:"ready"`
			State string `json:"state"`
			OS    struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"os"`
			IOS struct {
				SimulatorVersion string `json:"simulatorVersion"`
			} `json:"ios"`
			Build struct {
				ProductBundleIdentifier string `json:"productBundleIdentifier"`
				UpgradedAt              string `json:"upgradedAt"`
				Version                 string `json:"version"`
			} `json:"build"`
		} `json:"value"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return Status{}, fmt.Errorf("parse WDA /status: %w", err)
	}
	return Status{
		Ready:                   env.Value.Ready,
		State:                   env.Value.State,
		OSName:                  env.Value.OS.Name,
		OSVersion:               env.Value.OS.Version,
		SimulatorVersion:        env.Value.IOS.SimulatorVersion,
		ProductBundleIdentifier: env.Value.Build.ProductBundleIdentifier,
		UpgradedAt:              env.Value.Build.UpgradedAt,
		Version:                 env.Value.Build.Version,
	}, nil
}

// CreateSession issues POST /session with the fixed host-built capabilities body
// and validates the returned sessionId against SessionIDRe.
func (c *Client) CreateSession(ctx context.Context) (string, error) {
	raw, code, err := c.doTemplate(ctx, tmplCreateSession, "", fixedCreateSessionBody)
	if err != nil {
		return "", err
	}
	if code < 200 || code >= 300 {
		return "", fmt.Errorf("WDA POST /session returned HTTP %d", code)
	}
	var env struct {
		SessionID string `json:"sessionId"`
		Value     struct {
			SessionID string `json:"sessionId"`
		} `json:"value"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return "", fmt.Errorf("parse WDA /session: %w", err)
	}
	sid := env.Value.SessionID
	if sid == "" {
		sid = env.SessionID
	}
	if err := ValidateSessionID(sid); err != nil {
		return "", err
	}
	return sid, nil
}

// DeleteSession issues DELETE /session/{sid}. Host-only, called strictly on a
// normal release BEFORE the access barrier; refused once stopped.
func (c *Client) DeleteSession(ctx context.Context, sid string) error {
	if c.reg.Stopped() || (c.gate != nil && c.gate.Stopped()) {
		return envelope.New(envelope.CodePreempted, "WDA access revoked")
	}
	_, code, err := c.doTemplate(ctx, tmplDeleteSession, sid, nil)
	if err != nil {
		return err
	}
	if code < 200 || code >= 300 {
		return fmt.Errorf("WDA DELETE /session returned HTTP %d", code)
	}
	return nil
}

// WindowSize issues GET /session/{sid}/window/size for px -> pt coordinate scaling.
func (c *Client) WindowSize(ctx context.Context, sid string) (WindowSize, error) {
	raw, code, err := c.doTemplate(ctx, tmplWindowSize, sid, nil)
	if err != nil {
		return WindowSize{}, err
	}
	if code < 200 || code >= 300 {
		return WindowSize{}, fmt.Errorf("WDA GET /window/size returned HTTP %d", code)
	}
	var env struct {
		Value struct {
			Width  float64 `json:"width"`
			Height float64 `json:"height"`
		} `json:"value"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return WindowSize{}, fmt.Errorf("parse WDA /window/size: %w", err)
	}
	w, h := int(env.Value.Width), int(env.Value.Height)
	if w <= 0 || h <= 0 {
		return WindowSize{}, errors.New("WDA returned non-positive window size")
	}
	return WindowSize{Width: w, Height: h}, nil
}

// PerformActions issues POST /session/{sid}/actions with a host-built W3C touch
// pointer gesture clamped to win.
func (c *Client) PerformActions(ctx context.Context, sid string, steps []PointerStep, win WindowSize) error {
	body, err := encodeTouchActions(steps, win)
	if err != nil {
		return err
	}
	_, code, err := c.doTemplate(ctx, tmplActions, sid, body)
	if err != nil {
		return err
	}
	if code < 200 || code >= 300 {
		return fmt.Errorf("WDA POST /actions returned HTTP %d", code)
	}
	return nil
}

// PressButton issues POST /session/{sid}/wda/pressButton for home|volumeUp|volumeDown.
func (c *Client) PressButton(ctx context.Context, sid string, btn Button) error {
	body, err := encodePressButton(btn)
	if err != nil {
		return err
	}
	_, code, err := c.doTemplate(ctx, tmplPressButton, sid, body)
	if err != nil {
		return err
	}
	if code < 200 || code >= 300 {
		return fmt.Errorf("WDA POST /wda/pressButton returned HTTP %d", code)
	}
	return nil
}

// Lock issues POST /session/{sid}/wda/lock.
func (c *Client) Lock(ctx context.Context, sid string) error {
	_, code, err := c.doTemplate(ctx, tmplLock, sid, emptyJSONObjectBody)
	if err != nil {
		return err
	}
	if code < 200 || code >= 300 {
		return fmt.Errorf("WDA POST /wda/lock returned HTTP %d", code)
	}
	return nil
}

// Unlock issues POST /session/{sid}/wda/unlock.
func (c *Client) Unlock(ctx context.Context, sid string) error {
	_, code, err := c.doTemplate(ctx, tmplUnlock, sid, emptyJSONObjectBody)
	if err != nil {
		return err
	}
	if code < 200 || code >= 300 {
		return fmt.Errorf("WDA POST /wda/unlock returned HTTP %d", code)
	}
	return nil
}

// Keys issues POST /session/{sid}/wda/keys with valid UTF-8 text (<= 300 bytes).
func (c *Client) Keys(ctx context.Context, sid string, text string) error {
	body, err := encodeKeys(text)
	if err != nil {
		return err
	}
	_, code, err := c.doTemplate(ctx, tmplKeys, sid, body)
	if err != nil {
		return err
	}
	if code < 200 || code >= 300 {
		return fmt.Errorf("WDA POST /wda/keys returned HTTP %d", code)
	}
	return nil
}

// ApplyMJPEGSettings issues POST /session/{sid}/appium/settings with the host's
// per-path MJPEG preset (spec §5, §6).
func (c *Client) ApplyMJPEGSettings(ctx context.Context, sid string, settings MJPEGSettings) error {
	body, err := encodeMJPEGSettings(settings)
	if err != nil {
		return err
	}
	_, code, err := c.doTemplate(ctx, tmplAppiumSettings, sid, body)
	if err != nil {
		return err
	}
	if code < 200 || code >= 300 {
		return fmt.Errorf("WDA POST /appium/settings returned HTTP %d", code)
	}
	return nil
}
