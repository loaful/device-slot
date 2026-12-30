package ioshost

import (
	"context"

	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/screen"
)

// findEncoder looks for what makes the H.264 of a screen: idb's sim-video, which
// only a simulator has, and else the video helper. Without either the picture is
// WebDriverAgent's MJPEG.
func findEncoder(stateDir string, getenv func(string) string, simulator bool) (simVideo, helper string) {
	if simulator {
		simVideo = ios.FindSimVideo(stateDir, getenv)
	}
	if simVideo == "" {
		helper = ios.FindVideoHelper(stateDir)
	}
	return simVideo, helper
}

// ScreenCodec says what the picture of a device will be, and why it is no H.264.
func ScreenCodec(stateDir string, getenv func(string) string, simulator bool) (codec, fallback string) {
	if sim, helper := findEncoder(stateDir, getenv, simulator); sim+helper == "" {
		return screen.CodecMJPEG, screen.FallbackVideoMissing
	}
	return screen.CodecH264, ""
}

// videoSource is the encoder of the device whose WebDriverAgent is w, nil without
// one. alive says whether a simulator still runs.
func videoSource(p wdaLaunchParams, w screen.WDA, sid string, alive func() bool, procs *ios.ProcessTracker) screen.VideoSource {
	sim, helper := findEncoder(p.stateDir, p.getenv, p.target.IsSimulator)
	switch {
	case sim != "":
		sv := &simVideo{
			path: sim, target: p.target, tracker: procs, alive: alive,
			display: func(ctx context.Context) (w, h int, err error) {
				return ios.Runner{Environ: p.environ}.SimulatorDisplay(ctx, procs, p.xcrunPath, p.target)
			},
		}
		if p.displayW > 0 && p.displayH > 0 {
			sv.long = max(p.displayW, p.displayH)
		}
		return sv
	case helper != "":
		return wdaVideo{wda: w, sid: sid, helper: helper, procs: procs}
	}
	return nil
}
