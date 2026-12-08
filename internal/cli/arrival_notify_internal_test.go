package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type postLog struct {
	mu    sync.Mutex
	posts []notification
}

func (p *postLog) add(n notification) {
	p.mu.Lock()
	p.posts = append(p.posts, n)
	p.mu.Unlock()
}

func (p *postLog) all() []notification {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]notification(nil), p.posts...)
}

func startWorker(t *testing.T, w *arrivalNotifier) (stop func() time.Duration) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.run(ctx)
	}()
	stopped := false
	stop = func() time.Duration {
		if stopped {
			return 0
		}
		stopped = true
		start := time.Now()
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("arrival worker did not stop within 5s of shutdown")
		}
		return time.Since(start)
	}
	t.Cleanup(func() { stop() })
	return stop
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestArrivalNotifierCoalescesBursts: the first request notifies at once, a
// burst inside the gap becomes one more notification naming its size, and
// the log names every batch. The text never carries caller-chosen fields.
func TestArrivalNotifierCoalescesBursts(t *testing.T) {
	var errOut syncBuffer
	var log postLog
	w := newArrivalNotifier("device-slot", "mac-01", envelope.FormatText, &errOut, nil, time.Now)
	w.minGap = 300 * time.Millisecond
	w.post = func(_ context.Context, n notification) error { log.add(n); return nil }
	startWorker(t, w)

	w.OnPending("apr-000000000001")
	waitFor(t, "the first notification", func() bool { return len(log.all()) == 1 })
	for i := 2; i <= 40; i++ {
		w.OnPending(fmt.Sprintf("apr-%012d", i))
	}
	waitFor(t, "the coalesced notification", func() bool { return len(log.all()) >= 2 })
	time.Sleep(2 * w.minGap)
	posts := log.all()
	if len(posts) != 2 {
		t.Fatalf("posts %d for a burst of 40, want 2: %+v", len(posts), posts)
	}
	if posts[0].Subtitle != "An approval request is waiting" || posts[1].Subtitle != "39 approval requests are waiting" {
		t.Fatalf("subtitles %q / %q", posts[0].Subtitle, posts[1].Subtitle)
	}
	for _, n := range posts {
		// The banner points at the caller's link; it never sends the owner
		// to a terminal.
		if n.Title != "device-slot" || !strings.Contains(n.Body, "Host mac-01") || strings.Contains(n.Body, "apr-") ||
			strings.Contains(n.Body, "Terminal") || strings.Contains(n.Body, "provider approve") {
			t.Fatalf("notification %+v", n)
		}
	}
	out := errOut.String()
	if !strings.Contains(out, "approval pending: apr-000000000001;") || !strings.Contains(out, "and 31 more") {
		t.Fatalf("log lines:\n%s", out)
	}
}

// TestArrivalNotifierDropsWithoutBlocking: with the poster stuck, the hook
// still returns at once for far more events than the queue holds, the
// overflow is counted as dropped, and shutdown stops the stuck post.
func TestArrivalNotifierDropsWithoutBlocking(t *testing.T) {
	var errOut syncBuffer
	w := newArrivalNotifier("device-slot", "mac-01", envelope.FormatJSON, &errOut, nil, time.Now)
	posting := make(chan struct{})
	w.post = func(ctx context.Context, _ notification) error {
		close(posting)
		<-ctx.Done() // stuck until shutdown, like a hung osascript
		return ctx.Err()
	}
	stop := startWorker(t, w)
	w.OnPending("apr-000000000001")
	<-posting

	start := time.Now()
	for i := 0; i < 10*arrivalQueue; i++ {
		w.OnPending(fmt.Sprintf("apr-%012d", i))
	}
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Fatalf("hook blocked for %v with the poster stuck", took)
	}
	if got := w.dropped.Load(); got != int64(10*arrivalQueue-arrivalQueue) {
		t.Fatalf("dropped %d, want %d", got, 9*arrivalQueue)
	}
	if took := stop(); took > 2*time.Second {
		t.Fatalf("shutdown took %v", took)
	}
	// JSON mode logs one approval_pending line per batch, nothing else.
	for _, line := range strings.Split(strings.TrimSpace(errOut.String()), "\n") {
		if !strings.HasPrefix(line, `{"event":"approval_pending"`) {
			t.Fatalf("JSON-mode log line %q", line)
		}
	}
}

// TestArrivalNotifierStopsPostingWithoutDesktop: a host with no desktop
// session keeps logging and stops calling osascript after the first refusal.
func TestArrivalNotifierStopsPostingWithoutDesktop(t *testing.T) {
	var errOut syncBuffer
	calls := 0
	var mu sync.Mutex
	w := newArrivalNotifier("device-slot", "mac-01", envelope.FormatText, &errOut, nil, time.Now)
	w.minGap = 0
	w.post = func(context.Context, notification) error {
		mu.Lock()
		calls++
		mu.Unlock()
		return envelope.New(envelope.CodeCapabilityUnsupported, "no desktop")
	}
	startWorker(t, w)
	w.OnPending("apr-000000000001")
	waitFor(t, "the unavailable note", func() bool { return strings.Contains(errOut.String(), "notifications are unavailable") })
	w.OnPending("apr-000000000002")
	waitFor(t, "the second log line", func() bool { return strings.Contains(errOut.String(), "apr-000000000002") })
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("posted %d times after the desktop refused, want 1", calls)
	}
}

// TestArrivalNotifierUsesFixedNotificationScript: through the real MacTools
// seam, the worker runs only the constant notification script.
func TestArrivalNotifierUsesFixedNotificationScript(t *testing.T) {
	mac := &recordingMac{}
	w := newArrivalNotifier("device-slot", "mac-01", envelope.FormatText, &syncBuffer{}, mac, time.Now)
	startWorker(t, w)
	w.OnPending("apr-000000000001")
	waitFor(t, "one osascript run", func() bool { return mac.count() == 1 })
	args := mac.last()
	if args[0] != toolOsascript || args[1] != "-e" || args[2] != notificationScript || args[3] != notifyScriptToken || len(args) != 7 {
		t.Fatalf("notification argv %q", args)
	}
}

type recordingMac struct {
	mu    sync.Mutex
	calls [][]string
}

func (r *recordingMac) Run(_ context.Context, tool string, args ...string) (MacToolResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, append([]string{tool}, args...))
	return MacToolResult{Stdout: "posted\n"}, nil
}

func (r *recordingMac) count() int { r.mu.Lock(); defer r.mu.Unlock(); return len(r.calls) }

func (r *recordingMac) last() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls[len(r.calls)-1]
}

// TestArrivalNotifierShutdownWithStalledStderr: a stderr nobody reads never
// holds up the worker's shutdown (serve waits for it before closing the
// daemon).
func TestArrivalNotifierShutdownWithStalledStderr(t *testing.T) {
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pr.Close() })
	w := newArrivalNotifier("device-slot", "mac-01", envelope.FormatText, pw, nil, time.Now)
	w.minGap = 0
	stop := startWorker(t, w)
	for i := 0; i < 3*arrivalLogQueue; i++ {
		w.OnPending(fmt.Sprintf("apr-%012d", i))
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if took := stop(); took > time.Second {
		t.Fatalf("shutdown with a stalled stderr took %v", took)
	}
}

// TestArrivalNotifierRetriesAfterPostTimeout: a post that ran out of time is
// not a missing desktop; the next batch is posted again.
func TestArrivalNotifierRetriesAfterPostTimeout(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	w := newArrivalNotifier("device-slot", "mac-01", envelope.FormatText, &syncBuffer{}, nil, time.Now)
	w.minGap, w.postTimeout = 0, 50*time.Millisecond
	w.post = func(ctx context.Context, _ notification) error {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			<-ctx.Done() // a hung osascript, killed at the post timeout (exit 143)
			return envelope.New(envelope.CodeCapabilityUnsupported, "osascript exit 143")
		}
		return nil
	}
	startWorker(t, w)
	w.OnPending("apr-000000000001")
	waitFor(t, "the timed-out post", func() bool { mu.Lock(); defer mu.Unlock(); return calls == 1 })
	time.Sleep(100 * time.Millisecond)
	w.OnPending("apr-000000000002")
	waitFor(t, "a second post after the timeout", func() bool { mu.Lock(); defer mu.Unlock(); return calls == 2 })
}

// TestArrivalNotifierGapRunsFromPostCompletion: with the first post slow,
// the next notification still waits a full gap after the first finished.
func TestArrivalNotifierGapRunsFromPostCompletion(t *testing.T) {
	var mu sync.Mutex
	var starts, ends []time.Time
	w := newArrivalNotifier("device-slot", "mac-01", envelope.FormatText, &syncBuffer{}, nil, time.Now)
	w.minGap = 200 * time.Millisecond
	w.post = func(context.Context, notification) error {
		mu.Lock()
		starts = append(starts, time.Now())
		first := len(starts) == 1
		mu.Unlock()
		if first {
			time.Sleep(300 * time.Millisecond)
		}
		mu.Lock()
		ends = append(ends, time.Now())
		mu.Unlock()
		return nil
	}
	startWorker(t, w)
	w.OnPending("apr-000000000001")
	waitFor(t, "the first post to start", func() bool { mu.Lock(); defer mu.Unlock(); return len(starts) == 1 })
	w.OnPending("apr-000000000002")
	waitFor(t, "the second post", func() bool { mu.Lock(); defer mu.Unlock(); return len(starts) == 2 })
	mu.Lock()
	defer mu.Unlock()
	if gap := starts[1].Sub(ends[0]); gap < w.minGap-10*time.Millisecond {
		t.Fatalf("second notification %v after the first finished, want >= %v", gap, w.minGap)
	}
}
