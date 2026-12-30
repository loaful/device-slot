package envelope

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestExitCodeMapIntegrity(t *testing.T) {
	validExits := map[int]bool{}
	for _, c := range ExitClasses() {
		validExits[c.Exit] = true
	}
	seen := map[Code]bool{}
	codes := Codes()
	if len(codes) == 0 {
		t.Fatal("codeTable is empty")
	}
	for _, row := range codes {
		if seen[row.Code] {
			t.Errorf("duplicate error code %q", row.Code)
		}
		seen[row.Code] = true
		if !validExits[row.Exit] || row.Exit == 0 {
			t.Errorf("code %q maps to undeclared or zero exit %d", row.Code, row.Exit)
		}
		if row.Description == "" {
			t.Errorf("code %q has empty description", row.Code)
		}
		if row.Hint == "" {
			t.Errorf("code %q has empty default hint", row.Code)
		}
		if row.NextAction == "" {
			t.Errorf("code %q has empty default next_action", row.Code)
		}
		if got := ExitCode(row.Code); got != row.Exit {
			t.Errorf("ExitCode(%q) = %d, want %d", row.Code, got, row.Exit)
		}
		built := New(row.Code, "sample failure")
		if built.Hint != row.Hint || built.NextAction != row.NextAction || built.Retryable != row.Retryable {
			t.Errorf("New(%q) defaults = (%q, %q, %v), want (%q, %q, %v)",
				row.Code, built.Hint, built.NextAction, built.Retryable, row.Hint, row.NextAction, row.Retryable)
		}
		if built.HasExplicitNextAction() {
			t.Errorf("New(%q) unexpectedly marked default next_action explicit", row.Code)
		}
		if summary, ok := CodeMap()[row.Code]; !ok || summary.Hint != row.Hint || summary.NextAction != row.NextAction {
			t.Errorf("CodeMap()[%q] = %+v, want hint=%q next_action=%q", row.Code, summary, row.Hint, row.NextAction)
		}
	}
	// Every spec §9 error code must exist.
	specCodes := []Code{
		CodeNoFreeSlot, CodeSlotOffline, CodeAlreadyLeased, CodeHeldByOther,
		CodeResourceLocked, CodeLeaseExpired, CodePreempted, CodeFenceMismatch,
		CodeServiceNotAllowed, CodeDeviceVerbUnsafe, CodeCapabilityUnsupported,
		CodeConfirmationRequired, CodeGuardRefused, CodeBrokerUnreachable,
		CodeTicketInvalid, CodeExecutorIsolationUnverified, CodeLeaseNotApproved,
		CodeDeviceCodeExpired, CodeCapabilityNotTrusted, CodeSuperseded,
		CodeApprovalBindingFailed, CodeSlotNotEnrolled, CodeDeadlineTooShort,
		CodeReverseUnsupported, CodeCleanupPending, CodeAmbiguousSlot,
		CodeAdbUnavailable, CodeInternal, CodeInvalidInput, CodeUsageError, CodeNotFound,
		CodeDependencyMissing, CodeScreenBudgetExhausted, CodeShareDisabled,
		CodeLendRouteOccupied, CodeBrokerRateLimited, CodeLendOwnInvitation,
	}
	for _, c := range specCodes {
		if !seen[c] {
			t.Errorf("spec error code %q missing from codeTable", c)
		}
	}
}

func TestWriteJSONAndTextStreams(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	meta := MetaFor("test", now, true)

	// JSON success: stdout has single envelope, stderr empty.
	var out, errBuf bytes.Buffer
	code := Write(Streams{Out: &out, Err: &errBuf}, FormatJSON, Response{
		Meta: meta,
		Data: map[string]any{"hello": "world"},
	}, nil)
	if code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	if errBuf.Len() != 0 {
		t.Fatalf("unexpected stderr in JSON mode: %q", errBuf.String())
	}
	var doc map[string]any
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("invalid JSON: %v (%s)", err, out.String())
	}
	if doc["ok"] != true || doc["v"] != float64(1) {
		t.Fatalf("unexpected envelope header: %v", doc)
	}

	// JSON error: stdout has error envelope, stderr empty, semantic exit code returned.
	out.Reset()
	errBuf.Reset()
	code = Write(Streams{Out: &out, Err: &errBuf}, FormatJSON, Response{
		Meta: meta,
		Err:  New(CodeNoFreeSlot, "pool busy").WithNextAction("device-slot ls"),
	}, nil)
	if code != 5 {
		t.Fatalf("exit = %d, want 5", code)
	}
	if errBuf.Len() != 0 {
		t.Fatalf("unexpected stderr in JSON error mode: %q", errBuf.String())
	}
	var errDoc map[string]any
	if err := json.Unmarshal(out.Bytes(), &errDoc); err != nil {
		t.Fatalf("invalid error JSON: %v", err)
	}
	if errDoc["ok"] != false || errDoc["exit"] != float64(5) {
		t.Fatalf("unexpected error envelope: %v", errDoc)
	}

	// Text error: stdout MUST stay empty, stderr has code + next_action.
	out.Reset()
	errBuf.Reset()
	code = Write(Streams{Out: &out, Err: &errBuf}, FormatText, Response{
		Meta: meta,
		Err:  New(CodeGuardRefused, "unattended").WithNextAction("run interactively"),
	}, nil)
	if code != 6 {
		t.Fatalf("exit = %d, want 6", code)
	}
	if out.Len() != 0 {
		t.Fatalf("text error wrote to stdout: %q", out.String())
	}
	if !strings.Contains(errBuf.String(), "error [guard_refused]: unattended") || !strings.Contains(errBuf.String(), "next: run interactively") {
		t.Fatalf("unexpected stderr: %q", errBuf.String())
	}

	// Renderer panic falls back to indented JSON without failing the success.
	out.Reset()
	errBuf.Reset()
	code = Write(Streams{Out: &out, Err: &errBuf}, FormatText, Response{
		Meta: meta,
		Data: map[string]string{"k": "v"},
	}, func(any) string { panic("boom") })
	if code != 0 || !strings.Contains(out.String(), `"k": "v"`) {
		t.Fatalf("safe renderer fallback failed: code=%d out=%q", code, out.String())
	}
}

func TestAsWrapsUntypedErrors(t *testing.T) {
	e := As(errors.New("plain error"))
	if e.Code != CodeInternal || e.ExitStatus() != 1 || e.Hint == "" || e.NextAction == "" || e.Retryable {
		t.Fatalf("got %+v, want internal/1 with default hint and next_action", e)
	}
	typed := New(CodeSuperseded, "gone")
	if As(typed) != typed {
		t.Fatalf("typed error was not preserved")
	}
	typed.WithNextAction("device-slot ls")
	if !typed.HasExplicitNextAction() {
		t.Fatalf("WithNextAction did not mark next_action explicit")
	}
}

func TestDevNullIsNotTerminal(t *testing.T) {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if isTerminal(f.Fd()) {
		t.Fatalf("%s reported as terminal", os.DevNull)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

// TestWriteReportsAFailedStdoutInBothFormats: a success envelope that never
// reached stdout exits non-zero in text mode as in JSON mode (spec §4.7: the
// detach launcher publishes only an output it actually wrote).
func TestWriteReportsAFailedStdoutInBothFormats(t *testing.T) {
	for _, f := range []Format{FormatJSON, FormatText} {
		var errBuf bytes.Buffer
		code := Write(Streams{Out: failingWriter{}, Err: &errBuf}, f, Response{Data: map[string]string{"k": "v"}}, nil)
		if code == 0 {
			t.Errorf("format %v: a failed stdout write exited 0", f)
		}
	}
}
