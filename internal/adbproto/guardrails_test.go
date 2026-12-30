package adbproto

import (
	"context"
	"strings"
	"testing"
)

func TestIsUnboundedLogcatService(t *testing.T) {
	cases := []struct {
		name    string
		service string
		want    bool
	}{
		// Unbounded streaming invocations (must be rejected on remote leases).
		{name: "bare shell logcat", service: "shell:logcat", want: true},
		{name: "stock adb logcat v2", service: `shell,v2,TERM=xterm-256color,raw:export ANDROID_LOG_TAGS=""; exec logcat`, want: true},
		{name: "stock adb logcat format space", service: `shell,v2,raw:export ANDROID_LOG_TAGS=""; exec logcat -v time`, want: true},
		{name: "attached format threadtime must not match -t/-h/-d/-m", service: "shell:logcat -vthreadtime", want: true},
		{name: "attached buffer crash must not match -c", service: "shell:logcat -bcrash", want: true},
		{name: "attached buffer default must not match -d", service: "shell:logcat -bdefault", want: true},
		{name: "uppercase -T streams after recent lines", service: "shell:logcat -T 50", want: true},
		{name: "uppercase -T attached", service: "shell:logcat -T50", want: true},
		{name: "-d consumed as value of -v", service: "shell:logcat -v -d", want: true},
		{name: "sh -c nested logcat", service: "shell:sh -c 'logcat -v brief'", want: true},
		{name: "chained pipeline logcat", service: "shell:echo start; logcat | grep MyTag", want: true},
		{name: "env and absolute path", service: "shell:env FOO=1 /system/bin/logcat", want: true},
		{name: "timeout zero is unbounded", service: "shell:timeout 0 logcat", want: true},
		{name: "timeout 0s is unbounded", service: "shell:timeout 0s logcat", want: true},
		{name: "exec logcat", service: "exec:logcat", want: true},

		// Bounded invocations (must be allowed).
		{name: "dump -d", service: "shell:logcat -d", want: false},
		{name: "stock adb logcat -d quoted", service: `shell,v2,raw:export ANDROID_LOG_TAGS=""; exec logcat '-d'`, want: false},
		{name: "dump --dump", service: "shell:logcat --dump", want: false},
		{name: "tail -t space", service: "shell:logcat -t 100", want: false},
		{name: "tail -t attached", service: "shell:logcat -t50", want: false},
		{name: "max count -m", service: "shell:logcat -m 20", want: false},
		{name: "max count long", service: "shell:logcat --max-count=10", want: false},
		{name: "clear -c", service: "shell:logcat -c", want: false},
		{name: "buffer size -g", service: "shell:logcat -g", want: false},
		{name: "set buffer size -G", service: "shell:logcat -G 16M", want: false},
		{name: "stats -S", service: "shell:logcat -S", want: false},
		{name: "help -h", service: "shell:logcat -h", want: false},
		{name: "version", service: "shell:logcat --version", want: false},
		{name: "-T combined with -d", service: "shell:logcat -T 50 -d", want: false},
		{name: "--last with -d", service: "shell:logcat --last -d", want: false},
		{name: "--dividers with -d", service: "shell:logcat --dividers -d", want: false},
		{name: "timeout bounded seconds", service: "shell:timeout 5 logcat", want: false},
		{name: "timeout with signal flag", service: "shell:timeout -s INT 10s logcat -v threadtime", want: false},
		{name: "echo logcat is not logcat", service: "shell:echo logcat", want: false},
		{name: "interactive shell", service: "shell:", want: false},
		{name: "non-shell service", service: "sync:", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsUnboundedLogcatService(tc.service); got != tc.want {
				t.Fatalf("IsUnboundedLogcatService(%q) = %v, want %v", tc.service, got, tc.want)
			}
		})
	}
}

func TestAuthorizeDeviceServiceLogcatGuard(t *testing.T) {
	ctx := context.Background()
	remote := Policy{Profile: ProfileFull, DenyUnboundedLogcat: true}
	local := Policy{Profile: ProfileFull, DenyUnboundedLogcat: false}

	unbounded := `shell,v2,raw:export ANDROID_LOG_TAGS=""; exec logcat`
	bounded := `shell,v2,raw:export ANDROID_LOG_TAGS=""; exec logcat -d`

	err := remote.AuthorizeDeviceService(ctx, unbounded)
	if err == nil {
		t.Fatalf("expected remote policy to refuse unbounded logcat")
	}
	sna, ok := IsServiceNotAllowed(err)
	if !ok {
		t.Fatalf("expected ServiceNotAllowedError, got %T: %v", err, err)
	}
	if !strings.Contains(sna.Reason, "-d") || !strings.Contains(sna.Reason, "timeout") {
		t.Fatalf("expected actionable bounding hint in reason, got %q", sna.Reason)
	}

	if err := remote.AuthorizeDeviceService(ctx, bounded); err != nil {
		t.Fatalf("expected bounded logcat -d to be allowed, got: %v", err)
	}
	if err := local.AuthorizeDeviceService(ctx, unbounded); err != nil {
		t.Fatalf("expected local policy (DenyUnboundedLogcat=false) to allow logcat, got: %v", err)
	}
}

func TestIsPackageInstallAndShellV2Detection(t *testing.T) {
	installCases := []struct {
		service string
		install bool
		v2      bool
	}{
		{"abb_exec:package\x00install\x00-S\x001024", true, false},
		{"abb:package\x00install-commit\x0042", true, true},
		{"abb_exec:package\x00list\x00packages", false, false},
		{"shell:pm install -r /data/local/tmp/app.apk", true, false},
		{"shell,v2,raw:pm install /data/local/tmp/app.apk", true, true},
		{"shell,v2,raw:cmd package install-write 10 base.apk", true, true},
		{"exec:sh -c 'pm install /tmp/a.apk'", true, false},
		{"shell:echo pm install", false, false},
		{"shell,raw:pm list packages", false, false},
	}

	for _, tc := range installCases {
		if got := IsPackageInstallService(tc.service); got != tc.install {
			t.Errorf("IsPackageInstallService(%q) = %v, want %v", tc.service, got, tc.install)
		}
		if got := IsShellV2FramedService(tc.service); got != tc.v2 {
			t.Errorf("IsShellV2FramedService(%q) = %v, want %v", tc.service, got, tc.v2)
		}
	}
}
