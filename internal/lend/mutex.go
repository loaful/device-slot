package lend

import (
	"strings"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

// IsVirtualDevice reports whether a slot occupies the host as a virtual device
// (Android emulator or iOS simulator, v1.0.0 spec §3).
func IsVirtualDevice(kind, serial string) bool {
	return kind == tunnel.DeviceKindEmulator || kind == tunnel.DeviceKindSimulator || strings.HasPrefix(serial, "emulator-")
}

// IsRemoteLease reports whether rec is a remote lease (click-to-lend, share,
// or remote transport) rather than a local slot.Manager lease.
func IsRemoteLease(rec store.LeaseRecord) bool {
	return rec.Lend != nil || rec.Transport == "lend" || rec.Transport == "share" || rec.Transport == "remote"
}

// CheckVirtualDeviceMutex enforces the symmetric host-wide virtual-device mutex
// (v1.0.0 spec §3) over the unified live, cleanup_pending, and expired-scoped
// lease sets. Both picker preview (LOCK_SH) and slot reservation (LOCK_EX) call
// this exact predicate so preview and reservation always agree.
//
//   - M1: while ANY virtual occupancy exists on another slot (local OR remote;
//     live, expired-scoped, or cleanup_pending), refuse every new remote grant
//     for another device.
//   - M2 (default): a new remote grant of a virtual device is refused while
//     any other REMOTE lease (live, expired-scoped, or remote cleanup_pending)
//     exists. A local lease on a physical device does not block a remote
//     virtual lend.
func CheckVirtualDeviceMutex(
	targetSerial, targetKind string,
	live map[string]store.LeaseRecord,
	effCleanup map[string]store.CleanupPendingRecord,
	expScoped []store.LeaseRecord,
) (blocked bool, conflictSerial string) {
	// M1: Any virtual occupancy on another slot (local or remote) blocks every
	// new remote grant.
	for s, rec := range live {
		if s == targetSerial {
			continue
		}
		if IsVirtualDevice(rec.Kind, s) {
			return true, s
		}
	}
	for _, rec := range expScoped {
		if rec.Serial == targetSerial {
			continue
		}
		if IsVirtualDevice(rec.Kind, rec.Serial) {
			return true, rec.Serial
		}
	}
	for s, cp := range effCleanup {
		if s == targetSerial {
			continue
		}
		if IsVirtualDevice(cp.Kind, s) {
			return true, s
		}
	}

	// M2 (default): A new remote grant of a virtual device is refused while
	// any other remote lease exists.
	if IsVirtualDevice(targetKind, targetSerial) {
		for s, rec := range live {
			if s == targetSerial {
				continue
			}
			if IsRemoteLease(rec) {
				return true, s
			}
		}
		for _, rec := range expScoped {
			if rec.Serial == targetSerial {
				continue
			}
			if IsRemoteLease(rec) {
				return true, rec.Serial
			}
		}
		for s, cp := range effCleanup {
			if s == targetSerial {
				continue
			}
			if cp.Remote {
				return true, s
			}
		}
	}
	return false, ""
}

// VirtualMutexError returns the canonical resource_locked error with detail
// reason virtual_device_exclusive (v1.0.0 spec §3). It carries zero device
// serials or UDIDs.
func VirtualMutexError() error {
	return envelope.New(
		envelope.CodeResourceLocked,
		"host virtual-device mutex active: another virtual or remote lease is in progress",
	).WithDetails(map[string]any{"reason": DenyReasonVirtualDeviceExclusive})
}

// IsVirtualMutexError reports whether err is a virtual_device_exclusive
// resource_locked refusal.
func IsVirtualMutexError(err error) bool {
	if err == nil {
		return false
	}
	ae := envelope.As(err)
	if ae.Code != envelope.CodeResourceLocked {
		return false
	}
	m, ok := ae.Details.(map[string]any)
	if !ok {
		return false
	}
	r, _ := m["reason"].(string)
	return r == DenyReasonVirtualDeviceExclusive
}

// WDAUnavailableError returns the canonical capability_unsupported error with
// detail reason wda_unavailable (v1.0.0 spec §2.3, §7).
func WDAUnavailableError() error {
	return envelope.New(
		envelope.CodeCapabilityUnsupported,
		"wda_unavailable: iOS screen access requires an eligible WDA setup on the provider",
	).WithDetails(map[string]any{"reason": DenyReasonWDAUnavailable})
}

// IsWDAUnavailableError reports whether err is a wda_unavailable refusal.
func IsWDAUnavailableError(err error) bool {
	if err == nil {
		return false
	}
	ae := envelope.As(err)
	if ae.Code != envelope.CodeCapabilityUnsupported {
		return false
	}
	m, ok := ae.Details.(map[string]any)
	if !ok {
		return false
	}
	r, _ := m["reason"].(string)
	return r == DenyReasonWDAUnavailable
}

// NoMatchingDeviceError returns the canonical not_found error with detail
// reason no_matching_device (v1.0.0 spec §2.3).
func NoMatchingDeviceError() error {
	return envelope.New(
		envelope.CodeNotFound,
		"no matching ready device available on host",
	).WithDetails(map[string]any{"reason": DenyReasonNoMatchingDevice})
}

// IsNoMatchingDeviceError reports whether err is a no_matching_device refusal.
func IsNoMatchingDeviceError(err error) bool {
	if err == nil {
		return false
	}
	ae := envelope.As(err)
	if ae.Code != envelope.CodeNotFound {
		return false
	}
	m, ok := ae.Details.(map[string]any)
	if !ok {
		return false
	}
	r, _ := m["reason"].(string)
	return r == DenyReasonNoMatchingDevice
}

// TransportIncompatibleError returns the canonical capability_unsupported error
// with closed detail reason transport_incompatible.
func TransportIncompatibleError() error {
	return envelope.New(
		envelope.CodeCapabilityUnsupported,
		"requested transport mode is incompatible with host transport policy",
	).WithDetails(map[string]any{"reason": DenyReasonTransportIncompatible})
}
