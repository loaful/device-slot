package screen_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/tunnel"
)

// TestScreenBrowserLaneHarness serves the browser E2E's fake device through
// a real click-to-lend pair (relay carrier, Host capture parking, Caller
// RemoteProxy) instead of a local screen.sock server. Each time
// DEVICE_SLOT_SCREEN_HARNESS_CUT_FILE appears the harness removes it and
// drops the Caller's relay screen video lane with the ctl and data lanes
// alive, then reports the parking counters once the capture is reattached
// (DS_HARNESS_CUT=). Stdout lines match TestScreenBrowserHarness.
func TestScreenBrowserLaneHarness(t *testing.T) {
	if os.Getenv("DEVICE_SLOT_SCREEN_BROWSER_HARNESS") != "1" {
		t.Skip("set DEVICE_SLOT_SCREEN_BROWSER_HARNESS=1 to run the lane screen browser harness")
	}
	var outMu sync.Mutex
	emitLine := func(prefix string, v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			return
		}
		outMu.Lock()
		fmt.Printf("%s%s\n", prefix, raw)
		outMu.Unlock()
	}

	dev := screen.StartBrowserFakeUpstreamForTest(t, "fake-browser-lane", emitLine)
	killer := &laneKiller{}
	parking := screen.NewHostParking(30 * time.Second)
	pair := startScreenLendPairWithHandler(t, lend.RightsInteract, lend.TransportRelay, nil, 0, 0,
		tunnel.ScreenOpenRequest{}, killer.wrap, nil, screenPairParking{parking: parking, device: dev})

	w, h := screen.BrowserTestGeometry()
	emitLine("DS_HARNESS_READY=", map[string]any{
		"socket": pair.proxy.SocketPath(),
		"serial": dev.Serial(),
		"width":  w,
		"height": h,
		"rights": "interact",
	})

	cutFile := strings.TrimSpace(os.Getenv("DEVICE_SLOT_SCREEN_HARNESS_CUT_FILE"))
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	parentDead := make(chan struct{})
	if ppidStr := strings.TrimSpace(os.Getenv("DEVICE_SLOT_SCREEN_HARNESS_PPID")); ppidStr != "" {
		var ppid int
		if _, err := fmt.Sscanf(ppidStr, "%d", &ppid); err == nil && ppid > 1 {
			go func() {
				for range time.Tick(250 * time.Millisecond) {
					if syscall.Kill(ppid, 0) != nil {
						close(parentDead)
						return
					}
				}
			}()
		}
	}
	safety := time.NewTimer(120 * time.Second)
	defer safety.Stop()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	cuts := 0
	for {
		select {
		case <-sigCh:
			return
		case <-parentDead:
			return
		case <-safety.C:
			return
		case <-pair.remoteSess.Done():
			return
		case <-tick.C:
		}
		if cutFile == "" {
			continue
		}
		if _, err := os.Stat(cutFile); err != nil {
			continue
		}
		_ = os.Remove(cutFile)
		cuts++
		_, before := parking.Stats()
		killer.killLast(t)
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if _, resumes := parking.Stats(); resumes > before {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		starts, resumes := parking.Stats()
		emitLine("DS_HARNESS_CUT=", map[string]any{
			"cut":       cuts,
			"starts":    starts,
			"resumes":   resumes,
			"instances": dev.InstanceCount(),
			"lanes":     killer.dialed(),
		})
	}
}
