package cli

import (
	"context"
	"runtime"

	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/upgrade"
)

// lendSetupSimVideo is the part of the iOS setup that brings sim-video, which
// makes the H.264 picture of a simulator.
type lendSetupSimVideo struct {
	SimVideo           string `json:"sim_video,omitempty"` // its path, empty: the picture is MJPEG
	SimVideoFetched    bool   `json:"sim_video_fetched,omitempty"`
	WouldFetchSimVideo bool   `json:"would_fetch_sim_video,omitempty"`
}

// setupSimVideo looks for sim-video and, online, downloads the pinned one when
// setup has not installed it yet, also beside another one on PATH. The release is
// for Apple silicon alone.
func setupSimVideo(ctx context.Context, env *registry.Env, stateDir string, online, dry bool) (lendSetupSimVideo, error) {
	out := lendSetupSimVideo{SimVideo: ios.FindSimVideo(stateDir, env.Getenv)}
	svc := servicesOf(env)
	fetch := upgrade.PinnedFetchConfig{UserAgent: env.Program + "/" + version}
	possible := svc.mac != nil && runtime.GOARCH == "arm64"
	if svc.simVideoFetch != nil {
		fetch, possible = *svc.simVideoFetch, true
	}
	if !online || !possible || ios.FindSimVideo(stateDir, nil) != "" {
		return out, nil
	}
	if dry {
		out.WouldFetchSimVideo = true
		return out, nil
	}
	fetch.DestDir = ios.SimVideoDir(stateDir)
	if err := upgrade.FetchSimVideo(ctx, fetch); err != nil {
		return out, err
	}
	out.SimVideo, out.SimVideoFetched = ios.FindSimVideo(stateDir, nil), true
	return out, nil
}

func (s lendSetupSimVideo) text() string {
	switch {
	case s.WouldFetchSimVideo:
		return "would fetch"
	case s.SimVideo == "":
		return "none"
	default:
		return s.SimVideo
	}
}
