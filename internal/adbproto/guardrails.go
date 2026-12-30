package adbproto

import (
	"path"
	"strings"
)

const (
	// UnboundedLogcatReason explains why an unbounded remote `adb logcat`
	// stream was rejected by Policy.AuthorizeDeviceService.
	UnboundedLogcatReason = "unbounded remote adb logcat is refused; pass -d (dump), -t <count>, -m <count>, or wrap with `timeout <sec> logcat`"

	// InstallUserRestrictedToken is the Android PackageManager failure token
	// emitted when an OEM security prompt or setting blocks ADB APK install.
	InstallUserRestrictedToken = "INSTALL_FAILED_USER_RESTRICTED"

	// InstallUserRestrictedHint is the non-retryable diagnostic guidance
	// surfaced when a remote package install hits INSTALL_FAILED_USER_RESTRICTED.
	InstallUserRestrictedHint = "device-slot [device_prompt_required, retryable=false]: APK installation was blocked by an on-device confirmation prompt or OEM setting (INSTALL_FAILED_USER_RESTRICTED). Do not blindly retry; ask the device owner to approve the prompt or enable USB/ADB installation in Developer Options (for example MIUI 'Install via USB'), or inspect and tap the prompt with `device-slot screen shot -o /tmp/prompt.png` and `device-slot screen tap`."
)

// IsShellV2FramedService reports whether an ADB device service uses the 5-byte
// shell_v2 packet framing ([id:1][len:4le][payload]) on the wire.
func IsShellV2FramedService(service string) bool {
	if strings.HasPrefix(service, "abb:") {
		return true
	}
	rest, ok := strings.CutPrefix(service, "shell,")
	if !ok {
		return false
	}
	opts, _, hasColon := strings.Cut(rest, ":")
	if !hasColon {
		return false
	}
	for _, opt := range strings.Split(opts, ",") {
		if opt == "v2" {
			return true
		}
	}
	return false
}

// extractShellCommand returns the shell command body from `shell:<cmd>`,
// `shell,<opts>:<cmd>`, or `exec:<cmd>`, or ("", false) for other services.
func extractShellCommand(service string) (string, bool) {
	if cmd, ok := strings.CutPrefix(service, "shell:"); ok {
		return cmd, true
	}
	if rest, ok := strings.CutPrefix(service, "shell,"); ok {
		_, cmd, hasColon := strings.Cut(rest, ":")
		if hasColon {
			return cmd, true
		}
		return "", false
	}
	if cmd, ok := strings.CutPrefix(service, "exec:"); ok {
		return cmd, true
	}
	return "", false
}

// IsPackageInstallService reports whether service invokes Android APK
// installation via `abb_exec:package\x00install*`, `abb:package\x00install*`,
// or shell/exec `pm install*` / `cmd package install*`.
func IsPackageInstallService(service string) bool {
	if payload, ok := cutABBPayload(service); ok {
		parts := strings.Split(payload, "\x00")
		if len(parts) >= 2 && parts[0] == "package" && isInstallSubcmd(parts[1]) {
			return true
		}
		return false
	}
	cmd, ok := extractShellCommand(service)
	if !ok {
		return false
	}
	return shellContainsPackageInstall(cmd, 0)
}

func cutABBPayload(service string) (string, bool) {
	if p, ok := strings.CutPrefix(service, "abb_exec:"); ok {
		return p, true
	}
	if p, ok := strings.CutPrefix(service, "abb:"); ok {
		return p, true
	}
	return "", false
}

func isInstallSubcmd(arg string) bool {
	return arg == "install" || strings.HasPrefix(arg, "install-")
}

func shellContainsPackageInstall(cmd string, depth int) bool {
	if depth > 2 {
		return false
	}
	for _, seg := range splitShellSegments(cmd) {
		words := stripCommandPrefixes(seg)
		if len(words) < 2 {
			continue
		}
		base := path.Base(words[0])
		if base == "sh" || base == "bash" || base == "ash" || base == "mksh" {
			if inner, ok := extractShellDashC(words[1:]); ok && shellContainsPackageInstall(inner, depth+1) {
				return true
			}
			continue
		}
		if base == "pm" && isInstallSubcmd(words[1]) {
			return true
		}
		if base == "cmd" && len(words) >= 3 && words[1] == "package" && isInstallSubcmd(words[2]) {
			return true
		}
	}
	return false
}

// IsUnboundedLogcatService reports whether an ADB shell/exec service runs
// `logcat` in unbounded streaming mode (without `-d`/`--dump`, `-t`,
// `-m`/`--max-count`, `-c`/`--clear`, `-g`/`--buffer-size`, `-S`/`--statistics`,
// `-h`/`--help`, `--version`, or an on-device `timeout` wrapper).
func IsUnboundedLogcatService(service string) bool {
	cmd, ok := extractShellCommand(service)
	if !ok {
		return false
	}
	return shellContainsUnboundedLogcat(cmd, 0)
}

func shellContainsUnboundedLogcat(cmd string, depth int) bool {
	if depth > 2 {
		return false
	}
	for _, seg := range splitShellSegments(cmd) {
		if segmentIsUnboundedLogcat(seg, depth) {
			return true
		}
	}
	return false
}

func segmentIsUnboundedLogcat(words []string, depth int) bool {
	// Skip leading env assignments and wrappers; a `timeout` wrapper bounds
	// the entire segment.
	i := 0
	for i < len(words) {
		w := words[i]
		if isEnvAssignment(w) {
			i++
			continue
		}
		base := path.Base(w)
		switch base {
		case "export":
			// Stock `adb logcat` sends `export ANDROID_LOG_TAGS=""; exec logcat ...`.
			return false
		case "timeout":
			// On-device `timeout <dur> logcat ...` bounds execution only when
			// a non-zero duration is supplied (duration 0 disables the timeout
			// in toybox/GNU timeout).
			if timeoutWrapperIsBounded(words[i+1:]) {
				return false
			}
			i = advancePastTimeoutHeader(words, i)
			continue
		case "exec", "command", "nohup":
			i++
			for i < len(words) && strings.HasPrefix(words[i], "-") && words[i] != "--" {
				// `exec -a name cmd` takes a value for -a.
				if base == "exec" && words[i] == "-a" && i+1 < len(words) {
					i += 2
					continue
				}
				i++
			}
			if i < len(words) && words[i] == "--" {
				i++
			}
			continue
		case "env":
			i++
			for i < len(words) {
				if words[i] == "--" {
					i++
					break
				}
				if isEnvAssignment(words[i]) {
					i++
					continue
				}
				if words[i] == "-u" && i+1 < len(words) {
					i += 2
					continue
				}
				if strings.HasPrefix(words[i], "-") {
					i++
					continue
				}
				break
			}
			continue
		case "nice":
			i++
			for i < len(words) {
				if words[i] == "-n" && i+1 < len(words) {
					i += 2
					continue
				}
				if strings.HasPrefix(words[i], "-") {
					i++
					continue
				}
				break
			}
			continue
		case "toybox", "busybox":
			i++
			continue
		}
		break
	}
	if i >= len(words) {
		return false
	}
	base := path.Base(words[i])
	if base == "sh" || base == "bash" || base == "ash" || base == "mksh" {
		if inner, ok := extractShellDashC(words[i+1:]); ok {
			return shellContainsUnboundedLogcat(inner, depth+1)
		}
		return false
	}
	if base != "logcat" {
		return false
	}
	return !logcatArgsAreBounded(words[i+1:])
}

// logcatArgsAreBounded parses Android logcat option tokens and reports whether
// any flag makes logcat terminate on its own (dump/count/clear/stats/help).
// Note: lowercase `-t` implies `-d` (bounded), whereas uppercase `-T` starts
// printing from a count/time and keeps streaming (unbounded).
func logcatArgsAreBounded(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			continue
		}
		if strings.HasPrefix(a, "--") {
			name, hasEq := a, false
			if cut, _, ok := strings.Cut(a, "="); ok {
				name, hasEq = cut, true
			}
			switch name {
			case "--dump", "--clear", "--statistics", "--help", "--version":
				return true
			case "--max-count":
				return true
			case "--buffer-size":
				// `-g` / `--buffer-size` prints buffer size and exits (no arg).
				return true
			case "--format", "--buffer", "--file", "--rotate-kbytes", "--rotate-count",
				"--regex", "--pid", "--uid", "--prune":
				if !hasEq && i+1 < len(args) {
					i++
				}
			}
			continue
		}

		// Short flag or short flag cluster (e.g. -d, -dv, -t50, -vthreadtime, -T50).
		cluster := a[1:]
		for j := 0; j < len(cluster); j++ {
			ch := cluster[j]
			switch ch {
			case 'd', 'c', 'g', 'G', 'S', 'h', 'p':
				return true
			case 't', 'm':
				// `-t <count|time>` implies `-d`; `-m <count>` stops after count lines.
				return true
			case 'v', 'b', 'e', 'f', 'n', 'r', 'P', 'T':
				// These options take an argument: if anything remains in the
				// same token (e.g. -vthreadtime, -T50), it is this flag's value
				// and MUST NOT be scanned as further short flags; otherwise
				// consume the next argv token.
				if j+1 >= len(cluster) && i+1 < len(args) {
					i++
				}
				j = len(cluster) // done with this cluster
			}
		}
	}
	return false
}

func timeoutDurationToken(args []string) (string, int) {
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "--" {
			i++
			break
		}
		if !strings.HasPrefix(a, "-") {
			break
		}
		if a == "-s" || a == "-k" || a == "--signal" || a == "--kill-after" {
			i += 2
			continue
		}
		i++
	}
	if i >= len(args) {
		return "", len(args)
	}
	return args[i], i + 1
}

func timeoutWrapperIsBounded(args []string) bool {
	dur, _ := timeoutDurationToken(args)
	if dur == "" {
		return false
	}
	// Strip optional suffix (s/m/h/d) and check for at least one non-zero digit.
	trimmed := strings.TrimRight(dur, "smhdSMHD")
	if trimmed == "" {
		return false
	}
	hasNonZero := false
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if c >= '1' && c <= '9' {
			hasNonZero = true
		} else if c != '0' && c != '.' {
			return false
		}
	}
	return hasNonZero
}

func advancePastTimeoutHeader(words []string, timeoutIdx int) int {
	_, consumed := timeoutDurationToken(words[timeoutIdx+1:])
	return timeoutIdx + 1 + consumed
}

func stripCommandPrefixes(words []string) []string {
	i := 0
	for i < len(words) {
		w := words[i]
		if isEnvAssignment(w) {
			i++
			continue
		}
		base := path.Base(w)
		if base == "exec" || base == "command" || base == "nohup" || base == "toybox" || base == "busybox" {
			i++
			continue
		}
		break
	}
	return words[i:]
}

func extractShellDashC(args []string) (string, bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return "", false
		}
		if a == "-c" {
			if i+1 < len(args) {
				return args[i+1], true
			}
			return "", false
		}
		// Combined short flags like -ec or -lc.
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsRune(a[1:], 'c') {
			if i+1 < len(args) {
				return args[i+1], true
			}
			return "", false
		}
	}
	return "", false
}

func isEnvAssignment(w string) bool {
	eq := strings.IndexByte(w, '=')
	if eq <= 0 {
		return false
	}
	name := w[:eq]
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

// splitShellSegments splits a POSIX shell command into pipeline/list segments
// of unquoted words, respecting single quotes, double quotes, and backslash
// escapes.
func splitShellSegments(cmd string) [][]string {
	var (
		segments [][]string
		curSeg   []string
		curWord  strings.Builder
		hasWord  bool
		inSingle bool
		inDouble bool
	)
	flushWord := func() {
		if hasWord {
			curSeg = append(curSeg, curWord.String())
			curWord.Reset()
			hasWord = false
		}
	}
	flushSeg := func() {
		flushWord()
		if len(curSeg) > 0 {
			segments = append(segments, curSeg)
			curSeg = nil
		}
	}

	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if inSingle {
			if c == '\'' {
				inSingle = false
			} else {
				curWord.WriteByte(c)
				hasWord = true
			}
			continue
		}
		if inDouble {
			if c == '\\' && i+1 < len(cmd) {
				i++
				curWord.WriteByte(cmd[i])
				hasWord = true
				continue
			}
			if c == '"' {
				inDouble = false
			} else {
				curWord.WriteByte(c)
				hasWord = true
			}
			continue
		}
		switch c {
		case '\\':
			if i+1 < len(cmd) {
				i++
				curWord.WriteByte(cmd[i])
				hasWord = true
			}
		case '\'':
			inSingle = true
			hasWord = true
		case '"':
			inDouble = true
			hasWord = true
		case ' ', '\t', '\r':
			flushWord()
		case '\n', ';':
			flushSeg()
		case '|':
			flushSeg()
			if i+1 < len(cmd) && cmd[i+1] == '|' {
				i++
			}
		case '&':
			flushSeg()
			if i+1 < len(cmd) && cmd[i+1] == '&' {
				i++
			}
		default:
			curWord.WriteByte(c)
			hasWord = true
		}
	}
	flushSeg()
	return segments
}
