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

// matchProcSnippet emits a POSIX sh helper function `is_target_proc <pid>`
// that returns 0 iff /proc/<pid> is the exact scrcpy-server app_process for
// (scidHex, jarPath).
//
// Self-match prevention:
//   - Explicitly skips $$ (the shell itself).
//   - Constructs CLS and SCID via shell quote concatenation so the shell's own
//     cmdline never contains the contiguous literal needle.
//   - Requires argv[0] to be app_process (or */app_process*), cmdline to carry
//     both com.genymobile.scrcpy.Server and scid=<scidHex>, and (when environ
//     is readable) CLASSPATH=<jarPath> to match the exact jar path.
func matchProcSnippet(procRoot, jarPath, scidHex string) string {
	// Split literals across quotes so `sh -c` cmdline never self-matches.
	scidPart1, scidPart2 := scidHex[:4], scidHex[4:]
	return fmt.Sprintf(
		"PROC='%s'; JAR='%s'; "+
			"CLS='com.genymobile.''scrcpy.Server'; "+
			"SCID='scid=''%s''%s'; "+
			"NL='\n'; "+
			"is_target_proc() { "+
			"pid=\"$1\"; "+
			"[ \"$pid\" = \"$$\" ] && return 1; "+
			"c=$(cat \"$PROC/$pid/cmdline\" 2>/dev/null | tr '\\0' '\\n') || return 1; "+
			"[ -n \"$c\" ] || return 1; "+
			"argv0=${c%%%%\"$NL\"*}; "+
			"case \"$argv0\" in app_process|app_process32|app_process64|*/app_process|*/app_process32|*/app_process64) ;; *) return 1 ;; esac; "+
			"case \"$NL$c$NL\" in *\"$NL$CLS$NL\"*) ;; *) return 1 ;; esac; "+
			"case \"$NL$c$NL\" in *\"$NL$SCID$NL\"*) ;; *) return 1 ;; esac; "+
			"if e=$(cat \"$PROC/$pid/environ\" 2>/dev/null | tr '\\0' '\\n') && [ -n \"$e\" ]; then "+
			"case \"$NL$e$NL\" in *\"$NL\"CLASSPATH=\"$JAR\"\"$NL\"*) ;; *) return 1 ;; esac; "+
			"fi; "+
			"return 0; "+
			"}; ",
		procRoot, jarPath, scidPart1, scidPart2,
	)
}

// BuildLaunchWrapperCommand builds the host-owned POSIX shell wrapper that
// launches scrcpy-server v5.0.1 with fixed options, holds stdin open, and on
// stdin EOF kills ONLY the exact app_process matching (scidHex, jarPath) and
// unlinks ONLY the exact jarPath (v0.5.0 spec §3.2 step 4).
func BuildLaunchWrapperCommand(jarPath, scidHex string, enc EncoderOptions) (string, error) {
	return BuildLaunchWrapperCommandForPath(PathDirect, jarPath, scidHex, enc)
}

// BuildLaunchWrapperCommandForPath builds the host-owned POSIX shell wrapper
// using path's periodic H.264 IDR interval.
func BuildLaunchWrapperCommandForPath(path PathClass, jarPath, scidHex string, enc EncoderOptions) (string, error) {
	if err := ValidateJarPath(jarPath); err != nil {
		return "", err
	}
	if _, err := adbproto.ParseScrcpySCID(scidHex); err != nil {
		return "", envelope.New(envelope.CodeInvalidInput, "%v", err)
	}
	args := FormatFixedServerArgsForPath(path, scidHex, enc)
	matchFn := matchProcSnippet("/proc", jarPath, scidHex)
	cmd := fmt.Sprintf(
		"%s"+
			"CLASSPATH=\"$JAR\" app_process / com.genymobile.scrcpy.Server %s </dev/null & "+
			"SPID=$!; "+
			"printf 'DS_SCREEN_PID=%%s\\n' \"$SPID\"; "+
			"cat >/dev/null; "+
			"if is_target_proc \"$SPID\"; then "+
			"kill -TERM \"$SPID\" 2>/dev/null || true; sleep 0.2; "+
			"if is_target_proc \"$SPID\"; then "+
			"kill -KILL \"$SPID\" 2>/dev/null || true; fi; fi; "+
			"rm -f \"$JAR\" 2>/dev/null || true; "+
			"wait \"$SPID\" 2>/dev/null || true",
		matchFn, args,
	)
	return cmd, nil
}

// BuildCleanupAndVerifyCommand builds the host-owned shell command that:
//  1. Verifies /proc is observable (fails closed with DS_SCREEN_DIRTY=proc_unreadable if not).
//  2. Scans /proc/[0-9]* using is_target_proc (exact app_process + Server class
//     + scid + CLASSPATH=jarPath, never matching $$ or unrelated PIDs) and sends
//     SIGTERM then SIGKILL.
//  3. Removes ONLY the exact jarPath (`rm -f "$JAR"`).
//  4. Re-scans /proc/[0-9]* and checks `[ -e "$JAR" ]`, emitting exact sentinel
//     `DS_SCREEN_CLEAN=1` iff zero matching processes and no jar remain.
func BuildCleanupAndVerifyCommand(jarPath, scidHex string) (string, error) {
	return buildCleanupOrVerifyCommand("/proc", jarPath, scidHex, true)
}

// BuildVerifyOnlyCommand builds a strictly read-only verification command
// (zero kill, zero rm) used by `unpark --dry-run` to check whether the server
// process and jar are already absent.
func BuildVerifyOnlyCommand(jarPath, scidHex string) (string, error) {
	return buildCleanupOrVerifyCommand("/proc", jarPath, scidHex, false)
}

func buildCleanupOrVerifyCommand(procRoot, jarPath, scidHex string, mutate bool) (string, error) {
	if err := ValidateJarPath(jarPath); err != nil {
		return "", err
	}
	if _, err := adbproto.ParseScrcpySCID(scidHex); err != nil {
		return "", envelope.New(envelope.CodeInvalidInput, "%v", err)
	}
	matchFn := matchProcSnippet(procRoot, jarPath, scidHex)
	var mutPart string
	if mutate {
		mutPart = "for f in $(scan); do " +
			"pid=${f%%/cmdline}; pid=${pid##*/}; " +
			"if is_target_proc \"$pid\"; then kill -TERM \"$pid\" 2>/dev/null || true; fi; " +
			"done; " +
			"rm -f \"$JAR\" 2>/dev/null || true; " +
			"for f in $(scan); do " +
			"pid=${f%%/cmdline}; pid=${pid##*/}; " +
			"if is_target_proc \"$pid\"; then kill -KILL \"$pid\" 2>/dev/null || true; fi; " +
			"done; " +
			"rm -f \"$JAR\" 2>/dev/null || true; "
	}
	// Fail closed if /proc is unobservable or grep -a -l -F is unavailable/broken.
	procCheck := "if [ ! -d \"$PROC\" ] || ! command -v grep >/dev/null 2>&1; then printf '%sproc_unreadable\\n'; exit 0; fi; " +
		"if [ \"$PROC\" = '/proc' ] && ! grep -a -l -F '' \"/proc/$$/cmdline\" >/dev/null 2>&1; then printf '%sproc_unreadable\\n'; exit 0; fi; " +
		"scan() { grep -a -l -F 'app_process' \"$PROC\"/[0-9]*/cmdline 2>/dev/null || true; }; "
	cmd := fmt.Sprintf(
		"%s"+procCheck+
			"%s"+
			"FOUND=''; "+
			"for f in $(scan); do "+
			"pid=${f%%/cmdline}; pid=${pid##*/}; "+
			"if is_target_proc \"$pid\"; then FOUND=\"$FOUND $pid\"; fi; "+
			"done; "+
			"JAR_EXISTS=0; [ -e \"$JAR\" ] && JAR_EXISTS=1; "+
			"if [ -z \"$FOUND\" ] && [ \"$JAR_EXISTS\" = '0' ]; then "+
			"printf '%s\\n'; "+
			"else "+
			"printf '%sproc:%%s;jar:%%s\\n' \"$FOUND\" \"$JAR_EXISTS\"; "+
			"fi",
		matchFn, dirtySentinel, dirtySentinel, mutPart, cleanSentinel, dirtySentinel,
	)
	return cmd, nil
}

// ShellRunner executes a single host-built shell command on the target device.
type ShellRunner func(ctx context.Context, cmd string) (string, error)

// VerifyAndCleanEntry runs targeted exact-identity cleanup and absence
// confirmation for one ScreenJournalRecord within timeout. Returns nil ONLY
// when the device emits the explicit positive sentinel DS_SCREEN_CLEAN=1.
func VerifyAndCleanEntry(ctx context.Context, runShell ShellRunner, rec store.ScreenJournalRecord, timeout time.Duration) error {
	return verifyScreenEntry(ctx, runShell, rec, timeout, true)
}

func verifyScreenEntry(ctx context.Context, runShell ShellRunner, rec store.ScreenJournalRecord, timeout time.Duration, mutate bool) error {
	if runShell == nil {
		return envelope.New(envelope.CodeCleanupPending, "screen cleanup shell runner unavailable for scid %s", rec.SCID)
	}
	if timeout <= 0 {
		timeout = DefaultTeardownTimeout
	}
	var (
		cmd string
		err error
	)
	if mutate {
		cmd, err = BuildCleanupAndVerifyCommand(rec.JarPath, rec.SCID)
	} else {
		cmd, err = BuildVerifyOnlyCommand(rec.JarPath, rec.SCID)
	}
	if err != nil {
		return envelope.New(envelope.CodeCleanupPending, "invalid screen journal entry (scid=%s jar=%s): %v", rec.SCID, rec.JarPath, err)
	}

	cleanCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	maxAttempts := 5
	if !mutate {
		maxAttempts = 1
	}

	var lastDetail string
	deadline, _ := cleanCtx.Deadline()
	for attempt := 0; attempt < maxAttempts; attempt++ {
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
		if !mutate || cleanCtx.Err() != nil || time.Now().After(deadline) || attempt+1 >= maxAttempts {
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

// VerifyDeviceScreenEntries verifies (and when dryRun is false, cleans) the
// exact provided screen journal entries for serial via upstream ADB smart-socket
// without touching disk journals.
func VerifyDeviceScreenEntries(ctx context.Context, dial adbbridge.UpstreamDialer, serial string, entries []store.ScreenJournalRecord, dryRun bool) error {
	if len(entries) == 0 {
		return nil
	}
	runner := func(rctx context.Context, cmd string) (string, error) {
		return adbbridge.RunDeviceShell(rctx, dial, serial, cmd)
	}
	var failures []string
	for _, rec := range entries {
		if verr := verifyScreenEntry(ctx, runner, rec, DefaultTeardownTimeout, !dryRun); verr != nil {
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
// journals for serial on device and removes only the verified entries (plus
// cleanup_pending marker when no newer entries appeared).
func ReconcileScreenJournals(ctx context.Context, dial adbbridge.UpstreamDialer, stateDir, serial string) error {
	journals, err := store.ReadScreenJournalsForSerial(stateDir, serial)
	if err != nil {
		return err
	}
	if err := VerifyDeviceScreenEntries(ctx, dial, serial, journals, false); err != nil {
		return err
	}
	for _, rec := range journals {
		if err := store.RemoveScreenJournalEntry(stateDir, serial, rec.LeaseID, rec.Fence, rec.SCID); err != nil {
			return err
		}
	}
	rem, err := store.ReadScreenJournalsForSerial(stateDir, serial)
	if err != nil {
		return err
	}
	if len(rem) == 0 {
		return store.DeleteCleanupPending(stateDir, serial)
	}
	return nil
}
