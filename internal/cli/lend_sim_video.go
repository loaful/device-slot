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
	Path       string `json:"path,omitempty"`
	Fetched    bool   `json:"fetched"`
	WouldFetch bool   `json:"would_fetch,omitempty"`
}

// setupSimVideo looks for sim-video and, online, downloads the pinned one when
// setup has not installed it yet, also beside another one on PATH. The release is
// for Apple silicon alone.
func setupSimVideo(ctx context.Context, env *registry.Env, stateDir string, online, dry bool) (lendSetupSimVideo, error) {
	out := lendSetupSimVideo{Path: ios.FindSimVideo(stateDir, env.Getenv)}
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
		out.WouldFetch = true
		return out, nil
	}
	fetch.DestDir = ios.SimVideoDir(stateDir)
	if err := upgrade.FetchSimVideo(ctx, fetch); err != nil {
		return out, err
	}
	out.Path, out.Fetched = ios.FindSimVideo(stateDir, nil), true
	return out, nil
}

func (s lendSetupSimVideo) text() string {
	switch {
	case s.WouldFetch:
		return "would fetch"
	case s.Path == "":
		return "none"
	default:
		return s.Path
	}
}
