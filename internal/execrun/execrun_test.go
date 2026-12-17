package execrun

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/envelope"
)

func TestBuildChildEnvInjectsAndStripsWithoutMutatingBase(t *testing.T) {
	base := []string{"PATH=/usr/bin:/bin", "ANDROID_SERIAL=old", "SIMULATOR_UDID=stale"}
	origCopy := append([]string(nil), base...)
	got := BuildChildEnv(base, map[string]string{
		"ANDROID_SERIAL":    "emulator-5554",
		"DEVICE_SLOT_LEASE": "sl-abc",
	}, []string{"SIMULATOR_UDID"})

	// Base slice must not be mutated.
	for i := range base {
		if base[i] != origCopy[i] {
			t.Fatalf("base[%d] mutated to %q", i, base[i])
		}
	}
	envMap := map[string]string{}
	for _, kv := range got {
		k, v, _ := strings.Cut(kv, "=")
		envMap[k] = v
	}
	if envMap["ANDROID_SERIAL"] != "emulator-5554" || envMap["DEVICE_SLOT_LEASE"] != "sl-abc" {
		t.Fatalf("unexpected injected env: %v", envMap)
	}
	if _, ok := envMap["SIMULATOR_UDID"]; ok {
		t.Fatalf("stale SIMULATOR_UDID was not stripped: %v", envMap)
	}
	if _, ok := envMap["ADB_SERVER_SOCKET"]; ok {
		t.Fatalf("ADB_SERVER_SOCKET should not be present: %v", envMap)
	}
}

func TestRunPropagatesExitStatusAndRunsCleanup(t *testing.T) {
	shPath, err := ResolveExecutable("sh", "", "/bin:/usr/bin")
	if err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	cleaned := false
	code, err := Run(shPath, Request{
		Command: []string{"sh", "-c", `printf "%s|%s|%s" "$ANDROID_SERIAL" "$DEVICE_SLOT_LEASE" "${ADB_SERVER_SOCKET:-unset}"; exit 42`},
		BaseEnv: []string{"PATH=/bin:/usr/bin"},
		PathEnv: "/bin:/usr/bin",
		InjectEnv: map[string]string{
			"ANDROID_SERIAL":    "emulator-5554",
			"DEVICE_SLOT_LEASE": "sl-test42",
		},
		Streams: envelope.Streams{Out: &out, Err: &errBuf},
	}, func() error {
		cleaned = true
		return nil
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if code != 42 {
		t.Fatalf("exit code = %d, want 42", code)
	}
	if !cleaned {
		t.Fatal("cleanup did not run")
	}
	if out.String() != "emulator-5554|sl-test42|unset" {
		t.Fatalf("child stdout = %q, want %q", out.String(), "emulator-5554|sl-test42|unset")
	}
}

func TestRunSignalForwardsAndCleansUpWith143(t *testing.T) {
	sleepPath, err := ResolveExecutable("sleep", "", "/bin:/usr/bin")
	if err != nil {
		t.Fatal(err)
	}
	sigCh := make(chan os.Signal, 1)
	go func() {
		time.Sleep(60 * time.Millisecond)
		sigCh <- unix.SIGTERM
	}()
	cleaned := false
	code, err := Run(sleepPath, Request{
		Command:     []string{"sleep", "30"},
		BaseEnv:     []string{"PATH=/bin:/usr/bin"},
		PathEnv:     "/bin:/usr/bin",
		Streams:     envelope.Streams{Out: &bytes.Buffer{}, Err: &bytes.Buffer{}},
		SignalGrace: 500 * time.Millisecond,
		Signals:     sigCh,
	}, func() error {
		cleaned = true
		return nil
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if code != 143 || !cleaned {
		t.Fatalf("got code=%d cleaned=%v, want 143 and true", code, cleaned)
	}
}

func TestRunKillsAndReapsTermIgnoringChildBeforeCleanup(t *testing.T) {
	shPath, err := ResolveExecutable("sh", "", "/bin:/usr/bin")
	if err != nil {
		t.Fatal(err)
	}
	sigCh := make(chan os.Signal, 1)
	go func() {
		time.Sleep(80 * time.Millisecond)
		sigCh <- unix.SIGTERM
	}()
	cleaned := false
	code, err := Run(shPath, Request{
		Command:     []string{"sh", "-c", `trap '' TERM; while true; do sleep 1; done`},
		BaseEnv:     []string{"PATH=/bin:/usr/bin"},
		PathEnv:     "/bin:/usr/bin",
		Streams:     envelope.Streams{Out: &bytes.Buffer{}, Err: &bytes.Buffer{}},
		SignalGrace: 150 * time.Millisecond,
		Signals:     sigCh,
	}, func() error {
		cleaned = true
		return nil
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if code != 143 || !cleaned {
		t.Fatalf("got code=%d cleaned=%v, want 143 and true", code, cleaned)
	}
}

func TestResolveExecutableRelativePATHEntryResolvesAbsolute(t *testing.T) {
	dir := t.TempDir()
	script := dir + "/probe-local-cmd"
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 24\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	resolved, err := ResolveExecutable("probe-local-cmd", dir, ".:/usr/bin:/bin")
	if err != nil {
		t.Fatalf("ResolveExecutable failed: %v", err)
	}
	if resolved != script {
		t.Fatalf("resolved = %q, want absolute %q", resolved, script)
	}
	code, err := Run(resolved, Request{
		Command: []string{"probe-local-cmd"},
		BaseEnv: []string{"PATH=.:/usr/bin:/bin"},
		PathEnv: ".:/usr/bin:/bin",
		Cwd:     dir,
		Streams: envelope.Streams{Out: &bytes.Buffer{}, Err: &bytes.Buffer{}},
	}, nil)
	if err != nil || code != 24 {
		t.Fatalf("Run relative PATH cmd = (%d, %v), want (24, nil)", code, err)
	}
}

func TestRunOnStartCallback(t *testing.T) {
	shPath, err := ResolveExecutable("sh", "", "/bin:/usr/bin")
	if err != nil {
		t.Fatal(err)
	}
	started := 0
	code, err := Run(shPath, Request{
		Command: []string{"sh", "-c", "exit 0"},
		BaseEnv: []string{"PATH=/bin:/usr/bin"},
		Streams: envelope.Streams{Out: &bytes.Buffer{}, Err: &bytes.Buffer{}},
		OnStart: func() { started++ },
	}, nil)
	if err != nil || code != 0 || started != 1 {
		t.Fatalf("Run valid cmd = (code=%d err=%v started=%d), want (0, nil, 1)", code, err, started)
	}

	startedFail := 0
	_, err = Run(t.TempDir()+"/does-not-exist", Request{
		Command: []string{"does-not-exist"},
		BaseEnv: []string{"PATH=/bin:/usr/bin"},
		Streams: envelope.Streams{Out: &bytes.Buffer{}, Err: &bytes.Buffer{}},
		OnStart: func() { startedFail++ },
	}, nil)
	if err == nil || startedFail != 0 {
		t.Fatalf("Run missing cmd = (err=%v started=%d), want non-nil err and started=0", err, startedFail)
	}
}

func TestDecodeH264ToPNGMissingDependencyAndFakeFFmpeg(t *testing.T) {
	emptyDir := t.TempDir()
	// Missing ffmpeg on PATH -> CodeDependencyMissing with --format h264 hint.
	_, err := DecodeH264ToPNG(context.Background(), emptyDir, emptyDir, []byte{0, 0, 0, 1, 0x67})
	if err == nil {
		t.Fatalf("expected dependency_missing error when ffmpeg absent")
	}
	ae := envelope.As(err)
	if ae.Code != envelope.CodeDependencyMissing {
		t.Fatalf("error code = %q, want %q", ae.Code, envelope.CodeDependencyMissing)
	}
	if !strings.Contains(ae.Hint, "--format h264") {
		t.Fatalf("expected --format h264 hint, got %q", ae.Hint)
	}

	// Fake PATH-resolved ffmpeg verifies fixed argv and writes a valid PNG header.
	binDir := t.TempDir()
	argsLog := filepath.Join(t.TempDir(), "ffmpeg-args.txt")
	fakeFFmpeg := filepath.Join(binDir, "ffmpeg")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" > '" + argsLog + "'\n" +
		"cat >/dev/null\n" +
		"out=''\n" +
		"for a in \"$@\"; do out=\"$a\"; done\n" +
		"printf '\\211PNG\\r\\n\\032\\nFAKEPNGDATA' > \"$out\"\n" +
		"exit 0\n"
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	pngBytes, err := DecodeH264ToPNG(context.Background(), binDir+":/bin:/usr/bin", binDir, []byte{0, 0, 0, 1, 0x65, 1, 2, 3})
	if err != nil {
		t.Fatalf("DecodeH264ToPNG with fake ffmpeg failed: %v", err)
	}
	if !bytes.HasPrefix(pngBytes, pngMagic) {
		t.Fatalf("decoded output missing PNG magic header: %x", pngBytes)
	}
	loggedArgs, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(loggedArgs), "-f h264 -i pipe:0 -f image2 -update 1") {
		t.Fatalf("unexpected fixed ffmpeg argv: %q", string(loggedArgs))
	}
}
