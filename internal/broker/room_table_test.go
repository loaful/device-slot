package broker

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/relayproto"
)

// testdata/room_cases.json is the contract of the lease room on both brokers;
// its "about" describes the steps and the outcomes.
type roomTable struct {
	Limits struct {
		MaxActive      int   `json:"max_active"`
		MaxMessages    int64 `json:"max_messages"`
		MaxBytes       int64 `json:"max_bytes"`
		MaxLifetimeSec int   `json:"max_lifetime_sec"`
		MaxUnpairedSec int   `json:"max_unpaired_sec"`
	} `json:"limits"`
	Cases []roomCase `json:"cases"`
}

type roomCase struct {
	ID    string     `json:"id"`
	Steps []roomStep `json:"steps"`
	Want  []string   `json:"want"`
}

type roomStep struct {
	Do      string `json:"do"`
	As      string `json:"as"`
	Role    string `json:"role"`
	Lane    string `json:"lane"`
	Room    string `json:"room"`
	Token   string `json:"token"`
	Peer    string `json:"peer"`
	Name    string `json:"name"`
	Query   string `json:"query"`
	Upgrade *bool  `json:"upgrade"`
	Data    string `json:"data"`
	Count   int    `json:"count"`
	Size    int    `json:"size"`
}

func loadRoomTable(t *testing.T) roomTable {
	t.Helper()
	return readRoomTable(t, "testdata/room_cases.json")
}

func readRoomTable(t *testing.T, path string) roomTable {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var tab roomTable
	if err := json.Unmarshal(raw, &tab); err != nil {
		t.Fatal(err)
	}
	return tab
}

func (tab roomTable) config() Config {
	return Config{
		PathPrefix:        "/slot",
		MaxActiveChannels: tab.Limits.MaxActive,
		RoomMaxMessages:   tab.Limits.MaxMessages,
		RoomMaxBytes:      tab.Limits.MaxBytes,
		RoomMaxLifetime:   time.Duration(tab.Limits.MaxLifetimeSec) * time.Second,
		RoomMaxUnpaired:   time.Duration(tab.Limits.MaxUnpairedSec) * time.Second,
	}
}

// roomKeys is the token pair of one room.
type roomKeys struct {
	caller, host [relayproto.RoomTokenBytes]byte
}

func newRoomKeys() (k roomKeys) {
	_, _ = rand.Read(k.caller[:])
	_, _ = rand.Read(k.host[:])
	return k
}

func (k roomKeys) name() string {
	return relayproto.RoomName(relayproto.RoomTokenHash(k.caller), relayproto.RoomTokenHash(k.host))
}

// request builds a join of role on lane that shows the right values.
func (k roomKeys) request(base, role, lane string) (string, http.Header) {
	own, peer := k.caller, k.host
	if role == relayproto.RoleHost {
		own, peer = peer, own
	}
	peerHash := relayproto.RoomTokenHash(peer)
	h := http.Header{}
	h.Set("Authorization", "Bearer "+hex.EncodeToString(own[:]))
	h.Set(relayproto.RoomPeerHeader, hex.EncodeToString(peerHash[:]))
	return base + "/v1/room?name=" + k.name() + "&role=" + role + "&lane=" + lane, h
}

func (k roomKeys) dial(ctx context.Context, base, role, lane string) (*websocket.Conn, error) {
	u, h := k.request(base, role, lane)
	ws, _, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPHeader: h, CompressionMode: websocket.CompressionDisabled})
	if err == nil {
		ws.SetReadLimit(-1)
	}
	return ws, err
}

func activeChannels(base string) int {
	resp, err := http.Get(base + "/v1/status")
	if err != nil {
		return -1
	}
	defer resp.Body.Close()
	var doc struct{ Data Status }
	if json.NewDecoder(resp.Body).Decode(&doc) != nil {
		return -1
	}
	return doc.Data.ActiveChannels
}

func waitActiveChannels(base string, want int) int {
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := activeChannels(base)
		if got == want || time.Now().After(deadline) {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func numbered(i, size int) []byte {
	b := fmt.Appendf(nil, "%d;", i)
	if len(b) < size {
		b = append(b, bytes.Repeat([]byte{'.'}, size-len(b))...)
	}
	return b
}

// runRoomCase plays c against the broker at base and returns its outcomes.
func runRoomCase(t *testing.T, base string, c roomCase) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	rooms := map[string]roomKeys{}
	socks := map[string]*websocket.Conn{}
	defer func() {
		for _, ws := range socks {
			_ = ws.CloseNow()
		}
	}()
	var out []string
	note := func(format string, a ...any) { out = append(out, fmt.Sprintf(format, a...)) }
	ended := func(as string, err error) {
		if ce := (websocket.CloseError{}); errors.As(err, &ce) {
			note("%s!%d %s", as, ce.Code, ce.Reason)
		} else {
			note("%s!%v", as, err)
		}
	}
	for _, st := range c.Steps {
		ws := socks[st.As]
		switch st.Do {
		case "join":
			keys, ok := rooms[st.Room]
			if !ok {
				keys = newRoomKeys()
				rooms[st.Room] = keys
			}
			note("%s=%d", st.As, joinRoomCase(ctx, base, keys, st, socks))
		case "send":
			_ = ws.Write(ctx, websocket.MessageBinary, []byte(st.Data))
		case "send_text":
			_ = ws.Write(ctx, websocket.MessageText, []byte(st.Data))
		case "send_many":
			for i := range st.Count {
				if ws.Write(ctx, websocket.MessageBinary, numbered(i, st.Size)) != nil {
					break // the broker ended the socket; a later step reads why
				}
			}
		case "recv":
			if _, raw, err := ws.Read(ctx); err != nil {
				ended(st.As, err)
			} else {
				note("%s<%s", st.As, raw)
			}
		case "recv_many":
			n := 0
			for ; n < st.Count; n++ {
				_, raw, err := ws.Read(ctx)
				if err != nil {
					ended(st.As, err)
					break
				}
				if !bytes.HasPrefix(raw, fmt.Appendf(nil, "%d;", n)) {
					break
				}
			}
			if n == st.Count {
				note("%s<%d in order", st.As, n)
			} else {
				note("%s<out of order after %d", st.As, n)
			}
		case "closed":
			_, raw, err := ws.Read(ctx)
			if err != nil {
				ended(st.As, err)
			} else {
				note("%s<%s", st.As, raw)
			}
		case "leave":
			_ = ws.Close(websocket.StatusNormalClosure, "")
		case "active":
			note("active=%d", waitActiveChannels(base, st.Count))
		default:
			t.Fatalf("unknown step %q", st.Do)
		}
	}
	return out
}

func joinRoomCase(ctx context.Context, base string, keys roomKeys, st roomStep, socks map[string]*websocket.Conn) int {
	u, h := keys.request(base, st.Role, st.Lane)
	_, peerHeader := keys.request(base, map[string]string{"caller": "host", "host": "caller"}[st.Role], st.Lane)
	_, otherHeader := newRoomKeys().request(base, st.Role, st.Lane)
	for _, f := range []struct{ how, header string }{{st.Token, "Authorization"}, {st.Peer, relayproto.RoomPeerHeader}} {
		switch f.how {
		case "other":
			h.Set(f.header, otherHeader.Get(f.header))
		case "peer", "own": // what the other role would show
			h.Set(f.header, peerHeader.Get(f.header))
		case "none":
			h.Del(f.header)
		case "short":
			h.Set(f.header, h.Get(f.header)[:20])
		}
	}
	switch st.Name {
	case "other":
		u = strings.Replace(u, keys.name(), newRoomKeys().name(), 1)
	case "short":
		u = strings.Replace(u, keys.name(), keys.name()[:20], 1)
	}
	u += st.Query
	if st.Upgrade != nil && !*st.Upgrade {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		req.Header = h
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return -1
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	ws, resp, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPHeader: h, CompressionMode: websocket.CompressionDisabled})
	if err == nil {
		ws.SetReadLimit(-1)
		socks[st.As] = ws
	}
	if resp == nil {
		return -1
	}
	return resp.StatusCode
}

func TestRoomCases(t *testing.T) {
	tab := loadRoomTable(t)
	for _, c := range tab.Cases {
		t.Run(c.ID, func(t *testing.T) {
			t.Parallel()
			bs, err := NewServer(tab.config())
			if err != nil {
				t.Fatal(err)
			}
			ts := httptest.NewServer(bs.Handler())
			defer ts.Close()
			got := runRoomCase(t, ts.URL+"/slot", c)
			if g, w := strings.Join(got, "; "), strings.Join(c.Want, "; "); g != w {
				t.Fatalf("\n got %s\nwant %s", g, w)
			}
			// Whatever the case left open is gone with its sockets.
			if n := waitActiveChannels(ts.URL+"/slot", 0); n != 0 {
				t.Fatalf("active_channels = %d after every socket left", n)
			}
		})
	}
}

// TestRoomBrokerProcess is no test: deploy/cf-broker/interop/room.test.ts runs
// this binary as a Go broker with the table's limits, which `broker serve`
// has no flags for.
func TestRoomBrokerProcess(t *testing.T) {
	path := os.Getenv("DEVICE_SLOT_ROOM_TABLE")
	if path == "" {
		t.Skip("serves only for the Worker's interop suite")
	}
	bs, err := NewServer(readRoomTable(t, path).config())
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(bs.Handler())
	defer ts.Close()
	line, _ := json.Marshal(map[string]any{
		"http_url": ts.URL + bs.PathPrefix(),
		"defaults": map[string]int64{
			"max_messages":     DefaultRoomMaxMessages,
			"max_bytes":        DefaultRoomMaxBytes,
			"max_lifetime_sec": int64(DefaultRoomMaxLifetime / time.Second),
			"max_unpaired_sec": int64(DefaultRoomMaxUnpaired / time.Second),
		},
	})
	fmt.Println(string(line))
	select {} // until the suite kills it
}

// The recorded evidence is about today's table and today's limits.
func TestRoomEvidenceIsCurrent(t *testing.T) {
	raw, err := os.ReadFile("../../docs/evidence/v230-room-conformance.json")
	if err != nil {
		t.Fatal(err)
	}
	var ev struct {
		Cases  []struct{ ID, Want, Go, Worker string }
		Limits struct {
			MaxMessages int64 `json:"max_messages"`
			MaxBytes    int64 `json:"max_bytes"`
		}
	}
	if err := json.Unmarshal(raw, &ev); err != nil {
		t.Fatal(err)
	}
	const redo = "run `npm run evidence:room` in deploy/cf-broker"
	cases := loadRoomTable(t).Cases
	if len(ev.Cases) != len(cases) {
		t.Fatalf("evidence has %d cases, the table %d: %s", len(ev.Cases), len(cases), redo)
	}
	for i, c := range cases {
		want := strings.Join(c.Want, "; ")
		if e := ev.Cases[i]; e.ID != c.ID || e.Want != want || e.Go != want || e.Worker != want {
			t.Errorf("evidence for %s is not the table's outcome: %s", c.ID, redo)
		}
	}
	if ev.Limits.MaxMessages != DefaultRoomMaxMessages || ev.Limits.MaxBytes != DefaultRoomMaxBytes {
		t.Errorf("evidence records other limits (%+v): %s", ev.Limits, redo)
	}
}
