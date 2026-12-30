package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

// Non-blocking Direction 2 (spec §4.8). `borrow --detach` runs the borrow
// as a detached worker that owns one request: a worker-minted, non-secret
// request_id with a request-scoped bctl socket that answers status, wait,
// and release from before the link is printed until the worker ends, plus a
// private record (store.BorrowRequestRecord) that survives it. The request
// moves pending -> connecting -> live -> ended; ended is reached on every
// worker exit before the socket closes.

const (
	borrowPhasePending    = "pending"
	borrowPhaseConnecting = "connecting"
	borrowPhaseLive       = "live"
	borrowPhaseEnded      = "ended"

	// borrowOutcomeWorkerLost is reported, never stored: a record without
	// an outcome whose worker no longer answers.
	borrowOutcomeWorkerLost = "worker_lost"

	borrowDefaultWait = 5 * time.Minute
	borrowMaxWait     = 10 * time.Minute
	// borrowRequestReleaseBound bounds how long a release waits for the
	// worker to reach ended.
	borrowRequestReleaseBound = 20 * time.Second
)

// borrowRequestStatus is the reply of the request socket's status and wait
// ops and the data of `borrow status --request`.
type borrowRequestStatus struct {
	RequestID      string          `json:"request_id"`
	Phase          string          `json:"phase"`
	OfferExpiresAt string          `json:"offer_expires_at,omitempty"`
	LeaseID        string          `json:"lease_id,omitempty"`
	Outcome        string          `json:"outcome,omitempty"`
	Code           envelope.Code   `json:"code,omitempty"`
	Cause          string          `json:"cause,omitempty"`
	EndedAt        string          `json:"ended_at,omitempty"`
	Hold           *borrowHoldInfo `json:"hold,omitempty"`
}

// borrowRequest is the worker-side request state.
type borrowRequest struct {
	stateDir string
	id       string
	now      func() time.Time
	cancel   context.CancelFunc // ends the run before it is live

	mu           sync.Mutex
	phase        string
	changed      chan struct{} // closed and replaced on every transition
	offerExpires time.Time
	leaseID      string
	hold         *borrowHoldInfo
	release      func() bool  // live-phase release; nil before live
	acceptExec   func() error // live-phase admission check for new borrow exec lookups
	releasing    bool
	unpublished  bool
	finishing    bool
	cause        tunnel.CloseCause
	rec          store.BorrowRequestRecord
	srv          *borrowControlServer
}

func newBorrowRequestID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", envelope.New(envelope.CodeInternal, "generate borrow request id: %v", err)
	}
	return "br-" + hex.EncodeToString(b[:]), nil
}

// startBorrowRequest records a pending request and binds its control
// socket; the caller reports ready only after it returns.
func startBorrowRequest(stateDir string, pid int, now func() time.Time, cancel context.CancelFunc) (*borrowRequest, error) {
	id, err := newBorrowRequestID()
	if err != nil {
		return nil, err
	}
	r := &borrowRequest{stateDir: stateDir, id: id, now: now, cancel: cancel, phase: borrowPhasePending, changed: make(chan struct{})}
	r.rec = store.BorrowRequestRecord{RequestID: id, PID: pid, CreatedUnix: now().Unix()}
	if err := store.WriteBorrowRequest(stateDir, r.rec, now()); err != nil {
		return nil, err
	}
	srv, err := bindBorrowControl(stateDir, id, "request", map[string]int{"status": 0, "wait": 1, "exec_env": 0, "release": 0}, r.handle)
	if err != nil {
		r.rec.Outcome, r.rec.Code, r.rec.EndedUnix = store.BorrowOutcomeFailed, envelope.As(err).Code, now().Unix()
		_ = store.WriteBorrowRequest(stateDir, r.rec, now())
		return nil, err
	}
	r.srv = srv
	return r, nil
}

func (r *borrowRequest) transitionLocked(phase string) {
	r.phase = phase
	close(r.changed)
	r.changed = make(chan struct{})
}

func (r *borrowRequest) setOfferExpires(t time.Time) {
	r.mu.Lock()
	r.offerExpires = t
	r.mu.Unlock()
}

func (r *borrowRequest) markUnpublished() {
	r.mu.Lock()
	r.unpublished = true
	r.mu.Unlock()
	r.cancel()
}

func (r *borrowRequest) connecting() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.phase == borrowPhasePending {
		r.transitionLocked(borrowPhaseConnecting)
	}
}

func (r *borrowRequest) live(info borrowHoldInfo, release func() bool, acceptExec func() error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.phase == borrowPhaseEnded {
		return
	}
	r.hold, r.release, r.acceptExec, r.leaseID = &info, release, acceptExec, info.LeaseID
	r.transitionLocked(borrowPhaseLive)
}

func (r *borrowRequest) ended(cause tunnel.CloseCause) {
	r.mu.Lock()
	r.cause = cause
	r.mu.Unlock()
}

// finish drives the request to ended from the worker's result, writes the
// terminal record, wakes every waiter, and closes the control socket, in
// that order, so no call ever finds neither a live socket nor an outcome.
func (r *borrowRequest) finish(runErr error, interrupted bool) {
	r.mu.Lock()
	if r.phase == borrowPhaseEnded || r.finishing {
		r.mu.Unlock()
		return
	}
	wasLive := r.phase == borrowPhaseLive
	rec := r.rec
	rec.LeaseID = r.leaseID
	rec.EndedUnix = r.now().Unix()
	code := envelope.Code("")
	if runErr != nil {
		code = envelope.As(runErr).Code
	}
	switch {
	case r.unpublished:
		rec.Outcome = store.BorrowOutcomeUnpublished
	case wasLive && r.releasing:
		rec.Outcome = store.BorrowOutcomeReleased
	case wasLive && runErr == nil:
		rec.Outcome = store.BorrowOutcomeEnded
	case !wasLive && (r.releasing || interrupted):
		rec.Outcome = store.BorrowOutcomeCancelled
	case code == envelope.CodeLeaseNotApproved:
		rec.Outcome = store.BorrowOutcomeDenied
	case code == envelope.CodeDeviceCodeExpired:
		rec.Outcome = store.BorrowOutcomeOfferExpired
	case code == envelope.CodeCapabilityUnsupported:
		rec.Outcome = store.BorrowOutcomeUnsupported
	default:
		rec.Outcome = store.BorrowOutcomeFailed
		if code == "" {
			code = envelope.CodeInternal
		}
	}
	if rec.Outcome == store.BorrowOutcomeFailed || rec.Outcome == store.BorrowOutcomeUnsupported {
		rec.Code = code
	}
	if wasLive && r.cause.Valid() {
		rec.Cause = string(r.cause)
	}
	r.finishing = true
	r.mu.Unlock()
	// The record lands before any waiter or release reply sees ended.
	_ = store.WriteBorrowRequest(r.stateDir, rec, r.now())
	r.mu.Lock()
	r.rec = rec
	r.hold, r.release, r.acceptExec = nil, nil, nil
	r.transitionLocked(borrowPhaseEnded)
	r.mu.Unlock()
	_ = r.srv.Close()
}

func (r *borrowRequest) statusLocked() borrowRequestStatus {
	st := borrowRequestStatus{RequestID: r.id, Phase: r.phase, LeaseID: r.leaseID}
	if !r.offerExpires.IsZero() {
		st.OfferExpiresAt = r.offerExpires.UTC().Format(time.RFC3339)
	}
	if r.phase == borrowPhaseLive && r.hold != nil {
		h := *r.hold
		st.Hold = &h
	}
	if r.phase == borrowPhaseEnded {
		applyRecordOutcome(&st, r.rec)
	}
	return st
}

func applyRecordOutcome(st *borrowRequestStatus, rec store.BorrowRequestRecord) {
	st.Phase = borrowPhaseEnded
	st.Outcome = string(rec.Outcome)
	st.Code = rec.Code
	st.Cause = rec.Cause
	st.LeaseID = rec.LeaseID
	if rec.EndedUnix > 0 {
		st.EndedAt = time.Unix(rec.EndedUnix, 0).UTC().Format(time.RFC3339)
	}
}

func (r *borrowRequest) handle(op string, args []string) string {
	switch op {
	case "wait":
		if len(args) != 1 {
			return "ERR invalid_input malformed wait timeout"
		}
		ms, err := strconv.ParseInt(args[0], 10, 64)
		if err != nil || ms < 0 || time.Duration(ms)*time.Millisecond > borrowMaxWait {
			return "ERR invalid_input malformed wait timeout"
		}
		timer := time.NewTimer(time.Duration(ms) * time.Millisecond)
		defer timer.Stop()
		for {
			r.mu.Lock()
			if r.phase == borrowPhaseLive || r.phase == borrowPhaseEnded {
				break
			}
			ch := r.changed
			r.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-timer.C:
			}
			r.mu.Lock()
			break
		}
		st := r.statusLocked()
		r.mu.Unlock()
		return replyJSON(st)
	case "exec_env":
		r.mu.Lock()
		if r.phase == borrowPhaseLive && (r.releasing || r.finishing) {
			r.mu.Unlock()
			return fmt.Sprintf("ERR %s borrow request %s is ending", envelope.CodeLeaseExpired, r.id)
		}
		accept := r.acceptExec
		st := r.statusLocked()
		r.mu.Unlock()
		if st.Phase == borrowPhaseLive && accept != nil {
			if err := accept(); err != nil {
				ae := envelope.As(err)
				return fmt.Sprintf("ERR %s %s", ae.Code, ae.Message)
			}
		}
		return replyJSON(st)
	case "release":
		return fmt.Sprintf("OK confirmed=%v", r.doRelease())
	default:
		r.mu.Lock()
		st := r.statusLocked()
		r.mu.Unlock()
		return replyJSON(st)
	}
}

// doRelease ends the request in any phase and replies only once it is
// ended (bounded): a live lease through the same release as `borrow
// release --lease`, a pending or connecting one by cancelling the run.
func (r *borrowRequest) doRelease() (confirmed bool) {
	r.mu.Lock()
	if r.phase == borrowPhaseEnded {
		r.mu.Unlock()
		return false
	}
	r.releasing = true
	release := r.release
	r.mu.Unlock()
	if release != nil {
		confirmed = release()
	} else {
		r.cancel()
	}
	deadline := time.NewTimer(borrowRequestReleaseBound)
	defer deadline.Stop()
	for {
		r.mu.Lock()
		if r.phase == borrowPhaseEnded {
			r.mu.Unlock()
			return confirmed
		}
		ch := r.changed
		r.mu.Unlock()
		select {
		case <-ch:
		case <-deadline.C:
			return confirmed
		}
	}
}

func replyJSON(v any) string {
	raw, _ := json.Marshal(v)
	return "OK " + string(raw)
}

// --- client side ---

func borrowRequestArg(env *registry.Env, in registry.Input, path []string) (string, error) {
	id := strings.TrimSpace(in.Str("request"))
	if id == "" {
		return "", registry.UsageFor(env.Program, path, "--request <request-id> is required (printed by borrow --detach)")
	}
	if !store.ValidBorrowRequestID(id) {
		return "", envelope.New(envelope.CodeInvalidInput, "invalid --request %q (want br- and 16 hex digits)", id)
	}
	return id, nil
}

// queryBorrowRequest asks the worker (op status, or wait up to waitFor) and
// falls back to the request record once the worker no longer answers.
func queryBorrowRequest(ctx context.Context, stateDir, id, op string, waitFor time.Duration) (borrowRequestStatus, error) {
	var args []string
	within := borrowControlDialTimeout
	if op == "wait" {
		args = []string{strconv.FormatInt(waitFor.Milliseconds(), 10)}
		within += waitFor
	}
	reply, _, err := borrowControlCallWithin(ctx, stateDir, id, within, op, args...)
	if err == nil {
		raw, ok := strings.CutPrefix(reply, "OK ")
		if !ok {
			return borrowRequestStatus{}, borrowControlReplyError(reply)
		}
		var st borrowRequestStatus
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.DisallowUnknownFields()
		if derr := dec.Decode(&st); derr != nil || st.RequestID != id {
			return borrowRequestStatus{}, envelope.New(envelope.CodeInternal, "malformed borrow request reply for %s", id)
		}
		return st, nil
	}
	if envelope.As(err).Code != envelope.CodeNotFound {
		return borrowRequestStatus{}, err
	}
	return borrowRequestFromRecord(stateDir, id)
}

// queryBorrowRequestExec asks the worker via `exec_env` (which enforces live
// deadline and teardown admission before returning Hold), falling back to
// `status` only for legacy detached workers that predate `exec_env`, and to
// the persisted terminal record once the worker has exited.
func queryBorrowRequestExec(ctx context.Context, stateDir, id string) (borrowRequestStatus, error) {
	reply, _, err := borrowControlCallWithin(ctx, stateDir, id, borrowControlDialTimeout, "exec_env")
	if err == nil {
		raw, ok := strings.CutPrefix(reply, "OK ")
		if !ok {
			if isLegacyUnsupportedControlOp(reply) {
				return queryBorrowRequest(ctx, stateDir, id, "status", 0)
			}
			return borrowRequestStatus{}, borrowControlReplyError(reply)
		}
		var st borrowRequestStatus
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.DisallowUnknownFields()
		if derr := dec.Decode(&st); derr != nil || st.RequestID != id {
			return borrowRequestStatus{}, envelope.New(envelope.CodeInternal, "malformed borrow request exec_env reply for %s", id)
		}
		return st, nil
	}
	if envelope.As(err).Code != envelope.CodeNotFound {
		return borrowRequestStatus{}, err
	}
	return borrowRequestFromRecord(stateDir, id)
}

func borrowRequestFromRecord(stateDir, id string) (borrowRequestStatus, error) {
	rec, ok, err := store.ReadBorrowRequest(stateDir, id)
	if err != nil {
		return borrowRequestStatus{}, err
	}
	if !ok {
		return borrowRequestStatus{}, envelope.New(envelope.CodeNotFound, "no borrow request %s in this state root", id)
	}
	st := borrowRequestStatus{RequestID: id}
	if rec.Outcome == "" {
		st.Phase, st.Outcome = borrowPhaseEnded, borrowOutcomeWorkerLost
		return st, nil
	}
	applyRecordOutcome(&st, rec)
	return st, nil
}

// borrowRequestTerminalError is the error a wait returns for an ended
// request, one closed code per outcome.
func borrowRequestTerminalError(st borrowRequestStatus) error {
	details := map[string]any{"request_id": st.RequestID, "outcome": st.Outcome}
	if st.Cause != "" {
		details["cause"] = st.Cause
	}
	var e *envelope.Error
	switch st.Outcome {
	case string(store.BorrowOutcomeDenied):
		e = envelope.New(envelope.CodeLeaseNotApproved, "the owner denied borrow request %s", st.RequestID)
	case string(store.BorrowOutcomeOfferExpired):
		e = envelope.New(envelope.CodeDeviceCodeExpired, "borrow request %s expired before the owner answered", st.RequestID).WithRetryable(false).
			WithNextAction("device-slot borrow --detach")
	case string(store.BorrowOutcomeUnsupported):
		e = envelope.New(envelope.CodeCapabilityUnsupported, "borrow request %s failed: no matching device or capability", st.RequestID)
	case string(store.BorrowOutcomeFailed):
		code := st.Code
		if _, known := envelope.CodeMap()[code]; !known {
			code = envelope.CodeInternal
		}
		e = envelope.New(code, "borrow request %s failed (%s)", st.RequestID, code)
	case borrowOutcomeWorkerLost:
		e = envelope.New(envelope.CodeLeaseExpired, "the worker of borrow request %s is gone (worker_lost)", st.RequestID)
	case string(store.BorrowOutcomeUnpublished):
		e = envelope.New(envelope.CodeNotFound, "borrow request %s was never published", st.RequestID)
	default: // cancelled, released, ended
		msg := fmt.Sprintf("borrow request %s ended (%s)", st.RequestID, st.Outcome)
		if st.Cause != "" {
			msg += ": " + st.Cause
		}
		e = envelope.New(envelope.CodeLeaseExpired, "%s", msg)
	}
	return e.WithDetails(details)
}

func borrowWaitVerb(program string) *registry.Verb {
	return &registry.Verb{
		Path:    []string{"borrow", "wait"},
		Summary: "wait for a `borrow --detach` request to go live and print its endpoints",
		Flags: []registry.Flag{
			{Name: "request", Kind: registry.FlagString, Input: sanitize.ID, Help: "request id printed by borrow --detach (br-...)"},
			{Name: "timeout", Kind: registry.FlagDuration, Default: "5m", MinDur: 0, MaxDur: borrowMaxWait, Help: "how long to wait for live (0..10m, default 5m); never cancels the request"},
		},
		Guardrails: []string{
			"prints the same endpoints envelope as borrow --hold once the lease is live; calling it again is safe",
			"returns retryable lease_pending while the owner has not answered or the path is connecting; the request keeps waiting",
			"an ended request returns its closed outcome: lease_not_approved (denied), device_code_expired (expired), capability_unsupported, or lease_expired (released, ended, worker_lost)",
		},
		Examples: []string{program + " --json borrow wait --request br-0123456789abcdef --timeout 2m"},
		Run:      runBorrowWait,
		Text:     textBorrowHold,
	}
}

func borrowStatusVerb(program string) *registry.Verb {
	return &registry.Verb{
		Path:       []string{"borrow", "status"},
		Summary:    "show the phase of a `borrow --detach` request: pending, connecting, live, or ended with its outcome",
		Idempotent: true,
		Flags: []registry.Flag{
			{Name: "request", Kind: registry.FlagString, Input: sanitize.ID, Help: "request id printed by borrow --detach (br-...)"},
		},
		Guardrails: []string{"read-only: never waits, cancels, or releases"},
		Examples:   []string{program + " --json borrow status --request br-0123456789abcdef"},
		Run:        runBorrowStatus,
		Text:       textBorrowRequestStatus,
	}
}

func runBorrowWait(env *registry.Env, in registry.Input) (registry.Result, error) {
	id, err := borrowRequestArg(env, in, []string{"borrow", "wait"})
	if err != nil {
		return registry.Result{}, err
	}
	stateDir, err := StateDir(env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	waitFor := borrowDefaultWait
	if in.Given("timeout") {
		waitFor = in.Duration("timeout")
	}
	st, err := queryBorrowRequest(context.Background(), stateDir, id, "wait", waitFor)
	if err != nil {
		return registry.Result{}, err
	}
	switch st.Phase {
	case borrowPhaseLive:
		if st.Hold == nil {
			return registry.Result{}, envelope.New(envelope.CodeInternal, "borrow request %s is live without endpoints", id)
		}
		return ok(*st.Hold)
	case borrowPhaseEnded:
		return registry.Result{}, borrowRequestTerminalError(st)
	default:
		return registry.Result{}, envelope.New(envelope.CodeLeasePending, "borrow request %s is %s", id, st.Phase).
			WithNextAction(env.Program + " borrow wait --request " + id).
			WithDetails(map[string]any{"request_id": id, "phase": st.Phase})
	}
}

func runBorrowStatus(env *registry.Env, in registry.Input) (registry.Result, error) {
	id, err := borrowRequestArg(env, in, []string{"borrow", "status"})
	if err != nil {
		return registry.Result{}, err
	}
	stateDir, err := StateDir(env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	st, err := queryBorrowRequest(context.Background(), stateDir, id, "status", 0)
	if err != nil {
		return registry.Result{}, err
	}
	return ok(st)
}

func textBorrowRequestStatus(d any) string {
	st := d.(borrowRequestStatus)
	line := fmt.Sprintf("borrow request %s: %s", st.RequestID, st.Phase)
	if st.Outcome != "" {
		line += " (" + st.Outcome
		if st.Cause != "" {
			line += ": " + st.Cause
		}
		line += ")"
	}
	if st.LeaseID != "" {
		line += " lease=" + st.LeaseID
	}
	return line
}

// releaseBorrowRequest is `borrow release --request`.
func releaseBorrowRequest(stateDir, id string) (borrowReleaseOutput, error) {
	reply, sockPath, err := borrowControlCallWithin(context.Background(), stateDir, id, borrowControlDialTimeout+borrowRequestReleaseBound, "release")
	if err != nil {
		if envelope.As(err).Code != envelope.CodeNotFound {
			return borrowReleaseOutput{}, err
		}
		st, rerr := borrowRequestFromRecord(stateDir, id)
		if rerr != nil {
			return borrowReleaseOutput{}, rerr
		}
		return borrowReleaseOutput{}, envelope.New(envelope.CodeNotFound, "borrow request %s already ended (%s)", id, st.Outcome).
			WithDetails(map[string]any{"request_id": id, "outcome": st.Outcome})
	}
	var confirmed bool
	switch reply {
	case "OK confirmed=true":
		confirmed = true
	case "OK confirmed=false":
	default:
		return borrowReleaseOutput{}, borrowControlReplyError(reply)
	}
	out := borrowReleaseOutput{Released: true, Confirmed: confirmed, RequestID: id, ControlSocket: sockPath}
	if st, serr := borrowRequestFromRecord(stateDir, id); serr == nil {
		out.LeaseID = st.LeaseID
		out.Outcome = st.Outcome
	}
	return out, nil
}

// borrowDetachOutput is what `borrow --detach` prints: one bearer for the
// phone owner (web_url) and the non-secret request handle. Never the rid.
type borrowDetachOutput struct {
	RequestID         string              `json:"request_id"`
	WebURL            string              `json:"web_url"`
	OfferExpiresAt    string              `json:"offer_expires_at"`
	CallerFingerprint string              `json:"caller_fingerprint"`
	Rights            lend.Rights         `json:"rights"`
	Platform          lend.PlatformFilter `json:"platform,omitempty"`
	Kind              lend.KindFilter     `json:"kind,omitempty"`
	RequireScreen     bool                `json:"require_screen,omitempty"`
	TTLSec            int                 `json:"ttl_sec"`
	ScreenUIOrigin    string              `json:"screen_ui_origin,omitempty"`
	ScreenUIURL       string              `json:"screen_ui_url,omitempty"`
	ScreenUIOpened    *bool               `json:"screen_ui_opened,omitempty"`
	WaitArgv          []string            `json:"wait_argv"`
	ReleaseArgv       []string            `json:"release_argv"`
}

func borrowRequestArgv(program, id string) (wait, release []string) {
	return []string{program, "borrow", "wait", "--request", id}, []string{program, "borrow", "release", "--request", id}
}

func textBorrowDetach(o borrowDetachOutput) string {
	lines := []string{
		"send this link to the phone owner: " + o.WebURL,
		fmt.Sprintf("request %s (rights=%s, offer expires %s, caller %s)", o.RequestID, o.Rights, o.OfferExpiresAt, o.CallerFingerprint),
	}
	if o.ScreenUIURL != "" {
		lines = append(lines, "screen ui: open "+o.ScreenUIURL)
	}
	lines = append(lines, "wait: "+strings.Join(o.WaitArgv, " "), "release: "+strings.Join(o.ReleaseArgv, " "))
	return strings.Join(lines, "\n")
}
