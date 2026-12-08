package provider

import (
	"net"

	"github.com/loaful/device-slot/internal/envelope"
)

// LeaseHandle is an opaque reference to one activated lease generation. Tests
// hold it across a release, renew, or replacement to replay that generation's
// late callbacks against its successor.
type LeaseHandle struct{ al *activeLease }

// Valid reports whether the handle refers to a lease generation.
func (h LeaseHandle) Valid() bool { return h.al != nil }

// ActiveLeaseForTest returns the generation currently active on serial.
func ActiveLeaseForTest(d *Daemon, serial string) LeaseHandle {
	d.mu.Lock()
	defer d.mu.Unlock()
	return LeaseHandle{al: d.active[serial]}
}

// FireLeaseEndedForTest replays the bridge-Done / transport-Done watcher
// callback of h's generation, as a late queued callback would.
func FireLeaseEndedForTest(d *Daemon, serial string, h LeaseHandle) {
	d.cleanupEndedLease(serial, h.al, envelope.CodeLeaseExpired)
}

// MarkCleanupPendingForTest replays the bridge OnCleanupPending callback of the
// (leaseID, fence) generation.
func MarkCleanupPendingForTest(d *Daemon, serial, leaseID string, fence uint64, detail string) error {
	return d.markCleanupPendingForLease(serial, leaseID, fence, detail)
}

// FireExpiryForTest replays one fire of h's expiry scheduler, as a timer
// callback queued before a renew or a replacement would.
func FireExpiryForTest(d *Daemon, serial string, h LeaseHandle) {
	snap := h.al.snapshot()
	d.expireLeaseIfDue(serial, h.al, snap.ticket.LeaseID, snap.ticket.Fence)
}

// SimulateCrashForTest models kernel FD closure on SIGKILL by closing the
// daemon's listening host.sock and releasing its lifetime serve.lock without
// revoking leases or removing persisted leases/<serial>.json records.
func SimulateCrashForTest(d *Daemon) {
	if d.ctlLn != nil {
		if ul, ok := d.ctlLn.(*net.UnixListener); ok {
			// Preserve the dead socket file on disk just as SIGKILL does.
			ul.SetUnlinkOnClose(false)
		}
		_ = d.ctlLn.Close()
		d.ctlLn = nil
	}
	if d.ownsServeLock && d.serveLock != nil {
		_ = d.serveLock.Release()
		d.serveLock = nil
	}
}
