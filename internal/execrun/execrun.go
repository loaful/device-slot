// Package execrun executes the child command for one-shot `device-slot exec`.
// It is one of the AST-enforced exec owners: it resolves the target executable
// against the injected PATH, injects lease environment variables into the child
// process only, connects caller stdio without leaking extra descriptors,
// forwards SIGINT/SIGTERM with a bounded wait, and guarantees orderly cleanup.
package execrun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/envelope"
)

// DefaultSignalGrace is how long exec waits for a child to exit after
// forwarding SIGINT or SIGTERM before forcibly stopping (SIGKILL) and reaping
// the direct child so a local lease is never released while its direct child
// still holds device access.
const DefaultSignalGrace = 2 * time.Second

const killReapTimeout = 2 * time.Second

// Request describes one child command execution.
type Request struct {
	Command     []string
	BaseEnv     []string
	PathEnv     string
	Cwd         string
	InjectEnv   map[string]string
	StripEnv    []string
	Streams     envelope.Streams
	SignalGrace time.Duration
	// Signals optionally overrides OS SIGINT/SIGTERM subscription in tests.
	Signals <-chan os.Signal
	// OnStart, when non-nil, is invoked immediately after cmd.Start() succeeds
	// and before waiting for the child to exit.
	OnStart func()
}

// ResolveExecutable checks that cmdName resolves to an executable regular file
// using cwd (for relative paths and relative PATH entries such as ".") and
// pathEnv (for bare names), returning an absolute path so exec.Command never
// performs a second lookup after a lease has been acquired.
func ResolveExecutable(cmdName, cwd, pathEnv string) (string, error) {
	if cmdName == "" {
		return "", envelope.New(envelope.CodeUsageError, "exec requires a command after '--'")
	}
	resolveRel := func(cand string) string {
		if filepath.IsAbs(cand) {
			return filepath.Clean(cand)
		}
		if cwd != "" {
			return filepath.Clean(filepath.Join(cwd, cand))
		}
		if abs, err := filepath.Abs(cand); err == nil {
			return abs
		}
		return filepath.Clean(cand)
	}
	if strings.Contains(cmdName, "/") {
		cand := resolveRel(cmdName)
		if isExecutableFile(cand) {
			return cand, nil
		}
		return "", envelope.New(envelope.CodeNotFound, "command %q is not an executable file", cmdName)
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			dir = "."
		}
		cand := resolveRel(filepath.Join(dir, cmdName))
		if isExecutableFile(cand) {
			return cand, nil
		}
	}
	return "", envelope.New(envelope.CodeNotFound, "command %q not found on PATH", cmdName)
}

// Run executes req.Command using resolvedPath, injecting req.InjectEnv into
// the child environment only, and invokes cleanup once the child exits or
// after forwarding SIGINT/SIGTERM. Returns the child's exit code (or 130/143
// on SIGINT/SIGTERM).
func Run(resolvedPath string, req Request, cleanup func() error) (int, error) {
	cmd := exec.Command(resolvedPath, req.Command[1:]...)
	cmd.Dir = req.Cwd
	cmd.Env = BuildChildEnv(req.BaseEnv, req.InjectEnv, req.StripEnv)
	cmd.Stdin = req.Streams.In
	cmd.Stdout = req.Streams.Out
	cmd.Stderr = req.Streams.Err
	// ExtraFiles is intentionally nil so no extra descriptors leak to the child.
	cmd.ExtraFiles = nil

	sigCh := req.Signals
	if sigCh == nil {
		ch := make(chan os.Signal, 2)
		signal.Notify(ch, unix.SIGINT, unix.SIGTERM)
		defer signal.Stop(ch)
		sigCh = ch
	}

	if err := cmd.Start(); err != nil {
		if cleanup != nil {
			_ = cleanup()
		}
		return 1, envelope.New(envelope.CodeInternal, "start %q: %v", req.Command[0], err)
	}
	if req.OnStart != nil {
		req.OnStart()
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	grace := req.SignalGrace
	if grace <= 0 {
		grace = DefaultSignalGrace
	}

	var exitCode int
	childReaped := false
	select {
	case err := <-waitCh:
		exitCode = exitStatusFromWait(err)
		childReaped = true
	case sig := <-sigCh:
		if cmd.Process != nil {
			_ = cmd.Process.Signal(sig)
		}
		timer := time.NewTimer(grace)
		select {
		case <-waitCh:
			timer.Stop()
			childReaped = true
		case <-timer.C:
			// Grace expired while the direct child is still running: force-stop
			// and reap it before releasing a local lease so another caller
			// cannot overlap on the same device.
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			killTimer := time.NewTimer(killReapTimeout)
			select {
			case <-waitCh:
				killTimer.Stop()
				childReaped = true
			case <-killTimer.C:
			}
		}
		switch sig {
		case unix.SIGINT:
			exitCode = 130
		case unix.SIGTERM:
			exitCode = 143
		default:
			exitCode = 130
		}
	}

	if !childReaped {
		// Direct child could not be verified reaped after SIGKILL; skip
		// immediate lease deletion and emit diagnostic on stderr.
		if req.Streams.Err != nil {
			fmt.Fprintf(req.Streams.Err, "device-slot exec warning: direct child could not be reaped after SIGKILL; skipping immediate lease deletion\n")
		}
		return exitCode, nil
	}

	if cleanup != nil {
		if err := cleanup(); err != nil {
			// Child already owned stdout and its exit status is the command's
			// contract (spec §8.2); report teardown failure separately on stderr.
			if req.Streams.Err != nil {
				fmt.Fprintf(req.Streams.Err, "device-slot exec cleanup warning: %v\n", err)
			}
		}
	}
	return exitCode, nil
}

// BuildChildEnv returns a fresh environment slice copied from baseEnv with
// strip keys removed and inject keys added/replaced. baseEnv is never mutated.
func BuildChildEnv(baseEnv []string, inject map[string]string, strip []string) []string {
	drop := make(map[string]bool, len(inject)+len(strip))
	for _, k := range strip {
		drop[k] = true
	}
	for k := range inject {
		drop[k] = true
	}
	out := make([]string, 0, len(baseEnv)+len(inject))
	for _, entry := range baseEnv {
		k, _, ok := strings.Cut(entry, "=")
		if ok && drop[k] {
			continue
		}
		out = append(out, entry)
	}
	for k, v := range inject {
		out = append(out, k+"="+v)
	}
	return out
}

func exitStatusFromWait(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		if code := ee.ExitCode(); code >= 0 {
			return code
		}
	}
	return 1
}

func isExecutableFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0
}

var pngMagic = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

const defaultFFmpegTimeout = 10 * time.Second

// DecodeH264ToPNG decodes an Annex-B H.264 stream (config + IDR + optional
// deltas from the cached current-epoch GOP) into a single PNG image of the
// last decoded frame using a fixed-argv, PATH-resolved ffmpeg process (v0.5.0
// spec §3.1, §3.5). When ffmpeg is absent from PATH it returns
// CodeDependencyMissing with an actionable `--format h264` fallback hint.
func DecodeH264ToPNG(ctx context.Context, pathEnv, cwd string, annexB []byte) ([]byte, error) {
	if len(annexB) == 0 {
		return nil, envelope.New(envelope.CodeInvalidInput, "cannot decode empty H.264 snapshot stream")
	}
	ffmpegPath, err := ResolveExecutable("ffmpeg", cwd, pathEnv)
	if err != nil {
		return nil, envelope.New(
			envelope.CodeDependencyMissing,
			"ffmpeg not found on PATH; required to decode H.264 screen snapshots to PNG",
		).WithHint("install ffmpeg (for example `brew install ffmpeg`) or pass --format h264 to save raw Annex-B H.264").
			WithDetails(map[string]any{"dependency": "ffmpeg", "fallback": "--format h264"})
	}

	tmpDir, err := os.MkdirTemp("", "ds-shot-*")
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "create snapshot decode temp dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	if err := os.Chmod(tmpDir, 0o700); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "chmod snapshot decode temp dir: %v", err)
	}
	outPath := filepath.Join(tmpDir, "frame.png")

	runCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		runCtx, cancel = context.WithTimeout(ctx, defaultFFmpegTimeout)
		defer cancel()
	}

	// Fixed argv: never accepts caller-chosen ffmpeg flags.
	cmd := exec.CommandContext(
		runCtx,
		ffmpegPath,
		"-y",
		"-hide_banner",
		"-loglevel", "error",
		"-f", "h264",
		"-i", "pipe:0",
		"-f", "image2",
		"-update", "1",
		outPath,
	)
	cmd.Stdin = bytes.NewReader(annexB)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.ExtraFiles = nil

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, envelope.New(envelope.CodeInternal, "ffmpeg snapshot decode failed: %s", msg)
	}
	pngBytes, err := os.ReadFile(outPath)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "read decoded PNG snapshot: %v", err)
	}
	if len(pngBytes) < len(pngMagic) || !bytes.Equal(pngBytes[:len(pngMagic)], pngMagic) {
		return nil, envelope.New(envelope.CodeInternal, "ffmpeg produced invalid PNG output (%d bytes)", len(pngBytes))
	}
	return pngBytes, nil
}
