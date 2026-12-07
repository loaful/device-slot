package provider_test

import (
	"context"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/isolation"
	"github.com/loaful/device-slot/internal/provider"
)

// A host owner's explicit deny reaches the caller as lease_not_approved (exit
// 3, not retryable) on poll, wait, and redeem, and is audited once. A lockout
// keeps approval_binding_failed, and an expiry stays unaudited.
func TestDeniedRequestReturnsLeaseNotApprovedAndIsAudited(t *testing.T) {
	rig := newTestRig(t, []provider.HostSlot{
		{Serial: "SER1", Platform: "android", Kind: "physical", Online: true},
	})
	if _, err := rig.daemon.Store().EnrollExecutor(provider.ExecutorProfile{
		Name:            "exec-iso",
		Trust:           isolation.TrustIsolatedNetwork,
		IsolationReport: provenReport("exec-iso", isolation.TrustIsolatedNetwork),
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	start := func(t *testing.T) *provider.DeviceCodeChallenge {
		t.Helper()
		ch, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
			BrokerURL:    rig.brokerURL,
			TargetHost:   rig.daemon.HostID(),
			Slot:         "SER1",
			Executor:     "exec-iso",
			Profile:      adbproto.ProfileFull,
			TTLSec:       300,
			OneShotExec:  true,
			Now:          rig.clock.Now,
			PollInterval: 10 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("StartDeviceCode: %v", err)
		}
		t.Cleanup(func() { _ = ch.Close() })
		return ch
	}
	denyAudits := func(t *testing.T) []provider.AuditEntry {
		t.Helper()
		all, err := rig.daemon.Store().ReadAudit()
		if err != nil {
			t.Fatal(err)
		}
		var out []provider.AuditEntry
		for _, e := range all {
			if e.Event == "deny_device_code" {
				out = append(out, e)
			}
		}
		return out
	}

	denied := start(t)
	// Showing the prompt (what a cancelled single-step approve does) is not a decision.
	if _, err := provider.CallHostControl(ctx, rig.daemon.ControlSocketPath(), provider.HostControlReq{Op: "prompt", RequestID: denied.RequestID}); err != nil {
		t.Fatalf("prompt: %v", err)
	}
	if got := denyAudits(t); len(got) != 0 {
		t.Fatalf("prompt alone wrote deny audit entries: %+v", got)
	}
	if _, err := provider.CallHostControl(ctx, rig.daemon.ControlSocketPath(), provider.HostControlReq{
		Op: "deny", RequestID: denied.RequestID, Approver: "owner-alice",
	}); err != nil {
		t.Fatalf("deny: %v", err)
	}

	_, _, err := denied.PollOnce(ctx)
	if err == nil {
		t.Fatal("poll after deny succeeded, want lease_not_approved")
	}
	if ae := envelope.As(err); ae.Code != envelope.CodeLeaseNotApproved || ae.Retryable || envelope.ExitCode(ae.Code) != 3 {
		t.Fatalf("poll after deny = %v (retryable=%v), want lease_not_approved exit 3 not retryable", err, ae.Retryable)
	}
	// The wire message is unchanged from before denial had its own code.
	if want := "approval request \"" + denied.RequestID + "\" failed or was denied"; envelope.As(err).Message != want {
		t.Fatalf("poll after deny message = %q, want %q", envelope.As(err).Message, want)
	}
	if _, err := denied.Wait(ctx); errCode(err) != envelope.CodeLeaseNotApproved {
		t.Fatalf("wait after deny = %v, want lease_not_approved", err)
	}
	nonce := make([]byte, 16)
	_, _ = rand.Read(nonce)
	if _, err := denied.RedeemWithNonce(ctx, nonce); errCode(err) != envelope.CodeLeaseNotApproved {
		t.Fatalf("redeem after deny = %v, want lease_not_approved", err)
	}

	audits := denyAudits(t)
	if len(audits) != 1 {
		t.Fatalf("deny audit entries = %d, want 1: %+v", len(audits), audits)
	}
	a := audits[0]
	if a.Approver != "owner-alice" || a.Slot != "SER1" || a.Executor != "exec-iso" || a.HostID != rig.daemon.HostID() ||
		a.CallerLabel == "" || a.RequestKeyFingerprint == "" || a.Detail != "request "+denied.RequestID {
		t.Fatalf("deny audit entry = %+v", a)
	}
	// A repeated deny changes nothing and is not audited again.
	if _, err := provider.CallHostControl(ctx, rig.daemon.ControlSocketPath(), provider.HostControlReq{
		Op: "deny", RequestID: denied.RequestID, Approver: "owner-alice",
	}); errCode(err) != envelope.CodeDeviceCodeExpired {
		t.Fatalf("second deny = %v, want device_code_expired", err)
	}

	// A lockout after three wrong codes keeps approval_binding_failed.
	locked := start(t)
	if _, err := provider.CallHostControl(ctx, rig.daemon.ControlSocketPath(), provider.HostControlReq{Op: "prompt", RequestID: locked.RequestID}); err != nil {
		t.Fatalf("prompt: %v", err)
	}
	for i := 0; i < provider.MaxApprovalAttempts; i++ {
		if _, err := rig.daemon.Approve(provider.ApprovalOptions{RequestID: locked.RequestID, Code: "0000-0000-0000-0000", Approver: "owner-alice"}); errCode(err) != envelope.CodeApprovalBindingFailed {
			t.Fatalf("wrong code %d = %v", i, err)
		}
	}
	if _, _, err := locked.PollOnce(ctx); errCode(err) != envelope.CodeApprovalBindingFailed || !strings.Contains(err.Error(), "failed or was denied") {
		t.Fatalf("poll after lockout = %v, want approval_binding_failed with the unchanged message", err)
	}

	// An expired request stays device_code_expired and writes no deny entry,
	// even when the owner's deny arrives after the deadline but before any
	// poll observed the expiry.
	expired := start(t)
	rig.clock.Advance(provider.DefaultApprovalTTL + 5*time.Second)
	if _, err := provider.CallHostControl(ctx, rig.daemon.ControlSocketPath(), provider.HostControlReq{
		Op: "deny", RequestID: expired.RequestID, Approver: "owner-alice",
	}); errCode(err) != envelope.CodeDeviceCodeExpired {
		t.Fatalf("deny after the deadline = %v, want device_code_expired", err)
	}
	if _, _, err := expired.PollOnce(ctx); errCode(err) != envelope.CodeDeviceCodeExpired {
		t.Fatalf("poll after expiry = %v, want device_code_expired", err)
	}
	if got := denyAudits(t); len(got) != 1 {
		t.Fatalf("lockout or expiry wrote deny audit entries: %+v", got)
	}
}

// errCode is the envelope code of err, or "" for nil.
func errCode(err error) envelope.Code {
	if err == nil {
		return ""
	}
	return envelope.As(err).Code
}
