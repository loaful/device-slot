package cli_test

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/cli"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lock"
	"github.com/loaful/device-slot/internal/provider"
)

type failingADBClient struct {
	findErr      error
	devicesErr   error
	devices      map[string]adb.DeviceInfo
	devicesCalls *int
}

func (f failingADBClient) FindBinary(func(string) string, string) (string, error) {
	if f.findErr != nil {
		return "", f.findErr
	}
	return "/fake/adb", nil
}

func (f failingADBClient) Devices(context.Context, string, string) (map[string]adb.DeviceInfo, error) {
	if f.devicesCalls != nil {
		*f.devicesCalls++
	}
	if f.devicesErr != nil {
		return nil, f.devicesErr
	}
	return f.devices, nil
}

func (f failingADBClient) QueryEmulatorAVD(context.Context, string, string, string) string {
	return ""
}

func TestProviderServeCLIHygieneAndTruthfulDiscovery(t *testing.T) {
	// 1. Second `provider serve` refused via serve.lock BEFORE creating identity
	// or invoking adb discovery (S8).
	t.Run("second_serve_refused_by_serve_lock", func(t *testing.T) {
		state := shortCLIDir(t, "ds-srv-hyg1-")
		home := shortCLIDir(t, "ds-srv-hh1-")
		held, err := lock.TryAcquireServe(state)
		if err != nil {
			t.Fatal(err)
		}
		defer held.Release()

		var adbCalls int
		envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": state, "HOME": home}
		var outBuf bytes.Buffer
		code := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "provider", "serve", "--broker", "ws://127.0.0.1:9/slot", "--host", "should-not-exist"},
			Getenv:  func(k string) string { return envMap[k] },
			Environ: func() []string { return nil },
			Home:    home,
			Cwd:     home,
			ADB:     failingADBClient{devicesCalls: &adbCalls},
			Streams: envelope.Streams{In: strings.NewReader(""), Out: &outBuf, Err: &bytes.Buffer{}},
		})
		out := outBuf.String()
		if code != 5 {
			t.Fatalf("second provider serve exit %d, want 5: %s", code, out)
		}
		if r := decodeEnv(t, out); r.Error == nil || r.Error.Code != string(envelope.CodeResourceLocked) {
			t.Fatalf("second provider serve = %s, want resource_locked", out)
		}
		if adbCalls != 0 {
			t.Fatalf("refused second provider serve invoked adb Devices %d times, want 0", adbCalls)
		}
		if _, err := os.Stat(filepath.Join(state, "provider", "host_key.json")); !os.IsNotExist(err) {
			t.Fatalf("refused provider serve created host_key.json")
		}
	})

	// 2. Connectable lockless host.sock refused BEFORE invoking adb or creating
	// identity, and never unlinked.
	t.Run("connectable_lockless_host_sock_refused", func(t *testing.T) {
		state := shortCLIDir(t, "ds-srv-hyg2-")
		home := shortCLIDir(t, "ds-srv-hh2-")
		sock := provider.HostControlSocket(state)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				_ = c.Close()
			}
		}()

		var adbCalls int
		envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": state, "HOME": home}
		var outBuf bytes.Buffer
		code := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "provider", "serve", "--broker", "ws://127.0.0.1:9/slot", "--host", "should-not-exist"},
			Getenv:  func(k string) string { return envMap[k] },
			Environ: func() []string { return nil },
			Home:    home,
			Cwd:     home,
			ADB:     failingADBClient{devicesCalls: &adbCalls},
			Streams: envelope.Streams{In: strings.NewReader(""), Out: &outBuf, Err: &bytes.Buffer{}},
		})
		out := outBuf.String()
		if code != 5 {
			t.Fatalf("provider serve over live lockless host.sock exit %d, want 5: %s", code, out)
		}
		if r := decodeEnv(t, out); r.Error == nil || r.Error.Code != string(envelope.CodeResourceLocked) {
			t.Fatalf("got %s, want resource_locked", out)
		}
		if adbCalls != 0 {
			t.Fatalf("refused provider serve invoked adb Devices %d times, want 0", adbCalls)
		}
		if _, err := os.Stat(filepath.Join(state, "provider", "host_key.json")); !os.IsNotExist(err) {
			t.Fatalf("refused provider serve created host_key.json")
		}
		c, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatalf("live lockless host.sock was unlinked: %v", err)
		}
		_ = c.Close()
	})

	// 3. Discovery error surfaces warning instead of silently collapsing, while
	// keeping the v1 HostSlot JSON projection byte-compatible (S7).
	t.Run("truthful_discovery_error_and_v1_slot_projection", func(t *testing.T) {
		state := shortCLIDir(t, "ds-srv-hyg3-")
		home := shortCLIDir(t, "ds-srv-hh3-")
		envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": state, "HOME": home}

		var outBuf bytes.Buffer
		code := cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "provider", "serve", "--broker", "ws://127.0.0.1:8080/slot", "--dry-run"},
			Getenv:  func(k string) string { return envMap[k] },
			Environ: func() []string { return nil },
			Home:    home,
			Cwd:     home,
			ADB:     failingADBClient{devicesErr: envelope.New(envelope.CodeAdbUnavailable, "adb server crashed")},
			Streams: envelope.Streams{In: strings.NewReader(""), Out: &outBuf, Err: &bytes.Buffer{}},
		})
		if code != 0 {
			t.Fatalf("dry-run exit %d: %s", code, outBuf.String())
		}
		if !strings.Contains(outBuf.String(), "adb server crashed") {
			t.Fatalf("discovery error collapsed silently in output: %s", outBuf.String())
		}

		outBuf.Reset()
		code = cli.Execute(cli.BuildFor("device-slot"), cli.Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "provider", "serve", "--broker", "ws://127.0.0.1:8080/slot", "--dry-run"},
			Getenv:  func(k string) string { return envMap[k] },
			Environ: func() []string { return nil },
			Home:    home,
			Cwd:     home,
			ADB: failingADBClient{devices: map[string]adb.DeviceInfo{
				"emulator-5554": {Serial: "emulator-5554", State: "device", Props: map[string]string{"model": "Emu"}},
				"USB-UNAUTH":    {Serial: "USB-UNAUTH", State: "unauthorized", Props: map[string]string{"model": "Pixel_8"}},
				"USB-OK":        {Serial: "USB-OK", State: "device", Props: map[string]string{"model": "Pixel_9"}},
			}},
			Streams: envelope.Streams{In: strings.NewReader(""), Out: &outBuf, Err: &bytes.Buffer{}},
		})
		if code != 0 {
			t.Fatalf("dry-run unauthorized exit %d: %s", code, outBuf.String())
		}
		got := outBuf.String()
		if strings.Contains(got, "emulator-5554") {
			t.Fatalf("emulator leaked into physical Android slots: %s", got)
		}
		if strings.Contains(got, `"adb_state"`) || strings.Contains(got, `"label"`) {
			t.Fatalf("v1 HostSlot JSON drifted with lend-only fields: %s", got)
		}
		if !strings.Contains(got, `"serial":"USB-UNAUTH","platform":"android","kind":"physical","online":false`) {
			t.Fatalf("unauthorized slot not represented cleanly in v1 projection: %s", got)
		}
	})
}
