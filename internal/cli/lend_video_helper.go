package cli

import (
	"context"
	"fmt"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/registry"
)

// lendSetupVideoHelper is the program that makes H.264 of an iPhone's screen.
type lendSetupVideoHelper struct {
	Path       string `json:"path,omitempty"`
	Built      bool   `json:"built"`
	WouldBuild bool   `json:"would_build,omitempty"`
	Error      string `json:"error,omitempty"`
}

func videoHelperState(stateDir string) lendSetupVideoHelper {
	path := ios.FindVideoHelper(stateDir)
	return lendSetupVideoHelper{Path: path, Built: path != ""}
}

// buildVideoHelper builds it. A failure is reported and does not fail the setup:
// without the helper an iPhone's screen is WebDriverAgent's MJPEG.
func buildVideoHelper(env *registry.Env, stateDir string) lendSetupVideoHelper {
	_, err := (ios.Runner{Environ: env.Environ()}).BuildVideoHelper(context.Background(), env.Getenv, stateDir)
	out := videoHelperState(stateDir)
	if err != nil {
		out.Error = envelope.As(err).Message
	}
	return out
}

// warnings says what a failed build costs.
func (h lendSetupVideoHelper) warnings() []string {
	if h.Error == "" {
		return nil
	}
	return []string{"iPhone screens stay MJPEG, the H.264 video helper was not built: " + h.Error}
}

func (h lendSetupVideoHelper) text() string {
	if h.WouldBuild {
		return fmt.Sprintf("would_build_video_helper=%v", h.WouldBuild)
	}
	return fmt.Sprintf("video_helper_built=%v", h.Built)
}
