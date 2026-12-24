package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/screen"
)

// TestBorrowAsksForTheRelayPicture: with and without ADB beside the screen,
// the relay's picture follows the borrower's flags and is low without them;
// a direct one follows neither.
func TestBorrowAsksForTheRelayPicture(t *testing.T) {
	low := screen.EncoderOptions{MaxSize: 1024, MaxFPS: 20, VideoBitRate: 1_000_000}
	direct := screen.EncoderOptions{MaxSize: 1920, MaxFPS: 60, VideoBitRate: 8_000_000}
	for _, tc := range []struct {
		name string
		cfg  labConfig
		want screen.EncoderOptions
	}{
		{"relay", labConfig{Transport: lend.TransportRelay}, low},
		{"relay, screen only", labConfig{Transport: lend.TransportRelay, Rights: lend.RightsInteract}, low},
		{"relay, asked", labConfig{Transport: lend.TransportRelay, RelayFPS: 45, RelayBitRate: 1_500_000}, screen.EncoderOptions{MaxSize: 1024, MaxFPS: 45, VideoBitRate: 1_500_000}},
		{"relay, asked, screen only", labConfig{Transport: lend.TransportRelay, Rights: lend.RightsInteract, RelayFPS: 45, RelayBitRate: 1_500_000}, screen.EncoderOptions{MaxSize: 1024, MaxFPS: 45, VideoBitRate: 1_500_000}},
		{"direct", labConfig{}, direct},
		{"direct, asked", labConfig{RelayFPS: 45, RelayBitRate: 1_500_000}, direct},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.cfg.HighMotion = true // the lab asks for nothing by itself
			l := startLab(t, tc.cfg)
			v := l.watch()
			got := l.dev.asked()
			l.unwatch(v)
			if got != tc.want {
				t.Errorf("the phone was asked for %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestBorrowClaimAsksForTheRelayPicture is the same for a claimed offer.
func TestBorrowClaimAsksForTheRelayPicture(t *testing.T) {
	s := newOfferSandbox(t)
	s.adb = makeFakeADB(t, t.TempDir(), fakeADBOpts{devicesOutput: "List of devices attached\n" + labSerial + " device product:lab model:Lab_Phone device:lab transport_id:1\n"})
	dev := startLabDevice(t, &labDevice{encoder: labAlways})
	_, port, _ := strings.Cut(dev.ln.Addr().String(), ":")
	d := offerData(t, s.run(t, map[string]string{"DEVICE_SLOT_ADB_PORT": port}, "--json", "lend", "offer", "--platform", "android", "--kind", "physical"))

	callerState := shortCLIStateDir(t, "ds-clm-")
	if _, err := lend.SaveConfig(callerState, lend.Config{Version: 1, Brokers: []string{s.broker}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.deviceSlot, "--json", "borrow", "claim", "--hold", "--transport", "relay", "--no-stun", "--relay-max-fps", "45", "--relay-bit-rate", "1500000")
	cmd.Env = s.envList("", map[string]string{"DEVICE_SLOT_STATE_DIR": callerState})
	cmd.Stdin = strings.NewReader(d["claim_url"].(string) + "\n")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); _ = cmd.Wait() })
	var hold struct{ Data borrowHoldInfo }
	line, _ := bufio.NewReader(stdout).ReadString('\n')
	if err := json.Unmarshal([]byte(line), &hold); err != nil || hold.Data.DeviceSlotScreenSocket == "" {
		t.Fatalf("no screen: %q, %v", line, err)
	}
	c, err := screen.Dial(ctx, hold.Data.DeviceSlotScreenSocket)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if got, want := dev.asked(), (screen.EncoderOptions{MaxSize: 1024, MaxFPS: 45, VideoBitRate: 1_500_000}); got != want {
		t.Errorf("the phone was asked for %+v, want %+v", got, want)
	}
}
