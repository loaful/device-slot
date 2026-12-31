package cli

import (
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/store"
)

func (s *offerSandbox) killWatches() {
	entries, _ := os.ReadDir(store.WatchesDir(s.stateDir))
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		rec, ok, err := store.ReadWatchRaw(s.stateDir, strings.TrimSuffix(e.Name(), ".json"))
		if err == nil && ok && rec.PID != nil && *rec.PID > 1 && *rec.PID != os.Getpid() {
			_ = syscall.Kill(*rec.PID, syscall.SIGTERM)
		}
	}
}

func TestLendOfferWatchAlongCLIEndToEnd(t *testing.T) {
	s := newOfferSandbox(t)
	t.Cleanup(s.killWatches)

	// 1. Agent acquires an exclusive local lease on USB-OFFER-1.
	leaseOut := offerData(t, s.run(t, map[string]string{"DEVICE_SLOT_OWNER": "agent-alpha"},
		"--json", "lease", "--serial", "USB-OFFER-1", "--ttl", "5m"))
	parentLeaseID, _ := leaseOut["lease_id"].(string)
	parentFence := uint64(leaseOut["fence"].(float64))
	if parentLeaseID == "" || parentFence == 0 {
		t.Fatalf("unexpected local lease output: %+v", leaseOut)
	}

	// 2. Another principal CANNOT attach a watch-along (slot exclusivity intact).
	otherCall := s.run(t, map[string]string{"DEVICE_SLOT_OWNER": "agent-beta"},
		"--json", "lend", "offer", "--lease", parentLeaseID, "--rights", "view", "--dry-run")
	if otherCall.code == 0 {
		t.Fatalf("expected other principal watch-along to fail, got 0: %s", otherCall.stdout)
	}
	otherEnv := parseJSONStrict(t, otherCall.stdout, otherCall.stderr)
	if asMap(t, otherEnv["error"])["code"] != "held_by_other" {
		t.Fatalf("expected held_by_other for other principal, got %v", otherEnv["error"])
	}

	// 3. Same principal (using implicit DEVICE_SLOT_OWNER forwarded into detached child!)
	//    starts a live watch-along without colliding with its own local lease.
	watchOut := offerData(t, s.run(t, map[string]string{"DEVICE_SLOT_OWNER": "agent-alpha"},
		"--json", "lend", "offer", "--lease", parentLeaseID, "--rights", "view"))
	watchLeaseID, _ := watchOut["lease_id"].(string)
	watchFence := uint64(watchOut["fence"].(float64))
	claimURL, _ := watchOut["claim_url"].(string)
	attachedID, _ := watchOut["attached_lease_id"].(string)
	if watchLeaseID == "" || claimURL == "" || attachedID != parentLeaseID {
		t.Fatalf("unexpected watch offer output: %+v", watchOut)
	}
	if watchFence <= parentFence {
		t.Fatalf("watch fence %d should exceed parent fence %d", watchFence, parentFence)
	}

	// 4. `lend status` shows the active watch-along with attached_lease_id.
	statusData := offerData(t, s.run(t, nil, "--json", "lend", "status"))
	active, _ := statusData["active"].([]any)
	if len(active) != 1 {
		t.Fatalf("expected 1 active lend in status, got %+v", statusData)
	}
	entry := asMap(t, active[0])
	if entry["lease_id"] != watchLeaseID || entry["attached_lease_id"] != parentLeaseID || entry["phase"] != "offered" {
		t.Fatalf("unexpected lend status watch entry: %+v", entry)
	}

	// 5. `lend stop` stops ONLY the watch-along; parent local lease survives untouched!
	stopOut := offerData(t, s.run(t, nil, "--json", "lend", "stop", "--lease", watchLeaseID, "--fence", strconv.FormatUint(watchFence, 10)))
	if stopOut["stopped"] != true || stopOut["pool_released"] != true {
		t.Fatalf("unexpected lend stop output: %+v", stopOut)
	}
	parentRec, ok := s.lease(t, "USB-OFFER-1")
	if !ok || parentRec.LeaseID != parentLeaseID || parentRec.Fence != parentFence || parentRec.Owner != "agent-alpha" {
		t.Fatalf("parent local lease did not survive watch lend stop: ok=%v rec=%+v", ok, parentRec)
	}
	if _, okW, _ := store.ReadWatchRaw(s.stateDir, "USB-OFFER-1"); okW {
		t.Fatalf("watch sidecar should be removed after lend stop")
	}

	// 6. Attach a second watch-along (--rights interact), then release the PARENT local lease:
	//    parent release synchronously revokes the attached watch-along and cleans both files.
	watch2 := offerData(t, s.run(t, map[string]string{"DEVICE_SLOT_OWNER": "agent-alpha"},
		"--json", "lend", "offer", "--lease", parentLeaseID, "--rights", "interact"))
	watch2ID, _ := watch2["lease_id"].(string)
	if watch2ID == "" || watch2ID == watchLeaseID {
		t.Fatalf("unexpected second watch output: %+v", watch2)
	}

	relOut := offerData(t, s.run(t, map[string]string{"DEVICE_SLOT_OWNER": "agent-alpha"},
		"--json", "release", "USB-OFFER-1", "--lease", parentLeaseID))
	if relOut["released"] != true {
		t.Fatalf("expected parent release true, got %+v", relOut)
	}
	if _, ok := s.lease(t, "USB-OFFER-1"); ok {
		t.Fatalf("parent lease should be gone after release")
	}
	if _, okW, _ := store.ReadWatchRaw(s.stateDir, "USB-OFFER-1"); okW {
		t.Fatalf("attached watch should be gone after parent release")
	}
	// Verify watch2 worker exited cleanly and `lend status` shows 0 active lends.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := offerData(t, s.run(t, nil, "--json", "lend", "status"))
		if act, _ := st["active"].([]any); len(act) == 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("lend status still reported active watch after parent release")
}

func TestLendOfferWatchAlongTakeoverRevokesAttachedWatch(t *testing.T) {
	s := newOfferSandbox(t)
	t.Cleanup(s.killWatches)

	leaseOut := offerData(t, s.run(t, map[string]string{"DEVICE_SLOT_OWNER": "agent-alpha"},
		"--json", "lease", "--serial", "USB-OFFER-1", "--ttl", "5m"))
	parentLeaseID, _ := leaseOut["lease_id"].(string)
	parentFence := uint64(leaseOut["fence"].(float64))

	watchOut := offerData(t, s.run(t, map[string]string{"DEVICE_SLOT_OWNER": "agent-alpha"},
		"--json", "lend", "offer", "--lease", parentLeaseID, "--rights", "view"))
	if watchOut["attached_lease_id"] != parentLeaseID {
		t.Fatalf("unexpected watch output: %+v", watchOut)
	}

	// Same principal takes over its own local lease: attached watch must be synchronously revoked.
	takeOut := offerData(t, s.run(t, map[string]string{"DEVICE_SLOT_OWNER": "agent-alpha"},
		"--json", "lease", "--takeover", "--serial", "USB-OFFER-1",
		"--replace-lease", parentLeaseID, "--replace-fence", strconv.FormatUint(parentFence, 10), "--ttl", "5m"))
	newLeaseID, _ := takeOut["lease_id"].(string)
	if newLeaseID == "" || newLeaseID == parentLeaseID {
		t.Fatalf("unexpected takeover output: %+v", takeOut)
	}
	if _, okW, _ := store.ReadWatchRaw(s.stateDir, "USB-OFFER-1"); okW {
		t.Fatalf("attached watch should be removed on parent takeover")
	}
	st := offerData(t, s.run(t, nil, "--json", "lend", "status"))
	if act, _ := st["active"].([]any); len(act) != 0 {
		t.Fatalf("expected 0 active lends after takeover, got %+v", act)
	}
}

func TestLendOfferWatchAlongUUIDv7Owner(t *testing.T) {
	s := newOfferSandbox(t)
	t.Cleanup(s.killWatches)

	// Codex / harness sessions inject digit-prefixed UUIDv7 owners (e.g.
	// CODEX_THREAD_ID=01a2ca1d-...). Both implicit forwarding from the launcher
	// into the detached child and explicit --owner with sanitize.ID characters
	// (digits, uppercase, colons) must succeed rather than failing sanitize.Name.
	codexEnv := map[string]string{"CODEX_THREAD_ID": "01a2ca1d-af69-7e91-b719-8825a976f1e0"}
	leaseOut := offerData(t, s.run(t, codexEnv, "--json", "lease", "--serial", "USB-OFFER-1", "--ttl", "5m"))
	parentLeaseID, _ := leaseOut["lease_id"].(string)
	if leaseOut["owner"] != codexEnv["CODEX_THREAD_ID"] {
		t.Fatalf("expected CODEX_THREAD_ID owner, got %+v", leaseOut["owner"])
	}

	watchOut := offerData(t, s.run(t, codexEnv,
		"--json", "lend", "offer", "--lease", parentLeaseID, "--rights", "interact"))
	watchLeaseID, _ := watchOut["lease_id"].(string)
	watchFence := uint64(watchOut["fence"].(float64))
	if watchOut["attached_lease_id"] != parentLeaseID || watchOut["rights"] != "interact" {
		t.Fatalf("unexpected watch offer output for UUIDv7 owner: %+v", watchOut)
	}

	stopOut := offerData(t, s.run(t, nil, "--json", "lend", "stop", "--lease", watchLeaseID, "--fence", strconv.FormatUint(watchFence, 10)))
	if stopOut["stopped"] != true {
		t.Fatalf("unexpected stop output: %+v", stopOut)
	}

	// Explicit --owner with uppercase/colon (valid sanitize.ID, invalid sanitize.Name).
	dryOut := offerData(t, s.run(t, nil, "--json", "lend", "offer", "--lease", parentLeaseID,
		"--owner", codexEnv["CODEX_THREAD_ID"], "--rights", "view", "--dry-run"))
	if dryOut["attached_lease_id"] != parentLeaseID {
		t.Fatalf("unexpected explicit UUIDv7 --owner dry-run output: %+v", dryOut)
	}

	relOut := offerData(t, s.run(t, codexEnv, "--json", "release", "USB-OFFER-1", "--lease", parentLeaseID))
	if relOut["released"] != true {
		t.Fatalf("expected release true, got %+v", relOut)
	}
}
