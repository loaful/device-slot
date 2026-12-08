package adbproto

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

func TestWireRoundTripAndNULPreservation(t *testing.T) {
	var buf bytes.Buffer
	abbReq := "abb_exec:package\x00install\x00-r\x00-t\x00-S\x00150000000"
	if err := WriteMessage(&buf, abbReq); err != nil {
		t.Fatalf("WriteMessage: %v", err)
	}
	got, err := ReadMessage(&buf)
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	if got != abbReq {
		t.Fatalf("round-trip mismatch: got %q, want %q", got, abbReq)
	}

	buf.Reset()
	if err := WriteOKAYTransport(&buf, 0x0102030405060708); err != nil {
		t.Fatalf("WriteOKAYTransport: %v", err)
	}
	tid, err := ReadOKAYTransport(&buf)
	if err != nil || tid != 0x0102030405060708 {
		t.Fatalf("ReadOKAYTransport = (%#x, %v)", tid, err)
	}

	buf.Reset()
	refusal := &ServiceNotAllowedError{Service: "root:", Reason: "forbidden"}
	if err := WriteServiceNotAllowed(&buf, refusal); err != nil {
		t.Fatalf("WriteServiceNotAllowed: %v", err)
	}
	err = ReadStatus(&buf)
	var wf *WireFailError
	if !errors.As(err, &wf) {
		t.Fatalf("expected WireFailError, got %v", err)
	}
	if wf.Message != "service_not_allowed: root:" {
		t.Fatalf("wire fail message = %q, want %q", wf.Message, "service_not_allowed: root:")
	}

	// Oversized / malformed hex headers must fail loudly without panic.
	for _, bad := range []string{"zzzz", "00-1", "10001"} {
		if _, err := ReadMessage(strings.NewReader(bad)); err == nil {
			t.Errorf("ReadMessage(%q) unexpectedly succeeded", bad)
		}
	}
}

func TestIntersectFeaturesDropsUnsupportedAndRemountShell(t *testing.T) {
	got := IntersectFeatures([]string{
		"shell_v2",
		"remount_shell",
		"sendrecv_v2_zstd",
		"sendrecv_v2",
		"abb_exec",
		"abb",
		"apex",
		"stat_v2",
	})
	want := []string{"shell_v2", "stat_v2", "abb", "abb_exec", "sendrecv_v2"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("IntersectFeatures = %v, want %v", got, want)
	}
	if len(IntersectFeatures(nil)) != 0 {
		t.Fatalf("empty device features must return empty intersection")
	}
}

func TestClassifyHostServiceAllowAndRefuseMatrix(t *testing.T) {
	const serial = "USB0001"
	pol := FullPolicy()

	allowed := []struct {
		svc  string
		kind HostRequestKind
	}{
		{"host:version", HostVersion},
		{"host:devices", HostDevices},
		{"host:devices-l", HostDevicesLong},
		{"host:track-devices", HostTrackDevices},
		{"host:features", HostFeatures},
		{"host:host-features", HostFeatures},
		{"host-serial:USB0001:features", HostFeatures},
		{"host-serial:USB0001:get-state", HostGetState},
		{"host-serial:USB0001:get-serialno", HostGetSerialNo},
		{"host-serial:USB0001:wait-for-any-device", HostWaitForAnyDevice},
		{"host:tport:serial:USB0001", HostTransportSerial},
		{"host:tport:any", HostTransportSerial},
		{"host:transport:USB0001", HostTransportLegacy},
		{"host:transport-any", HostTransportLegacy},
		{"host:list-forward", HostListForward},
		{"host-serial:USB0001:list-forward", HostListForward},
		{"host:forward:tcp:0;tcp:8080", HostForward},
		{"host:forward:norebind:tcp:9000;localabstract:chrome_devtools_remote", HostForward},
		{"host:killforward:tcp:9000", HostKillForward},
		{"host:killforward-all", HostKillForwardAll},
		{"host-serial:USB0001:forward:tcp:0;tcp:8080", HostForward},
		{"host-serial:USB0001:killforward:tcp:9000", HostKillForward},
		{"host-serial:USB0001:killforward-all", HostKillForwardAll},
	}
	for _, tc := range allowed {
		req, err := pol.ClassifyHostService(tc.svc, serial)
		if err != nil {
			t.Errorf("ClassifyHostService(%q) failed: %v", tc.svc, err)
			continue
		}
		if req.Kind != tc.kind {
			t.Errorf("ClassifyHostService(%q).Kind = %v, want %v", tc.svc, req.Kind, tc.kind)
		}
	}

	refused := []string{
		"",
		"host:kill",
		"host:connect:127.0.0.1:5555",
		"host:disconnect:",
		"host:disconnect:127.0.0.1:5555",
		"host:pair:123456:127.0.0.1:5555",
		"host:mdns:services",
		"host:mdns:check",
		"host:reconnect",
		"host-serial:USB0001:reconnect",
		"host-serial:OTHER:get-state",
		"host-serial:OTHER:features",
		"host-serial:OTHER:get-serialno",
		"host-serial:OTHER:wait-for-any-device",
		"host-serial:OTHER:list-forward",
		"host-serial:OTHER:forward:tcp:0;tcp:8080",
		"host:tport:serial:OTHER",
		"host:transport:OTHER",
		"host:track-devices-l",
		"host:track-devices:OTHER",
		"host:attach",
		"host:forward:localfilesystem:/tmp/x;tcp:8080",
		"host:unknown",
	}
	for _, svc := range refused {
		_, err := pol.ClassifyHostService(svc, serial)
		sna, ok := IsServiceNotAllowed(err)
		if !ok {
			t.Errorf("ClassifyHostService(%q) = %v, want ServiceNotAllowedError", svc, err)
			continue
		}
		if sna.Service != svc {
			t.Errorf("ServiceNotAllowedError.Service = %q, want exact %q", sna.Service, svc)
		}
	}

	// When AllowForward is false, host:forward:* and host:killforward* must fail closed.
	noFwd := FullPolicy()
	noFwd.AllowForward = false
	for _, svc := range []string{"host:forward:tcp:0;tcp:8080", "host:killforward:tcp:8080", "host:killforward-all"} {
		if _, err := noFwd.ClassifyHostService(svc, serial); err == nil {
			t.Errorf("expected %q refused when AllowForward=false", svc)
		}
	}
}

func TestAuthorizeDeviceServiceMatrixFullAndH5(t *testing.T) {
	ctx := context.Background()
	full := FullPolicy()
	h5 := H5Policy(func(_ context.Context, pid int) (bool, error) {
		return pid == 4242, nil
	}, false)
	h5DedicatedChrome := H5Policy(func(_ context.Context, pid int) (bool, error) {
		return pid == 4242, nil
	}, true)
	denyDevTools := FullPolicy()
	denyDevTools.DenyDevTools = true

	fullOnly := []string{
		"shell:echo hi",
		"shell,v2,TERM=xterm-256color,raw:echo hi",
		"shell,v2,TERM=dumb:export ANDROID_LOG_TAGS=''; exec logcat '-d'",
		"exec:echo hi",
		"abb:settings\x00get\x00global\x00enable_adb_incremental_install_default",
		"abb_exec:settings\x00get\x00global\x00enable_adb_incremental_install_default",
		"abb_exec:package\x00install\x00-r\x00-t\x00-S\x001234",
		"sync:",
		"tcp:8080",
		"tcp:1",
		"tcp:65535",
		"jdwp",
		"jdwp:1234",
	}
	for _, svc := range fullOnly {
		if err := full.AuthorizeDeviceService(ctx, svc); err != nil {
			t.Errorf("full refused allowed service %q: %v", svc, err)
		}
		err := h5.AuthorizeDeviceService(ctx, svc)
		sna, ok := IsServiceNotAllowed(err)
		if !ok || sna.Service != svc {
			t.Errorf("h5 AuthorizeDeviceService(%q) = %v, want exact ServiceNotAllowedError", svc, err)
		}
	}

	// DevTools rules across full, h5, h5 dedicated Chrome, and DenyDevTools.
	if err := full.AuthorizeDeviceService(ctx, "localabstract:chrome_devtools_remote"); err != nil {
		t.Errorf("full refused chrome_devtools_remote: %v", err)
	}
	if err := full.AuthorizeDeviceService(ctx, "localabstract:webview_devtools_remote_9999"); err != nil {
		t.Errorf("full refused webview_devtools_remote_9999: %v", err)
	}
	if err := h5.AuthorizeDeviceService(ctx, "localabstract:webview_devtools_remote_4242"); err != nil {
		t.Errorf("h5 refused enrolled webview pid 4242: %v", err)
	}
	if err := h5.AuthorizeDeviceService(ctx, "localabstract:webview_devtools_remote_9999"); err == nil {
		t.Errorf("h5 allowed non-enrolled webview pid 9999")
	}
	if err := h5.AuthorizeDeviceService(ctx, "localabstract:chrome_devtools_remote"); err == nil {
		t.Errorf("h5 allowed chrome_devtools_remote without dedicated profile")
	}
	if err := h5DedicatedChrome.AuthorizeDeviceService(ctx, "localabstract:chrome_devtools_remote"); err != nil {
		t.Errorf("h5 dedicated profile refused chrome_devtools_remote: %v", err)
	}
	for _, dt := range []string{"localabstract:chrome_devtools_remote", "localabstract:webview_devtools_remote_4242"} {
		if err := denyDevTools.AuthorizeDeviceService(ctx, dt); err == nil {
			t.Errorf("DenyDevTools allowed %q", dt)
		}
	}

	// Always refused on EVERY profile (spec §5.1).
	alwaysRefused := []string{
		"",
		"localabstract:other_socket",
		"localabstract:scrcpy",
		"localabstract:scrcpy_12345678",
		"localabstract:scrcpy_00000001",
		"localabstract:webview_devtools_remote_",
		"localabstract:webview_devtools_remote_0",
		"localabstract:webview_devtools_remote_0123",
		"localabstract:webview_devtools_remote_12345678",
		"localabstract:webview_devtools_remote_4242_extra",
		"localabstract:chrome_devtools_remote_2",
		"localreserved:foo",
		"localfilesystem:/data/local/tmp/sock",
		"dev:/dev/null",
		"vsock:2:5555",
		"host:forward:tcp:9000;tcp:8080",
		"host:killforward:tcp:9000",
		"host:killforward-all",
		"host:attach",
		"reverse:forward:tcp:8080;tcp:3000",
		"reverse:killforward:tcp:8080",
		"reverse:list-forward",
		"root:",
		"unroot:",
		"remount:",
		"remount",
		"reboot:",
		"reboot:bootloader",
		"usb:",
		"tcpip:5555",
		"sideload:100",
		"sideload-host:100:65536",
		"emu:kill",
		"shell",
		"shell,:echo hi",
		"shell:echo\x00hi",
		"abb:",
		"abb_exec:",
		"abb_exec:\x00package",
		"abb_exec:-bad\x00arg",
		"tcp:0",
		"tcp:65536",
		"tcp:08080",
		"tcp:abc",
		"jdwp:0",
		"jdwp:abc",
		"track-jdwp",
		"framebuffer:",
		"unrecognized:foo",
	}
	for _, pol := range []Policy{full, h5, h5DedicatedChrome} {
		for _, svc := range alwaysRefused {
			err := pol.AuthorizeDeviceService(ctx, svc)
			sna, ok := IsServiceNotAllowed(err)
			if !ok {
				t.Errorf("profile=%s AuthorizeDeviceService(%q) = %v, want ServiceNotAllowedError", pol.Profile, svc, err)
				continue
			}
			if sna.Service != svc {
				t.Errorf("ServiceNotAllowedError.Service = %q, want exact %q", sna.Service, svc)
			}
		}
	}
}

func TestParseReverseCommandBounds(t *testing.T) {
	cmd, err := ParseReverseCommand("reverse:forward:tcp:8080;tcp:3000")
	if err != nil || cmd.Kind != ReverseAdd || cmd.DevicePort != 8080 || cmd.WorkspacePort != 3000 || cmd.NoRebind {
		t.Fatalf("ParseReverseCommand valid add = (%+v, %v)", cmd, err)
	}
	cmd, err = ParseReverseCommand("reverse:forward:norebind:tcp:1024;tcp:65535")
	if err != nil || cmd.Kind != ReverseAdd || !cmd.NoRebind || cmd.DevicePort != 1024 || cmd.WorkspacePort != 65535 {
		t.Fatalf("ParseReverseCommand norebind = (%+v, %v)", cmd, err)
	}
	cmd, err = ParseReverseCommand("reverse:killforward:tcp:8080")
	if err != nil || cmd.Kind != ReverseRemove || cmd.DevicePort != 8080 {
		t.Fatalf("ParseReverseCommand killforward = (%+v, %v)", cmd, err)
	}
	cmd, err = ParseReverseCommand("reverse:killforward-all")
	if err != nil || cmd.Kind != ReverseRemoveAll {
		t.Fatalf("ParseReverseCommand killforward-all = (%+v, %v)", cmd, err)
	}
	cmd, err = ParseReverseCommand("reverse:list-forward")
	if err != nil || cmd.Kind != ReverseList {
		t.Fatalf("ParseReverseCommand list-forward = (%+v, %v)", cmd, err)
	}

	invalid := []string{
		"reverse:forward:tcp:0;tcp:3000",
		"reverse:forward:tcp:1023;tcp:3000",
		"reverse:forward:tcp:65536;tcp:3000",
		"reverse:forward:tcp:8080;tcp:0",
		"reverse:forward:tcp:8080;tcp:localhost:3000",
		"reverse:forward:tcp:8080;tcp:127.0.0.1:3000",
		"reverse:forward:tcp:8080;localfilesystem:/tmp/a.sock",
		"reverse:forward:localabstract:foo;tcp:3000",
		"reverse:killforward:tcp:80",
		"reverse:killforward:localabstract:foo",
		"reverse:unknown",
	}
	for _, svc := range invalid {
		if _, err := ParseReverseCommand(svc); err == nil {
			t.Errorf("ParseReverseCommand(%q) unexpectedly succeeded", svc)
		}
	}
}

func TestScrcpySCIDValidationAndFormatting(t *testing.T) {
	if got, err := FormatScrcpyAbstractSocket(0x0123abcd); err != nil || got != "localabstract:scrcpy_0123abcd" {
		t.Fatalf("FormatScrcpyAbstractSocket valid = (%q, %v)", got, err)
	}
	for _, bad := range []uint32{0, 0x80000000, 0xffffffff} {
		if _, err := FormatScrcpyAbstractSocket(bad); err == nil {
			t.Errorf("FormatScrcpyAbstractSocket(0x%08x) unexpectedly succeeded", bad)
		}
	}
	if got, err := ParseScrcpySCID("00ff12ab"); err != nil || got != 0x00ff12ab {
		t.Fatalf("ParseScrcpySCID valid = (0x%08x, %v)", got, err)
	}
	for _, bad := range []string{"", "00000000", "80000000", "1234567", "123456789", "00FF12AB", "00zz12ab"} {
		if _, err := ParseScrcpySCID(bad); err == nil {
			t.Errorf("ParseScrcpySCID(%q) unexpectedly succeeded", bad)
		}
	}
}
