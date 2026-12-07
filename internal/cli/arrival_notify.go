package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

// arrivalMinGap is the shortest time between two arrival notifications;
// requests arriving inside it are coalesced into the next one.
const arrivalMinGap = 10 * time.Second

// arrivalQueue bounds request ids waiting for the worker; a full queue drops.
const arrivalQueue = 64

// arrivalLogQueue bounds log lines waiting for stderr; a full queue drops,
// so a stalled stderr never stalls the worker or serve's shutdown.
const arrivalLogQueue = 32

// arrivalPostTimeout bounds one notification post.
const arrivalPostTimeout = 15 * time.Second

// arrivalNotifier is `provider serve`'s single arrival-alert worker. The
// daemon's OnApprovalPending hook feeds it without blocking; it coalesces
// bursts, posts at most one passive notification per arrivalMinGap, and
// writes one log line per batch to stderr. A notification has fixed text:
// no request field the caller chose, no advisory command, no code. It never
// approves anything; `provider pending` and `status` stay authoritative.
type arrivalNotifier struct {
	events  chan string
	dropped atomic.Int64
	program string
	hostID  string
	format  envelope.Format
	errOut  io.Writer
	// post shows a notification; nil when this host has no desktop.
	post        func(context.Context, notification) error
	minGap      time.Duration
	postTimeout time.Duration
	now         func() time.Time
	logs        chan string
}

func newArrivalNotifier(program, hostID string, format envelope.Format, errOut io.Writer, mac MacTools, now func() time.Time) *arrivalNotifier {
	w := &arrivalNotifier{
		events:      make(chan string, arrivalQueue),
		program:     program,
		hostID:      hostID,
		format:      format,
		errOut:      errOut,
		minGap:      arrivalMinGap,
		postTimeout: arrivalPostTimeout,
		now:         now,
		logs:        make(chan string, arrivalLogQueue),
	}
	if mac != nil {
		w.post = func(ctx context.Context, n notification) error { return postNotification(ctx, mac, n) }
	}
	return w
}

// OnPending is the daemon's OnApprovalPending hook: a non-blocking send.
func (w *arrivalNotifier) OnPending(requestID string) {
	select {
	case w.events <- requestID:
	default:
		w.dropped.Add(1)
	}
}

// run serves events until ctx ends; a notification in flight is stopped
// with it. Log lines go to stderr from a goroutine of their own that run
// never waits for.
func (w *arrivalNotifier) run(ctx context.Context) {
	go w.writeLogs(ctx)
	var last time.Time
	for {
		var batch []string
		select {
		case <-ctx.Done():
			return
		case id := <-w.events:
			batch = append(batch, id)
		}
		if wait := w.minGap - w.now().Sub(last); !last.IsZero() && wait > 0 {
			timer := time.NewTimer(wait)
		collect:
			for {
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case id := <-w.events:
					batch = append(batch, id)
				case <-timer.C:
					break collect
				}
			}
		}
		for drained := false; !drained; {
			select {
			case id := <-w.events:
				batch = append(batch, id)
			default:
				drained = true
			}
		}
		w.log(batch, w.dropped.Swap(0))
		if w.post == nil {
			last = w.now()
			continue
		}
		pctx, cancel := context.WithTimeout(ctx, w.postTimeout)
		err := w.post(pctx, arrivalNotice(w.hostID, len(batch), w.program))
		expired := pctx.Err() != nil
		cancel()
		// The gap runs from when the post finished, so a slow desktop
		// cannot put two notifications back to back.
		last = w.now()
		if err != nil && !expired && envelope.As(err).Code == envelope.CodeCapabilityUnsupported {
			// osascript refused on its own (no desktop session): keep the
			// log lines, stop trying. A post that merely ran out of time
			// is retried with the next batch.
			w.post = nil
			w.logf("desktop notifications are unavailable (%s); approval requests are still logged here", envelope.As(err).Message)
		}
	}
}

// writeLogs copies queued log lines to stderr until ctx ends.
func (w *arrivalNotifier) writeLogs(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case line := <-w.logs:
			_, _ = io.WriteString(w.errOut, line)
		}
	}
}

// emit queues one log line without blocking.
func (w *arrivalNotifier) emit(line string) {
	select {
	case w.logs <- line:
	default:
	}
}

// arrivalNotice is the fixed notification text for n new requests.
func arrivalNotice(hostID string, n int, program string) notification {
	sub := "An approval request is waiting"
	if n > 1 {
		sub = fmt.Sprintf("%d approval requests are waiting", n)
	}
	return notification{
		Title:    notifyTitle,
		Subtitle: sub,
		Body:     fmt.Sprintf("Host %s. Open the approval link you were sent, or run `%s provider approve` in Terminal. Dismiss any request you did not expect.", hostID, program),
	}
}

// maxLoggedIDs caps how many request ids one log line names.
const maxLoggedIDs = 8

func (w *arrivalNotifier) log(batch []string, dropped int64) {
	ids := batch
	if len(ids) > maxLoggedIDs {
		ids = ids[:maxLoggedIDs]
	}
	if w.format == envelope.FormatJSON {
		line, _ := json.Marshal(struct {
			Event      string   `json:"event"`
			Count      int      `json:"count"`
			RequestIDs []string `json:"request_ids"`
			Dropped    int64    `json:"dropped,omitempty"`
		}{"approval_pending", len(batch), ids, dropped})
		w.emit(string(line) + "\n")
		return
	}
	more := ""
	if len(batch) > len(ids) {
		more = fmt.Sprintf(" and %d more", len(batch)-len(ids))
	}
	if dropped > 0 {
		more += fmt.Sprintf(" (%d more alerts dropped)", dropped)
	}
	w.logf("approval pending: %s%s; review with: %s provider approve <request-id>", strings.Join(ids, ", "), more, w.program)
}

func (w *arrivalNotifier) logf(format string, a ...any) {
	if w.format == envelope.FormatJSON {
		return
	}
	w.emit(fmt.Sprintf("device-slot provider: "+format+"\n", a...))
}
