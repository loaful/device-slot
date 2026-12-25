package ioshost

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/screen"
)

// sim-video makes the picture of a simulator and the video helper that of
// everything else; what is said ahead of a screen agrees with what it gets.
func TestVideoSourceOfEachDevice(t *testing.T) {
	none := func(string) string { return "" }
	put := func(t *testing.T, path string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct{ simVideo, helper, simulator, isSim, isHelper bool }{
		"simulator":                   {simVideo: true, helper: true, simulator: true, isSim: true},
		"simulator without sim-video": {helper: true, simulator: true, isHelper: true},
		"iPhone":                      {simVideo: true, helper: true, isHelper: true},
		"iPhone without the helper":   {simVideo: true},
		"simulator without either":    {simulator: true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if c.simVideo {
				put(t, filepath.Join(ios.SimVideoDir(dir), "sim-video"))
			}
			if c.helper {
				put(t, ios.VideoHelperPath(dir))
			}
			p := wdaLaunchParams{stateDir: dir, getenv: none, target: ios.Target{IsSimulator: c.simulator}}
			src := videoSource(p, nil, "sid", func() bool { return true }, ios.NewProcessTracker())
			_, isSim := src.(*simVideo)
			_, isHelper := src.(wdaVideo)
			if isSim != c.isSim || isHelper != c.isHelper {
				t.Errorf("the source is %T", src)
			}
			want, why := screen.CodecH264, ""
			if src == nil {
				want, why = screen.CodecMJPEG, screen.FallbackVideoMissing
			}
			if codec, fallback := ScreenCodec(dir, none, c.simulator); codec != want || fallback != why {
				t.Errorf("ScreenCodec: %s %q", codec, fallback)
			}
		})
	}
}
