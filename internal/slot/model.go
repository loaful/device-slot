// Package slot implements the spec §3 unified slot/lease model and local
// Android and iOS leasing operations (list, acquire, renew, release,
// generation-named takeover, and doctor).
package slot

import "time"

// Platform identifies the mobile platform of a slot (spec §3).
type Platform string

const (
	PlatformAndroid Platform = "android"
	PlatformIOS     Platform = "ios"
)

// Kind identifies emulator, simulator, or physical hardware (spec §3).
type Kind string

const (
	KindEmulator  Kind = "emulator"
	KindSimulator Kind = "simulator"
	KindPhysical  Kind = "physical"
)

// Role identifies the device form-factor or role (spec §3).
type Role string

const (
	RolePhone    Role = "phone"
	RoleFold     Role = "fold"
	RoleTablet   Role = "tablet"
	RoleTV       Role = "tv"
	RolePhysical Role = "physical"
)

// State is the slot lifecycle state (spec §3).
type State string

const (
	StateFree     State = "free"
	StateLeased   State = "leased"
	StateDraining State = "draining"
	StateAbsent   State = "absent"
)

// AbsentReason explains why a slot is absent (spec §3).
type AbsentReason string

const (
	AbsentNone           AbsentReason = ""
	AbsentUnplugged      AbsentReason = "unplugged"
	AbsentOffline        AbsentReason = "offline"
	AbsentUnauthorized   AbsentReason = "unauthorized"
	AbsentBooting        AbsentReason = "booting"
	AbsentShutdown       AbsentReason = "shutdown"
	AbsentUnpaired       AbsentReason = "unpaired"
	AbsentCleanupPending AbsentReason = "cleanup_pending"
)

// TransportKind describes whether a lease is local or remote (spec §3).
type TransportKind string

const (
	TransportLocal  TransportKind = "local"
	TransportRemote TransportKind = "remote"
)

// Profile selects device capability scope (spec §3).
type Profile string

const (
	ProfileFull Profile = "full"
	ProfileH5   Profile = "h5"
)

// Cap names one slot capability (spec §3, §5, §6).
type Cap string

const (
	CapShell          Cap = "shell"
	CapSync           Cap = "sync"
	CapInstall        Cap = "install"
	CapForward        Cap = "forward"
	CapReverse        Cap = "reverse"
	CapDevTools       Cap = "devtools"
	CapLocalSimctl    Cap = "local_simctl"
	CapLocalDevicectl Cap = "local_devicectl"
)

// LocalAndroidCaps are the capabilities supported on a local Android slot.
var LocalAndroidCaps = []Cap{CapShell, CapSync, CapInstall, CapForward, CapReverse, CapDevTools}

// LocalIOSSimulatorCaps are the capabilities supported on a local iOS simulator slot.
var LocalIOSSimulatorCaps = []Cap{CapLocalSimctl}

// LocalIOSPhysicalCaps are the capabilities supported on a local physical iOS slot.
var LocalIOSPhysicalCaps = []Cap{CapLocalDevicectl}

// CapabilitiesFor returns the declared local capabilities for (platform, kind).
func CapabilitiesFor(platform Platform, kind string) []Cap {
	if platform == PlatformIOS {
		if kind == string(KindSimulator) {
			return append([]Cap(nil), LocalIOSSimulatorCaps...)
		}
		return append([]Cap(nil), LocalIOSPhysicalCaps...)
	}
	return append([]Cap(nil), LocalAndroidCaps...)
}

// SlotSpec describes a configured or autodiscovered local Android or iOS slot.
type SlotSpec struct {
	Platform    Platform
	Serial      string
	Role        string
	Kind        string
	AVD         string
	DeviceSet   string
	UDID        string
	Label       string
	OfflineHint string
	Backend     string
	Transport   TransportKind
}

// Lease is the domain representation of an active lease (spec §3).
type Lease struct {
	ID        string        `json:"id"`
	Slot      string        `json:"slot"`
	Principal string        `json:"principal"`
	PID       *int          `json:"pid"`
	Expires   time.Time     `json:"expires"`
	ExpiresAt string        `json:"expires_at"`
	Fence     uint64        `json:"fence"`
	Transport TransportKind `json:"transport"`
	Profile   Profile       `json:"profile"`
}

// Slot is the unified domain slot view (spec §3).
type Slot struct {
	ID           string       `json:"id"`
	Serial       string       `json:"serial"`
	Platform     Platform     `json:"platform"`
	Kind         Kind         `json:"kind"`
	Role         Role         `json:"role"`
	AVD          *string      `json:"avd"`
	DeviceSet    string       `json:"device_set,omitempty"`
	UDID         string       `json:"udid,omitempty"`
	Label        string       `json:"label"`
	Backend      string       `json:"backend"`
	Capabilities []Cap        `json:"capabilities"`
	ADBState     string       `json:"adb_state,omitempty"`
	DeviceState  string       `json:"device_state,omitempty"`
	State        State        `json:"state"`
	Absent       AbsentReason `json:"absent,omitempty"`
	Lease        *Lease       `json:"lease,omitempty"`
	Fence        uint64       `json:"fence"`
}

// DefaultTTL and bounds match adb-slot (30m default, 4h max) and §8.3.
const (
	DefaultTTL = 30 * time.Minute
	MinTTL     = 1 * time.Second
	MaxTTL     = 4 * time.Hour
	MaxWait    = 10 * time.Minute
)
