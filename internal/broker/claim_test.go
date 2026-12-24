package broker

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/relayproto"
)

// Pre-authorized claim rendezvous (`role=offer|claim`, spec §4.1).

func dialLend(ctx context.Context, wsBase, query string) (*websocket.Conn, *http.Response, error) {
	return websocket.Dial(ctx, wsBase+"/v1/lend?"+query, &websocket.DialOptions{CompressionMode: websocket.CompressionDisabled})
}

func mustDialLend(t *testing.T, ctx context.Context, wsBase, query string) *websocket.Conn {
	t.Helper()
	ws, _, err := dialLend(ctx, wsBase, query)
	if err != nil {
		t.Fatalf("dial %s: %v", query, err)
	}
	t.Cleanup(func() { _ = ws.CloseNow() })
	return ws
}

func refusedLend(t *testing.T, ctx context.Context, wsBase, query string, want int) {
	t.Helper()
	ws, resp, err := dialLend(ctx, wsBase, query)
	if err == nil {
		_ = ws.CloseNow()
		t.Fatalf("%s upgraded, want %d", query, want)
	}
	if resp == nil || resp.StatusCode != want {
		t.Fatalf("%s status = %v, want %d", query, resp, want)
	}
	_ = resp.Body.Close()
}

func offerQuery(rid string) string {
	return fmt.Sprintf("id=%s&role=offer&exp=%d", rid, time.Now().Add(2*time.Minute).Unix())
}

func readReady(t *testing.T, ctx context.Context, ws *websocket.Conn) {
	t.Helper()
	typ, raw, err := ws.Read(ctx)
	if err != nil {
		t.Fatalf("read ready: %v", err)
	}
	if typ != websocket.MessageText || string(raw) != relayproto.LendReadyFrame {
		t.Fatalf("first offer frame = %v %q, want text %q", typ, raw, relayproto.LendReadyFrame)
	}
}

func TestClaimQueryGrammar(t *testing.T) {
	_, wsBase, _ := startLendBroker(t, Config{BrokerID: "brk-claim-grammar"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r0 := lendTestRID(0xc1)
	future := time.Now().Add(2 * time.Minute).Unix()
	for _, q := range []string{
		"id=" + r0 + "&role=offer",
		fmt.Sprintf("id=%s&role=claim&exp=%d", r0, future),
		fmt.Sprintf("id=%s&role=offerer&exp=%d", r0, future),
		fmt.Sprintf("id=%s&role=offer&exp=%d", r0, time.Now().Add(-time.Second).Unix()),
	} {
		refusedLend(t, ctx, wsBase, q, http.StatusBadRequest)
	}
	// A claim with no waiting offer is refused before upgrade.
	refusedLend(t, ctx, wsBase, "id="+r0+"&role=claim", http.StatusNotFound)
}

func TestClaimOfferReadyPairSpliceAndSingleUse(t *testing.T) {
	_, wsBase, srv := startLendBroker(t, Config{BrokerID: "brk-claim-pair"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r0 := lendTestRID(0xc2)

	offer := mustDialLend(t, ctx, wsBase, offerQuery(r0))
	readReady(t, ctx, offer)
	refusedLend(t, ctx, wsBase, offerQuery(r0), http.StatusConflict)

	claim := mustDialLend(t, ctx, wsBase, "id="+r0+"&role=claim")
	refusedLend(t, ctx, wsBase, "id="+r0+"&role=claim", http.StatusConflict)
	if n := srv.ActiveLendChannels(); n != 1 {
		t.Fatalf("active lend channels = %d, want 1", n)
	}

	if err := claim.Write(ctx, websocket.MessageBinary, []byte{22, 3, 1}); err != nil {
		t.Fatal(err)
	}
	typ, raw, err := offer.Read(ctx)
	if err != nil || typ != websocket.MessageBinary || string(raw) != string([]byte{22, 3, 1}) {
		t.Fatalf("offer got %v %v %v", typ, raw, err)
	}
	if err := offer.Write(ctx, websocket.MessageBinary, []byte{23, 3, 3}); err != nil {
		t.Fatal(err)
	}
	typ, raw, err = claim.Read(ctx)
	if err != nil || typ != websocket.MessageBinary || string(raw) != string([]byte{23, 3, 3}) {
		t.Fatalf("claim got %v %v %v", typ, raw, err)
	}
	_ = claim.Close(websocket.StatusNormalClosure, "bye")
	if _, _, err := offer.Read(ctx); err == nil {
		t.Fatal("offer stayed open after the claim closed")
	}
}

func TestClaimAndLendKeySpacesAreDisjoint(t *testing.T) {
	_, wsBase, _ := startLendBroker(t, Config{BrokerID: "brk-claim-disjoint"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r0 := lendTestRID(0xc3)

	caller := mustDialLend(t, ctx, wsBase, fmt.Sprintf("id=%s&role=caller&exp=%d", r0, time.Now().Add(time.Minute).Unix()))
	refusedLend(t, ctx, wsBase, "id="+r0+"&role=claim", http.StatusNotFound)

	// The same rid may wait as an offer at the same time: its own key space.
	offer := mustDialLend(t, ctx, wsBase, offerQuery(r0))
	readReady(t, ctx, offer)
	_ = caller.Close(websocket.StatusNormalClosure, "bye")
	time.Sleep(50 * time.Millisecond)
	refusedLend(t, ctx, wsBase, "id="+r0+"&role=host", http.StatusNotFound)
}

func TestLendCallerNeverReceivesReadyFrame(t *testing.T) {
	_, wsBase, _ := startLendBroker(t, Config{BrokerID: "brk-claim-noready"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r0 := lendTestRID(0xc4)
	caller := mustDialLend(t, ctx, wsBase, fmt.Sprintf("id=%s&role=caller&exp=%d", r0, time.Now().Add(time.Minute).Unix()))
	host := mustDialLend(t, ctx, wsBase, "id="+r0+"&role=host")
	if err := host.Write(ctx, websocket.MessageBinary, []byte{7, 7}); err != nil {
		t.Fatal(err)
	}
	typ, raw, err := caller.Read(ctx)
	if err != nil || typ != websocket.MessageBinary || string(raw) != string([]byte{7, 7}) {
		t.Fatalf("caller first frame = %v %q %v, want the host's binary frame", typ, raw, err)
	}
}

// TestClaimReadyFrameAlwaysPrecedesSplicedFrames races a claim that pairs and
// writes as soon as the offer is registered; the offer's first frame must
// still be the ready frame.
func TestClaimReadyFrameAlwaysPrecedesSplicedFrames(t *testing.T) {
	_, wsBase, srv := startLendBroker(t, Config{BrokerID: "brk-claim-race", LendRatePerMin: -1})
	// Widen the window between registration and the ready write, so a claim
	// pairs and writes inside it on every round.
	srv.beforeLendReady = func() { time.Sleep(50 * time.Millisecond) }
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for i := 0; i < 10; i++ {
		rid := lendTestRID(0xc500 + i)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				ws, resp, err := dialLend(ctx, wsBase, "id="+rid+"&role=claim")
				if err != nil {
					if resp != nil {
						_ = resp.Body.Close()
					}
					continue
				}
				_ = ws.Write(ctx, websocket.MessageBinary, []byte{1})
				_, _, _ = ws.Read(ctx)
				_ = ws.CloseNow()
				return
			}
		}()
		offer := mustDialLend(t, ctx, wsBase, offerQuery(rid))
		readReady(t, ctx, offer)
		typ, raw, err := offer.Read(ctx)
		if err != nil || typ != websocket.MessageBinary || len(raw) != 1 {
			t.Fatalf("round %d: second offer frame = %v %v %v", i, typ, raw, err)
		}
		_ = offer.Close(websocket.StatusNormalClosure, "bye")
		wg.Wait()
	}
}

type dirObserver struct {
	mu   sync.Mutex
	dirs []string
}

func (o *dirObserver) OnDataFrame(_, _, direction string, _ []byte) ([]byte, bool) {
	o.mu.Lock()
	o.dirs = append(o.dirs, direction)
	o.mu.Unlock()
	return nil, false
}

// TestClaimObserverDirectionsStayDeviceBased: c2h is borrower -> device owner
// in both directions, so on offer|claim the joiner (the Mac) sends c2h.
func TestClaimObserverDirectionsStayDeviceBased(t *testing.T) {
	obs := &dirObserver{}
	_, wsBase, _ := startLendBroker(t, Config{BrokerID: "brk-claim-dirs", Observer: obs})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r0 := lendTestRID(0xc6)
	offer := mustDialLend(t, ctx, wsBase, offerQuery(r0))
	readReady(t, ctx, offer)
	claim := mustDialLend(t, ctx, wsBase, "id="+r0+"&role=claim")
	if err := claim.Write(ctx, websocket.MessageBinary, []byte{1}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := offer.Read(ctx); err != nil {
		t.Fatal(err)
	}
	if err := offer.Write(ctx, websocket.MessageBinary, []byte{2}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := claim.Read(ctx); err != nil {
		t.Fatal(err)
	}
	obs.mu.Lock()
	defer obs.mu.Unlock()
	if strings.Join(obs.dirs, ",") != "c2h,h2c" {
		t.Fatalf("observer directions = %v, want [c2h h2c]", obs.dirs)
	}
}

// TestWorkerSendsTheSameReadyFrame keeps the Cloudflare Worker's ready frame
// byte-identical to the Go broker's.
func TestWorkerSendsTheSameReadyFrame(t *testing.T) {
	src, err := os.ReadFile(filepath.FromSlash("../../deploy/cf-broker/src/data.ts"))
	if err != nil {
		t.Fatal(err)
	}
	want := `export const LEND_READY_FRAME = "` + relayproto.LendReadyFrame + `";`
	if !strings.Contains(string(src), want) {
		t.Fatalf("deploy/cf-broker/src/data.ts lacks %q", want)
	}
}

// TestClaimOfferReWaitsAfterABogusClaim: the offer worker answers a joiner
// that fails its TLS pins by closing that pairing and waiting again on the
// same rid, so a wrong-seed attempt never consumes the offer (spec §9.3).
func TestClaimOfferReWaitsAfterABogusClaim(t *testing.T) {
	_, wsBase, _ := startLendBroker(t, Config{BrokerID: "brk-claim-rewait"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r0 := lendTestRID(0xc7)

	offer := mustDialLend(t, ctx, wsBase, offerQuery(r0))
	readReady(t, ctx, offer)
	bogus := mustDialLend(t, ctx, wsBase, "id="+r0+"&role=claim")
	_ = bogus.Write(ctx, websocket.MessageBinary, []byte{22, 3, 1})
	if _, _, err := offer.Read(ctx); err != nil {
		t.Fatal(err)
	}
	// The worker refuses the pins and drops this pairing.
	_ = offer.Close(websocket.StatusNormalClosure, "bad claim")
	if _, _, err := bogus.Read(ctx); err == nil {
		t.Fatal("bogus claimer stayed paired")
	}

	var again *websocket.Conn
	deadline := time.Now().Add(2 * time.Second)
	for {
		ws, resp, err := dialLend(ctx, wsBase, offerQuery(r0))
		if err == nil {
			again = ws
			break
		}
		if resp == nil || resp.StatusCode != http.StatusConflict || time.Now().After(deadline) {
			t.Fatalf("re-wait on the same rid: %v (resp %v)", err, resp)
		}
		time.Sleep(20 * time.Millisecond)
	}
	defer again.CloseNow()
	readReady(t, ctx, again)
	real := mustDialLend(t, ctx, wsBase, "id="+r0+"&role=claim")
	if err := real.Write(ctx, websocket.MessageBinary, []byte{9}); err != nil {
		t.Fatal(err)
	}
	if typ, raw, err := again.Read(ctx); err != nil || typ != websocket.MessageBinary || len(raw) != 1 || raw[0] != 9 {
		t.Fatalf("re-waited offer got %v %v %v", typ, raw, err)
	}
}

// A caller knows that its socket is open before the broker has registered it.
// A host that comes in between joins it, and is not told that somebody else
// has the route.
func TestLendHostJoinsACallerThatIsJustBeingSeated(t *testing.T) {
	_, wsBase, srv := startLendBroker(t, Config{BrokerID: "brk-lend-seat"})
	srv.beforeLendSeat = func() { time.Sleep(100 * time.Millisecond) }
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r0 := lendTestRID(0xc6)
	caller := mustDialLend(t, ctx, wsBase, fmt.Sprintf("id=%s&role=caller&exp=%d", r0, time.Now().Add(time.Minute).Unix()))
	host := mustDialLend(t, ctx, wsBase, "id="+r0+"&role=host")
	refusedLend(t, ctx, wsBase, "id="+r0+"&role=host", http.StatusConflict)
	if err := host.Write(ctx, websocket.MessageBinary, []byte{7}); err != nil {
		t.Fatal(err)
	}
	if _, raw, err := caller.Read(ctx); err != nil || string(raw) != "\x07" {
		t.Fatalf("caller got %v %v", raw, err)
	}
}
