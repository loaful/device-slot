package tunnel_test

import (
	"context"
	"io"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbcap"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

// wantRightsOpCodes is the Caller-visible outcome of every remote op under
// every lend rights value, recorded on the S2 tip (v0.8.2 wire, before the
// typed-header dispatcher): the dispatcher's default-deny refusals must keep
// each code.
var wantRightsOpCodes = map[string]string{
	"debug/auth_webview_pid":    "ok",
	"debug/close_reverse":       "ok",
	"debug/device_features":     "ok",
	"debug/device_info":         "ok",
	"debug/getprop_model":       "ok",
	"debug/list_devtools":       "ok",
	"debug/list_reverse":        "ok",
	"debug/open_reverse":        "reverse_unsupported",
	"debug/open_screen":         "service_not_allowed",
	"debug/shell_id":            "internal",
	"info/auth_webview_pid":     "ok",
	"info/close_reverse":        "ok",
	"info/device_features":      "ok",
	"info/device_info":          "ok",
	"info/getprop_model":        "ok",
	"info/list_devtools":        "ok",
	"info/list_reverse":         "ok",
	"info/open_reverse":         "reverse_unsupported",
	"info/open_screen":          "service_not_allowed",
	"info/shell_id":             "service_not_allowed",
	"interact/auth_webview_pid": "ok",
	"interact/close_reverse":    "ok",
	"interact/device_features":  "service_not_allowed",
	"interact/device_info":      "service_not_allowed",
	"interact/getprop_model":    "service_not_allowed",
	"interact/list_devtools":    "ok",
	"interact/list_reverse":     "ok",
	"interact/open_reverse":     "reverse_unsupported",
	"interact/open_screen":      "service_not_allowed",
	"interact/shell_id":         "service_not_allowed",
	"view/auth_webview_pid":     "ok",
	"view/close_reverse":        "ok",
	"view/device_features":      "service_not_allowed",
	"view/device_info":          "service_not_allowed",
	"view/getprop_model":        "service_not_allowed",
	"view/list_devtools":        "ok",
	"view/list_reverse":         "ok",
	"view/open_reverse":         "reverse_unsupported",
	"view/open_screen":          "service_not_allowed",
	"view/shell_id":             "service_not_allowed",
}

func rightsOpOutcome(err error) string {
	if err == nil {
		return "ok"
	}
	if _, ok := adbproto.IsServiceNotAllowed(err); ok {
		return "service_not_allowed"
	}
	return string(envelope.As(err).Code)
}

func TestRemoteOpCodesPerRights(t *testing.T) {
	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(bs.Handler())
	defer func() {
		_ = bs.Close(context.Background())
		ts.Close()
	}()
	brokerURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/slot"
	upstream := startLendTestUpstream(t, "USB-LEND-1", map[string]string{
		"ro.product.model":     "Pixel_Info",
		"ro.build.version.sdk": "35",
	})
	ops := []struct {
		name string
		run  func(ctx context.Context, rs *adbcap.RemoteSession) error
	}{
		{"device_features", func(ctx context.Context, rs *adbcap.RemoteSession) error {
			_, err := rs.DeviceFeatures(ctx)
			return err
		}},
		{"device_info", func(ctx context.Context, rs *adbcap.RemoteSession) error { _, err := rs.DeviceInfo(ctx); return err }},
		{"getprop_model", func(ctx context.Context, rs *adbcap.RemoteSession) error {
			st, err := rs.OpenService(ctx, "shell:getprop ro.product.model")
			if err == nil {
				_, _ = io.ReadAll(st)
				_ = st.Close()
			}
			return err
		}},
		{"shell_id", func(ctx context.Context, rs *adbcap.RemoteSession) error {
			st, err := rs.OpenService(ctx, "shell:id")
			if err == nil {
				_ = st.Close()
			}
			return err
		}},
		{"open_reverse", func(ctx context.Context, rs *adbcap.RemoteSession) error {
			return rs.OpenReverse(ctx, 8080, func(c io.ReadWriteCloser) { _ = c.Close() })
		}},
		{"list_reverse", func(ctx context.Context, rs *adbcap.RemoteSession) error { _, err := rs.ListReverse(ctx); return err }},
		{"close_reverse", func(ctx context.Context, rs *adbcap.RemoteSession) error { return rs.CloseReverse(ctx, 8081) }},
		{"list_devtools", func(ctx context.Context, rs *adbcap.RemoteSession) error {
			_, err := rs.ListDevToolsTargets(ctx)
			return err
		}},
		{"auth_webview_pid", func(ctx context.Context, rs *adbcap.RemoteSession) error {
			_, err := rs.AuthorizeWebViewPID(ctx, 4242)
			return err
		}},
		{"open_screen", func(ctx context.Context, rs *adbcap.RemoteSession) error {
			lane, err := rs.OpenScreen(ctx, tunnel.ScreenOpenRequest{})
			if err == nil {
				_ = lane.Close()
			}
			return err
		}},
	}
	got := map[string]string{}
	for _, rights := range []string{tunnel.LendRightsInfo, tunnel.LendRightsView, tunnel.LendRightsInteract, tunnel.LendRightsDebug} {
		for _, op := range ops {
			_, _, rs, _ := buildLendTunnelPair(t, rights, brokerURL, upstream.dialer(),
				tunnel.MuxConfig{}, tunnel.MuxConfig{},
				adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
				nil, nil, 2*time.Minute,
			)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			got[rights+"/"+op.name] = rightsOpOutcome(op.run(ctx, rs))
			cancel()
			_ = rs.Close()
		}
	}
	if os.Getenv("DEVICE_SLOT_RECORD_RIGHTS_CODES") != "" {
		keys := make([]string, 0, len(got))
		for k := range got {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			t.Logf("RECORD\t%q: %q,", k, got[k])
		}
		return
	}
	for k, want := range wantRightsOpCodes {
		if got[k] != want {
			t.Errorf("%s = %s, want %s", k, got[k], want)
		}
	}
	if len(got) != len(wantRightsOpCodes) {
		t.Errorf("ran %d cases, table has %d", len(got), len(wantRightsOpCodes))
	}
}
