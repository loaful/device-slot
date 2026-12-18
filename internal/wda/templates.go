package wda

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/loaful/device-slot/internal/envelope"
)

// TemplateKind enumerates the closed 10-route WDA HTTP template allowlist
// (v1.0.0 spec §5; verified against WebDriverAgent v16.15.3).
type TemplateKind int

const (
	tmplStatus TemplateKind = iota + 1
	tmplCreateSession
	tmplDeleteSession
	tmplWindowSize
	tmplActions
	tmplPressButton
	tmplLock
	tmplUnlock
	tmplKeys
	tmplAppiumSettings
)

var (
	// allowlistedPathRe matches ONLY the exact 10 allowlisted routes.
	// Explicitly excludes /source, /element*, /screenshot, /wda/touch/perform,
	// /wda/apps/*, pasteboard, /url, siri, execute, and any unknown route.
	pathSessionDeleteRe = regexp.MustCompile(`^/session/[A-Za-z0-9-]{8,64}$`)
	pathWindowSizeRe    = regexp.MustCompile(`^/session/[A-Za-z0-9-]{8,64}/window/size$`)
	pathActionsRe       = regexp.MustCompile(`^/session/[A-Za-z0-9-]{8,64}/actions$`)
	pathPressButtonRe   = regexp.MustCompile(`^/session/[A-Za-z0-9-]{8,64}/wda/pressButton$`)
	pathLockRe          = regexp.MustCompile(`^/session/[A-Za-z0-9-]{8,64}/wda/lock$`)
	pathUnlockRe        = regexp.MustCompile(`^/session/[A-Za-z0-9-]{8,64}/wda/unlock$`)
	pathKeysRe          = regexp.MustCompile(`^/session/[A-Za-z0-9-]{8,64}/wda/keys$`)
	pathSettingsRe      = regexp.MustCompile(`^/session/[A-Za-z0-9-]{8,64}/appium/settings$`)
)

// ValidateOutboundRequest is the transport-level defense-in-depth choke point
// that verifies every HTTP request before a single byte is sent to WDA.
func ValidateOutboundRequest(req *http.Request) error {
	if req == nil || req.URL == nil {
		return envelope.New(envelope.CodeGuardRefused, "nil WDA request")
	}
	if req.URL.Scheme != "http" || req.URL.RawQuery != "" || req.URL.Fragment != "" || req.URL.User != nil {
		return envelope.New(envelope.CodeGuardRefused, "disallowed WDA URL shape")
	}
	// Reject any raw path encoding tricks, traversal, or double slashes.
	p := req.URL.EscapedPath()
	if p != req.URL.Path || strings.Contains(p, "..") || strings.Contains(p, "%") || strings.Contains(p, "//") {
		return envelope.New(envelope.CodeGuardRefused, "disallowed WDA path encoding")
	}
	if req.ContentLength > MaxRequestBodyBytes {
		return envelope.New(envelope.CodeGuardRefused, "WDA request body exceeds cap")
	}
	switch req.Method {
	case http.MethodGet:
		if p == "/status" || pathWindowSizeRe.MatchString(p) {
			return nil
		}
	case http.MethodPost:
		if p == "/session" ||
			pathActionsRe.MatchString(p) ||
			pathPressButtonRe.MatchString(p) ||
			pathLockRe.MatchString(p) ||
			pathUnlockRe.MatchString(p) ||
			pathKeysRe.MatchString(p) ||
			pathSettingsRe.MatchString(p) {
			return nil
		}
	case http.MethodDelete:
		if pathSessionDeleteRe.MatchString(p) {
			return nil
		}
	}
	return envelope.New(envelope.CodeGuardRefused, "WDA route %s %s is not allowlisted", req.Method, p)
}

func buildTemplateRequest(ctx context.Context, baseURL string, kind TemplateKind, sid string, body []byte) (*http.Request, error) {
	if len(body) > MaxRequestBodyBytes {
		return nil, envelope.New(envelope.CodeInvalidInput, "WDA request body exceeds %d byte cap", MaxRequestBodyBytes)
	}
	var (
		method string
		path   string
	)
	switch kind {
	case tmplStatus:
		method, path = http.MethodGet, "/status"
	case tmplCreateSession:
		method, path = http.MethodPost, "/session"
	case tmplDeleteSession:
		if err := ValidateSessionID(sid); err != nil {
			return nil, err
		}
		method, path = http.MethodDelete, "/session/"+sid
	case tmplWindowSize:
		if err := ValidateSessionID(sid); err != nil {
			return nil, err
		}
		method, path = http.MethodGet, "/session/"+sid+"/window/size"
	case tmplActions:
		if err := ValidateSessionID(sid); err != nil {
			return nil, err
		}
		method, path = http.MethodPost, "/session/"+sid+"/actions"
	case tmplPressButton:
		if err := ValidateSessionID(sid); err != nil {
			return nil, err
		}
		method, path = http.MethodPost, "/session/"+sid+"/wda/pressButton"
	case tmplLock:
		if err := ValidateSessionID(sid); err != nil {
			return nil, err
		}
		method, path = http.MethodPost, "/session/"+sid+"/wda/lock"
	case tmplUnlock:
		if err := ValidateSessionID(sid); err != nil {
			return nil, err
		}
		method, path = http.MethodPost, "/session/"+sid+"/wda/unlock"
	case tmplKeys:
		if err := ValidateSessionID(sid); err != nil {
			return nil, err
		}
		method, path = http.MethodPost, "/session/"+sid+"/wda/keys"
	case tmplAppiumSettings:
		if err := ValidateSessionID(sid); err != nil {
			return nil, err
		}
		method, path = http.MethodPost, "/session/"+sid+"/appium/settings"
	default:
		return nil, envelope.New(envelope.CodeGuardRefused, "unknown WDA request template")
	}

	var reader *bytes.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	} else {
		reader = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL+path, reader)
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(body))
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	req.Header.Set("Accept", "application/json")
	if err := ValidateOutboundRequest(req); err != nil {
		return nil, err
	}
	return req, nil
}

// fixedCreateSessionBody is the exact host-built POST /session payload
// (spec §5: shouldUseCompactResponses; MJPEG settings are applied immediately
// via POST /session/{sid}/appium/settings after session creation).
var fixedCreateSessionBody = []byte(`{"capabilities":{"alwaysMatch":{"shouldUseCompactResponses":true}}}`)

var emptyJSONObjectBody = []byte(`{}`)

type w3cActionsPayload struct {
	Actions []w3cPointerSource `json:"actions"`
}

type w3cPointerSource struct {
	Type       string            `json:"type"`
	ID         string            `json:"id"`
	Parameters w3cPointerParams  `json:"parameters"`
	Actions    []w3cPointerEvent `json:"actions"`
}

type w3cPointerParams struct {
	PointerType string `json:"pointerType"`
}

type w3cPointerEvent struct {
	Type     string `json:"type"`
	Duration *int   `json:"duration,omitempty"`
	X        *int   `json:"x,omitempty"`
	Y        *int   `json:"y,omitempty"`
	Origin   string `json:"origin,omitempty"`
	Button   *int   `json:"button,omitempty"`
}

const maxW3CActionSteps = 32

// encodeTouchActions validates, clamps coordinates to [0, win.Width] x [0, win.Height],
// bounds pauses to [0, MaxPauseMS], and marshals a strict W3C touch pointer payload.
func encodeTouchActions(steps []PointerStep, win WindowSize) ([]byte, error) {
	if len(steps) == 0 || len(steps) > maxW3CActionSteps {
		return nil, envelope.New(envelope.CodeInvalidInput, "W3C touch actions require 1..%d steps", maxW3CActionSteps)
	}
	if win.Width <= 0 || win.Height <= 0 {
		return nil, envelope.New(envelope.CodeInvalidInput, "WDA window size must be positive")
	}
	zeroBtn := 0
	events := make([]w3cPointerEvent, 0, len(steps))
	for _, s := range steps {
		switch s.Kind {
		case "pointerMove":
			dur := clampInt(s.DurationMS, 0, MaxPauseMS)
			x := clampInt(s.X, 0, win.Width)
			y := clampInt(s.Y, 0, win.Height)
			events = append(events, w3cPointerEvent{
				Type:     "pointerMove",
				Duration: &dur,
				X:        &x,
				Y:        &y,
				Origin:   "viewport",
			})
		case "pointerDown":
			events = append(events, w3cPointerEvent{
				Type:   "pointerDown",
				Button: &zeroBtn,
			})
		case "pause":
			dur := clampInt(s.DurationMS, 0, MaxPauseMS)
			events = append(events, w3cPointerEvent{
				Type:     "pause",
				Duration: &dur,
			})
		case "pointerUp":
			events = append(events, w3cPointerEvent{
				Type:   "pointerUp",
				Button: &zeroBtn,
			})
		default:
			return nil, envelope.New(envelope.CodeGuardRefused, "disallowed W3C pointer action %q", s.Kind)
		}
	}
	payload := w3cActionsPayload{
		Actions: []w3cPointerSource{{
			Type:       "pointer",
			ID:         "finger1",
			Parameters: w3cPointerParams{PointerType: "touch"},
			Actions:    events,
		}},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxRequestBodyBytes {
		return nil, envelope.New(envelope.CodeInvalidInput, "W3C actions body exceeds cap")
	}
	return raw, nil
}

func encodePressButton(btn Button) ([]byte, error) {
	if !btn.Valid() {
		return nil, envelope.New(envelope.CodeGuardRefused, "disallowed WDA pressButton %q", string(btn))
	}
	return json.Marshal(struct {
		Name string `json:"name"`
	}{Name: string(btn)})
}

// encodeKeys validates UTF-8 text (1..300 bytes, no NUL) and encodes WDA's
// expected {"value":["c1","c2",...]} array (verified in FBElementCommands.m:556).
func encodeKeys(text string) ([]byte, error) {
	if len(text) == 0 || len(text) > MaxTextBytes {
		return nil, envelope.New(envelope.CodeInvalidInput, "WDA keys text length must be 1..%d bytes", MaxTextBytes)
	}
	if !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
		return nil, envelope.New(envelope.CodeInvalidInput, "WDA keys text must be valid UTF-8 without NUL")
	}
	chars := make([]string, 0, len(text))
	for _, r := range text {
		chars = append(chars, string(r))
	}
	raw, err := json.Marshal(struct {
		Value []string `json:"value"`
	}{Value: chars})
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxRequestBodyBytes {
		return nil, envelope.New(envelope.CodeInvalidInput, "WDA keys body exceeds cap")
	}
	return raw, nil
}

func encodeMJPEGSettings(s MJPEGSettings) ([]byte, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Settings MJPEGSettings `json:"settings"`
	}{Settings: s})
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
