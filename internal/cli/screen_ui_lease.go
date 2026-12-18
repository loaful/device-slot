package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/screenui"
	"github.com/loaful/device-slot/internal/slot"
	"github.com/loaful/device-slot/internal/store"
)

// screenUILeaseKind names how `screen ui` found the lease behind its socket.
const (
	screenUILeaseLocal  = "local"
	screenUILeaseBorrow = "borrow"
)

// screenUILease ties the bridged screen.sock to the lease that serves it, so
// the page can show the lease countdown and offer release. A socket with no
// provable lease binding gets none of this: the page shows no countdown and
// no release button.
type screenUILease struct {
	Kind    string `json:"kind"`
	LeaseID string `json:"lease_id"`
	Serial  string `json:"serial"`
	// Note says why release is not offered, when it is not.
	Note string `json:"note,omitempty"`

	borrowRights lend.Rights
	read         func() (screenui.Lease, bool)
	release      func(ctx context.Context) error
}

// screenUILeaseCandidate returns the lease id the user pointed at: --lease,
// the live lease of --serial/--slot, or DEVICE_SLOT_LEASE.
// explicit is true whenever any of those selectors was provided (even if
// malformed or unresolved), so bindScreenUILease never falls back to socket
// path inference when an explicit selector fails to resolve.
func screenUILeaseCandidate(env *registry.Env, in registry.Input, stateDir string) (leaseID string, explicit bool) {
	if id := in.Str("lease"); id != "" {
		return id, true
	}
	serial := in.Str("serial")
	if serial == "" {
		serial = in.Str("slot")
	}
	if serial != "" {
		if rec, ok, err := store.ReadLeaseRaw(stateDir, serial); err == nil && ok {
			return rec.LeaseID, true
		}
		return "", true
	}
	id, err := scopedLeaseFromEnv(env)
	if err != nil {
		return "", true
	}
	if id != "" {
		return id, true
	}
	return "", false
}

// findLocalLease returns the lease record whose id is leaseID.
func findLocalLease(stateDir, leaseID string) (store.LeaseRecord, bool) {
	entries, err := os.ReadDir(store.LeasesDir(stateDir))
	if err != nil {
		return store.LeaseRecord{}, false
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		rec, ok, rerr := store.ReadLeaseRaw(stateDir, strings.TrimSuffix(name, ".json"))
		if rerr == nil && ok && rec.LeaseID == leaseID {
			return rec, true
		}
	}
	return store.LeaseRecord{}, false
}

// resolveScreenUILease proves which lease serves sockPath. A local lease
// binds only its own `<state>/leases/<lease-id>/screen.sock`; a borrow --hold
// binds only the screen.sock its control socket reports. Anything else is
// unbound (nil).
func resolveScreenUILease(env *registry.Env, in registry.Input, sockPath string, rights screen.Rights) *screenUILease {
	lease := bindScreenUILease(env, in, sockPath)
	if lease != nil && lease.release != nil {
		switch {
		case rights == screen.RightsView:
			// view-rights sessions stay read-only in the page, release included.
			lease.release = nil
			lease.Note = "view-only session: release this lease from the CLI (release or borrow release)"
		case rights == "":
			// Booting before initial RecordHello: only keep browser release
			// when owner-private bctl proved non-view rights; otherwise fail closed.
			if lease.Kind == screenUILeaseBorrow && lease.borrowRights == lend.RightsView {
				lease.release = nil
				lease.Note = "view-only session: release this lease from the CLI (release or borrow release)"
			} else if lease.Kind != screenUILeaseBorrow || (lease.borrowRights != lend.RightsInteract && lease.borrowRights != lend.RightsDebug) {
				lease.release = nil
				lease.Note = "rights pending while screen is booting; release this lease from the CLI (release or borrow release)"
			}
		}
	}
	return lease
}

// leaseIDFromLocalSocketPath returns <id> when sockPath is exactly
// <state>/leases/<id>/screen.sock.
func leaseIDFromLocalSocketPath(stateDir, sockPath string) string {
	dir, name := filepath.Split(filepath.Clean(sockPath))
	if name != "screen.sock" {
		return ""
	}
	dir = filepath.Clean(dir)
	if filepath.Dir(dir) != filepath.Clean(store.LeasesDir(stateDir)) {
		return ""
	}
	return filepath.Base(dir)
}

// canonicalBorrowTmpPath normalizes only the OS `/tmp` symlink alias (e.g.
// macOS `/private/tmp` -> `/tmp`) when `/tmp` itself resolves to that target,
// without chasing any symlinks inside the borrow socket path.
func canonicalBorrowTmpPath(p string) string {
	p = filepath.Clean(p)
	realTmp, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		return p
	}
	realTmp = filepath.Clean(realTmp)
	if realTmp == "" || realTmp == "/tmp" {
		return p
	}
	prefix := realTmp + string(filepath.Separator)
	if rest, ok := strings.CutPrefix(p, prefix); ok {
		return filepath.Join("/tmp", rest)
	}
	return p
}

// leaseIDFromBorrowSocketPath returns <id> when sockPath matches a borrow
// session's ephemeral socket path `/tmp/ds-brw-<rand>/leases/<id>/screen.sock`
// (including the verified OS `/tmp` alias such as `/private/tmp` on macOS).
// The caller must still prove ownership through the hold's owner-private bctl
// socket before binding the lease.
func leaseIDFromBorrowSocketPath(sockPath string) string {
	dir, name := filepath.Split(canonicalBorrowTmpPath(sockPath))
	if name != "screen.sock" {
		return ""
	}
	leaseDir := filepath.Clean(dir)
	leaseID := filepath.Base(leaseDir)
	if leaseID == "" || leaseID == "." || leaseID == string(filepath.Separator) || sanitize.Check(sanitize.ID, leaseID) != "" {
		return ""
	}
	leasesDir := filepath.Dir(leaseDir)
	if filepath.Base(leasesDir) != "leases" {
		return ""
	}
	rootDir := filepath.Dir(leasesDir)
	rootBase := filepath.Base(rootDir)
	if !strings.HasPrefix(rootBase, "ds-brw-") || len(rootBase) <= len("ds-brw-") {
		return ""
	}
	if filepath.Dir(rootDir) != "/tmp" {
		return ""
	}
	return leaseID
}

func bindScreenUILease(env *registry.Env, in registry.Input, sockPath string) *screenUILease {
	stateDir, err := StateDir(env.Getenv, env.Home)
	if err != nil {
		return nil
	}
	sockPath = filepath.Clean(sockPath)
	leaseID, explicit := screenUILeaseCandidate(env, in, stateDir)
	if !explicit {
		// --socket (or DEVICE_SLOT_SCREEN_SOCKET) alone: a local lease's own
		// socket path or a borrow --hold's `/tmp/ds-brw-*` socket path names
		// its candidate lease; the same local/bctl proof and owner checks follow.
		leaseID = leaseIDFromLocalSocketPath(stateDir, sockPath)
		if leaseID == "" {
			leaseID = leaseIDFromBorrowSocketPath(sockPath)
		}
	}
	if leaseID == "" || sanitize.Check(sanitize.ID, leaseID) != "" {
		return nil
	}

	if sockPath == filepath.Join(store.LeaseSocketDir(stateDir, leaseID), "screen.sock") {
		if rec, ok := findLocalLease(stateDir, leaseID); ok {
			return localScreenUILease(env, in, stateDir, rec)
		}
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	st, err := requestBorrowControlStatus(ctx, stateDir, leaseID)
	cancel()
	if err != nil || st.ScreenSocket == "" || canonicalBorrowTmpPath(st.ScreenSocket) != canonicalBorrowTmpPath(sockPath) {
		return nil
	}
	expires := time.Unix(st.ExpiresUnix, 0)
	lease := &screenUILease{Kind: screenUILeaseBorrow, LeaseID: leaseID, Serial: st.Serial, borrowRights: st.Rights}
	// The link telemetry is live: re-read through the borrow --hold
	// control socket at most once per borrowLinkPoll, keeping the last
	// answer when a read fails.
	var (
		linkMu   sync.Mutex
		link     = st.Link
		linkRead = time.Now()
	)
	lease.read = func() (screenui.Lease, bool) {
		out := screenui.Lease{LeaseID: leaseID, Serial: st.Serial, ExpiresAt: expires, Note: lease.Note}
		linkMu.Lock()
		defer linkMu.Unlock()
		if time.Since(linkRead) >= borrowLinkPoll {
			linkRead = time.Now()
			rctx, rcancel := context.WithTimeout(context.Background(), borrowLinkPoll)
			if cur, err := requestBorrowControlStatus(rctx, stateDir, leaseID); err == nil {
				link = cur.Link
			}
			rcancel()
		}
		if link != nil {
			out.Link = screenLinkView(*link)
		}
		return out, true
	}
	lease.release = func(ctx context.Context) error {
		confirmed, err := requestBorrowControlRelease(ctx, stateDir, leaseID)
		if err != nil {
			return err
		}
		if !confirmed {
			return envelope.New(envelope.CodeCleanupPending, "borrow release of %s was sent but the owner did not confirm it", leaseID)
		}
		return nil
	}
	return lease
}

// borrowLinkPoll bounds how often the screen page re-reads a borrow
// lease's link telemetry over its control socket.
const borrowLinkPoll = time.Second

func localScreenUILease(env *registry.Env, in registry.Input, stateDir string, rec store.LeaseRecord) *screenUILease {
	lease := &screenUILease{Kind: screenUILeaseLocal, LeaseID: rec.LeaseID, Serial: rec.Serial}
	leaseID, serial, fence := rec.LeaseID, rec.Serial, rec.Fence
	lease.read = func() (screenui.Lease, bool) {
		cur, ok, err := store.ReadLeaseRaw(stateDir, serial)
		if err != nil || !ok || cur.LeaseID != leaseID || cur.Fence != fence {
			return screenui.Lease{}, false
		}
		out := screenui.Lease{LeaseID: leaseID, Serial: serial, Note: lease.Note}
		if cur.ExpiresEpoch > 0 {
			out.ExpiresAt = time.Unix(cur.ExpiresEpoch, 0)
		}
		return out, true
	}

	mgr, rt, err := managerFor(env)
	if err != nil {
		lease.Note = "release unavailable: " + envelope.As(err).Message
		return lease
	}
	owner, _, err := slot.ResolveOwnerAndPID(in.Str("owner"), nil, rt.Getenv, mgr.Proc)
	if err != nil {
		lease.Note = "release unavailable: " + envelope.As(err).Message
		return lease
	}
	if owner != rec.Owner {
		lease.Note = "lease is held by another owner; release it from the shell that holds it, or pass --owner"
		return lease
	}
	lease.release = func(ctx context.Context) error {
		res, err := mgr.Release(ctx, rt, slot.ReleaseOptions{
			Serial:  serial,
			Owner:   owner,
			LeaseID: leaseID,
			Fence:   fence,
		})
		if err != nil {
			return err
		}
		if !res.Released {
			return envelope.New(envelope.CodeFenceMismatch, "lease %s is no longer the current lease of %s", leaseID, serial)
		}
		return nil
	}
	return lease
}

// resolveScreenUISocket resolves the socket like the other screen verbs, then
// lets a lease id that is not a local lease (`--lease <borrow id>`, or
// DEVICE_SLOT_LEASE) find its borrow --hold screen.sock through the hold's
// owner-private control socket.
func resolveScreenUISocket(env *registry.Env, in registry.Input, verbPath []string) (string, error) {
	sockPath, err := resolveScreenSocket(env, in, verbPath)
	if err != nil || in.Str("socket") != "" {
		return sockPath, err
	}
	stateDir, serr := StateDir(env.Getenv, env.Home)
	if serr != nil {
		return sockPath, nil
	}
	leaseID := leaseIDFromLocalSocketPath(stateDir, sockPath)
	if leaseID == "" {
		return sockPath, nil
	}
	if _, lerr := os.Lstat(sockPath); !errors.Is(lerr, os.ErrNotExist) {
		return sockPath, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	st, berr := requestBorrowControlStatus(ctx, stateDir, leaseID)
	cancel()
	if berr != nil || st.ScreenSocket == "" || !filepath.IsAbs(st.ScreenSocket) || filepath.Base(filepath.Clean(st.ScreenSocket)) != "screen.sock" {
		return sockPath, nil
	}
	return filepath.Clean(st.ScreenSocket), nil
}
