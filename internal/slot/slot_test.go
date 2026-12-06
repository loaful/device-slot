package slot

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/store"
)

type fakeADB struct {
	mu      sync.Mutex
	devices map[string]adb.DeviceInfo
	avds    map[string]string
}

func (f *fakeADB) FindBinary(func(string) string, string) (string, error) {
	return "/fake/adb", nil
}

func (f *fakeADB) Devices(context.Context, string, string) (map[string]adb.DeviceInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]adb.DeviceInfo, len(f.devices))
	for k, v := range f.devices {
		out[k] = v
	}
	return out, nil
}

func (f *fakeADB) QueryEmulatorAVD(_ context.Context, _, _, serial string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.avds[serial]
}

type fakeProc struct {
	mu    sync.Mutex
	alive map[int]bool
	self  int
}

func (p *fakeProc) Alive(pid int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.alive[pid]
}

func (p *fakeProc) AncestorPID() int { return 4242 }
func (p *fakeProc) SelfPID() int {
	if p.self != 0 {
		return p.self
	}
	return 9000
}

func TestLeaseRenewReleaseExpiryDeadOwnerAndFenceRestart(t *testing.T) {
	stateDir := t.TempDir()
	nowMu := sync.Mutex{}
	curTime := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curTime
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		curTime = curTime.Add(d)
		nowMu.Unlock()
	}

	fADB := &fakeADB{
		devices: map[string]adb.DeviceInfo{
			"emulator-5554": {Serial: "emulator-5554", State: "device", Props: map[string]string{"model": "Pixel"}},
		},
	}
	fProc := &fakeProc{alive: map[int]bool{7001: true}}
	newMgr := func() *Manager {
		return &Manager{ADB: fADB, Proc: fProc, Now: getNow, PollInterval: 20 * time.Millisecond}
	}
	env := RuntimeEnv{Program: "device-slot", StateDir: stateDir, Home: t.TempDir()}

	// 1. First grant -> fence = 1.
	pid := 7001
	l1, err := newMgr().Acquire(context.Background(), env, AcquireOptions{
		Owner: "alice", BindPID: &pid, TTL: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("acquire 1: %v", err)
	}
	if l1.Fence != 1 || !l1.Changed {
		t.Fatalf("first lease = %+v, want fence=1 changed=true", l1)
	}

	// 2. Renew keeps same lease_id and fence=1.
	rn, err := newMgr().Renew(context.Background(), env, RenewOptions{
		Serial: l1.Serial, Owner: "alice", LeaseID: l1.LeaseID, Fence: l1.Fence, TTL: 10 * time.Minute,
	})
	if err != nil || rn.Fence != 1 || rn.LeaseID != l1.LeaseID {
		t.Fatalf("renew = (%+v, %v)", rn, err)
	}

	// 3. Dead-owner auto-reap: kill PID 7001, a fresh Manager ("restart") acquires fence = 2!
	fProc.mu.Lock()
	fProc.alive[7001] = false
	fProc.mu.Unlock()

	l2, err := newMgr().Acquire(context.Background(), env, AcquireOptions{
		Owner: "bob", TTL: 2 * time.Minute,
	})
	if err != nil {
		t.Fatalf("acquire after dead PID: %v", err)
	}
	if l2.Fence != 2 || l2.Owner != "bob" {
		t.Fatalf("second lease after dead reap = %+v, want fence=2 owner=bob", l2)
	}

	// 4. TTL expiry auto-reap: advance clock past 2m -> fresh Manager acquires fence = 3!
	advance(3 * time.Minute)
	l3, err := newMgr().Acquire(context.Background(), env, AcquireOptions{
		Owner: "carol", TTL: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("acquire after expiry: %v", err)
	}
	if l3.Fence != 3 {
		t.Fatalf("third lease after expiry = %+v, want fence=3", l3)
	}

	// 5. Orderly release leaves no active lease, keeps persisted fence=3, next acquire gets fence=4.
	rel, err := newMgr().Release(context.Background(), env, ReleaseOptions{
		Serial: l3.Serial, Owner: "carol", LeaseID: l3.LeaseID, Fence: l3.Fence,
	})
	if err != nil || !rel.Released {
		t.Fatalf("release = (%+v, %v)", rel, err)
	}
	persisted, err := store.ReadFence(stateDir, l3.Serial)
	if err != nil || persisted != 3 {
		t.Fatalf("persisted fence after release = (%d, %v), want 3", persisted, err)
	}
	l4, err := newMgr().Acquire(context.Background(), env, AcquireOptions{
		Owner: "dave", TTL: 5 * time.Minute,
	})
	if err != nil || l4.Fence != 4 {
		t.Fatalf("fourth lease after release = (%+v, %v), want fence=4", l4, err)
	}
}

func TestTakeoverConcurrentRaceOldReleaseIgnoredAndOtherPrincipalRefused(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	fADB := &fakeADB{
		devices: map[string]adb.DeviceInfo{
			"emulator-5554": {Serial: "emulator-5554", State: "device", Props: map[string]string{"model": "Pixel"}},
		},
	}
	fProc := &fakeProc{alive: map[int]bool{}}
	mgr := &Manager{ADB: fADB, Proc: fProc, Now: func() time.Time { return now }}
	env := RuntimeEnv{Program: "device-slot", StateDir: stateDir, Home: t.TempDir()}

	// Principal "alice" acquires generation 1.
	gen1, err := mgr.Acquire(context.Background(), env, AcquireOptions{
		Serial: "emulator-5554", Owner: "alice", TTL: 15 * time.Minute,
	})
	if err != nil || gen1.Fence != 1 {
		t.Fatalf("initial lease = (%+v, %v)", gen1, err)
	}

	// Another principal "mallory" attempting takeover gets held_by_other and changes nothing.
	if _, err := mgr.Takeover(context.Background(), env, TakeoverOptions{
		Serial:       "emulator-5554",
		ReplaceLease: gen1.LeaseID,
		ReplaceFence: gen1.Fence,
		Owner:        "mallory",
		TTL:          15 * time.Minute,
	}); err == nil {
		t.Fatal("expected mallory takeover to fail")
	} else if e := envelope.As(err); e.Code != envelope.CodeHeldByOther || e.ExitStatus() != 5 {
		t.Fatalf("mallory takeover got %s/%d, want held_by_other/5", e.Code, e.ExitStatus())
	}

	// Two concurrent same-principal takeovers race for (gen1.LeaseID, gen1.Fence):
	// exactly ONE must win with fence=2 and the other must get superseded (exit 5).
	type outcome struct {
		res LeaseResult
		err error
	}
	start := make(chan struct{})
	results := make([]outcome, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			res, err := mgr.Takeover(context.Background(), env, TakeoverOptions{
				Serial:       "emulator-5554",
				ReplaceLease: gen1.LeaseID,
				ReplaceFence: gen1.Fence,
				Owner:        "alice",
				TTL:          15 * time.Minute,
			})
			results[idx] = outcome{res: res, err: err}
		}(i)
	}
	close(start)
	wg.Wait()

	var winner LeaseResult
	wins, superseded := 0, 0
	for _, o := range results {
		if o.err == nil {
			wins++
			winner = o.res
		} else if e := envelope.As(o.err); e.Code == envelope.CodeSuperseded && e.ExitStatus() == 5 {
			superseded++
		} else {
			t.Fatalf("unexpected takeover error: %v", o.err)
		}
	}
	if wins != 1 || superseded != 1 {
		t.Fatalf("concurrent takeover outcomes: wins=%d superseded=%d, want 1 and 1", wins, superseded)
	}
	if winner.Fence != 2 || winner.LeaseID == gen1.LeaseID || winner.ReplacedLeaseID != gen1.LeaseID || winner.ReplacedFence != 1 {
		t.Fatalf("unexpected winning takeover lease: %+v", winner)
	}

	// A late release from old generation (gen1) MUST change nothing!
	lateRel, err := mgr.Release(context.Background(), env, ReleaseOptions{
		Serial:  "emulator-5554",
		Owner:   "alice",
		LeaseID: gen1.LeaseID,
		Fence:   gen1.Fence,
	})
	if err != nil {
		t.Fatalf("late release returned error: %v", err)
	}
	if lateRel.Released || lateRel.Changed || !lateRel.Ignored {
		t.Fatalf("late old-generation release should be ignored no-op, got %+v", lateRel)
	}

	// A late renew from old generation (gen1) MUST fail with fence_mismatch!
	if _, err := mgr.Renew(context.Background(), env, RenewOptions{
		Serial: "emulator-5554", Owner: "alice", LeaseID: gen1.LeaseID, Fence: gen1.Fence, TTL: 10 * time.Minute,
	}); err == nil || envelope.As(err).Code != envelope.CodeFenceMismatch {
		t.Fatalf("late old-generation renew got %v, want fence_mismatch", err)
	}

	// Verify winner's lease is STILL active and intact on disk.
	live, err := store.ReadAndReapLeases(stateDir, now, fProc.Alive, false)
	if err != nil {
		t.Fatal(err)
	}
	cur, ok := live["emulator-5554"]
	if !ok || cur.LeaseID != winner.LeaseID || cur.Fence != 2 || cur.Owner != "alice" {
		t.Fatalf("winner lease was disturbed! got (%+v, %v), want %s/2", cur, ok, winner.LeaseID)
	}

	// Another principal trying to take over gen2 also gets held_by_other and leaves gen2 intact.
	if _, err := mgr.Takeover(context.Background(), env, TakeoverOptions{
		Serial:       "emulator-5554",
		ReplaceLease: winner.LeaseID,
		ReplaceFence: winner.Fence,
		Owner:        "intruder",
		TTL:          10 * time.Minute,
	}); err == nil || envelope.As(err).Code != envelope.CodeHeldByOther {
		t.Fatalf("intruder takeover got %v, want held_by_other", err)
	}
}

func TestExclusiveNewAcquireNeverAttachesToExistingLease(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	fADB := &fakeADB{
		devices: map[string]adb.DeviceInfo{
			"emulator-5554": {Serial: "emulator-5554", State: "device", Props: map[string]string{}},
		},
	}
	mgr := &Manager{ADB: fADB, Proc: &fakeProc{}, Now: func() time.Time { return now }}
	env := RuntimeEnv{Program: "device-slot", StateDir: stateDir, Home: t.TempDir()}

	if _, err := mgr.Acquire(context.Background(), env, AcquireOptions{Owner: "alice", TTL: 10 * time.Minute}); err != nil {
		t.Fatal(err)
	}
	// Normal Acquire by same owner idempotently re-enters (changed=false).
	reenter, err := mgr.Acquire(context.Background(), env, AcquireOptions{Owner: "alice", TTL: 10 * time.Minute})
	if err != nil || reenter.Changed {
		t.Fatalf("normal re-enter = (%+v, %v), want changed=false", reenter, err)
	}
	// ExclusiveNew Acquire (used by `exec`) MUST NOT attach; with only 1 slot it returns no_free_slot.
	if _, err := mgr.Acquire(context.Background(), env, AcquireOptions{Owner: "alice", TTL: 10 * time.Minute, ExclusiveNew: true}); err == nil || envelope.As(err).Code != envelope.CodeNoFreeSlot {
		t.Fatalf("ExclusiveNew acquire got %v, want no_free_slot", err)
	}
}

func TestLocalH5ProfileFailsClosed(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	fADB := &fakeADB{
		devices: map[string]adb.DeviceInfo{
			"emulator-5554": {Serial: "emulator-5554", State: "device", Props: map[string]string{}},
		},
	}
	mgr := &Manager{ADB: fADB, Proc: &fakeProc{}, Now: func() time.Time { return now }}
	env := RuntimeEnv{Program: "device-slot", StateDir: stateDir, Home: t.TempDir()}

	if _, err := mgr.Acquire(context.Background(), env, AcquireOptions{Owner: "alice", Profile: ProfileH5}); err == nil || envelope.As(err).Code != envelope.CodeCapabilityUnsupported {
		t.Fatalf("Acquire h5 got %v, want capability_unsupported", err)
	}
	if _, err := mgr.Takeover(context.Background(), env, TakeoverOptions{
		Serial: "emulator-5554", ReplaceLease: "sl-1", ReplaceFence: 1, Owner: "alice", Profile: ProfileH5,
	}); err == nil || envelope.As(err).Code != envelope.CodeCapabilityUnsupported {
		t.Fatalf("Takeover h5 got %v, want capability_unsupported", err)
	}
}

func TestLsPairsActiveLeaseWithItsOwnFenceWhenPersistedFenceAhead(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	fADB := &fakeADB{
		devices: map[string]adb.DeviceInfo{
			"emulator-5554": {Serial: "emulator-5554", State: "device", Props: map[string]string{}},
		},
	}
	mgr := &Manager{ADB: fADB, Proc: &fakeProc{}, Now: func() time.Time { return now }}
	env := RuntimeEnv{Program: "device-slot", StateDir: stateDir, Home: t.TempDir()}

	gen1, err := mgr.Acquire(context.Background(), env, AcquireOptions{Owner: "alice", TTL: 10 * time.Minute})
	if err != nil || gen1.Fence != 1 {
		t.Fatalf("acquire = (%+v, %v)", gen1, err)
	}
	// Simulate a failed write after BumpFence: persisted fence advances to 2 while lease stays gen 1.
	if bumped, err := store.BumpFence(stateDir, "emulator-5554", 1, now); err != nil || bumped != 2 {
		t.Fatalf("BumpFence = (%d, %v)", bumped, err)
	}

	ls, err := mgr.List(context.Background(), env, ListOptions{})
	if err != nil || len(ls.RawItems) != 1 {
		t.Fatalf("List = (%+v, %v)", ls, err)
	}
	it := ls.RawItems[0]
	if *it.LeaseID != gen1.LeaseID || it.Fence != 1 || it.PersistedFence != 2 {
		t.Fatalf("ls item = (lease=%v fence=%d persisted=%d), want (%s, 1, 2)", *it.LeaseID, it.Fence, it.PersistedFence, gen1.LeaseID)
	}
	// Takeover using the tuple reported by ls MUST succeed and jump above persisted fence (to 3).
	gen3, err := mgr.Takeover(context.Background(), env, TakeoverOptions{
		Serial: "emulator-5554", ReplaceLease: *it.LeaseID, ReplaceFence: it.Fence, Owner: "alice", TTL: 10 * time.Minute,
	})
	if err != nil || gen3.Fence != 3 {
		t.Fatalf("takeover from ls tuple = (%+v, %v), want fence=3", gen3, err)
	}
}

func TestCleanupPendingLifecycleAndScopedH5(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Date(2026, 12, 6, 2, 0, 0, 0, time.UTC)
	fADB := &fakeADB{
		devices: map[string]adb.DeviceInfo{
			"SLOT01": {Serial: "SLOT01", State: "device", Props: map[string]string{"model": "Pixel"}},
			"SLOT02": {Serial: "SLOT02", State: "device", Props: map[string]string{"model": "Pixel"}},
		},
	}
	fProc := &fakeProc{alive: map[int]bool{7001: true}}
	mgr := &Manager{ADB: fADB, Proc: fProc, Now: func() time.Time { return now }}
	env := RuntimeEnv{Program: "device-slot", StateDir: stateDir, Home: t.TempDir()}

	// Park SLOT01 as cleanup_pending.
	if err := mgr.MarkCleanupPending(context.Background(), stateDir, "SLOT01", "reverse list-forward failed"); err != nil {
		t.Fatalf("MarkCleanupPending: %v", err)
	}

	// List reports SLOT01 as absent:cleanup_pending even though ADB sees it online.
	ls, err := mgr.List(context.Background(), env, ListOptions{})
	if err != nil || len(ls.RawItems) != 2 {
		t.Fatalf("List = (%+v, %v)", ls, err)
	}
	bySerial := map[string]SlotItem{}
	for _, it := range ls.RawItems {
		bySerial[it.Serial] = it
	}
	if bySerial["SLOT01"].State != string(StateAbsent) || bySerial["SLOT01"].Absent != AbsentCleanupPending {
		t.Fatalf("SLOT01 item = %+v, want state=absent absent=cleanup_pending", bySerial["SLOT01"])
	}
	if bySerial["SLOT02"].State != string(StateFree) {
		t.Fatalf("SLOT02 item = %+v, want state=free", bySerial["SLOT02"])
	}

	// Targeting SLOT01 explicitly fails with cleanup_pending.
	if _, err := mgr.Acquire(context.Background(), env, AcquireOptions{Serial: "SLOT01", Owner: "alice"}); err == nil || envelope.As(err).Code != envelope.CodeCleanupPending {
		t.Fatalf("Acquire(SLOT01) = %v, want cleanup_pending", err)
	}

	// Pool acquire skips parked SLOT01 and leases SLOT02; AllowScopedH5 allows profile=h5.
	got, err := mgr.Acquire(context.Background(), env, AcquireOptions{
		Owner:         "alice",
		Profile:       ProfileH5,
		AllowScopedH5: true,
		ExclusiveNew:  true,
		TTL:           5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("Acquire pool with AllowScopedH5: %v", err)
	}
	if got.Serial != "SLOT02" || got.Profile != string(ProfileH5) {
		t.Fatalf("Acquire pool got (%s, %s), want (SLOT02, h5)", got.Serial, got.Profile)
	}

	// Non-scoped Acquire with profile=h5 still fails closed with capability_unsupported.
	if _, err := mgr.Acquire(context.Background(), env, AcquireOptions{Owner: "bob", Profile: ProfileH5}); err == nil || envelope.As(err).Code != envelope.CodeCapabilityUnsupported {
		t.Fatalf("unscoped Acquire(h5) = %v, want capability_unsupported", err)
	}

	// Doctor surfaces SLOT01 in cleanup_pending_slots.
	doc, err := mgr.Doctor(context.Background(), env)
	if err != nil {
		t.Fatalf("Doctor: %v", err)
	}
	if len(doc.CleanupPendingSlots) != 1 || doc.CleanupPendingSlots[0] != "SLOT01" {
		t.Fatalf("Doctor CleanupPendingSlots = %v, want [SLOT01]", doc.CleanupPendingSlots)
	}

	// If SLOT02 is also parked while leased, takeover by another owner still returns held_by_other first,
	// and takeover by the same owner returns cleanup_pending.
	if err := mgr.MarkCleanupPending(context.Background(), stateDir, "SLOT02", "unconfirmed killforward"); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Takeover(context.Background(), env, TakeoverOptions{
		Serial: "SLOT02", ReplaceLease: got.LeaseID, ReplaceFence: got.Fence, Owner: "bob", TTL: time.Minute,
	}); err == nil || envelope.As(err).Code != envelope.CodeHeldByOther {
		t.Fatalf("Takeover by other principal = %v, want held_by_other", err)
	}
	if _, err := mgr.Takeover(context.Background(), env, TakeoverOptions{
		Serial: "SLOT02", ReplaceLease: got.LeaseID, ReplaceFence: got.Fence, Owner: "alice", TTL: time.Minute,
	}); err == nil || envelope.As(err).Code != envelope.CodeCleanupPending {
		t.Fatalf("Takeover on parked slot = %v, want cleanup_pending", err)
	}
}
