package adbproto

import (
	"context"
	"testing"
)

func TestEmptyAndUnknownProfileFailClosed(t *testing.T) {
	ctx := context.Background()
	for _, prof := range []Profile{"", "debug", "admin", "unknown"} {
		if ValidProfile(prof) {
			t.Fatalf("ValidProfile(%q) = true, want false", prof)
		}
		pol := Policy{Profile: prof, AllowForward: true, AllowReverse: true}
		for _, svc := range []string{
			"shell:echo hi",
			"shell:getprop ro.product.model",
			"sync:",
			"localabstract:chrome_devtools_remote",
		} {
			err := pol.AuthorizeDeviceService(ctx, svc)
			if _, ok := IsServiceNotAllowed(err); !ok {
				t.Errorf("profile %q allowed or non-SNA error on %q: %v", prof, svc, err)
			}
		}
	}
}

func TestInfoPolicyAllowsOnlyFixedStaticProps(t *testing.T) {
	ctx := context.Background()
	pol := InfoPolicy()
	if pol.AllowForward || pol.AllowReverse || pol.AllowChromeDevTools || !pol.DenyDevTools {
		t.Fatalf("InfoPolicy leaked capabilities: %+v", pol)
	}

	for _, key := range InfoPropKeys {
		for _, prefix := range []string{"shell:getprop ", "exec:getprop "} {
			svc := prefix + key
			gotKey, ok := CanonicalInfoProp(svc)
			if !ok || gotKey != key {
				t.Errorf("CanonicalInfoProp(%q) = (%q, %v), want (%q, true)", svc, gotKey, ok, key)
			}
			if err := pol.AuthorizeDeviceService(ctx, svc); err != nil {
				t.Errorf("InfoPolicy refused allowed prop %q: %v", svc, err)
			}
		}
	}

	refused := []string{
		"shell:id",
		"shell:getprop",
		"shell:getprop ",
		"shell:getprop ro.serialno",
		"shell:getprop ro.product.model; id",
		"shell:getprop ro.product.model && id",
		"shell:getprop ro.product.model\nid",
		"shell:getprop  ro.product.model",
		"shell,v2,TERM=dumb:getprop ro.product.model",
		"exec:id",
		"sync:",
		"abb:package\x00list",
		"tcp:8080",
		"jdwp",
		"jdwp:1234",
		"localabstract:chrome_devtools_remote",
		"localabstract:webview_devtools_remote_4242",
		"reverse:list-forward",
	}
	for _, svc := range refused {
		if _, ok := CanonicalInfoProp(svc); ok {
			t.Errorf("CanonicalInfoProp unexpectedly accepted %q", svc)
		}
		err := pol.AuthorizeDeviceService(ctx, svc)
		sna, ok := IsServiceNotAllowed(err)
		if !ok || sna.Service != svc {
			t.Errorf("InfoPolicy(%q) = %v, want ServiceNotAllowedError", svc, err)
		}
	}
}
