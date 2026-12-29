// Package envelope owns the output contract of every device-slot invocation: a
// closed set of error codes, the exit code each maps to (spec §8.3, §9), and
// the one function that writes stdout. It is the only package that may touch
// the process's stdin, stdout, and stderr; internal/archtest enforces that.
package envelope

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

// Version is the envelope schema version, the "v" field. The shape changes
// only by addition.
const Version = 1

// Code is a closed enum of error codes. Callers branch on it, so a new value
// is a contract change: add it to codeTable with its exit class and
// description, and never renumber an existing one.
type Code string

const (
	// Exit 1 — runtime or upstream failures.
	CodeInternal                  Code = "internal"
	CodeAdbUnavailable            Code = "adb_unavailable"
	CodeBrokerUnreachable         Code = "broker_unreachable"
	CodeBrokerRateLimited         Code = "broker_rate_limited"
	CodeReleaseUnreachable        Code = "release_unreachable"
	CodeReleaseVerificationFailed Code = "release_verification_failed"
	CodeUpgradeFailed             Code = "upgrade_failed"
	CodePackageManagerUnavailable Code = "package_manager_unavailable"
	CodeDependencyMissing         Code = "dependency_missing"

	// Exit 2 — usage, invalid input, missing confirmation.
	CodeUsageError           Code = "usage_error"
	CodeInvalidInput         Code = "invalid_input"
	CodeConfirmationRequired Code = "confirmation_required"
	CodeDeadlineTooShort     Code = "deadline_too_short"
	CodeDeviceVerbUnsafe     Code = "device_verb_unsafe"
	CodeAmbiguousSlot        Code = "ambiguous_slot"

	// Exit 3 — authentication or approval failures.
	CodeTicketInvalid         Code = "ticket_invalid"
	CodeLeaseNotApproved      Code = "lease_not_approved"
	CodeDeviceCodeExpired     Code = "device_code_expired"
	CodeApprovalBindingFailed Code = "approval_binding_failed"

	// Exit 4 — not found.
	CodeNotFound        Code = "not_found"
	CodeSlotNotEnrolled Code = "slot_not_enrolled"

	// Exit 5 — conflict or precondition failed.
	CodeNoFreeSlot            Code = "no_free_slot"
	CodeSlotOffline           Code = "slot_offline"
	CodeAlreadyLeased         Code = "already_leased"
	CodeHeldByOther           Code = "held_by_other"
	CodeResourceLocked        Code = "resource_locked"
	CodeLendRouteOccupied     Code = "lend_route_occupied"
	CodeLeasePending          Code = "lease_pending"
	CodeLeaseExpired          Code = "lease_expired"
	CodePreempted             Code = "preempted"
	CodeFenceMismatch         Code = "fence_mismatch"
	CodeSuperseded            Code = "superseded"
	CodeCleanupPending        Code = "cleanup_pending"
	CodeCapabilityUnsupported Code = "capability_unsupported"
	CodeReverseUnsupported    Code = "reverse_unsupported"
	CodeScreenBudgetExhausted Code = "screen_budget_exhausted"

	// Exit 6 — guard or security policy refusal.
	CodeGuardRefused                Code = "guard_refused"
	CodeServiceNotAllowed           Code = "service_not_allowed"
	CodeExecutorIsolationUnverified Code = "executor_isolation_unverified"
	CodeCapabilityNotTrusted        Code = "capability_not_trusted"
	CodeShareDisabled               Code = "share_disabled"
	CodeLendOwnInvitation           Code = "lend_own_invitation"
)

// CodeInfo is one row of `device-slot schema errors`.
type CodeInfo struct {
	Code        Code   `json:"code"`
	Exit        int    `json:"exit"`
	Retryable   bool   `json:"retryable"`
	Description string `json:"description"`
}

// CodeSummary is one error code in the map of `device-slot schema errors`.
type CodeSummary struct {
	Exit        int    `json:"exit"`
	Retryable   bool   `json:"retryable"`
	Description string `json:"description"`
}

var codeTable = []CodeInfo{
	// Exit 1: runtime
	{CodeInternal, 1, false, "unexpected failure inside device-slot; details or a crash dump say where"},
	{CodeAdbUnavailable, 1, true, "adb binary is missing, not executable, timed out, or exited non-zero"},
	{CodeBrokerUnreachable, 1, true, "remote broker could not be reached"},
	{CodeBrokerRateLimited, 1, true, "the relay broker is at capacity or rate-limiting connections; retry after bounded backoff"},
	{CodeReleaseUnreachable, 1, true, "the release feed or a release asset could not be fetched, or returned an unusable response"},
	{CodeReleaseVerificationFailed, 1, false, "a downloaded release failed its SHA256SUMS, archive, or smoke check; nothing was replaced"},
	{CodeUpgradeFailed, 1, false, "replacing the standalone binary failed; the previous binary was kept or restored unless the message says otherwise"},
	{CodePackageManagerUnavailable, 1, false, "the package manager that owns this install (brew) is missing or exited non-zero; next_action is the command to run yourself"},
	{CodeDependencyMissing, 1, false, "a required local helper binary (such as ffmpeg) is missing from PATH; check hint for fallback"},

	// Exit 2: usage
	{CodeUsageError, 2, false, "unknown command or flag, missing argument, or conflicting flags; next_action names the help page"},
	{CodeInvalidInput, 2, false, "a value failed its input kind or config validation; details say which field and why"},
	{CodeConfirmationRequired, 2, false, "a destructive verb ran without a matching --confirm <target>; -y/--yes never counts"},
	{CodeDeadlineTooShort, 2, false, "requested lease deadline is too short for the operation"},
	{CodeDeviceVerbUnsafe, 2, false, "requested device verb is outside the allowed typed verb set"},
	{CodeAmbiguousSlot, 2, false, "selector matches multiple candidate slots where one explicit slot is required"},

	// Exit 3: auth
	{CodeTicketInvalid, 3, false, "lease ticket is malformed, expired, or fails cryptographic verification"},
	{CodeLeaseNotApproved, 3, false, "host owner denied or did not approve the lease request"},
	{CodeDeviceCodeExpired, 3, true, "device-code approval window expired before approval completed"},
	{CodeApprovalBindingFailed, 3, false, "approval key or grant-tuple binding check failed"},

	// Exit 4: not_found
	{CodeNotFound, 4, false, "the named slot serial, lease, schema topic, or directory does not exist"},
	{CodeSlotNotEnrolled, 4, false, "the named slot is not enrolled for remote or shared-UID access"},

	// Exit 5: conflict
	{CodeNoFreeSlot, 5, true, "all online matching slots are currently leased; retry or pass --wait"},
	{CodeSlotOffline, 5, false, "no matching slot is online; hint lists how to bring one online"},
	{CodeAlreadyLeased, 5, false, "this owner already holds a different or offline slot; release it first"},
	{CodeHeldByOther, 5, false, "the slot is leased by another owner or principal; nothing was changed"},
	{CodeResourceLocked, 5, true, "another device-slot process holds the pool lock; retry after details.retry_after_ms"},
	{CodeLendRouteOccupied, 5, true, "another connection is already handling this lend invitation route; cancel the other approval window and retry while unexpired"},
	{CodeLeasePending, 5, true, "the borrow request is not live yet (waiting for owner consent or connecting); call borrow wait --request again"},
	{CodeLeaseExpired, 5, false, "the lease expired before the operation completed"},
	{CodePreempted, 5, false, "the lease was preempted by the host owner"},
	{CodeFenceMismatch, 5, false, "the presented lease id or fence does not match the active generation"},
	{CodeSuperseded, 5, false, "a concurrent or prior transition already replaced the expected lease generation"},
	{CodeCleanupPending, 5, false, "reverse-mapping cleanup could not be confirmed; slot is parked until verified clean"},
	{CodeCapabilityUnsupported, 5, false, "the requested capability or platform mode is not supported"},
	{CodeReverseUnsupported, 5, false, "reverse port forwarding is not supported on this platform or trust mode"},
	{CodeScreenBudgetExhausted, 5, false, "the screen session reached its channel byte or message budget ceiling and ended; the lease remains active"},

	// Exit 6: guard
	{CodeGuardRefused, 6, false, "an agent session (a harness session variable is set) refused --force release"},
	{CodeServiceNotAllowed, 6, false, "the ADB service string is refused under the active lease profile"},
	{CodeExecutorIsolationUnverified, 6, false, "executor tenant isolation is unverified and the profile is not enrolled"},
	{CodeCapabilityNotTrusted, 6, false, "requested capability is disallowed under the executor's trust mode"},
	{CodeShareDisabled, 6, false, "retired: device-slot share was removed and no command emits this code"},
	{CodeLendOwnInvitation, 6, false, "the lend invitation belongs to a running borrow in this state root; send the link to the phone owner instead"},
}

// ExitClass is one published exit status and what it means.
type ExitClass struct {
	Exit    int    `json:"exit"`
	Name    string `json:"name"`
	Meaning string `json:"meaning"`
}

var exitClasses = []ExitClass{
	{0, "ok", "success, dry-run preview, or idempotent no-op (changed: false)"},
	{1, "runtime", "runtime or upstream (adb, broker) failure"},
	{2, "usage", "usage error, invalid input/config/duration, or missing --confirm"},
	{3, "auth", "authentication or approval failure"},
	{4, "not_found", "slot serial, lease, or target does not exist"},
	{5, "conflict", "pool locked, no free slot, slot offline, already leased, held by other, or superseded"},
	{6, "guard", "agent-session guard or security policy refusal"},
	{130, "interrupted", "interrupted by SIGINT after cleanup"},
	{143, "terminated", "terminated by SIGTERM after cleanup"},
}

// ExitClasses lists the published exit statuses in order.
func ExitClasses() []ExitClass { return append([]ExitClass(nil), exitClasses...) }

// Codes lists every error code, sorted by exit then name.
func Codes() []CodeInfo {
	out := append([]CodeInfo(nil), codeTable...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Exit != out[j].Exit {
			return out[i].Exit < out[j].Exit
		}
		return out[i].Code < out[j].Code
	})
	return out
}

// CodeMap returns error codes indexed by code name.
func CodeMap() map[Code]CodeSummary {
	out := make(map[Code]CodeSummary, len(codeTable))
	for _, row := range codeTable {
		out[row.Code] = CodeSummary{
			Exit:        row.Exit,
			Retryable:   row.Retryable,
			Description: row.Description,
		}
	}
	return out
}

func info(c Code) (CodeInfo, bool) {
	for _, row := range codeTable {
		if row.Code == c {
			return row, true
		}
	}
	return CodeInfo{}, false
}

// ExitCode maps a code to its exit status; an undeclared code is a runtime
// failure (1).
//
//go:noinline
func ExitCode(c Code) int {
	if row, ok := info(c); ok {
		return row.Exit
	}
	return 1
}

// Error is a failure with a code from the closed enum.
type Error struct {
	Code       Code   `json:"code"`
	Message    string `json:"message"`
	Retryable  bool   `json:"retryable"`
	Hint       string `json:"hint,omitempty"`
	NextAction string `json:"next_action,omitempty"`
	Details    any    `json:"details,omitempty"`
	Changed    bool   `json:"-"`
	Exit       int    `json:"-"`
}

// ExitStatus is the process exit status this error reports.
//
//go:noinline
func (e *Error) ExitStatus() int {
	if e.Exit != 0 {
		return e.Exit
	}
	return ExitCode(e.Code)
}

//go:noinline
func (e *Error) Error() string { return string(e.Code) + ": " + e.Message }

// New builds an Error; Retryable comes from the code's table row.
func New(code Code, format string, args ...any) *Error {
	row, _ := info(code)
	return &Error{Code: code, Message: fmt.Sprintf(format, args...), Retryable: row.Retryable}
}

// WithHint sets the hint and returns the same error.
//
//go:noinline
func (e *Error) WithHint(h string) *Error { e.Hint = h; return e }

// WithNextAction sets the runnable next step and returns the same error.
//
//go:noinline
func (e *Error) WithNextAction(cmd string) *Error { e.NextAction = cmd; return e }

// WithDetails sets details and returns the same error.
//
//go:noinline
func (e *Error) WithDetails(d any) *Error { e.Details = d; return e }

// WithRetryable overrides Retryable for a specific occurrence.
//
//go:noinline
func (e *Error) WithRetryable(retryable bool) *Error { e.Retryable = retryable; return e }

// MarkChanged records that state changed before the failure.
//
//go:noinline
func (e *Error) MarkChanged() *Error { e.Changed = true; return e }

// As converts any error to an *Error; an untyped error is internal.
func As(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Code: CodeInternal, Message: err.Error()}
}

// UnderlayEvidenceMeta records point-in-time underlay path evidence observed
// during a remote transport session (spec §2, C7, G3). Directness requires a
// non-empty CurAddr and an empty PeerRelay; HomeDERP stays populated on direct
// paths and is informational only.
type UnderlayEvidenceMeta struct {
	Path       string `json:"path"`
	Direct     bool   `json:"direct"`
	CurAddr    string `json:"cur_addr,omitempty"`
	PeerRelay  string `json:"peer_relay,omitempty"`
	HomeDERP   string `json:"home_derp,omitempty"`
	Active     bool   `json:"active,omitempty"`
	ObservedAt string `json:"observed_at,omitempty"`
}

// PathSwitchMeta records an observed underlay path change between samples.
type PathSwitchMeta struct {
	At        string `json:"at"`
	From      string `json:"from"`
	To        string `json:"to"`
	CurAddr   string `json:"cur_addr,omitempty"`
	PeerRelay string `json:"peer_relay,omitempty"`
}

// PathIntervalMeta records an interval between underlay observations and
// explicitly marks unpolled gaps as unknown_between_samples or mixed (spec §2).
type PathIntervalMeta struct {
	Start     string `json:"start"`
	End       string `json:"end"`
	Path      string `json:"path"`
	Certainty string `json:"certainty"` // "observed_sample" | "unknown_between_samples" | "mixed"
}

// TransportMeta is emitted as meta.transport for remote transport operations
// so callers see observed underlay evidence rather than unverified claims.
type TransportMeta struct {
	Requested              string                `json:"requested"`
	Selected               string                `json:"selected,omitempty"`
	FallbackReason         string                `json:"fallback_reason,omitempty"`
	DirectPolicyBlocked    string                `json:"direct_policy_blocked,omitempty"`
	DirectDiscoveryMs      int64                 `json:"direct_discovery_ms,omitempty"`
	Underlay               *UnderlayEvidenceMeta `json:"underlay,omitempty"`
	RejectedDirectUnderlay *UnderlayEvidenceMeta `json:"rejected_direct_underlay,omitempty"`
	ObservedSwitches       []PathSwitchMeta      `json:"observed_switches,omitempty"`
	Intervals              []PathIntervalMeta    `json:"intervals,omitempty"`
	UnknownIntervals       int                   `json:"unknown_intervals,omitempty"`
	MixedIntervals         int                   `json:"mixed_intervals,omitempty"`
	SampleCount            int                   `json:"sample_count,omitempty"`
	UDPSockets             []string              `json:"udp_sockets,omitempty"`
}

// Meta describes the invocation that produced the envelope.
type Meta struct {
	Command   string         `json:"command"`
	AsOf      string         `json:"as_of"`
	Complete  bool           `json:"complete"`
	TraceID   string         `json:"trace_id,omitempty"`
	Transport *TransportMeta `json:"transport,omitempty"`
}

// MetaFor stamps the command id and time.
func MetaFor(command string, now time.Time, complete bool) Meta {
	return Meta{Command: command, AsOf: now.UTC().Format(time.RFC3339), Complete: complete}
}

type success struct {
	OK       bool     `json:"ok"`
	V        int      `json:"v"`
	Data     any      `json:"data"`
	Meta     Meta     `json:"meta"`
	Warnings []string `json:"warnings"`
}

type failure struct {
	OK       bool     `json:"ok"`
	V        int      `json:"v"`
	Error    *Error   `json:"error"`
	Changed  bool     `json:"changed"`
	Exit     int      `json:"exit"`
	Data     any      `json:"data,omitempty"`
	Meta     Meta     `json:"meta"`
	Warnings []string `json:"warnings"`
}

// Format selects the machine envelope or human text.
type Format int

const (
	FormatJSON Format = iota
	FormatText
)

// Renderer turns a verb's data into human text.
type Renderer func(data any) string

// Response is one invocation's outcome.
type Response struct {
	Meta     Meta
	Data     any
	Warnings []string
	Err      *Error
}

// Streams are the process I/O channels; Process returns the real ones.
type Streams struct {
	In       io.Reader
	Out, Err io.Writer
	// OutTTY says stdout is a terminal, which selects text by default.
	OutTTY bool
	// InTTY and ErrTTY say stdin and stderr are terminals. Only a command
	// that asks a human a question reads them: both must hold before it
	// prompts on stderr and reads an answer from stdin.
	InTTY, ErrTTY bool
}

// Write prints r and returns the exit status. JSON mode writes exactly one
// envelope to stdout and nothing to stderr. Text mode writes data to stdout
// and every diagnostic to stderr, so a failure leaves stdout empty.
func Write(s Streams, f Format, r Response, render Renderer) int {
	warnings := r.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	if f == FormatJSON {
		enc := json.NewEncoder(s.Out)
		enc.SetEscapeHTML(false)
		if r.Err != nil {
			exit := r.Err.ExitStatus()
			_ = enc.Encode(failure{
				OK:       false,
				V:        Version,
				Error:    r.Err,
				Changed:  r.Err.Changed,
				Exit:     exit,
				Data:     r.Data,
				Meta:     r.Meta,
				Warnings: warnings,
			})
			return exit
		}
		if err := enc.Encode(success{
			OK:       true,
			V:        Version,
			Data:     r.Data,
			Meta:     r.Meta,
			Warnings: warnings,
		}); err != nil {
			return 1
		}
		return 0
	}
	if r.Err != nil {
		fmt.Fprintf(s.Err, "error [%s]: %s\n", r.Err.Code, r.Err.Message)
		if r.Err.Details != nil {
			fmt.Fprint(s.Err, ensureNL(indentJSON(r.Err.Details)))
		}
		if r.Err.Hint != "" {
			fmt.Fprintf(s.Err, "hint: %s\n", r.Err.Hint)
		}
		if r.Err.NextAction != "" {
			fmt.Fprintf(s.Err, "next: %s\n", r.Err.NextAction)
		}
		for _, w := range warnings {
			fmt.Fprintf(s.Err, "warning: %s\n", w)
		}
		return r.Err.ExitStatus()
	}
	if _, err := fmt.Fprint(s.Out, ensureNL(safe(render, r.Data))); err != nil {
		return 1
	}
	for _, w := range warnings {
		fmt.Fprintf(s.Err, "warning: %s\n", w)
	}
	return 0
}

// safe runs a renderer and falls back to indented JSON if it panics, so a
// renderer that meets unexpected data cannot turn a success into a crash.
func safe(render Renderer, v any) (s string) {
	if render == nil {
		return indentJSON(v)
	}
	defer func() {
		if recover() != nil {
			s = indentJSON(v)
		}
	}()
	return render(v)
}

func indentJSON(v any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return fmt.Sprint(v)
	}
	return b.String()
}

func ensureNL(s string) string {
	if s == "" || strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}
