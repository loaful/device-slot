package screen

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/store"
)

const (
	// DefaultTeardownTimeout bounds device-side server/jar absence confirmation
	// per v0.5.0 spec §3.2 step 9 (3 s on an attached device).
	DefaultTeardownTimeout = 3 * time.Second

	cleanSentinel = "DS_SCREEN_CLEAN=1"
	dirtySentinel = "DS_SCREEN_DIRTY="
)

var strictJarPathRe = regexp.MustCompile(`^/data/local/tmp/ds-screen-[0-9]+-[0-9a-f]{8}\.jar$`)

// ValidateJarPath ensures jarPath matches the host-generated pattern before
// embedding it in any host-built device shell command.
func ValidateJarPath(jarPath string) error {
	if !strictJarPathRe.MatchString(jarPath) {
		return envelope.New(envelope.CodeInvalidInput, "invalid host screen jar path %q", jarPath)
	}
	return nil
}

// BuildLaunchWrapperCommand builds the host-owned POSIX shell wrapper that
// launches scrcpy-server v5.0.1 with fixed options, holds stdin open, and on
// stdin EOF kills ONLY the server matching exact scid=<scidHex> and unlinks
// ONLY the exact jarPath (v0.5.0 spec §3.2 step 4).
func BuildLaunchWrapperCommand(jarPath, scidHex string, enc EncoderOptions) (string, error) {
	if err := ValidateJarPath(jarPath); err != nil {
		return "", err
	}
	if _, err := adbproto.ParseScrcpySCID(scidHex); err != nil {
		return "", envelope.New(envelope.CodeInvalidInput, "%v", err)
	}
	args := FormatFixedServerArgs(scidHex, enc)
	// Strictly host-constructed tokens: jarPath and scidHex are regex-verified,
	// args contains only fixed ASCII words and positive integers.
	cmd := fmt.Sprintf(
		"JAR='%s'; "+
			"CLASSPATH=\"$JAR\" app_process / com.genymobile.scrcpy.Server %s </dev/null & "+
			"SPID=$!; "+
			"printf 'DS_SCREEN_PID=%%s\\n' \"$SPID\"; "+
			"cat >/dev/null; "+
			"if [ -r \"/proc/$SPID/cmdline\" ] && tr '\\0' ' ' < \"/proc/$SPID/cmdline\" | grep -qF 'scid=%s'; then "+
			"kill -TERM \"$SPID\" 2>/dev/null || true; sleep 0.2; "+
			"if [ -r \"/proc/$SPID/cmdline\" ] && tr '\\0' ' ' < \"/proc/$SPID/cmdline\" | grep -qF 'scid=%s'; then "+
			"kill -KILL \"$SPID\" 2>/dev/null || true; fi; fi; "+
			"rm -f \"$JAR\" 2>/dev/null || true; "+
			"wait \"$SPID\" 2>/dev/null || true",
		jarPath, args, scidHex, scidHex,
	)
	return cmd, nil
}

// BuildCleanupAndVerifyCommand builds the host-owned shell command that:
//  1. Scans /proc/[0-9]*/cmdline for processes matching BOTH exact
//     `com.genymobile.scrcpy.Server` AND `scid=<scidHex>` (never bare PIDs,
//     never wildcards), sending SIGTERM then SIGKILL if still matching.
//  2. Removes ONLY the exact jarPath (`rm -f '<jarPath>'`).
//  3. Re-scans /proc/[0-9]*/cmdline and checks `[ -e '<jarPath>' ]`, emitting
//     exact sentinel `DS_SCREEN_CLEAN=1` iff zero matching processes and no jar
//     remain, or `DS_SCREEN_DIRTY=...` otherwise.
func BuildCleanupAndVerifyCommand(jarPath, scidHex string) (string, error) {
	if err := ValidateJarPath(jarPath); err != nil {
		return "", err
	}
	if _, err := adbproto.ParseScrcpySCID(scidHex); err != nil {
		return "", envelope.New(envelope.CodeInvalidInput, "%v", err)
	}
	cmd := fmt.Sprintf(
		"SCID='scid=%s'; JAR='%s'; "+
			"for p in /proc/[0-9]*; do "+
			"pid=${p#/proc/}; "+
			"if [ -r \"$p/cmdline\" ]; then "+
			"c=$(tr '\\0' ' ' < \"$p/cmdline\" 2>/dev/null); "+
			"case \"$c\" in *com.genymobile.scrcpy.Server*\"$SCID\"*|*\"$SCID\"*com.genymobile.scrcpy.Server*) "+
			"kill -TERM \"$pid\" 2>/dev/null || true ;; esac; "+
			"fi; done; "+
			"rm -f \"$JAR\" 2>/dev/null || true; "+
			"for p in /proc/[0-9]*; do "+
			"pid=${p#/proc/}; "+
			"if [ -r \"$p/cmdline\" ]; then "+
			"c=$(tr '\\0' ' ' < \"$p/cmdline\" 2>/dev/null); "+
			"case \"$c\" in *com.genymobile.scrcpy.Server*\"$SCID\"*|*\"$SCID\"*com.genymobile.scrcpy.Server*) "+
			"kill -KILL \"$pid\" 2>/dev/null || true ;; esac; "+
			"fi; done; "+
			"rm -f \"$JAR\" 2>/dev/null || true; "+
			"FOUND=''; "+
			"for p in /proc/[0-9]*; do "+
			"pid=${p#/proc/}; "+
			"if [ -r \"$p/cmdline\" ]; then "+
			"c=$(tr '\\0' ' ' < \"$p/cmdline\" 2>/dev/null); "+
			"case \"$c\" in *com.genymobile.scrcpy.Server*\"$SCID\"*|*\"$SCID\"*com.genymobile.scrcpy.Server*) "+
			"FOUND=\"$FOUND $pid\" ;; esac; "+
			"fi; done; "+
			"JAR_EXISTS=0; [ -e \"$JAR\" ] && JAR_EXISTS=1; "+
			"if [ -z \"$FOUND\" ] && [ \"$JAR_EXISTS\" = '0' ]; then "+
			"printf '%s\\n'; "+
			"else "+
			"printf '%sproc:%%s;jar:%%s\\n' \"$FOUND\" \"$JAR_EXISTS\"; "+
			"fi",
		scidHex, jarPath, cleanSentinel, dirtySentinel,
	)
	return cmd, nil
}

// ShellRunner executes a single host-built shell command on the target device.
type ShellRunner func(ctx context.Context, cmd string) (string, error)

// VerifyAndCleanEntry runs targeted exact-identity cleanup and absence
// confirmation for one ScreenJournalRecord within timeout. Returns nil ONLY
// when the device emits the explicit positive sentinel DS_SCREEN_CLEAN=1.
func VerifyAndCleanEntry(ctx context.Context, runShell ShellRunner, rec store.ScreenJournalRecord, timeout time.Duration) error {
	if runShell == nil {
		return envelope.New(envelope.CodeCleanupPending, "screen cleanup shell runner unavailable for scid %s", rec.SCID)
	}
	if timeout <= 0 {
		timeout = DefaultTeardownTimeout
	}
	cmd, err := BuildCleanupAndVerifyCommand(rec.JarPath, rec.SCID)
	if err != nil {
		return envelope.New(envelope.CodeCleanupPending, "invalid screen journal entry (scid=%s jar=%s): %v", rec.SCID, rec.JarPath, err)
	}

	cleanCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var lastDetail string
	deadline, _ := cleanCtx.Deadline()
	for attempt := 0; ; attempt++ {
		out, rerr := runShell(cleanCtx, cmd)
		if rerr == nil {
			if hasExactCleanSentinel(out) {
				return nil
			}
			lastDetail = strings.TrimSpace(out)
			if lastDetail == "" {
				lastDetail = "empty verification output (missing DS_SCREEN_CLEAN=1 sentinel)"
			}
		} else {
			lastDetail = rerr.Error()
		}
		if cleanCtx.Err() != nil || time.Now().After(deadline) || attempt >= 4 {
			break
		}
		select {
		case <-cleanCtx.Done():
			break
		case <-time.After(150 * time.Millisecond):
		}
	}
	return envelope.New(
		envelope.CodeCleanupPending,
		"screen cleanup unconfirmed for scid %s (%s): %s",
		rec.SCID, rec.JarPath, lastDetail,
	).WithDetails(map[string]any{
		"scid":     rec.SCID,
		"jar_path": rec.JarPath,
		"detail":   lastDetail,
	})
}

func hasExactCleanSentinel(out string) bool {
	for _, rawLine := range strings.Split(out, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if line == cleanSentinel {
			return true
		}
	}
	return false
}

// VerifyDeviceScreenClean reconciles every persisted write-ahead screen journal
// entry for serial against the attached device via upstream ADB smart-socket
// (zero subprocesses). Returns nil ONLY when every entry is confirmed absent
// (zero matching server process and jar absent). Never mutates disk journals;
// the caller removes journals atomically under pool.lock after nil is returned.
func VerifyDeviceScreenClean(ctx context.Context, dial adbbridge.UpstreamDialer, stateDir, serial string) error {
	journals, err := store.ReadScreenJournalsForSerial(stateDir, serial)
	if err != nil {
		return err
	}
	if len(journals) == 0 {
		return nil
	}
	runner := func(rctx context.Context, cmd string) (string, error) {
		return adbbridge.RunDeviceShell(rctx, dial, serial, cmd)
	}
	var failures []string
	for _, rec := range journals {
		if verr := VerifyAndCleanEntry(ctx, runner, rec, DefaultTeardownTimeout); verr != nil {
			failures = append(failures, verr.Error())
		}
	}
	if len(failures) > 0 {
		return envelope.New(
			envelope.CodeCleanupPending,
			"screen cleanup unconfirmed on %s: %s",
			serial, strings.Join(failures, "; "),
		).WithDetails(map[string]any{"serial": serial})
	}
	return nil
}

// ReconcileScreenJournals verifies and cleans all persisted write-ahead screen
// journals for serial on device and removes confirmed-clean entries and
// cleanup_pending markers from disk.
func ReconcileScreenJournals(ctx context.Context, dial adbbridge.UpstreamDialer, stateDir, serial string) error {
	if err := VerifyDeviceScreenClean(ctx, dial, stateDir, serial); err != nil {
		return err
	}
	if err := store.DeleteScreenJournalsForSerial(stateDir, serial); err != nil {
		return err
	}
	return store.DeleteCleanupPending(stateDir, serial)
}
