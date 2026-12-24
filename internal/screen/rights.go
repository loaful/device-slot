package screen

import (
	"fmt"
	"strings"

	"github.com/loaful/device-slot/internal/envelope"
)

// Rights identifies the explicit screen capability tier granted to a Caller
// (v0.5.0 spec §3.3). Empty or unknown values fail closed.
type Rights string

const (
	RightsView     Rights = "view"
	RightsInteract Rights = "interact"
	RightsDebug    Rights = "debug"
)

// ValidRights reports whether r is a recognized screen rights tier.
func ValidRights(r Rights) bool {
	switch r {
	case RightsView, RightsInteract, RightsDebug:
		return true
	default:
		return false
	}
}

// AllowsVideo reports whether r grants H.264 screen streaming.
func (r Rights) AllowsVideo() bool {
	return ValidRights(r)
}

// AllowsInput reports whether r grants the allowlisted typed input opcodes.
func (r Rights) AllowsInput() bool {
	return r == RightsInteract || r == RightsDebug
}

// PathClass selects the per-path default encoder envelope (v0.5.0 spec §3.4).
type PathClass string

const (
	PathDirect  PathClass = "direct"
	PathTurnUDP PathClass = "turn_udp"
	PathRelay   PathClass = "relay"
	// PathSlow is a relay or TURN route that turned out not to carry their
	// picture.
	PathSlow PathClass = "slow"
)

// PathDefaults holds the maximum allowed encoder settings for one path class.
type PathDefaults struct {
	MaxSize      int
	MaxFPS       int
	VideoBitRate int
}

// DefaultsForPath returns the defaults and ceilings of path. The relay's keep a
// lease with a moving picture and a dragging finger under 200 messages a second
// at the broker (docs/evidence/relay-picture.json). A slow or an unknown path
// gets what 0.15 MB/s carry.
func DefaultsForPath(path PathClass) PathDefaults {
	switch path {
	case PathDirect:
		return PathDefaults{MaxSize: 1920, MaxFPS: 60, VideoBitRate: 8_000_000}
	case PathRelay, PathTurnUDP:
		return PathDefaults{MaxSize: 1024, MaxFPS: 60, VideoBitRate: 2_000_000}
	default:
		return PathDefaults{MaxSize: 1024, MaxFPS: 20, VideoBitRate: 1_000_000}
	}
}

// EncoderOptions are the resolved, clamped encoder bounds for a screen session.
// Callers may lower max_size, max_fps, and video_bit_rate below the path
// defaults, never raise them (v0.5.0 spec §3.2 step 1).
type EncoderOptions struct {
	MaxSize      int `json:"max_size"`
	MaxFPS       int `json:"max_fps"`
	VideoBitRate int `json:"video_bit_rate"`
}

// ResolveEncoderOptions clamps requested options against the path class ceiling
// and rejects negative values fail-closed.
func ResolveEncoderOptions(path PathClass, req EncoderOptions) (EncoderOptions, error) {
	if req.MaxSize < 0 || req.MaxFPS < 0 || req.VideoBitRate < 0 {
		return EncoderOptions{}, envelope.New(envelope.CodeInvalidInput, "screen encoder options must be non-negative")
	}
	def := DefaultsForPath(path)
	out := EncoderOptions{
		MaxSize:      def.MaxSize,
		MaxFPS:       def.MaxFPS,
		VideoBitRate: def.VideoBitRate,
	}
	if req.MaxSize > 0 && req.MaxSize < out.MaxSize {
		out.MaxSize = req.MaxSize
	}
	if req.MaxFPS > 0 && req.MaxFPS < out.MaxFPS {
		out.MaxFPS = req.MaxFPS
	}
	if req.VideoBitRate > 0 && req.VideoBitRate < out.VideoBitRate {
		out.VideoBitRate = req.VideoBitRate
	}
	return out, nil
}

const (
	// DirectIFrameIntervalSec is the periodic H.264 IDR interval on direct paths.
	DirectIFrameIntervalSec = 4
	// RelayIFrameIntervalSec widens periodic H.264 IDRs on reliable relay and
	// TURN paths so slow links avoid 4 s keyframe serialization stalls while RESET_VIDEO serves immediate on-demand IDRs on subscribe or
	// queue overflow.
	RelayIFrameIntervalSec = 60
)

// IFrameIntervalForPath returns the host-enforced H.264 periodic IDR interval
// in seconds for path. Only explicit PathDirect uses the 4 s interval;
// PathRelay, PathTurnUDP, and unknown paths fail safe to the 60 s relay
// interval, matching DefaultsForPath.
func IFrameIntervalForPath(path PathClass) int {
	if path == PathDirect {
		return DirectIFrameIntervalSec
	}
	return RelayIFrameIntervalSec
}

// FixedServerArgs returns the exact host-controlled scrcpy-server v5.0.1
// argument list per spec §3.2 step 1 (direct-path IDR cadence). Caller input
// never chooses server flags; only clamped max_size, max_fps, and
// video_bit_rate vary.
func FixedServerArgs(scidHex string, enc EncoderOptions) []string {
	return FixedServerArgsForPath(PathDirect, scidHex, enc)
}

// FixedServerArgsForPath returns the host-controlled scrcpy-server v5.0.1
// argument list using path's periodic H.264 IDR interval.
func FixedServerArgsForPath(path PathClass, scidHex string, enc EncoderOptions) []string {
	return []string{
		ScrcpyVersion,
		"scid=" + scidHex,
		"video_source=display",
		"audio=false",
		"control=true",
		"tunnel_forward=true",
		// The server's own cleanup process unlinks the jar at once and restores
		// settings that these arguments never change. The Host removes the jar.
		"cleanup=false",
		"power_on=false",
		"stay_awake=false",
		"show_touches=false",
		"power_off_on_close=false",
		"clipboard_autosync=false",
		"send_device_meta=true",
		"send_frame_meta=true",
		"send_dummy_byte=true",
		"send_stream_meta=true",
		"video_codec=h264",
		fmt.Sprintf("video_codec_options=i-frame-interval:int=%d", IFrameIntervalForPath(path)),
		fmt.Sprintf("max_size=%d", enc.MaxSize),
		fmt.Sprintf("max_fps=%d", enc.MaxFPS),
		fmt.Sprintf("video_bit_rate=%d", enc.VideoBitRate),
	}
}

// FormatFixedServerArgs joins FixedServerArgs into a space-delimited argument
// string; every token is strictly host-generated alphanumeric/punctuation.
func FormatFixedServerArgs(scidHex string, enc EncoderOptions) string {
	return strings.Join(FixedServerArgs(scidHex, enc), " ")
}

// FormatFixedServerArgsForPath joins FixedServerArgsForPath into a
// space-delimited argument string.
func FormatFixedServerArgsForPath(path PathClass, scidHex string, enc EncoderOptions) string {
	return strings.Join(FixedServerArgsForPath(path, scidHex, enc), " ")
}
