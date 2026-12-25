package ios

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"
)

// SimVideoVersion is the release of facebook/idb that the pinned sim-video is of.
const SimVideoVersion = "v1.8.0"

const simVideoName = "sim-video"

// SimVideoDir is where `lend setup --ios` puts sim-video. Only a verified
// download gets there, whole.
func SimVideoDir(stateDir string) string {
	return filepath.Join(stateDir, "ios", simVideoName, SimVideoVersion)
}

// FindSimVideo returns the path of the sim-video that setup installed, or of one
// on PATH, or "".
func FindSimVideo(stateDir string, getenv func(string) string) string {
	dirs := []string{SimVideoDir(stateDir)}
	if getenv != nil {
		dirs = append(dirs, filepath.SplitList(getenv("PATH"))...)
	}
	for _, dir := range dirs {
		p := filepath.Join(dir, simVideoName)
		if fi, err := os.Stat(p); filepath.IsAbs(p) && err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}

var mainDisplay = regexp.MustCompile(`(?s)Display class: 0\s+Default width: (\d+)\s+Default height: (\d+)`)

// SimulatorDisplay reads the size of a simulator's own display in pixels, as it
// is before any turn.
func (r Runner) SimulatorDisplay(ctx context.Context, tracker *ProcessTracker, xcrunPath string, target Target) (w, h int, err error) {
	if err := ValidateTarget(target); err != nil {
		return 0, 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	err = runTracked(ctx, tracker, xcrunPath, []string{"simctl", "--set", target.DeviceSet, "io", target.UDID, "enumerate"}, r.baseEnv(), nil, &stdout, &stderr)
	if err != nil {
		return 0, 0, wrapXcrunErr("simctl io enumerate", tracker, ctx, stderr.String(), err)
	}
	if m := mainDisplay.FindSubmatch(stdout.Bytes()); m != nil {
		w, _ = strconv.Atoi(string(m[1]))
		h, _ = strconv.Atoi(string(m[2]))
	}
	if w <= 0 || h <= 0 {
		return 0, 0, fmt.Errorf("simctl io enumerate names no main display")
	}
	return w, h, nil
}

// Alive reports whether the runner of a simulator still runs. Its process is one
// of this Mac, and ends with the simulator.
func (h *WDARunner) Alive() bool { return pidAlive(h.RunnerPID()) }
