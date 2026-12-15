package archtest

// Guard-removal mutation tests (v0.9.0 spec §5 "a mutation test removes each
// gate in turn", §13). Each mutant removes exactly one live gate through a
// `go test -overlay` copy of the source file in a temp dir, so the shipped
// source carries no gate-disabling switch, and runs the gate's named
// counterexample: the mutant is killed only when the test run exits non-zero,
// the named (sub)test prints its own `--- FAIL:` line, and, where the
// mutant names one, the test's dedicated witness line appears (a compile
// error or an unrelated failure does not count).
//
// Opt-in because each mutant recompiles a package:
//
//	DEVICE_SLOT_RUN_MUTATION=1 go test -count=1 -run TestGateMutationsAreKilled ./internal/archtest

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

type gateMutant struct {
	ID      string
	File    string // repo-relative source file
	Anchor  string // exact text that must occur exactly once
	Repl    string
	Pkg     string // package to test
	Run     string // -run regexp
	Killer  string // (sub)test that must FAIL
	Witness string // substring the killing failure must print (optional)
	Env     []string
	Also    []gateEdit // further edits that belong to the same removed gate
}

type gateEdit struct{ File, Anchor, Repl string }

// Each live EncryptedConn gate site guards two checks (deadline, fence).
// encConnGates yields one mutant per check: the deadline mutant keeps the
// fence check and is killed by the deadline-revocation subtest, and the
// fence mutant keeps the deadline check and is killed by the fence subtest.
func encConnGates(id, anchor, killer string) []gateMutant {
	var out []gateMutant
	for _, check := range []string{"deadline", "fence"} {
		out = append(out, gateMutant{
			ID:     id + "/" + check,
			File:   "internal/tunnel/crypto.go",
			Anchor: anchor,
			Repl:   check,
			Pkg:    "./internal/tunnel",
			Run:    "^" + killer + "$/^" + check + "$",
			Killer: killer + "/" + check,
		})
	}
	return out
}

func gateMutants() []gateMutant {
	var ms []gateMutant
	for _, g := range []struct{ id, anchor, killer string }{
		{"G1_send_pre_seal",
			"\tif c.closed.Load() {\n\t\treturn errors.New(\"tunnel connection closed\")\n\t}\n\tif c.checkDeadline != nil {",
			"TestGateCounterexampleSendAfterRevokeDeliversNothing"},
		{"G2_read_pre_open",
			"\t// delivering a single byte (spec §4, X1, v0.3.0 spec §8, v0.4.0 spec §5.1).\n\tif c.checkDeadline != nil {",
			"TestGateCounterexampleNoDecryptAfterRevokeAtArrival"},
		{"G3_readrecord_top",
			"\t\tif c.closed.Load() {\n\t\t\treturn nil, io.EOF\n\t\t}\n\t\tif c.checkDeadline != nil {",
			"TestGateCounterexampleReadRecordRevokedFailsWithoutWireRead"},
		{"G4_readrecord_post_decrypt",
			"\t\t\t// Post-decrypt live check before returning plaintext to caller (spec §5.1).\n\t\t\tif c.checkDeadline != nil {",
			"TestGateCounterexampleReadRecordRevokeDuringDecryptDeliversNothing"},
		{"G5_read_top_rxbuf",
			"\t\t// post-revocation plaintext (S1-09, v0.3.0 spec §8, v0.4.0 spec §5.1).\n\t\tif c.checkDeadline != nil {",
			"TestGateCounterexampleReadRevokedDrainsNothingAndNeverBlocks"},
		{"G6_read_post_decrypt",
			"\t\t\t// Post-decrypt delivery check before handing plaintext to bridge/smux (spec §5.1).\n\t\t\tif c.checkDeadline != nil {",
			"TestGateCounterexampleReadRevokeDuringDecryptDeliversNothing"},
	} {
		ms = append(ms, encConnGates(g.id, g.anchor, g.killer)...)
	}
	r1 := func(id string, m gateMutant) gateMutant {
		m.ID = id
		m.Pkg = "./internal/cli"
		m.Run = "^TestHarnessR1OwnerStop$"
		m.Killer = "TestHarnessR1OwnerStop"
		m.Witness = "R1-WITNESS"
		m.Env = []string{"DEVICE_SLOT_HARNESS_RUNS=9"}
		return m
	}
	r1bound := func(id string, m gateMutant) gateMutant {
		m = r1(id, m)
		m.Witness = "click to access revoked took"
		return m
	}
	harness := func(id, file, anchor, repl, killer, witness string) gateMutant {
		return gateMutant{ID: id, File: file, Anchor: anchor, Repl: repl, Pkg: "./internal/cli",
			Run: "^" + killer + "$", Killer: killer, Witness: witness}
	}
	openMutant := func(id, file, anchor, repl string) gateMutant {
		return gateMutant{ID: id, File: file, Anchor: anchor, Repl: repl, Pkg: "./internal/cli",
			Run: "^TestHarnessAbandonedOpenNeverReachesDevice$", Killer: "TestHarnessAbandonedOpenNeverReachesDevice",
			Witness: "abandoned open reached the device"}
	}
	gate := func(id, anchor, repl, killer string) gateMutant {
		return gateMutant{ID: id, File: "internal/session/gate.go", Anchor: anchor, Repl: repl,
			Pkg: "./internal/session", Run: "^" + killer + "$", Killer: killer}
	}
	ms = append(ms,
		// Session gate (v0.9.0 spec §6.2), one removed check each.
		gate("S_gate_tombstone",
			"\tif stopped {\n\t\treturn err\n\t}\n\tif g.check != nil {",
			"\tif false && stopped {\n\t\treturn err\n\t}\n\tif g.check != nil {",
			"TestGateCheckActiveFailsAfterStop"),
		gate("S_gate_acquire_recheck",
			"\tif g.stopped {\n\t\treturn Permit{}, g.stoppedErr()\n\t}\n\tif g.sealed {\n\t\treturn Permit{}, envelope.New(envelope.CodeLeaseExpired, \"admission ended\")\n\t}",
			"\t_ = envelope.New",
			"TestGateAcquireRacingStopIsRefused"),
		gate("S_gate_join_permits",
			"\t\tfor g.inflight > 0 {\n\t\t\tg.idle.Wait()\n\t\t}",
			"",
			"TestGateRevokeJoinsEveryPermit"),
		gate("S_gate_sink_after_stop",
			"\tif g.stopped {\n\t\treturn g.stoppedErr()\n\t}\n\tg.sinks = append(g.sinks, s)",
			"\tg.sinks = append(g.sinks, s)",
			"TestGateRegisterSinkRefusedAfterStop"),
		gate("S_gate_carrier_abort",
			"\t\tfor _, abort := range carriers {",
			"\t\tfor _, abort := range carriers[:0] {",
			"TestGateRevokeOrder"),
		gate("S_gate_carrier_after_stop",
			"\tif g.stopped {\n\t\treturn g.stoppedErr()\n\t}\n\tg.carriers = append(g.carriers, abortData)",
			"\tg.carriers = append(g.carriers, abortData)",
			"TestGateAttachCarrierRefusedAfterStop"),
		// Sink aborts removed: at the R1 seam the tombstone, the carrier
		// abort, and the permit join already stop every payload, so this
		// step's own witness is the barrier order test.
		gate("S_gate_sink_abort",
			"\t\tfor i := len(sinks) - 1; i >= 0; i-- {",
			"\t\tfor i := -1; i >= 0; i-- {",
			"TestGateRevokeOrder"),
		// R1, public acknowledgement order alone: the Stop handler replies
		// while the barrier still runs ("access revoked" is reported while
		// the data plane still runs).
		r1("R1_ack_before_barrier", gateMutant{
			File:   "internal/lend/worker.go",
			Anchor: "\t\treturn lgate.Revoke(reason)\n\t}",
			Repl:   "\t\tgo lgate.Revoke(reason)\n\t\treturn nil\n\t}",
		}),
		// R1, barrier removed: the handler does not run it, and the gate's
		// barrier no longer quiesces sinks, aborts carriers, or aborts any
		// sink (screen and data lanes, HostBridge).
		r1("R1_stop_reply_before_data_barrier", gateMutant{
			File:   "internal/lend/worker.go",
			Anchor: "\t\treturn lgate.Revoke(reason)\n\t}",
			Repl:   "\t\treturn nil\n\t}",
			Also: []gateEdit{{
				File:   "internal/session/gate.go",
				Anchor: "\t\tfor _, s := range sinks {\n\t\t\tif s.Quiesce != nil {",
				Repl:   "\t\tfor _, s := range sinks[:0] {\n\t\t\tif s.Quiesce != nil {",
			}, {
				File:   "internal/session/gate.go",
				Anchor: "\t\tfor _, abort := range carriers {",
				Repl:   "\t\tfor _, abort := range carriers[:0] {",
			}, {
				File:   "internal/session/gate.go",
				Anchor: "\t\tfor i := len(sinks) - 1; i >= 0; i-- {",
				Repl:   "\t\tfor i := -1; i >= 0; i-- {",
			}},
		}),
		// R1 bound (review S2-2): the Stop waits for the supervisor's
		// barrier, which is blocked behind the slow lend_active event.
		r1bound("R1_stop_waits_for_supervisor", gateMutant{
			File:   "internal/lend/worker.go",
			Anchor: "\t\treturn lgate.Revoke(reason)\n\t}",
			Repl:   "\t\t<-lgate.Done()\n\t\treturn nil\n\t}",
		}),
		// R1 bound (review S2-1): device screen cleanup back on the barrier
		// join (synchronous CloseWithReason in the prepared handler).
		r1bound("R1_screen_cleanup_on_barrier", gateMutant{
			File:   "internal/screen/tunnel_bridge.go",
			Anchor: "missing prepared screen session\")\n\t\t\twriteHostScreenPrepErr(lane, budget, err)\n\t\t\treturn err\n\t\t}\n\t\tendCode := ServeSessionOverLane(ctx, sess, lane, budget)\n\t\tsess.CloseDeferringDeviceCleanup(endCode)",
			Repl:   "missing prepared screen session\")\n\t\t\twriteHostScreenPrepErr(lane, budget, err)\n\t\t\treturn err\n\t\t}\n\t\tendCode := ServeSessionOverLane(ctx, sess, lane, budget)\n\t\t_ = sess.CloseWithReason(endCode)",
		}),
		// R1 bound (review S2-1 follow-up): a Stop during screen startup
		// waits on the startup rollback's device verification again.
		r1bound("R1_startup_cleanup_on_barrier", gateMutant{
			File:   "internal/screen/session.go",
			Anchor: "\t\tif cfg.DeferDeviceCleanup {",
			Repl:   "\t\tif false && cfg.DeferDeviceCleanup {",
		}),
		// Review S2-5: the control-socket revoke no longer waits for the
		// holder's verified cleanup, so `lend stop` releases a slot whose
		// screen cleanup is still unverified.
		harness("L_stop_releases_before_cleanup", "internal/lend/worker.go",
			"\t\t\tr.SetAwaitReusable(lg.awaitReusable)", "\t\t\t_ = r",
			"TestHarnessLendStopWaitsForVerifiedCleanup", "still unverified"),
		// Review S2-6: the Stop's cause is no longer recorded when it wins,
		// so a Caller release after the acknowledgement takes the history.
		harness("L_stop_cause_unrecorded", "internal/lend/worker.go",
			"\t\tlgate.recordStopCause(tunnel.CloseCause(cause))\n\t\tif inPreGrant.Load() {",
			"\t\tif inPreGrant.Load() {",
			"TestHarnessOwnerStopAttributedWhenCallerReleasesAtAccess", "want owner_revoked"),
		// Spec §11 (review S2-3): an open whose requester left before OKAY
		// still reaches the device when either side ignores it.
		openMutant("O_adapter_ignores_requester", "internal/adbadapter/server.go",
			"\t\t\tcase <-pf.Gone():\n\t\t\t\tcancelOpen()", "\t\t\tcase <-pf.Gone():\n\t\t\t\t_ = cancelOpen"),
		openMutant("O_host_ignores_requester", "internal/adbcap/session.go",
			"\t\t\tcase <-pf.Gone():\n\t\t\t\tcancelOp()", "\t\t\tcase <-pf.Gone():\n\t\t\t\t_ = cancelOp"),
	)
	// FenceGuard (v0.9.0 spec §6.2): each check site of the single-layer
	// QUIC stream gate, killed by its counterexample on both checks.
	fg := func(id, anchor, repl, killer string) gateMutant {
		return gateMutant{ID: id, File: "internal/tunnel/fenceguard.go", Anchor: anchor, Repl: repl,
			Pkg: "./internal/tunnel", Run: "^" + killer + "$", Killer: killer}
	}
	ms = append(ms,
		fg("F1_fenceguard_pre_read",
			"func (g *FenceGuard) Read(p []byte) (int, error) {\n\tif err := g.check(); err != nil {\n\t\treturn 0, err\n\t}\n",
			"func (g *FenceGuard) Read(p []byte) (int, error) {\n",
			"TestFenceGuardRevokedReadLeavesTheStreamUnread"),
		fg("F2_fenceguard_post_read",
			"\tif cerr := g.check(); cerr != nil {\n\t\tclear(p[:n])\n\t\treturn 0, cerr\n\t}\n",
			"",
			"TestFenceGuardRevokeDuringReadDeliversNothing"),
		fg("F2_fenceguard_post_read_clear",
			"\t\tclear(p[:n])\n",
			"",
			"TestFenceGuardRevokeDuringReadDeliversNothing"),
		fg("F3_fenceguard_pre_write",
			"func (g *FenceGuard) Write(p []byte) (int, error) {\n\tif err := g.check(); err != nil {\n\t\treturn 0, err\n\t}\n",
			"func (g *FenceGuard) Write(p []byte) (int, error) {\n",
			"TestFenceGuardRevokedWriteSendsNothing"),
	)
	// Relay transcript binding (v0.9.0 spec §5, S1): the ticket digest and
	// the broker route are bound in the signed client hello and transcript.
	relayBind := func(id, anchor, repl, sub string) gateMutant {
		return gateMutant{ID: id, File: "internal/tunnel/crypto.go", Anchor: anchor, Repl: repl, Pkg: "./internal/tunnel",
			Run:    "^TestRelayHandshakeBindsTicketRouteLaneAndAttempt$/^" + sub + "$",
			Killer: "TestRelayHandshakeBindsTicketRouteLaneAndAttempt/" + sub}
	}
	ms = append(ms,
		relayBind("B1_relay_route_binding", "\tb = appendLenStr(b, route)\n", "\t_ = route\n", "other_route"),
		relayBind("B2_relay_ticket_digest_binding", "\tb = appendLenBytes(b, digest[:])\n", "\t_ = digest\n", "tampered_ticket"),
	)
	// Relay screen input on ctl carries the data plane's guards (v0.9.0
	// spec §12): pre-delivery, receipt, and pre-write checks.
	ctlScr := func(id, anchor, repl, killer string) gateMutant {
		return gateMutant{ID: id, File: "internal/tunnel/ctl_screen.go", Anchor: anchor, Repl: repl, Pkg: "./internal/tunnel",
			Run: "^" + killer + "$", Killer: killer}
	}
	ms = append(ms,
		ctlScr("C1_ctl_screen_pre_delivery", "\t// Pre-delivery check: nothing received before a barrier is returned\n\t// after it.\n\tif err := c.check(); err != nil {", "\tif err := error(nil); err != nil {",
			"TestCtlScreenBufferedInputNotDeliveredAfterFenceRevoked"),
		ctlScr("C2_ctl_screen_pre_write", "func (o ctlScreenOut) writable() bool {\n\treturn o.conn.check() == nil", "func (o ctlScreenOut) writable() bool {\n\treturn true",
			"TestCtlScreenNoHostWriteAfterFenceRevoked"),
		ctlScr("C3_ctl_screen_barrier_join", "\tdefer s.joinCtlScreenWriter()\n", "",
			"TestCtlScreenInFlightWriteJoinsTheDataBarrier"),
	)
	return ms
}

// applyMutant applies one edit. For an EncryptedConn gate site (Repl is
// "deadline" or "fence") it disables exactly that check: the deadline check
// that ends the anchor, or the fence check that immediately follows it.
func applyMutant(t *testing.T, src string, m gateMutant) string {
	t.Helper()
	if n := strings.Count(src, m.Anchor); n != 1 {
		t.Fatalf("%s: anchor occurs %d times in %s (want exactly 1); the gate moved, update the mutant", m.ID, n, m.File)
	}
	if m.File != "internal/tunnel/crypto.go" || (m.Repl != "deadline" && m.Repl != "fence") {
		return strings.Replace(src, m.Anchor, m.Repl, 1)
	}
	const dl = "if c.checkDeadline != nil {"
	const fc = "if c.checkFence != nil {"
	i := strings.Index(src, m.Anchor) + len(m.Anchor) - len(dl)
	rest := src[i+len(dl):]
	j := strings.Index(rest, fc)
	if j < 0 || j > 200 {
		t.Fatalf("%s: fence check does not follow the deadline check", m.ID)
	}
	switch m.Repl {
	case "deadline":
		return src[:i] + "if false {" + rest
	case "fence":
		return src[:i] + dl + rest[:j] + "if false {" + rest[j+len(fc):]
	}
	t.Fatalf("%s: unknown EncryptedConn check %q", m.ID, m.Repl)
	return ""
}

func TestGateMutationsAreKilled(t *testing.T) {
	if os.Getenv("DEVICE_SLOT_RUN_MUTATION") != "1" {
		t.Skip("set DEVICE_SLOT_RUN_MUTATION=1 to run guard-removal mutation tests")
	}
	root := moduleRoot(t)
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go toolchain not on PATH")
	}
	for _, m := range gateMutants() {
		t.Run(m.ID, func(t *testing.T) {
			t.Parallel()
			edits := append([]gateEdit{{File: m.File, Anchor: m.Anchor, Repl: m.Repl}}, m.Also...)
			files := map[string]string{}
			var order []string
			for _, e := range edits {
				if _, ok := files[e.File]; !ok {
					raw, err := os.ReadFile(filepath.Join(root, e.File))
					if err != nil {
						t.Fatal(err)
					}
					files[e.File] = string(raw)
					order = append(order, e.File)
				}
				files[e.File] = applyMutant(t, files[e.File], gateMutant{ID: m.ID, File: e.File, Anchor: e.Anchor, Repl: e.Repl})
			}
			dir := t.TempDir()
			replace := map[string]string{}
			for i, f := range order {
				mf := filepath.Join(dir, strconv.Itoa(i)+"_"+filepath.Base(f))
				if err := os.WriteFile(mf, []byte(files[f]), 0o600); err != nil {
					t.Fatal(err)
				}
				replace[filepath.Join(root, f)] = mf
			}
			ov, _ := json.Marshal(map[string]map[string]string{"Replace": replace})
			ovPath := filepath.Join(dir, "overlay.json")
			if err := os.WriteFile(ovPath, ov, 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(goBin, "test", "-overlay", ovPath, "-count=1", "-run", m.Run, m.Pkg)
			cmd.Dir = root
			cmd.Env = append(os.Environ(), m.Env...)
			out, runErr := cmd.CombinedOutput()
			text := string(out)
			if strings.Contains(text, "[build failed]") || strings.Contains(text, "[setup failed]") {
				t.Fatalf("%s: mutant did not build:\n%s", m.ID, text)
			}
			kill := regexp.MustCompile(`(?m)^\s*--- FAIL: ` + regexp.QuoteMeta(m.Killer) + ` `)
			if runErr == nil || !kill.MatchString(text) {
				t.Fatalf("%s survived: %s did not fail with the gate removed (exit err=%v)\n%s", m.ID, m.Killer, runErr, text)
			}
			if m.Witness != "" && !strings.Contains(text, m.Witness) {
				t.Fatalf("%s: %s failed without its %s witness line, so the kill is not attributable\n%s", m.ID, m.Killer, m.Witness, text)
			}
			for _, line := range strings.Split(text, "\n") {
				if m.Witness != "" && strings.Contains(line, m.Witness) {
					t.Logf("%s witness: %s", m.ID, strings.TrimSpace(line))
				}
			}
			t.Logf("%s killed by %s", m.ID, m.Killer)
		})
	}
}
