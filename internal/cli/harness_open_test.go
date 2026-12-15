package cli

import (
	"bufio"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/lend"
)

// TestHarnessAbandonedOpenNeverReachesDevice (v0.9.0 spec §11, review
// S2-3): a stock-protocol client asks the Caller's ADB socket for a shell
// service, the Host's upstream dial for it is held, and the client closes
// its socket before OKAY. After the dial is released, the service must
// never reach the device (zero admissions at the Host's device sink). A
// following open on the same lease is the positive control.
func TestHarnessAbandonedOpenNeverReachesDevice(t *testing.T) {
	for _, mode := range []lend.TransportMode{lend.TransportDirect, lend.TransportRelay} {
		t.Run(string(mode), func(t *testing.T) {
			sinks := newHXSinkLog()
			sc := hxScenario{
				Name: "open-" + string(mode), UDP: hxProfileLAN, Broker: hxProfileLAN, LAN: true,
				Rights: lend.RightsDebug, Transport: mode, Seed: hxSeed(0), Sinks: sinks,
			}
			sc.Exec = func(t *testing.T, hold borrowHoldInfo) {
				release := make(chan struct{})
				sinks.dialHold.Store(&release)
				// Send the service request without waiting for its OKAY.
				c, err := net.Dial("unix", strings.TrimPrefix(hold.ADBServerSocket, "localfilesystem:"))
				if err != nil {
					t.Fatal(err)
				}
				if err := adbproto.SendRequest(c, "host:transport:"+hold.Serial); err != nil {
					t.Fatal(err)
				}
				if err := adbproto.WriteMessage(c, hxPingService); err != nil {
					t.Fatal(err)
				}
				select {
				case <-sinks.dialEntered:
				case <-time.After(10 * time.Second):
					close(release)
					t.Fatal("the Host never dialed upstream for the held open")
				}
				_ = c.Close()
				time.Sleep(100 * time.Millisecond)
				sinks.dialHold.Store(nil)
				close(release)
				time.Sleep(500 * time.Millisecond)
				if n := sinks.admissionsOf(hxSinkCallerPing); n != 0 {
					t.Fatalf("abandoned open reached the device: %d %s admission(s) at the Host sink", n, hxPingService)
				}

				// Positive control: the next open is served.
				c2 := hxBulk(t, hold.ADBServerSocket, hold.Serial, hxPingService)
				defer c2.Close()
				_ = c2.SetDeadline(time.Now().Add(10 * time.Second))
				line, err := bufio.NewReader(c2).ReadString('\n')
				if err != nil || strings.TrimSpace(line) != "pong" {
					t.Fatalf("control open read %q, %v", line, err)
				}
				if n := sinks.admissionsOf(hxSinkCallerPing); n != 1 {
					t.Fatalf("control open admissions = %d, want 1", n)
				}
			}
			res := runHX(t, sc)
			if !res.Committed {
				t.Fatalf("lease never committed: %+v", res)
			}
		})
	}
}
