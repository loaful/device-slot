// Package adbcap is the Android ADB capability driver (v0.9.0 spec §4 Layer
// 3): the host- and caller-side ADB RPC operations, reverse handling, and the
// screen-open RPC carried over a Layer 2 tunnel session. internal/tunnel and
// internal/session never import it.
package adbcap

import (
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/tunnel"
)

// PolicyFor converts authorized ticket capabilities into an adbproto.Policy.
// Empty or unknown profiles are preserved as-is so downstream gates fail
// closed rather than promoting an empty profile to full.
func PolicyFor(c tunnel.Capabilities) adbproto.Policy {
	return adbproto.Policy{
		Profile:                   adbproto.Profile(c.Profile),
		AllowForward:              c.AllowForward,
		AllowReverse:              c.AllowReverse,
		AllowChromeDevTools:       c.AllowChromeDevTools,
		DenyDevTools:              c.DenyDevTools,
		DenyUnboundedLogcat:       true,
		InspectInstallRestriction: true,
	}
}
