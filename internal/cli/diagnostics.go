package cli

import (
	"fmt"
	"strings"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

// fallbackDiagnosticWarning returns a zero-secret, actionable remediation
// warning for direct-path fallback reasons with concrete operator fixes, or ""
// when no special remediation applies.
//
// Zero-secret invariant: MUST NEVER contain IPv4/IPv6 addresses, host:port
// strings, or http/ws/stun/turn URI literals (verified by attribution tests).
func fallbackDiagnosticWarning(reason tunnel.FallbackReason) string {
	switch reason {
	case tunnel.FallbackICETimeout:
		return "direct UDP timed out (ice_timeout); if Clash/Surge TUN Fake-IP is active, add +.cloudflare.com and your broker domain to fake-ip-filter and DIRECT rules; across symmetric NAT configure an owner TURN relay via `device-slot lend setup --turn-uri <uri> --turn-secret-stdin` (providing the shared secret on stdin); for smoother relayed screen video pass `--relay-max-fps 60 --relay-bit-rate 2000000`"
	case tunnel.FallbackUDPBlocked:
		return "direct LAN UDP was blocked by the OS (udp_blocked); on macOS keep the SSH session that started a detached worker (`lend offer`, `borrow --detach`, `borrow claim --detach`) open until the lend ends, or allow Local Network access for the terminal app"
	default:
		return ""
	}
}

// lendStatusFallbackWarnings produces deduplicated actionable warnings for
// `lend status` from active lends (when any are active) or the latest ended
// lend in recent history (when none are active).
func lendStatusFallbackWarnings(active []activeLendStatus, recent []lend.HistoryEntry) []string {
	seen := map[tunnel.FallbackReason]bool{}
	var out []string
	add := func(reason tunnel.FallbackReason) {
		if reason == "" || seen[reason] {
			return
		}
		if w := fallbackDiagnosticWarning(reason); w != "" {
			seen[reason] = true
			out = append(out, w)
		}
	}
	hasServing := false
	for _, a := range active {
		if a.Phase == store.LendPhaseOffered {
			continue
		}
		hasServing = true
		add(a.FallbackReason)
	}
	if hasServing {
		return out
	}
	if len(recent) > 0 {
		r := recent[0]
		if r.CloseReport != nil && r.CloseReport.FallbackReason != "" {
			add(r.CloseReport.FallbackReason)
		}
		if r.OwnerAttribution != nil && r.OwnerAttribution.FallbackReason != "" {
			add(r.OwnerAttribution.FallbackReason)
		}
		if r.CallerAttribution != nil && r.CallerAttribution.FallbackReason != "" {
			add(r.CallerAttribution.FallbackReason)
		}
	}
	return out
}

// enrichScreenCleanupDiagHint ensures a screen or cleanup error carries
// concrete diagnostic file paths (<stateDir>/cleanup_pending/<serial>.json and
// <stateDir>/audit.jsonl) in its Hint.
func enrichScreenCleanupDiagHint(err error, stateDir, serial string) error {
	if err == nil || stateDir == "" {
		return err
	}
	ae := envelope.As(err)
	auditPath := store.AuditLogPath(stateDir)
	var diag string
	if serial != "" {
		cleanupPath := store.CleanupPendingFile(stateDir, serial)
		diag = fmt.Sprintf("diagnostic paths: %s and %s", cleanupPath, auditPath)
		if strings.Contains(ae.Hint, cleanupPath) && strings.Contains(ae.Hint, auditPath) {
			return err
		}
	} else {
		diag = fmt.Sprintf("diagnostic log: %s", auditPath)
		if strings.Contains(ae.Hint, auditPath) {
			return err
		}
	}
	if ae.Hint == "" {
		ae.WithHint(diag)
	} else {
		ae.WithHint(ae.Hint + "; " + diag)
	}
	return ae
}
