package relayproto

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/envelope"
)

const maxClientControlBytes = 512 * 1024

// DialConfig configures an outbound-only control WebSocket client.
type DialConfig struct {
	BrokerURL  string
	Role       string // RoleHost | RoleCaller | RoleDisklessCaller
	ID         string // host_id or principal (empty for RoleDisklessCaller)
	PrivKey    ed25519.PrivateKey
	Token      string
	HTTPClient *http.Client
}

// ControlClient is a dialed WebSocket connection to `<broker>/v1/control`
// after completing the in-WebSocket challenge-response authentication.
// A single background reader loop demultiplexes concurrent Route/ListSlots
// responses by RequestID while forwarding host-bound RouteReq messages to Recv.
type ControlClient struct {
	BrokerID string
	ws       *websocket.Conn
	writeMu  sync.Mutex

	pendMu   sync.Mutex
	pending  map[string]chan ControlMessage
	inbox    chan ControlMessage
	readCtx  context.Context
	readStop context.CancelFunc
	readDone chan struct{}
	readErr  error

	closed chan struct{}
	once   sync.Once
}

// NormalizeWSURL validates brokerURL and converts http(s) to ws(s).
func NormalizeWSURL(brokerURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(brokerURL))
	if err != nil || u.Host == "" {
		return "", envelope.New(envelope.CodeInvalidInput, "invalid broker url %q", brokerURL)
	}
	switch u.Scheme {
	case "http", "ws":
		u.Scheme = "ws"
	case "https", "wss":
		u.Scheme = "wss"
	default:
		return "", envelope.New(envelope.CodeInvalidInput, "broker url %q must use wss, ws, https, or http scheme", brokerURL)
	}
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/"), nil
}

// NormalizeHTTPURL validates brokerURL and converts ws(s) to http(s).
func NormalizeHTTPURL(brokerURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(brokerURL))
	if err != nil || u.Host == "" {
		return "", envelope.New(envelope.CodeInvalidInput, "invalid broker url %q", brokerURL)
	}
	switch u.Scheme {
	case "http", "ws":
		u.Scheme = "http"
	case "https", "wss":
		u.Scheme = "https"
	default:
		return "", envelope.New(envelope.CodeInvalidInput, "broker url %q must use https, http, wss, or ws scheme", brokerURL)
	}
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/"), nil
}

// DialControl dials `<broker>/v1/control` (outbound only, CompressionDisabled)
// and completes in-WebSocket authentication.
func DialControl(ctx context.Context, cfg DialConfig) (*ControlClient, error) {
	base, err := NormalizeWSURL(cfg.BrokerURL)
	if err != nil {
		return nil, err
	}
	ws, _, err := websocket.Dial(ctx, base+"/v1/control", &websocket.DialOptions{
		HTTPClient:      cfg.HTTPClient,
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		return nil, envelope.New(envelope.CodeBrokerUnreachable, "dial broker control %s: %v", base, err)
	}
	ws.SetReadLimit(maxClientControlBytes)

	hsCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	var ch ControlMessage
	if err := readMsg(hsCtx, ws, &ch); err != nil || ch.Type != TypeChallenge || ch.Nonce == "" {
		_ = ws.CloseNow()
		return nil, envelope.New(envelope.CodeBrokerUnreachable, "broker control challenge failed: %v", err)
	}

	hello := ControlMessage{
		Type:  TypeHello,
		Role:  cfg.Role,
		ID:    cfg.ID,
		Token: cfg.Token,
	}
	if cfg.Role == RoleHost || cfg.Role == RoleCaller {
		if len(cfg.PrivKey) != ed25519.PrivateKeySize {
			_ = ws.CloseNow()
			return nil, envelope.New(envelope.CodeTicketInvalid, "control auth for role %q requires ed25519 private key", cfg.Role)
		}
		hello.PubKey, hello.Sig = SignHello(cfg.PrivKey, ch.BrokerID, ch.Nonce, cfg.Role, cfg.ID)
	}

	if err := writeMsg(hsCtx, ws, hello); err != nil {
		_ = ws.CloseNow()
		return nil, envelope.New(envelope.CodeBrokerUnreachable, "write broker control hello: %v", err)
	}

	var welcome ControlMessage
	if err := readMsg(hsCtx, ws, &welcome); err != nil || welcome.Type != TypeWelcome {
		_ = ws.CloseNow()
		return nil, envelope.New(envelope.CodeBrokerUnreachable, "read broker welcome: %v", err)
	}
	if !welcome.OK {
		_ = ws.CloseNow()
		code := envelope.Code(welcome.Code)
		if code == "" {
			code = envelope.CodeTicketInvalid
		}
		return nil, envelope.New(code, "broker rejected control hello: %s", welcome.Error)
	}

	readCtx, readStop := context.WithCancel(context.Background())
	c := &ControlClient{
		BrokerID: welcome.BrokerID,
		ws:       ws,
		pending:  map[string]chan ControlMessage{},
		inbox:    make(chan ControlMessage, 64),
		readCtx:  readCtx,
		readStop: readStop,
		readDone: make(chan struct{}),
		closed:   make(chan struct{}),
	}
	go c.readLoop()
	return c, nil
}

func (c *ControlClient) readLoop() {
	defer close(c.readDone)
	for {
		var msg ControlMessage
		if err := readMsg(c.readCtx, c.ws, &msg); err != nil {
			c.readErr = err
			return
		}
		if (msg.Type == TypeRouteResp || msg.Type == TypeListSlotsResp) && msg.RequestID != "" {
			c.pendMu.Lock()
			ch, ok := c.pending[msg.RequestID]
			if ok {
				delete(c.pending, msg.RequestID)
			}
			c.pendMu.Unlock()
			if ok {
				ch <- msg
				continue
			}
		}
		if msg.Type == TypePreemptNotice {
			// Best-effort notice: never block readLoop if caller only uses Route/ListSlots.
			select {
			case c.inbox <- msg:
			default:
			}
			continue
		}
		select {
		case c.inbox <- msg:
		case <-c.closed:
			return
		}
	}
}

// Send writes one ControlMessage serialized under writeMu.
func (c *ControlClient) Send(ctx context.Context, msg ControlMessage) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return writeMsg(ctx, c.ws, msg)
}

// Recv reads the next unmatched ControlMessage (used by hosts for RouteReq).
func (c *ControlClient) Recv(ctx context.Context) (ControlMessage, error) {
	select {
	case msg := <-c.inbox:
		return msg, nil
	case <-c.readDone:
		if c.readErr != nil {
			return ControlMessage{}, c.readErr
		}
		return ControlMessage{}, envelope.New(envelope.CodeBrokerUnreachable, "control connection closed")
	case <-ctx.Done():
		return ControlMessage{}, ctx.Err()
	}
}

func (c *ControlClient) registerPending(reqID string) chan ControlMessage {
	ch := make(chan ControlMessage, 1)
	c.pendMu.Lock()
	c.pending[reqID] = ch
	c.pendMu.Unlock()
	return ch
}

func (c *ControlClient) unregisterPending(reqID string) {
	c.pendMu.Lock()
	delete(c.pending, reqID)
	c.pendMu.Unlock()
}

// Route sends one RouteReq and waits for the matching RouteResp by RequestID.
// Safe for concurrent callers sharing one ControlClient.
func (c *ControlClient) Route(ctx context.Context, targetHost, kind string, payload any) (ControlMessage, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return ControlMessage{}, envelope.New(envelope.CodeInternal, "marshal route payload: %v", err)
	}
	reqID := NewRequestID()
	ch := c.registerPending(reqID)
	defer c.unregisterPending(reqID)

	if err := c.Send(ctx, ControlMessage{
		Type:       TypeRouteReq,
		RequestID:  reqID,
		TargetHost: targetHost,
		Kind:       kind,
		Payload:    raw,
	}); err != nil {
		return ControlMessage{}, envelope.New(envelope.CodeBrokerUnreachable, "send routed request %s: %v", kind, err)
	}
	select {
	case msg := <-ch:
		return msg, nil
	case <-c.readDone:
		return ControlMessage{}, envelope.New(envelope.CodeBrokerUnreachable, "read routed response %s: %v", kind, c.readErr)
	case <-ctx.Done():
		return ControlMessage{}, envelope.New(envelope.CodeBrokerUnreachable, "read routed response %s: %v", kind, ctx.Err())
	}
}

// ListSlots queries the broker's advisory slot table.
func (c *ControlClient) ListSlots(ctx context.Context) ([]HostSummary, []AnnouncedSlot, error) {
	reqID := NewRequestID()
	ch := c.registerPending(reqID)
	defer c.unregisterPending(reqID)

	if err := c.Send(ctx, ControlMessage{
		Type:      TypeListSlotsReq,
		RequestID: reqID,
	}); err != nil {
		return nil, nil, envelope.New(envelope.CodeBrokerUnreachable, "send list_slots: %v", err)
	}
	select {
	case msg := <-ch:
		if !msg.OK {
			code := envelope.Code(msg.Code)
			if code == "" {
				code = envelope.CodeTicketInvalid
			}
			return nil, nil, envelope.New(code, "%s", msg.Error)
		}
		return msg.Hosts, msg.Slots, nil
	case <-c.readDone:
		return nil, nil, envelope.New(envelope.CodeBrokerUnreachable, "read list_slots: %v", c.readErr)
	case <-ctx.Done():
		return nil, nil, envelope.New(envelope.CodeBrokerUnreachable, "read list_slots: %v", ctx.Err())
	}
}

// Close closes the underlying control WebSocket immediately and joins readLoop.
func (c *ControlClient) Close() error {
	var err error
	c.once.Do(func() {
		close(c.closed)
		c.readStop()
		err = c.ws.CloseNow()
	})
	<-c.readDone
	return err
}

// NewRequestID generates a random request id matching sanitize.ID.
func NewRequestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "req-" + hex.EncodeToString(b[:])
}

func writeMsg(ctx context.Context, ws *websocket.Conn, msg ControlMessage) error {
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return ws.Write(ctx, websocket.MessageText, raw)
}

func readMsg(ctx context.Context, ws *websocket.Conn, dst *ControlMessage) error {
	_, raw, err := ws.Read(ctx)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}
