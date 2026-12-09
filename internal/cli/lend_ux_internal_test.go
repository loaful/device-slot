package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
)

type captureDialogMac struct {
	dialogs []string
}

func (c *captureDialogMac) Run(_ context.Context, tool string, args ...string) (MacToolResult, error) {
	if tool == toolOsascript && len(args) >= 5 && args[2] == "device-slot-info-v1" {
		c.dialogs = append(c.dialogs, args[4])
	}
	return MacToolResult{Stdout: "ok\n"}, nil
}

func TestGUIPrePickerDialogBranchDistinctCopiesFor409_429_404_LocalDuplicateAndOwnInvitation(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{name: "409", err: envelope.New(envelope.CodeLendRouteOccupied, "another connection is already handling this lend invitation route (role=host, status 409)")},
		{name: "429", err: envelope.New(envelope.CodeBrokerRateLimited, "relay broker is at capacity or rate-limiting lend host connections (status 429)")},
		{name: "404", err: envelope.New(envelope.CodeNotFound, "no caller waiting for lend invitation")},
		{name: "local_dup", err: envelope.New(envelope.CodeResourceLocked, "lend invitation is already being handled").WithDetails(map[string]any{"rid": "0123456789abcdef0123456789abcdef", "rid_locked": true})},
		{name: "own_inv", err: envelope.New(envelope.CodeLendOwnInvitation, "this invitation was created by a running borrow in this state root")},
	}

	bodies := make(map[string]string, len(cases))
	seen := make(map[string]string, len(cases))
	for _, tc := range cases {
		mac := &captureDialogMac{}
		g := &guiLendSession{mac: mac}
		g.showPrePickerFailure(tc.err)
		if len(mac.dialogs) != 1 {
			t.Fatalf("%s: expected 1 dialog, got %d", tc.name, len(mac.dialogs))
		}
		body := mac.dialogs[0]
		bodies[tc.name] = body
		if prev, dup := seen[body]; dup {
			t.Fatalf("%s produced same pre-picker dialog body as %s: %q", tc.name, prev, body)
		}
		seen[body] = tc.name
	}

	// Verify 409 invariants on pre-picker dialog branch.
	b409 := bodies["409"]
	if !strings.Contains(b409, "此邀请已有连接正在处理。若误开，请在误开的授权窗口取消，再用同一条未过期的邀请重试。") {
		t.Fatalf("409 pre-picker dialog missing required D5.3 copy: %q", b409)
	}
	if strings.Contains(b409, "繁忙") || strings.Contains(strings.ToLower(b409), "busy") {
		t.Fatalf("409 pre-picker dialog must not mention busy/繁忙: %q", b409)
	}

	// Verify 429 invariants on pre-picker dialog branch.
	b429 := bodies["429"]
	if strings.Contains(b429, "占用") || strings.Contains(strings.ToLower(b429), "occupied") {
		t.Fatalf("429 pre-picker dialog must not mention occupied/占用: %q", b429)
	}

	// Verify own_inv invariants on BOTH showPrePickerFailure and showLendPrecheckFailureDialog.
	if !strings.Contains(bodies["own_inv"], "这是你创建的邀请，请发给手机持有人") {
		t.Fatalf("own_inv pre-picker dialog missing required copy: %q", bodies["own_inv"])
	}
	preMac := &captureDialogMac{}
	showLendPrecheckFailureDialog(preMac, "device-slot", false, envelope.New(envelope.CodeLendOwnInvitation, "own"))
	if len(preMac.dialogs) != 1 || !strings.Contains(preMac.dialogs[0], "这是你创建的邀请，请发给手机持有人") {
		t.Fatalf("precheck dialog for own_inv = %q, want Chinese self-open guidance", preMac.dialogs)
	}

	// Verify local duplicate still satisfies lend.IsRIDLocked.
	if !lend.IsRIDLocked(cases[3].err) {
		t.Fatal("expected local_dup error to satisfy lend.IsRIDLocked")
	}
}
