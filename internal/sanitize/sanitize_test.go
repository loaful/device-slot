package sanitize

import (
	"testing"
	"time"
)

func TestHostileIDsRejected(t *testing.T) {
	hostile := []string{
		"",
		"-flag",
		".hidden",
		"..",
		"../../etc/passwd",
		"res_123?fields=secret",
		"res_123#frag",
		"res_123%2f..",
		"res_123\x07",
		"\x1b[31mred\x1b[0m",
		"\u202eevil",
		"\u2066isolate",
		"zero\u200bwidth",
		"two words",
		"foo';id;'",
		"a\\b",
		"a/b",
		"a\nb",
	}
	for _, payload := range hostile {
		if why := Check(ID, payload); why == "" {
			t.Errorf("Check(ID, %q) unexpectedly accepted", payload)
		}
		if why := Check(Fields, payload); why == "" {
			t.Errorf("Check(Fields, %q) unexpectedly accepted", payload)
		}
		if why := Check(Name, payload); why == "" {
			t.Errorf("Check(Name, %q) unexpectedly accepted", payload)
		}
	}
}

func TestValidIDsAccepted(t *testing.T) {
	valid := []string{
		"emulator-5554",
		"USB0001",
		"USB_XDG_1",
		"127.0.0.1:5555",
		"sl-a1b2c3d4",
		"agent@host:1",
		"worker+1",
	}
	for _, v := range valid {
		if why := Check(ID, v); why != "" {
			t.Errorf("Check(ID, %q) rejected: %s", v, why)
		}
	}
}

func TestParseDuration(t *testing.T) {
	cases := []struct {
		raw  string
		min  time.Duration
		max  time.Duration
		want time.Duration
		bad  bool
	}{
		{"60", time.Second, time.Hour, 60 * time.Second, false},
		{"0", 0, time.Minute, 0, false},
		{"0", time.Second, time.Minute, 0, true},
		{"10m", time.Second, time.Hour, 10 * time.Minute, false},
		{"10M", time.Second, time.Hour, 10 * time.Minute, false},
		{"500ms", 0, time.Minute, 500 * time.Millisecond, false},
		{"1h30m", time.Second, 4 * time.Hour, 90 * time.Minute, false},
		{"-5s", 0, time.Minute, 0, true},
		{"20m", time.Second, 10 * time.Minute, 0, true},
		{"not-a-dur", 0, time.Minute, 0, true},
	}
	for _, tc := range cases {
		got, err := ParseDuration(tc.raw, tc.min, tc.max)
		if tc.bad {
			if err == nil {
				t.Errorf("ParseDuration(%q) = %v, want error", tc.raw, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseDuration(%q) error: %v", tc.raw, err)
		} else if got != tc.want {
			t.Errorf("ParseDuration(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

func TestSanitizeEnvOwner(t *testing.T) {
	if got := SanitizeEnvOwner("block:01a2-ff"); got != "block:01a2-ff" {
		t.Fatalf("got %q", got)
	}
	if got := SanitizeEnvOwner("a/../b c"); got != "a___b_c" {
		t.Fatalf("got %q", got)
	}
	if got := SanitizeEnvOwner("---"); got != "" {
		t.Fatalf("expected empty for all dashes, got %q", got)
	}
}

func TestPlatformAndTransportKinds(t *testing.T) {
	for _, ok := range []string{"android", "ios"} {
		if why := Check(Platform, ok); why != "" {
			t.Errorf("Platform rejected %q: %s", ok, why)
		}
	}
	for _, bad := range []string{"", "iOS", "watchos", "../ios"} {
		if why := Check(Platform, bad); why == "" {
			t.Errorf("Platform accepted %q", bad)
		}
	}
	for _, ok := range []string{"local", "remote", "auto", "p2p", "relay"} {
		if why := Check(Transport, ok); why != "" {
			t.Errorf("Transport rejected %q: %s", ok, why)
		}
	}
	for _, bad := range []string{"", "LOCAL", "ssh", "../remote"} {
		if why := Check(Transport, bad); why == "" {
			t.Errorf("Transport accepted %q", bad)
		}
	}
	for _, ok := range []string{"com.example.app", "com.example.app,com.example.app_1"} {
		if why := Check(Packages, ok); why != "" {
			t.Errorf("Packages rejected %q: %s", ok, why)
		}
	}
	for _, bad := range []string{"", "-com.a", "com..a", "com.a, ", "com.a/b", "1bad.pkg", "com.a;id"} {
		if why := Check(Packages, bad); why == "" {
			t.Errorf("Packages accepted %q", bad)
		}
	}
}

func TestRemoteInputKinds(t *testing.T) {
	for _, ok := range []string{"wss://relay.example.com/slot", "http://127.0.0.1:8080/slot", "ws://127.0.0.1:9000/slot"} {
		if why := Check(URL, ok); why != "" {
			t.Errorf("URL rejected %q: %s", ok, why)
		}
	}
	for _, bad := range []string{"", "ftp://example.com/slot", "wss://user:pass@example.com/slot", "wss://example.com/slot bad", "not-a-url", "-wss://a"} {
		if why := Check(URL, bad); why == "" {
			t.Errorf("URL accepted %q", bad)
		}
	}

	for _, ok := range []string{"127.0.0.1:8080", "127.0.0.1:0", "[::1]:443"} {
		if why := Check(Addr, ok); why != "" {
			t.Errorf("Addr rejected %q: %s", ok, why)
		}
	}
	for _, bad := range []string{"", "127.0.0.1", "127.0.0.1:99999", "127.0.0.1:abc", "-127.0.0.1:80"} {
		if why := Check(Addr, bad); why == "" {
			t.Errorf("Addr accepted %q", bad)
		}
	}

	for _, ok := range []string{"shared_uid", "distinct_uid", "isolated_network"} {
		if why := Check(Trust, ok); why != "" {
			t.Errorf("Trust rejected %q: %s", ok, why)
		}
	}
	for _, bad := range []string{"", "unverified", "root", "SHARED_UID"} {
		if why := Check(Trust, bad); why == "" {
			t.Errorf("Trust accepted %q", bad)
		}
	}

	for _, ok := range []string{"ABCD-EFGH-JKMN-PQRS", "0123456789ABCDEF"} {
		if why := Check(Code, ok); why != "" {
			t.Errorf("Code rejected %q: %s", ok, why)
		}
	}
	for _, bad := range []string{"", "ab", "-ABCD", "ABCD EFGH", "ABCD\nEFGH"} {
		if why := Check(Code, bad); why == "" {
			t.Errorf("Code accepted %q", bad)
		}
	}

	for _, ok := range []string{"yamux", "conn-per-stream"} {
		if why := Check(Mux, ok); why != "" {
			t.Errorf("Mux rejected %q: %s", ok, why)
		}
	}
	for _, bad := range []string{"", "quic", "smux"} {
		if why := Check(Mux, bad); why == "" {
			t.Errorf("Mux accepted %q", bad)
		}
	}

	for _, ok := range []string{"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="} {
		if why := Check(Base64, ok); why != "" {
			t.Errorf("Base64 rejected %q: %s", ok, why)
		}
	}
	for _, bad := range []string{"", "short", "AAAA AAAA AAAA AAAA", "-AAAAAAAAAAAAAAAA"} {
		if why := Check(Base64, bad); why == "" {
			t.Errorf("Base64 accepted %q", bad)
		}
	}

	for _, ok := range []string{"SER1", "SER1,SER2,USB_01"} {
		if why := Check(IDList, ok); why != "" {
			t.Errorf("IDList rejected %q: %s", ok, why)
		}
	}
	for _, bad := range []string{"", "SER1,", "SER1,../bad", "SER1, SER2"} {
		if why := Check(IDList, bad); why == "" {
			t.Errorf("IDList accepted %q", bad)
		}
	}
}
